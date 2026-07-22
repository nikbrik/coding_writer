package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/patchset"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

func TestProjectServerProtocolAndTools(t *testing.T) {
	repo := newProjectGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "name "), []byte("space\n"), 0o644); err != nil {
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
	for _, want := range []string{"git_branch", "git_list_files", "git_diff", "read_file", "search_project", "stage_file_change"} {
		if !strings.Contains(mustJSON(t, tools.Result), want) {
			t.Fatalf("tools missing %q: %s", want, mustJSON(t, tools.Result))
		}
	}
	branch := projectCall(t, server, "git_branch", nil)
	if branch["branch"] == "" || branch["detached"] != false {
		t.Fatalf("bad branch: %#v", branch)
	}
	files := projectCall(t, server, "git_list_files", map[string]any{"path": "."})
	filesJSON := mustJSON(t, files["files"])
	if !strings.Contains(filesJSON, "new.txt") || !strings.Contains(filesJSON, `name `) {
		t.Fatalf("untracked file absent: %#v", files)
	}
	spaceRead := projectCall(t, server, "read_file", map[string]any{"path": "name "})
	if spaceRead["path"] != "name " || spaceRead["content"] != "space\n" {
		t.Fatalf("trailing-space path was retargeted: %#v", spaceRead)
	}
	diff := projectCall(t, server, "git_diff", map[string]any{"path": "README.md"})
	if !strings.Contains(diff["patch"].(string), "+changed") {
		t.Fatalf("diff missing change: %#v", diff)
	}
	read := projectCall(t, server, "read_file", map[string]any{"path": "README.md", "start_line": 1, "max_lines": 2})
	if read["sha256"] == "" || !strings.Contains(read["content"].(string), "changed") {
		t.Fatalf("read failed: %#v", read)
	}
	search := projectCall(t, server, "search_project", map[string]any{"query": "changed"})
	if search["count"].(float64) < 1 {
		t.Fatalf("search failed: %#v", search)
	}
	stage := projectCall(t, server, "stage_file_change", map[string]any{"path": "docs/map.md", "content": "map\n", "if_sha256": "absent"})
	if stage["workspace_written"] != false || stage["staged"] != true {
		t.Fatalf("stage should not write: %#v", stage)
	}
	invalid := projectToolPayload(t, server.call(context.Background(), "git_list_files", map[string]any{"path": "../outside"}))
	if invalid["code"] != "invalid_path" {
		t.Fatalf("expected invalid path, got %#v", invalid)
	}
}

func TestProjectServerRejectsArgumentsOutsidePublishedSchemas(t *testing.T) {
	repo := newProjectGitRepo(t)
	root, err := projectGitRoot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	server := projectServer{root: root}

	tests := []struct {
		name string
		tool string
		args map[string]any
	}{
		{name: "branch unknown property", tool: "git_branch", args: map[string]any{"verbose": true}},
		{name: "list unknown property", tool: "git_list_files", args: map[string]any{"recursive": true}},
		{name: "list path type", tool: "git_list_files", args: map[string]any{"path": 7}},
		{name: "diff unknown property", tool: "git_diff", args: map[string]any{"context": 5}},
		{name: "diff path type", tool: "git_diff", args: map[string]any{"path": 7}},
		{name: "diff scope type", tool: "git_diff", args: map[string]any{"scope": true}},
		{name: "diff empty scope", tool: "git_diff", args: map[string]any{"scope": ""}},
		{name: "diff scope enum", tool: "git_diff", args: map[string]any{"scope": "working-tree"}},
		{name: "unknown search mode", tool: "search_project", args: map[string]any{"query": "base", "mode": "regex"}},
		{name: "mode type", tool: "search_project", args: map[string]any{"query": "base", "mode": true}},
		{name: "query type", tool: "search_project", args: map[string]any{"query": 7}},
		{name: "path type", tool: "search_project", args: map[string]any{"query": "base", "path": 7}},
		{name: "case type", tool: "search_project", args: map[string]any{"query": "base", "case_sensitive": "yes"}},
		{name: "max type", tool: "search_project", args: map[string]any{"query": "base", "max_results": "10"}},
		{name: "max fractional", tool: "search_project", args: map[string]any{"query": "base", "max_results": 1.5}},
		{name: "max below minimum", tool: "search_project", args: map[string]any{"query": "base", "max_results": 0}},
		{name: "max above maximum", tool: "search_project", args: map[string]any{"query": "base", "max_results": 101}},
		{name: "unknown search property", tool: "search_project", args: map[string]any{"query": "base", "regex": true}},
		{name: "read start below minimum", tool: "read_file", args: map[string]any{"path": "README.md", "start_line": 0}},
		{name: "read start above maximum", tool: "read_file", args: map[string]any{"path": "README.md", "start_line": 1<<30 + 1}},
		{name: "read max above maximum", tool: "read_file", args: map[string]any{"path": "README.md", "max_lines": 2001}},
		{name: "read max fractional", tool: "read_file", args: map[string]any{"path": "README.md", "max_lines": 1.5}},
		{name: "stage unknown property", tool: "stage_file_change", args: map[string]any{"path": "new.md", "content": "new\n", "if_sha256": "absent", "apply": true}},
		{name: "stage missing path", tool: "stage_file_change", args: map[string]any{"content": "new\n", "if_sha256": "absent"}},
		{name: "stage missing content", tool: "stage_file_change", args: map[string]any{"path": "new.md", "if_sha256": "absent"}},
		{name: "stage missing hash", tool: "stage_file_change", args: map[string]any{"path": "new.md", "content": "new\n"}},
		{name: "stage path type", tool: "stage_file_change", args: map[string]any{"path": 7, "content": "new\n", "if_sha256": "absent"}},
		{name: "stage content type", tool: "stage_file_change", args: map[string]any{"path": "new.md", "content": []string{"new"}, "if_sha256": "absent"}},
		{name: "stage hash type", tool: "stage_file_change", args: map[string]any{"path": "new.md", "content": "new\n", "if_sha256": false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := server.call(context.Background(), tt.tool, tt.args)
			if result["isError"] != true {
				t.Fatalf("invalid arguments returned success: %#v", result)
			}
			payload := projectToolPayload(t, result)
			if payload["code"] != "invalid_arguments" {
				t.Fatalf("error code = %v, want invalid_arguments: %#v", payload["code"], payload)
			}
		})
	}

	valid := projectCall(t, server, "search_project", map[string]any{"query": "base", "mode": "symbol", "max_results": 1})
	if valid["mode"] != "symbol" || valid["degraded"] != true || valid["count"].(float64) > 1 {
		t.Fatalf("valid bounded symbol fallback failed: %#v", valid)
	}

	branch := projectCall(t, server, "git_branch", nil)
	if branch["head"] == "" {
		t.Fatalf("valid empty branch arguments failed: %#v", branch)
	}
	files := projectCall(t, server, "git_list_files", map[string]any{"path": "README.md"})
	if files["count"] != float64(1) || !strings.Contains(mustJSON(t, files["files"]), "README.md") {
		t.Fatalf("valid list arguments failed: %#v", files)
	}
	for _, scope := range []string{"all", "staged", "unstaged"} {
		diff := projectCall(t, server, "git_diff", map[string]any{"scope": scope, "path": "README.md"})
		if diff["scope"] != scope || diff["path"] != "README.md" {
			t.Fatalf("valid diff arguments failed for %s: %#v", scope, diff)
		}
	}
	stage := projectCall(t, server, "stage_file_change", map[string]any{"path": "new.md", "content": "new\n", "if_sha256": "absent"})
	if stage["staged"] != true || stage["workspace_written"] != false {
		t.Fatalf("valid stage arguments failed: %#v", stage)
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

func TestDay34TwoGoalLevelFileScenarios(t *testing.T) {
	ctx := context.Background()
	repo := newProjectGitRepo(t)
	for path, content := range map[string]string{
		"internal/a.go":      "package internal\nconst ProjectToolOutputLimit = 1024\n",
		"internal/b.go":      "package internal\nfunc capped() int { return ProjectToolOutputLimit }\n",
		"internal/a_test.go": "package internal\nfunc example() int { return ProjectToolOutputLimit }\n",
	} {
		full := filepath.Join(repo, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "project tool fixture")
	root, err := projectGitRoot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	server := projectServer{root: root}
	ws, err := workspace.Open(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	store := patchset.Store{StorageDir: t.TempDir()}

	// Goal 1: find usages across three files and create a project map.
	search := projectCall(t, server, "search_project", map[string]any{"query": "ProjectToolOutputLimit", "path": "internal"})
	if search["count"].(float64) != 3 {
		t.Fatalf("usage search did not cover three files: %#v", search)
	}
	for _, path := range []string{"internal/a.go", "internal/b.go", "internal/a_test.go"} {
		read := projectCall(t, server, "read_file", map[string]any{"path": path})
		if read["sha256"] == "" || !strings.Contains(read["content"].(string), "ProjectToolOutputLimit") {
			t.Fatalf("usage file not analyzed: %s %#v", path, read)
		}
	}
	mapContent := "# Project tools map\n\n- internal/a.go: defines the limit\n- internal/b.go: uses the limit\n- internal/a_test.go: covers the limit\n"
	stagedMap := projectCall(t, server, "stage_file_change", map[string]any{"path": "docs/day34-project-tools-map.md", "content": mapContent, "if_sha256": "absent"})
	if stagedMap["staged"] != true || stagedMap["workspace_written"] != false {
		t.Fatalf("map was not staged safely: %#v", stagedMap)
	}
	if _, err := os.Stat(filepath.Join(repo, "docs/day34-project-tools-map.md")); !os.IsNotExist(err) {
		t.Fatalf("stage wrote workspace before Apply: %v", err)
	}
	mapPatch, err := patchset.Create(ctx, ws, "session_map", "task_map", []workspace.Change{{Path: "docs/day34-project-tools-map.md", Content: mapContent, IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(mapPatch); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(ctx, mapPatch.ID, mapPatch.DiffSHA256); err != nil {
		t.Fatal(err)
	}

	// Add the actual project server source to the committed fixture so goal 2
	// verifies documentation against the implementation rather than a stub.
	projectServerSource, err := os.ReadFile("project_server.go")
	if err != nil {
		t.Fatal(err)
	}
	projectServerPath := filepath.Join(repo, "internal/mcp/project_server.go")
	if err := os.MkdirAll(filepath.Dir(projectServerPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectServerPath, projectServerSource, 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "internal/mcp/project_server.go")
	gitTest(t, repo, "commit", "-m", "add real project server fixture", "--", "internal/mcp/project_server.go")

	// Goal 2: read code-generated documentation and real tool schemas, then
	// update README from the exact implementation contract.
	mapRead := projectCall(t, server, "read_file", map[string]any{"path": "docs/day34-project-tools-map.md"})
	readme := projectCall(t, server, "read_file", map[string]any{"path": "README.md"})
	serverRead := projectCall(t, server, "read_file", map[string]any{"path": "internal/mcp/project_server.go", "start_line": 1, "max_lines": 2000})
	for _, contract := range []string{
		`"start_line": map[string]any{"type": "integer"`,
		`"max_results": map[string]any{"type": "integer"`,
		`"scope": map[string]any{"type": "string", "enum"`,
		`"if_sha256": map[string]any{"type": "string"`,
		`"workspace_written": false`,
	} {
		if !strings.Contains(serverRead["content"].(string), contract) {
			t.Fatalf("real project server contract missing %q", contract)
		}
	}
	readmeContent := readme["content"].(string) + "\nSee docs/day34-project-tools-map.md for ProjectToolOutputLimit usages.\nProject file contract: read_file(start_line), search_project(max_results), git_diff(scope), stage_file_change(if_sha256); successful staging returns workspace_written=false.\n"
	stagedReadme := projectCall(t, server, "stage_file_change", map[string]any{"path": "README.md", "content": readmeContent, "if_sha256": readme["sha256"].(string)})
	if mapRead["sha256"] == "" || serverRead["sha256"] == "" || stagedReadme["staged"] != true || stagedReadme["workspace_written"] != false {
		t.Fatalf("README scenario failed: map=%#v server=%#v stage=%#v", mapRead, serverRead, stagedReadme)
	}
	readmePatch, err := patchset.Create(ctx, ws, "session_readme", "task_readme", []workspace.Change{{Path: "README.md", Content: readmeContent, IfSHA256: readme["sha256"].(string)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(readmePatch); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(ctx, readmePatch.ID, readmePatch.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	diff := projectCall(t, server, "git_diff", nil)["patch"].(string)
	for _, want := range []string{"docs/day34-project-tools-map.md", "README.md", "ProjectToolOutputLimit", "start_line", "max_results", "scope", "if_sha256", "workspace_written=false"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("final reproducible diff missing %q:\n%s", want, diff)
		}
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
