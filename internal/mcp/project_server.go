package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	ProjectToolOutputLimit = 64 << 10
	projectToolTimeout     = 10 * time.Second
)

type projectServer struct {
	root string
}

type projectRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type projectRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Result  any              `json:"result,omitempty"`
	Error   *projectRPCError `json:"error,omitempty"`
}

type projectRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeProject runs a minimal read-only stdio MCP server pinned to workspace.
func ServeProject(ctx context.Context, in io.Reader, out io.Writer, workspace string) error {
	root, err := projectGitRoot(ctx, workspace)
	if err != nil {
		return err
	}
	server := projectServer{root: root}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	encoder := json.NewEncoder(out)
	for scanner.Scan() {
		var req projectRPCRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = encoder.Encode(projectRPCResponse{JSONRPC: "2.0", Error: &projectRPCError{Code: -32700, Message: "parse error"}})
			continue
		}
		response, reply := server.handle(ctx, req)
		if reply {
			if err := encoder.Encode(response); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func (s projectServer) handle(ctx context.Context, req projectRPCRequest) (projectRPCResponse, bool) {
	response := projectRPCResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "notifications/initialized":
		return response, false
	case "initialize":
		response.Result = map[string]any{
			"protocolVersion": DefaultProtocolVersion,
			"serverInfo":      map[string]string{"name": "coding-writer-project-git", "version": "1"},
			"capabilities":    map[string]any{"tools": map[string]any{}},
		}
	case "tools/list":
		response.Result = map[string]any{"tools": projectTools()}
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			response.Result = projectToolError("invalid_arguments", "tool arguments must be an object")
			break
		}
		response.Result = s.call(ctx, strings.TrimSpace(params.Name), params.Arguments)
	default:
		response.Error = &projectRPCError{Code: -32601, Message: "method not found"}
	}
	return response, true
}

func projectTools() []map[string]any {
	return []map[string]any{
		{"name": "git_branch", "description": "Return current Git branch and HEAD for this project.", "inputSchema": map[string]any{"type": "object", "additionalProperties": false}},
		{"name": "git_list_files", "description": "List tracked and untracked non-ignored project files. Optional repo-relative path narrows the list.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "additionalProperties": false}},
		{"name": "git_diff", "description": "Return Git diff for tracked files. scope is all, staged, or unstaged; path is optional and repo-relative.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"scope": map[string]any{"type": "string", "enum": []string{"all", "staged", "unstaged"}}, "path": map[string]any{"type": "string"}}, "additionalProperties": false}},
	}
}

func (s projectServer) call(ctx context.Context, name string, args map[string]any) map[string]any {
	switch name {
	case "git_branch":
		branch, branchErr := s.git(ctx, "symbolic-ref", "--short", "HEAD")
		head, headErr := s.git(ctx, "rev-parse", "HEAD")
		if headErr != nil {
			return projectToolError("git_failed", headErr.Error())
		}
		return projectToolResult(map[string]any{"branch": strings.TrimSpace(branch.output), "head": strings.TrimSpace(head.output), "detached": branchErr != nil})
	case "git_list_files":
		path, err := s.pathArg(args)
		if err != nil {
			return projectToolError("invalid_path", err.Error())
		}
		argv := []string{"ls-files", "--cached", "--others", "--exclude-standard"}
		if path != "" {
			argv = append(argv, "--", path)
		}
		result, err := s.git(ctx, argv...)
		if err != nil {
			return projectToolError("git_failed", err.Error())
		}
		files := nonEmptyLines(result.output)
		return projectToolResult(map[string]any{"files": files, "count": len(files), "truncated": result.truncated})
	case "git_diff":
		path, err := s.pathArg(args)
		if err != nil {
			return projectToolError("invalid_path", err.Error())
		}
		scope, _ := args["scope"].(string)
		switch scope {
		case "", "all", "staged", "unstaged":
		default:
			return projectToolError("invalid_scope", "scope must be all, staged, or unstaged")
		}
		argv := []string{"diff", "--no-ext-diff", "--unified=3"}
		switch scope {
		case "all", "":
			argv = append(argv, "HEAD")
		case "staged":
			argv = append(argv, "--cached")
		}
		if path != "" {
			argv = append(argv, "--", path)
		}
		result, err := s.git(ctx, argv...)
		if err != nil {
			return projectToolError("git_failed", err.Error())
		}
		return projectToolResult(map[string]any{"scope": firstNonEmpty(scope, "all"), "path": path, "patch": result.output, "bytes": len(result.output), "truncated": result.truncated})
	default:
		return projectToolError("unknown_tool", "unknown project Git tool")
	}
}

func (s projectServer) pathArg(args map[string]any) (string, error) {
	value, _ := args["path"].(string)
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if filepath.IsAbs(value) {
		return "", fmt.Errorf("path must be repo-relative")
	}
	clean := filepath.Clean(value)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path must stay inside repository")
	}
	return filepath.ToSlash(clean), nil
}

type cappedOutput struct {
	output    string
	truncated bool
}

func (s projectServer) git(ctx context.Context, args ...string) (cappedOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, projectToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = s.root
	buf := &cappedWriter{limit: ProjectToolOutputLimit}
	cmd.Stdout = buf
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return cappedOutput{}, fmt.Errorf("%s", message)
	}
	return cappedOutput{output: buf.String(), truncated: buf.truncated}, nil
}

type cappedWriter struct {
	limit     int
	builder   strings.Builder
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if remaining := w.limit - w.builder.Len(); remaining > 0 {
		if len(p) <= remaining {
			_, _ = w.builder.Write(p)
		} else {
			_, _ = w.builder.Write(p[:remaining])
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *cappedWriter) String() string { return w.builder.String() }

func projectGitRoot(ctx context.Context, workspace string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, projectToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", workspace, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("not_git_repo: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func projectToolResult(value any) map[string]any {
	data, _ := json.Marshal(value)
	return map[string]any{"content": []map[string]string{{"type": "text", "text": string(data)}}}
}

func projectToolError(code, message string) map[string]any {
	data, _ := json.Marshal(map[string]string{"code": code, "error": message})
	return map[string]any{"content": []map[string]string{{"type": "text", "text": string(data)}}, "isError": true}
}

func nonEmptyLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
