// Package patchset persists reviewed workspace changes and applies them only
// after an explicit UI decision.
package patchset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	pathpkg "path"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/storage"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

type Status string

const (
	Pending    Status = "pending"
	Applied    Status = "applied"
	Rejected   Status = "rejected"
	Conflicted Status = "conflicted"
	Failed     Status = "failed"
)

type FileChange struct {
	Path       string `json:"path"`
	Operation  string `json:"operation"`
	BaseSHA256 string `json:"base_sha256"`
	NewSHA256  string `json:"new_sha256"`
	NewContent string `json:"new_content"`
}

type PatchSet struct {
	ID            string        `json:"id"`
	SessionID     string        `json:"session_id"`
	TaskID        string        `json:"task_id"`
	WorkspaceRoot string        `json:"workspace_root"`
	BaseHead      string        `json:"base_head"`
	DiffSHA256    string        `json:"diff_sha256"`
	UnifiedDiff   string        `json:"unified_diff"`
	Files         []FileChange  `json:"files"`
	Status        Status        `json:"status"`
	Reason        string        `json:"reason,omitempty"`
	Journal       *ApplyJournal `json:"apply_journal,omitempty"`
	CreatedAt     time.Time     `json:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at"`
}

type Store struct {
	StorageDir         string
	rename             func(string, string) error
	link               func(string, string) error
	save               func(PatchSet) error
	beforeInstall      func(int)
	afterInstall       func(int) error
	afterArtifactCheck func(int)
	syncFile           func(string) error
	syncDir            func(string) error
}

func (s Store) Save(p PatchSet) error {
	if s.save != nil {
		return s.save(p)
	}
	if err := storage.ValidateID(p.ID); err != nil {
		return err
	}
	path, err := storage.SafeJoin(s.StorageDir, "patchsets", p.ID+".json")
	if err != nil {
		return err
	}
	return storage.AtomicWriteJSON(path, p)
}

func (s Store) Load(id string) (PatchSet, error) {
	if err := storage.ValidateID(id); err != nil {
		return PatchSet{}, err
	}
	path, err := storage.SafeJoin(s.StorageDir, "patchsets", id+".json")
	if err != nil {
		return PatchSet{}, err
	}
	var p PatchSet
	if err := storage.ReadJSON(path, &p); err != nil {
		return PatchSet{}, err
	}
	if err := validateStoredPatchSet(p, id); err != nil {
		return PatchSet{}, err
	}
	return p, nil
}

func validateStoredPatchSet(p PatchSet, requestedID string) error {
	if p.ID != requestedID || p.WorkspaceRoot == "" || p.DiffSHA256 != reviewHash(p.WorkspaceRoot, p.BaseHead, p.UnifiedDiff, p.Files) {
		return errors.New("invalid persisted patchset reviewed diff integrity")
	}
	if p.Status != Pending && p.Status != Applied && p.Status != Rejected && p.Status != Conflicted && p.Status != Failed {
		return errors.New("invalid persisted patchset status")
	}
	if p.Journal != nil {
		switch p.Journal.Phase {
		case journalApplying:
			if p.Status != Pending || p.Journal.FailureStatus != "" || p.Journal.FailureReason != "" {
				return errors.New("invalid persisted apply journal")
			}
		case journalRollingBack:
			if (p.Status != Pending && p.Status != Failed) || (p.Journal.FailureStatus != Conflicted && p.Journal.FailureStatus != Failed) || strings.TrimSpace(p.Journal.FailureReason) == "" {
				return errors.New("invalid persisted rollback journal")
			}
		default:
			return errors.New("invalid persisted apply journal phase")
		}
	}
	if len(p.Files) == 0 || len(p.Files) > workspace.MaxPatchFiles {
		return errors.New("invalid persisted patchset files")
	}
	seen, total := map[string]bool{}, 0
	for _, file := range p.Files {
		if !validStoredFilePath(file.Path) || seen[file.Path] || (file.Operation != "create" && file.Operation != "update") || workspace.Hash([]byte(file.NewContent)) != file.NewSHA256 {
			return errors.New("invalid persisted patchset file")
		}
		if file.Operation == "create" && file.BaseSHA256 != "absent" || file.Operation == "update" && file.BaseSHA256 == "absent" {
			return errors.New("invalid persisted patchset operation")
		}
		seen[file.Path] = true
		total += len(file.NewContent)
	}
	if total > workspace.MaxPatchBytes {
		return errors.New("invalid persisted patchset size")
	}
	return nil
}

func Create(ctx context.Context, ws workspace.Workspace, sessionID, taskID string, changes []workspace.Change) (PatchSet, error) {
	if err := ws.ValidateChanges(changes); err != nil {
		return PatchSet{}, err
	}
	now := time.Now().UTC()
	p := PatchSet{ID: app.NewID("patch"), SessionID: sessionID, TaskID: taskID, WorkspaceRoot: ws.Root, Status: Pending, CreatedAt: now, UpdatedAt: now}
	head, err := git(ctx, ws.Root, "rev-parse", "HEAD")
	if err != nil {
		return PatchSet{}, err
	}
	p.BaseHead = strings.TrimSpace(head)
	for _, change := range changes {
		path, _ := ws.SafePath(change.Path)
		op := "update"
		if change.IfSHA256 == "absent" {
			op = "create"
		}
		p.Files = append(p.Files, FileChange{Path: path, Operation: op, BaseSHA256: change.IfSHA256, NewSHA256: workspace.Hash([]byte(change.Content)), NewContent: change.Content})
	}
	sort.Slice(p.Files, func(i, j int) bool { return p.Files[i].Path < p.Files[j].Path })
	p.UnifiedDiff, err = renderDiff(ws, p.Files)
	if err != nil {
		return PatchSet{}, err
	}
	p.DiffSHA256 = reviewHash(p.WorkspaceRoot, p.BaseHead, p.UnifiedDiff, p.Files)
	return p, nil
}

// Apply performs all conflict checks before it touches any target. Files are
// installed through same-directory temporary files then renamed.
func (s Store) Apply(ctx context.Context, id, expectedDiff string) (PatchSet, error) {
	path, pathErr := s.path(id)
	if pathErr != nil {
		return PatchSet{}, pathErr
	}
	var result PatchSet
	err := storage.WithFileLock(path, true, func() error {
		var applyErr error
		result, applyErr = s.applyUnlocked(ctx, id, expectedDiff)
		return applyErr
	})
	return result, err
}

func (s Store) path(id string) (string, error) {
	if err := storage.ValidateID(id); err != nil {
		return "", err
	}
	return storage.SafeJoin(s.StorageDir, "patchsets", id+".json")
}

func (s Store) applyUnlocked(ctx context.Context, id, expectedDiff string) (PatchSet, error) {
	p, err := s.Load(id)
	if err != nil {
		return PatchSet{}, err
	}
	if expectedDiff != p.DiffSHA256 {
		return p, errors.New("patchset diff changed")
	}
	if p.Status == Applied {
		txn, err := newWorkspaceApplyTransaction(p.WorkspaceRoot, p, s, false, true)
		if err != nil {
			return p, err
		}
		defer txn.Close()
		if err := txn.VerifyAllNew(); err != nil {
			return p, errors.New("applied patchset no longer matches workspace")
		}
		for i := range p.Files {
			_ = txn.Cleanup(i)
		}
		_ = txn.SyncAll()
		return p, nil
	}
	if p.Journal == nil && p.Status != Pending {
		return p, fmt.Errorf("patchset is %s", p.Status)
	}
	if p.Journal != nil && p.Status != Pending && p.Status != Failed {
		return p, fmt.Errorf("patchset is %s", p.Status)
	}
	ws, err := workspace.Open(ctx, p.WorkspaceRoot)
	if err != nil {
		return p, err
	}
	persistConflict := func(cause error) (PatchSet, error) {
		p.Status, p.Reason, p.UpdatedAt = Conflicted, cause.Error(), time.Now().UTC()
		conflictErr := fmt.Errorf("patchset_conflict: %w", cause)
		if saveErr := s.Save(p); saveErr != nil {
			conflictErr = errors.Join(conflictErr, fmt.Errorf("persist conflict status: %w", saveErr))
		}
		return p, conflictErr
	}
	var preflightErr error
	if p.Journal == nil || p.Journal.Phase == journalApplying {
		currentHead, headErr := git(ctx, ws.Root, "rev-parse", "HEAD")
		if headErr != nil {
			return p, headErr
		}
		if strings.TrimSpace(currentHead) != p.BaseHead {
			preflightErr = conflictErrorf("workspace HEAD changed after patch review")
		}
	}
	if p.Journal == nil && preflightErr == nil {
		changes := make([]workspace.Change, 0, len(p.Files))
		for _, f := range p.Files {
			changes = append(changes, workspace.Change{Path: f.Path, Content: f.NewContent, IfSHA256: f.BaseSHA256})
		}
		if err := ws.ValidateChanges(changes); err != nil {
			return persistConflict(err)
		}
		canonicalDiff, err := renderDiff(ws, p.Files)
		if err != nil {
			return persistConflict(err)
		}
		if canonicalDiff != p.UnifiedDiff || reviewHash(p.WorkspaceRoot, p.BaseHead, canonicalDiff, p.Files) != p.DiffSHA256 {
			return p, errors.New("patchset content does not match reviewed diff")
		}
	}
	if p.Journal == nil && preflightErr != nil {
		return persistConflict(preflightErr)
	}
	return s.applyDurable(p, preflightErr)
}

func (s Store) Reject(id string) (PatchSet, error) {
	path, pathErr := s.path(id)
	if pathErr != nil {
		return PatchSet{}, pathErr
	}
	var result PatchSet
	err := storage.WithFileLock(path, true, func() error {
		var rejectErr error
		result, rejectErr = s.rejectUnlocked(id)
		return rejectErr
	})
	return result, err
}

func (s Store) rejectUnlocked(id string) (PatchSet, error) {
	p, err := s.Load(id)
	if err != nil {
		return PatchSet{}, err
	}
	if p.Status == Rejected {
		return p, nil
	}
	if p.Status != Pending {
		return p, fmt.Errorf("patchset is %s", p.Status)
	}
	if p.Journal != nil {
		return p, errors.New("patchset apply recovery is pending")
	}
	p.Status, p.UpdatedAt = Rejected, time.Now().UTC()
	return p, s.Save(p)
}

func git(ctx context.Context, root string, args ...string) (string, error) {
	// exec.CommandContext is intentionally argv-only; no shell is involved.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func renderDiff(ws workspace.Workspace, files []FileChange) (string, error) {
	var b strings.Builder
	for _, f := range files {
		oldName, newName := "a/"+f.Path, "b/"+f.Path
		if f.Operation == "create" {
			oldName = "/dev/null"
		}
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n", f.Path, f.Path)
		if f.Operation == "create" {
			b.WriteString("new file mode 100644\n")
			if f.NewContent == "" {
				b.WriteString("index 0000000..e69de29\n")
				continue
			}
		}
		fmt.Fprintf(&b, "--- %s\n+++ %s\n", oldName, newName)
		old := ""
		if f.Operation != "create" {
			current, _, err := ws.Read(f.Path, 1, 0)
			if err != nil {
				return "", fmt.Errorf("read current content for diff %s: %w", f.Path, err)
			}
			old = current.Content
		}
		oldLines, newLines := diffLines(old), diffLines(f.NewContent)
		if len(oldLines) == 0 && len(newLines) == 0 {
			continue
		}
		oldStart, newStart := 1, 1
		if len(oldLines) == 0 {
			oldStart = 0
		}
		if len(newLines) == 0 {
			newStart = 0
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, len(oldLines), newStart, len(newLines))
		writeDiffLines(&b, '-', old, oldLines)
		writeDiffLines(&b, '+', f.NewContent, newLines)
	}
	return b.String(), nil
}

func diffLines(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(value, "\n"), "\n")
}

func writeDiffLines(b *strings.Builder, prefix byte, value string, lines []string) {
	for _, line := range lines {
		b.WriteByte(prefix)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if value != "" && !strings.HasSuffix(value, "\n") {
		b.WriteString("\\ No newline at end of file\n")
	}
}

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func reviewHash(workspaceRoot, baseHead, diff string, files []FileChange) string {
	var b strings.Builder
	b.WriteString(workspaceRoot)
	b.WriteByte(0)
	b.WriteString(baseHead)
	b.WriteByte(0)
	b.WriteString(diff)
	for _, file := range files {
		b.WriteByte(0)
		b.WriteString(file.Path)
		b.WriteByte(0)
		b.WriteString(file.Operation)
		b.WriteByte(0)
		b.WriteString(file.BaseSHA256)
		b.WriteByte(0)
		b.WriteString(file.NewSHA256)
	}
	return hash(b.String())
}

func validStoredFilePath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") {
		return false
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") {
		return false
	}
	clean := pathpkg.Clean(value)
	if clean != value || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	first := strings.ToLower(strings.Split(clean, "/")[0])
	if first == ".git" || first == ".codingwriter" || first == ".assistant" {
		return false
	}
	for _, r := range clean {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
