package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectServerProtocolAndTools(t *testing.T) {
	repo := newProjectGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := projectGitRoot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	server := projectServer{root: root}

	init, _ := server.handle(context.Background(), projectRequest("initialize", nil))
	if init.Error != nil || !strings.Contains(mustJSON(t, init.Result), "coding-writer-project-git") {
		t.Fatalf("bad initialize: %+v", init)
	}
	tools, _ := server.handle(context.Background(), projectRequest("tools/list", nil))
	for _, want := range []string{"git_branch", "git_list_files", "git_diff"} {
		if !strings.Contains(mustJSON(t, tools.Result), want) {
			t.Fatalf("tools missing %q: %s", want, mustJSON(t, tools.Result))
		}
	}
	branch := projectCall(t, server, "git_branch", nil)
	if branch["branch"] == "" || branch["detached"] != false {
		t.Fatalf("bad branch: %#v", branch)
	}
	files := projectCall(t, server, "git_list_files", map[string]any{"path": "."})
	if !strings.Contains(mustJSON(t, files["files"]), "new.txt") {
		t.Fatalf("untracked file absent: %#v", files)
	}
	diff := projectCall(t, server, "git_diff", map[string]any{"path": "README.md"})
	if !strings.Contains(diff["patch"].(string), "+changed") {
		t.Fatalf("diff missing change: %#v", diff)
	}
	invalid := projectToolPayload(t, server.call(context.Background(), "git_list_files", map[string]any{"path": "../outside"}))
	if invalid["code"] != "invalid_path" {
		t.Fatalf("expected invalid path, got %#v", invalid)
	}
}

func TestProjectServerTruncatesLargeDiff(t *testing.T) {
	repo := newProjectGitRepo(t)
	large := strings.Repeat("x", ProjectToolOutputLimit+4096)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(large), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := projectGitRoot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	payload := projectToolPayload(t, (projectServer{root: root}).call(context.Background(), "git_diff", nil))
	if payload["truncated"] != true || len(payload["patch"].(string)) != ProjectToolOutputLimit {
		t.Fatalf("expected capped diff, got truncated=%v bytes=%d", payload["truncated"], len(payload["patch"].(string)))
	}
}

func newProjectGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	for _, args := range [][]string{{"init"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		gitTest(t, repo, args...)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	gitTest(t, repo, "commit", "-m", "initial")
	return repo
}

func gitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func projectRequest(method string, params any) projectRPCRequest {
	data, _ := json.Marshal(params)
	return projectRPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: method, Params: data}
}

func projectCall(t *testing.T, server projectServer, name string, args map[string]any) map[string]any {
	t.Helper()
	return projectToolPayload(t, server.call(context.Background(), name, args))
}

func projectToolPayload(t *testing.T, result map[string]any) map[string]any {
	t.Helper()
	content := result["content"].([]map[string]string)
	var payload map[string]any
	if err := json.Unmarshal([]byte(content[0]["text"]), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
