package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/workspace"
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
		{"name": "read_file", "description": "Read a bounded UTF-8 project file. Returns its full-file SHA-256 for a later staged change.", "inputSchema": map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{"path": map[string]any{"type": "string"}, "start_line": map[string]any{"type": "integer", "minimum": 1, "maximum": 1 << 30}, "max_lines": map[string]any{"type": "integer", "minimum": 1, "maximum": 2000}}, "additionalProperties": false}},
		{"name": "search_project", "description": "Find literal text across tracked and untracked non-ignored UTF-8 project files. mode is text or symbol; symbol is a safe text fallback when no index is attached.", "inputSchema": map[string]any{"type": "object", "required": []string{"query"}, "properties": map[string]any{"query": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"text", "symbol"}}, "path": map[string]any{"type": "string"}, "case_sensitive": map[string]any{"type": "boolean"}, "max_results": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}, "additionalProperties": false}},
		{"name": "stage_file_change", "description": "Validate and stage one UTF-8 create/update proposal. It never writes the workspace; the application aggregates proposals into one PatchSet for explicit TUI Apply/Reject.", "inputSchema": map[string]any{"type": "object", "required": []string{"path", "content", "if_sha256"}, "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "if_sha256": map[string]any{"type": "string"}}, "additionalProperties": false}},
	}
}

func (s projectServer) call(ctx context.Context, name string, args map[string]any) map[string]any {
	switch name {
	case "git_branch":
		if err := rejectUnknownProjectArgs(args); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		branch, branchErr := s.git(ctx, "symbolic-ref", "--short", "HEAD")
		head, headErr := s.git(ctx, "rev-parse", "HEAD")
		if headErr != nil {
			return projectToolError("git_failed", headErr.Error())
		}
		return projectToolResult(map[string]any{"branch": strings.TrimSpace(branch.output), "head": strings.TrimSpace(head.output), "detached": branchErr != nil})
	case "git_list_files":
		if err := rejectUnknownProjectArgs(args, "path"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		if _, _, err := optionalProjectStringArg(args, "path"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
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
		if err := rejectUnknownProjectArgs(args, "scope", "path"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		if _, _, err := optionalProjectStringArg(args, "path"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		path, err := s.pathArg(args)
		if err != nil {
			return projectToolError("invalid_path", err.Error())
		}
		scope, scopeSupplied, err := optionalProjectStringArg(args, "scope")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		if !scopeSupplied {
			scope = "all"
		}
		switch scope {
		case "all", "staged", "unstaged":
		default:
			return projectToolError("invalid_arguments", "scope must be all, staged, or unstaged")
		}
		argv := []string{"diff", "--no-ext-diff", "--unified=3"}
		switch scope {
		case "all":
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
		return projectToolResult(map[string]any{"scope": scope, "path": path, "patch": result.output, "bytes": len(result.output), "truncated": result.truncated})
	case "read_file":
		if err := rejectUnknownProjectArgs(args, "path", "start_line", "max_lines"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		path, err := requiredProjectStringArg(args, "path")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		start, err := optionalProjectIntegerArg(args, "start_line", 1, 1<<30)
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		max, err := optionalProjectIntegerArg(args, "max_lines", 1, 2000)
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		file, truncated, err := workspace.Workspace{Root: s.root}.Read(path, start, max)
		if err != nil {
			return projectToolError("invalid_file", err.Error())
		}
		return projectToolResult(map[string]any{"path": file.Path, "content": file.Content, "sha256": file.SHA256, "lines": file.Lines, "truncated": truncated})
	case "search_project":
		if err := rejectUnknownProjectArgs(args, "query", "mode", "path", "case_sensitive", "max_results"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		query, err := requiredProjectStringArg(args, "query")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		path, _, err := optionalProjectStringArg(args, "path")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		caseSensitive, _, err := optionalProjectBoolArg(args, "case_sensitive")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		max, err := optionalProjectIntegerArg(args, "max_results", 1, 100)
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		mode := "text"
		if suppliedMode, ok, modeErr := optionalProjectStringArg(args, "mode"); modeErr != nil {
			return projectToolError("invalid_arguments", modeErr.Error())
		} else if ok {
			switch suppliedMode {
			case "text", "symbol":
				mode = suppliedMode
			default:
				return projectToolError("invalid_arguments", "mode must be text or symbol")
			}
		}
		matches, truncated, err := (workspace.Workspace{Root: s.root}).Search(query, path, caseSensitive, max)
		if err != nil {
			return projectToolError("invalid_search", err.Error())
		}
		return projectToolResult(map[string]any{"query": query, "mode": mode, "degraded": mode == "symbol", "matches": matches, "count": len(matches), "truncated": truncated})
	case "stage_file_change":
		if err := rejectUnknownProjectArgs(args, "path", "content", "if_sha256"); err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		path, err := requiredProjectStringArg(args, "path")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		content, err := requiredProjectStringArg(args, "content")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		base, err := requiredProjectStringArg(args, "if_sha256")
		if err != nil {
			return projectToolError("invalid_arguments", err.Error())
		}
		ws := workspace.Workspace{Root: s.root}
		if err := ws.ValidateChanges([]workspace.Change{{Path: path, Content: content, IfSHA256: base}}); err != nil {
			return projectToolError("invalid_change", err.Error())
		}
		safePath, _ := ws.SafePath(path)
		operation := "update"
		if base == "absent" {
			operation = "create"
		}
		return projectToolResult(map[string]any{"staged": true, "path": safePath, "operation": operation, "new_sha256": workspace.Hash([]byte(content)), "bytes": len(content), "workspace_written": false})
	default:
		return projectToolError("unknown_tool", "unknown project Git tool")
	}
}

func rejectUnknownProjectArgs(args map[string]any, allowed ...string) error {
	known := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		known[name] = true
	}
	for name := range args {
		if !known[name] {
			return fmt.Errorf("unknown argument %q", name)
		}
	}
	return nil
}

func requiredProjectStringArg(args map[string]any, name string) (string, error) {
	value, ok := args[name]
	if !ok {
		return "", fmt.Errorf("%s is required", name)
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return text, nil
}

func optionalProjectStringArg(args map[string]any, name string) (string, bool, error) {
	value, ok := args[name]
	if !ok {
		return "", false, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", true, fmt.Errorf("%s must be a string", name)
	}
	return text, true, nil
}

func optionalProjectBoolArg(args map[string]any, name string) (bool, bool, error) {
	value, ok := args[name]
	if !ok {
		return false, false, nil
	}
	flag, ok := value.(bool)
	if !ok {
		return false, true, fmt.Errorf("%s must be a boolean", name)
	}
	return flag, true, nil
}

func optionalProjectIntegerArg(args map[string]any, name string, minimum, maximum int) (int, error) {
	value, ok := args[name]
	if !ok {
		return 0, nil
	}
	var number float64
	switch typed := value.(type) {
	case float64:
		number = typed
	case float32:
		number = float64(typed)
	case int:
		number = float64(typed)
	case int32:
		number = float64(typed)
	case int64:
		number = float64(typed)
	default:
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	if math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	if number < float64(minimum) || number > float64(maximum) {
		return 0, fmt.Errorf("%s must be between %d and %d", name, minimum, maximum)
	}
	return int(number), nil
}

func (s projectServer) pathArg(args map[string]any) (string, error) {
	value, _ := args["path"].(string)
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

func projectGitRoot(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, projectToolTimeout)
	defer cancel()
	ws, err := workspace.Open(ctx, dir)
	if err != nil {
		return "", err
	}
	return ws.Root, nil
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
		line = strings.TrimSuffix(line, "\r")
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
