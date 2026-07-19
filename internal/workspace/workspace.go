// Package workspace provides bounded, non-mutating access to a Git workspace.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nikbrik/coding_writer/internal/storage"
	"github.com/nikbrik/coding_writer/internal/validation"
)

const (
	MaxFileBytes    = 512 << 10
	MaxSearchResult = 100
	MaxPatchFiles   = 20
	MaxPatchBytes   = 1 << 20
)

type Workspace struct {
	Root       string
	beforeRead func(string)
}

type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
	Lines   int    `json:"lines"`
}

type SearchMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type Change struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	IfSHA256 string `json:"if_sha256"`
}

func Open(ctx context.Context, dir string) (Workspace, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return Workspace{}, fmt.Errorf("not_git_repo: %w", err)
	}
	rawRoot := string(out)
	if !strings.HasSuffix(rawRoot, "\n") {
		return Workspace{}, errors.New("unsafe_workspace: Git root record is not newline-terminated")
	}
	root := strings.TrimSuffix(rawRoot, "\n")
	if root == "" {
		return Workspace{}, errors.New("unsafe_workspace: empty Git root")
	}
	for _, r := range root {
		if unicode.IsControl(r) {
			return Workspace{}, errors.New("unsafe_workspace: control character in Git root")
		}
	}
	if err := storage.EnsureNoSymlinkParents(root); err != nil {
		return Workspace{}, fmt.Errorf("unsafe_workspace: %w", err)
	}
	return Workspace{Root: root}, nil
}

// SafePath validates a single repository-relative path and prevents writes to
// agent state or Git internals. .agents and .github remain allowed project docs.
func (w Workspace) SafePath(path string) (string, error) {
	if path == "" || filepath.IsAbs(path) || strings.ContainsAny(path, "\\\x00") {
		return "", errors.New("path must be a non-empty repo-relative path")
	}
	if strings.Contains(strings.ToLower(path), "%2e") || strings.Contains(strings.ToLower(path), "%2f") {
		return "", errors.New("encoded path is not allowed")
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("path escapes repository")
	}
	for _, r := range clean {
		if unicode.IsControl(r) {
			return "", errors.New("control character in path")
		}
	}
	first := strings.ToLower(strings.Split(clean, "/")[0])
	if first == ".git" || first == ".codingwriter" || first == ".assistant" {
		return "", errors.New("protected project path")
	}
	full, err := storage.SafeJoin(w.Root, filepath.FromSlash(clean))
	if err != nil {
		return "", err
	}
	if err := storage.EnsureNoSymlinkParents(full); err != nil {
		return "", err
	}
	if err := storage.RejectSymlinkTarget(full); err != nil {
		return "", err
	}
	return clean, nil
}

func (w Workspace) Read(path string, startLine, maxLines int) (File, bool, error) {
	path, err := w.SafePath(path)
	if err != nil {
		return File{}, false, err
	}
	data, err := w.readFile(path)
	if err != nil {
		return File{}, false, err
	}
	if len(data) > MaxFileBytes {
		return File{}, false, fmt.Errorf("file exceeds %d byte limit", MaxFileBytes)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return File{}, false, errors.New("binary file is not readable")
	}
	if validation.HasSecret(string(data)) {
		return File{}, false, errors.New("secret-like file content is not readable")
	}
	lines := strings.Split(string(data), "\n")
	if startLine < 1 {
		startLine = 1
	}
	if maxLines < 1 {
		maxLines = len(lines)
	}
	from := startLine - 1
	if from > len(lines) {
		from = len(lines)
	}
	remaining := len(lines) - from
	to := len(lines)
	truncated := false
	if maxLines < remaining {
		to = from + maxLines
		truncated = true
	}
	return File{Path: path, Content: strings.Join(lines[from:to], "\n"), SHA256: Hash(data), Lines: len(lines)}, truncated, nil
}

func (w Workspace) Search(query, prefix string, caseSensitive bool, max int) ([]SearchMatch, bool, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, false, errors.New("query is required")
	}
	if max < 1 || max > MaxSearchResult {
		max = MaxSearchResult
	}
	if prefix != "" {
		canonical, err := w.SafePath(prefix)
		if err != nil {
			return nil, false, err
		}
		prefix = canonical
	}
	cmd := exec.Command("git", "-C", w.Root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	out, err := cmd.Output()
	if err != nil {
		return nil, false, err
	}
	needle := query
	if validation.HasSecret(query) {
		return nil, false, errors.New("secret-like search query is not allowed")
	}
	if !caseSensitive {
		needle = strings.ToLower(needle)
	}
	var matches []SearchMatch
	incomplete := false
	for _, path := range strings.Split(string(out), "\x00") {
		if path == "" {
			continue
		}
		path = filepath.ToSlash(path)
		if prefix != "" && path != prefix && !strings.HasPrefix(path, strings.TrimSuffix(prefix, "/")+"/") {
			continue
		}
		if _, err := w.SafePath(path); err != nil {
			incomplete = true
			continue
		}
		data, err := w.readFile(path)
		if err != nil || len(data) > MaxFileBytes || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			incomplete = true
			continue
		}
		for n, line := range strings.Split(string(data), "\n") {
			candidate := line
			if !caseSensitive {
				candidate = strings.ToLower(candidate)
			}
			if strings.Contains(candidate, needle) {
				redacted, _ := validation.RedactText(line)
				matches = append(matches, SearchMatch{Path: path, Line: n + 1, Text: redacted})
				if len(matches) == max {
					return matches, true, nil
				}
			}
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Path == matches[j].Path {
			return matches[i].Line < matches[j].Line
		}
		return matches[i].Path < matches[j].Path
	})
	return matches, incomplete, nil
}

func (w Workspace) ValidateChanges(changes []Change) error {
	if len(changes) == 0 || len(changes) > MaxPatchFiles {
		return errors.New("invalid number of changes")
	}
	total, seen := 0, map[string]bool{}
	for _, change := range changes {
		path, err := w.SafePath(change.Path)
		if err != nil {
			return err
		}
		if w.ignored(path) {
			return fmt.Errorf("ignored path: %s", path)
		}
		if seen[path] {
			return fmt.Errorf("duplicate path: %s", path)
		}
		seen[path] = true
		data := []byte(change.Content)
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return fmt.Errorf("binary content: %s", path)
		}
		if validation.HasSecret(change.Content) {
			return fmt.Errorf("secret-like content: %s", path)
		}
		total += len(data)
		if total > MaxPatchBytes {
			return errors.New("patch exceeds byte limit")
		}
		current, err := w.readFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		actual := "absent"
		if err == nil {
			if len(current) > MaxFileBytes {
				return fmt.Errorf("current file exceeds %d byte limit: %s", MaxFileBytes, path)
			}
			if !utf8.Valid(current) || bytes.IndexByte(current, 0) >= 0 {
				return fmt.Errorf("current file is binary: %s", path)
			}
			if validation.HasSecret(string(current)) {
				return fmt.Errorf("current file has secret-like content: %s", path)
			}
			actual = Hash(current)
		}
		if change.IfSHA256 != actual {
			return fmt.Errorf("stale file hash: %s", path)
		}
		if err == nil && bytes.Equal(current, data) {
			return fmt.Errorf("no content change: %s", path)
		}
	}
	return nil
}

func (w Workspace) ignored(path string) bool {
	cmd := exec.Command("git", "-C", w.Root, "check-ignore", "--quiet", "--", path)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	return true
}

func (w Workspace) readFile(path string) ([]byte, error) {
	if w.beforeRead != nil {
		w.beforeRead(path)
	}
	return secureReadFile(w.Root, filepath.FromSlash(path))
}

func Hash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
