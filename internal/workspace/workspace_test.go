package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSearchAndValidateChanges(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "pkg", "api.go"), "package pkg\nconst ProjectToolOutputLimit = 7\n")
	write(t, filepath.Join(root, "docs", "map.md"), "ProjectToolOutputLimit is documented\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	file, truncated, err := ws.Read("pkg/api.go", 2, 1)
	if err != nil || !truncated || file.Content != "const ProjectToolOutputLimit = 7" || file.SHA256 == "" {
		t.Fatalf("read: %#v %v %v", file, truncated, err)
	}
	matches, truncated, err := ws.Search("ProjectToolOutputLimit", "", true, 100)
	if err != nil || truncated || len(matches) != 2 {
		t.Fatalf("search: %#v %v %v", matches, truncated, err)
	}
	if err := ws.ValidateChanges([]Change{{Path: "docs/new.md", Content: "ok\n", IfSHA256: "absent"}}); err != nil {
		t.Fatal(err)
	}
	if err := ws.ValidateChanges([]Change{{Path: "../escape", Content: "x", IfSHA256: "absent"}}); err == nil {
		t.Fatal("expected traversal rejection")
	}
	if err := ws.ValidateChanges([]Change{{Path: "pkg/api.go", Content: "x", IfSHA256: "stale"}}); err == nil {
		t.Fatal("expected stale hash rejection")
	}
}

func TestReadHandlesHugeLineLimitAndSearchNormalizesPrefix(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "docs", "map.md"), "needle\nsecond\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	file, truncated, err := ws.Read("docs/map.md", 1, int(^uint(0)>>1))
	if err != nil || truncated || file.Content != "needle\nsecond\n" {
		t.Fatalf("huge line limit: file=%#v truncated=%v err=%v", file, truncated, err)
	}
	matches, incomplete, err := ws.Search("needle", "docs/../docs", true, 10)
	if err != nil || incomplete || len(matches) != 1 || matches[0].Path != "docs/map.md" {
		t.Fatalf("normalized prefix: matches=%#v incomplete=%v err=%v", matches, incomplete, err)
	}
}

func TestValidateChangesRejectsUnsafeCurrentContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "binary", content: "a\x00b"},
		{name: "secret", content: "OPENROUTER_API_KEY=sk-abcdefghijklmnop\n"},
		{name: "oversize", content: strings.Repeat("x", MaxFileBytes+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := gitRepo(t)
			path := filepath.Join(root, "current.txt")
			write(t, path, tt.content)
			ws, err := Open(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			if err := ws.ValidateChanges([]Change{{Path: "current.txt", Content: "safe\n", IfSHA256: Hash([]byte(tt.content))}}); err == nil {
				t.Fatal("unsafe current content accepted")
			}
		})
	}
}

func TestWorkspaceSafetyAndSearchHandlesSpaces(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "docs", "file with spaces.md"), "needle here\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	matches, _, err := ws.Search("needle", "", true, 10)
	if err != nil || len(matches) != 1 || matches[0].Path != "docs/file with spaces.md" {
		t.Fatalf("space path search: %#v %v", matches, err)
	}
	for _, path := range []string{".git/config", ".GIT/config", "docs/bad\nname.md", "docs/%2e%2e/out"} {
		if _, err := ws.SafePath(path); err == nil {
			t.Fatalf("unsafe path accepted: %q", path)
		}
	}
	if err := ws.ValidateChanges([]Change{{Path: "docs/secret.md", Content: "OPENROUTER_API_KEY=sk-abcdefghijklmnop\n", IfSHA256: "absent"}}); err == nil {
		t.Fatal("secret-like content accepted")
	}
}

func TestReadPreservesTrailingSpaceInPath(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "docs", "name "), "exact\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := ws.Read("docs/name ", 1, 10)
	if err != nil || file.Path != "docs/name " || file.Content != "exact\n" {
		t.Fatalf("trailing-space path was retargeted: file=%#v err=%v", file, err)
	}
}

func TestOpenPreservesTrailingSpaceInRootAndRejectsControlRoot(t *testing.T) {
	parent := t.TempDir()
	trailingRoot := filepath.Join(parent, "repo ")
	if err := os.Mkdir(trailingRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init")
	cmd.Dir = trailingRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init trailing root: %v %s", err, out)
	}
	ws, err := Open(context.Background(), trailingRoot)
	if err != nil || filepath.Base(ws.Root) != "repo " {
		t.Fatalf("trailing-space root was retargeted: root=%q err=%v", ws.Root, err)
	}

	controlRoot := filepath.Join(parent, "repo\n")
	if err := os.Mkdir(controlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "init")
	cmd.Dir = controlRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init control root: %v %s", err, out)
	}
	if _, err := Open(context.Background(), controlRoot); err == nil || !strings.Contains(err.Error(), "control character") {
		t.Fatalf("control-character root accepted: %v", err)
	}
}

func TestReadAndSearchDoNotExposeSecretLikeContent(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "safe.txt"), "needle safe\n")
	write(t, filepath.Join(root, "secret.txt"), "needle OPENROUTER_API_KEY=sk-abcdefghijklmnop\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.Read("secret.txt", 1, 10); err == nil {
		t.Fatal("secret-like file content was returned")
	}
	matches, _, err := ws.Search("needle", "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 || matches[0].Path != "safe.txt" || matches[1].Path != "secret.txt" {
		t.Fatalf("redacted search did not preserve complete matches: %#v", matches)
	}
	if strings.Contains(matches[1].Text, "sk-abcdefghijklmnop") || !strings.Contains(matches[1].Text, "[REDACTED_SECRET]") {
		t.Fatalf("secret search line was not redacted: %#v", matches[1])
	}
}

func TestSearchDoesNotDropSafeUsageFromSecretLikeFile(t *testing.T) {
	root := gitRepo(t)
	write(t, filepath.Join(root, "mixed.go"), "package demo\ntoken := value\nconst ProjectToolOutputLimit = 7\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	matches, incomplete, err := ws.Search("ProjectToolOutputLimit", "", true, 10)
	if err != nil || incomplete || len(matches) != 1 || matches[0].Path != "mixed.go" {
		t.Fatalf("safe usage disappeared from mixed file: matches=%#v incomplete=%v err=%v", matches, incomplete, err)
	}
}

func TestReadRejectsParentSymlinkSwap(t *testing.T) {
	root := gitRepo(t)
	outside := t.TempDir()
	write(t, filepath.Join(root, "docs", "inside.md"), "inside\n")
	write(t, filepath.Join(outside, "inside.md"), "outside secret\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	ws.beforeRead = func(path string) {
		if swapped || path != "docs/inside.md" {
			return
		}
		swapped = true
		if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "docs")); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := ws.Read("docs/inside.md", 1, 10); err == nil {
		t.Fatal("parent symlink swap escaped workspace")
	}
}

func TestSearchReportsIncompleteOnParentSymlinkSwap(t *testing.T) {
	root := gitRepo(t)
	outside := t.TempDir()
	write(t, filepath.Join(root, "docs", "inside.md"), "needle inside\n")
	write(t, filepath.Join(outside, "inside.md"), "needle outside\n")
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	ws.beforeRead = func(path string) {
		if swapped || path != "docs/inside.md" {
			return
		}
		swapped = true
		if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "docs")); err != nil {
			t.Fatal(err)
		}
	}
	matches, incomplete, err := ws.Search("needle", "docs", true, 10)
	if err != nil || !incomplete || len(matches) != 0 {
		t.Fatalf("symlink-swapped search must fail closed: matches=%#v incomplete=%v err=%v", matches, incomplete, err)
	}
}

func TestReadRejectsWorkspaceAncestorSymlinkSwap(t *testing.T) {
	container := t.TempDir()
	holder := filepath.Join(container, "holder")
	root := filepath.Join(holder, "repo")
	write(t, filepath.Join(root, "inside.md"), "inside\n")
	for _, args := range [][]string{{"init"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	ws, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	outsideHolder := t.TempDir()
	outsideRoot := filepath.Join(outsideHolder, "repo")
	write(t, filepath.Join(outsideRoot, "inside.md"), "outside\n")
	if err := os.Rename(holder, filepath.Join(container, "holder-original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideHolder, holder); err != nil {
		t.Fatal(err)
	}
	if file, _, err := ws.Read("inside.md", 1, 10); err == nil {
		t.Fatalf("ancestor symlink swap escaped workspace: %#v", file)
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, args := range [][]string{{"init"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return root
}

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}
