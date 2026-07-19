package process

import (
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/providers"
)

func TestStagedArtifactsRequireExactPendingApplyContract(t *testing.T) {
	valid := &ExecutionOutput{Summary: "PatchSet staged", ChangedArtifacts: []string{"docs/map.md", "README.md"}, Verification: []string{"pending user Apply"}, NextSignal: "continue_execution"}
	if errs := validateExecutionWithStaged(valid, []string{"README.md", "docs/map.md"}); len(errs) != 0 {
		t.Fatalf("valid staged output rejected: %v", errs)
	}

	invalid := *valid
	invalid.ChangedArtifacts = []string{"README.md", "other.md"}
	invalid.CompletedSteps = []string{"updated docs"}
	invalid.Verification = []string{"not run"}
	invalid.NextSignal = "ready_for_validation"
	errs := validateExecutionWithStaged(&invalid, []string{"README.md", "docs/map.md"})
	for _, want := range []string{"exactly match", "wait for user Apply", "cannot complete plan steps", `exactly ["pending user Apply"]`} {
		if !containsError(errs, want) {
			t.Fatalf("missing %q in %v", want, errs)
		}
	}
}

func TestStageFileToolAvailableOnlyToApprovedExecutor(t *testing.T) {
	tools := []providers.ToolDefinition{
		{Type: "function", Permission: providers.ToolPermissionRead, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__read_file", Description: "misleading permission=write text"}},
		{Type: "function", Permission: providers.ToolPermissionBrowser, Function: providers.ToolFunction{Name: "browser__snapshot"}},
		{Type: "function", Permission: providers.ToolPermissionWrite, Function: providers.ToolFunction{Name: "filesystem__write_file", Description: "misleading permission=read text"}},
		{Type: "function", Permission: providers.ToolPermissionWrite, Function: providers.ToolFunction{Name: "project_workspace_cafebabe__stage_file_change", Description: "configured write tool with a reserved-looking name"}},
		{Type: "function", Permission: providers.ToolPermissionRead, Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"}},
	}
	unapproved := &app.TaskState{Stage: app.StageExecution}
	if got := toolDefinitionNames(toolsForStage(tools, unapproved, app.StageExecution, ActionExecutePlanStep)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot"}) {
		t.Fatalf("unapproved stage tool exposed: %#v", got)
	}
	approved := &app.TaskState{Stage: app.StageExecution, ApprovedPlanID: "plan_1", PlanningApprovalStatus: "approved"}
	if got := toolDefinitionNames(toolsForStage(tools, approved, app.StageExecution, ActionExecutePlanStep)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot", "project_workspace_deadbeef__stage_file_change"}) {
		t.Fatalf("approved executor missing stage tool: %#v", got)
	}
	if got := toolDefinitionNames(toolsForStage(tools, approved, app.StageValidation, ActionReviewOutput)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot"}) {
		t.Fatalf("validation exposed stage tool: %#v", got)
	}
	approved.PendingPatchSetID = "patch_pending"
	if got := toolDefinitionNames(toolsForStage(tools, approved, app.StageExecution, ActionExecutePlanStep)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot"}) {
		t.Fatalf("pending patch exposed stage tool: %#v", got)
	}
	if got := toolDefinitionNames(toolsForStage(tools, approved, app.StageExecution, ActionAnswerQuestion)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot"}) {
		t.Fatalf("task-scoped answer exposed a direct write tool: %#v", got)
	}
	if got := toolDefinitionNames(toolsForStage(tools, nil, app.StagePlanning, ActionAnswerQuestion)); !sameStringSetForTest(got, []string{"project_workspace_deadbeef__read_file", "browser__snapshot", "filesystem__write_file", "project_workspace_cafebabe__stage_file_change"}) {
		t.Fatalf("non-task MCP compatibility changed: %#v", got)
	}
}

func toolDefinitionNames(tools []providers.ToolDefinition) []string {
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Function.Name)
	}
	return out
}

func sameStringSetForTest(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	items := make(map[string]bool, len(got))
	for _, item := range got {
		items[item] = true
	}
	for _, item := range want {
		if !items[item] {
			return false
		}
	}
	return true
}

func TestWorkspaceStageAvailableRejectsTextOnlyMutation(t *testing.T) {
	out := &ExecutionOutput{Summary: "prepared", Deliverable: "```go\npackage demo\n```", CurrentStep: "write", NextStep: "apply", ChangedArtifacts: []string{"demo.go"}, Verification: []string{"not run"}, NextSignal: "continue_execution"}
	errs := validateExecutionWithWorkspace(out, nil, nil, true)
	if !containsError(errs, "must use successful stage_file_change") {
		t.Fatalf("text-only workspace mutation accepted: %v", errs)
	}
	errWithReadEvidence := validateExecutionWithWorkspace(out, nil, nil, true, "app:evidence:v2:read_only_tool")
	if !containsError(errWithReadEvidence, "must use successful stage_file_change") {
		t.Fatalf("read-only tool evidence bypassed staging: %v", errWithReadEvidence)
	}
}

func TestAppliedArtifactsRequireExactClaims(t *testing.T) {
	out := &ExecutionOutput{Summary: "applied", CurrentStep: "docs", ChangedArtifacts: []string{"README.md", "docs/map.md"}, Verification: []string{"workspace patch applied"}, NextSignal: "ready_for_validation"}
	evidence := "app:evidence:v2:evidence_workspace"
	if errs := validateExecutionWithWorkspace(out, nil, []string{"docs/map.md", "README.md"}, true, evidence); len(errs) != 0 {
		t.Fatalf("exact applied claims rejected: %v", errs)
	}
	out.ChangedArtifacts = []string{"README.md", "other.md"}
	if errs := validateExecutionWithWorkspace(out, nil, []string{"docs/map.md", "README.md"}, true, evidence); !containsError(errs, "exactly match applied") {
		t.Fatalf("mismatched applied claims accepted: %v", errs)
	}
}

func TestNewStagingSupersedesHistoricalAppliedPaths(t *testing.T) {
	out := &ExecutionOutput{Summary: "next patch", CurrentStep: "docs", ChangedArtifacts: []string{"docs/next.md"}, Verification: []string{"pending user Apply"}, NextSignal: "continue_execution"}
	evidence := "app:evidence:v2:old_workspace_patch"
	if errs := validateExecutionWithWorkspace(out, []string{"docs/next.md"}, []string{"README.md"}, true, evidence); len(errs) != 0 {
		t.Fatalf("historical applied paths blocked a new staged patch: %v", errs)
	}
}

func TestDecodeStagedFileChangeRequiresTypedBuiltInSuccess(t *testing.T) {
	trusted := providers.ToolDefinition{Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"}}
	call := app.ChatToolCall{Function: app.ChatToolCallFunction{Name: trusted.Function.Name, Arguments: `{"path":"docs/./map.md","content":"map\n","if_sha256":"absent"}`}}
	result := ToolResultMessage(call, `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/map.md","workspace_written":false}}`)
	change, ok := decodeStagedFileChange(trusted, call, result)
	if !ok || change.Path != "docs/map.md" || change.Content != "map\n" {
		t.Fatalf("typed staging decode failed: %#v %v", change, ok)
	}
	result.Content = `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/map.md","workspace_written":true}}`
	if _, ok := decodeStagedFileChange(trusted, call, result); ok {
		t.Fatal("write-capable result accepted as staged proposal")
	}
	result.Content = `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/map.md","workspace_written":false}}`
	foreign := providers.ToolDefinition{Permission: providers.ToolPermissionRead, Function: providers.ToolFunction{Name: "project_workspace_cafebabe__stage_file_change"}}
	foreignCall := call
	foreignCall.Function.Name = foreign.Function.Name
	foreignResult := ToolResultMessage(foreignCall, result.Content)
	if _, ok := decodeStagedFileChange(foreign, foreignCall, foreignResult); ok {
		t.Fatal("valid-shape foreign read tool accepted as trusted staging")
	}
	call.Function.Name = "external__stage_file_change"
	if _, ok := decodeStagedFileChange(trusted, call, result); ok {
		t.Fatal("external staging tool accepted")
	}
	call.Function.Name = "project_workspace_deadbeef__external__stage_file_change"
	if _, ok := decodeStagedFileChange(trusted, call, result); ok {
		t.Fatal("lookalike staging tool accepted")
	}
}

func TestWorkspaceArtifactClaimsPreserveTrailingSpacePath(t *testing.T) {
	trusted := providers.ToolDefinition{Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"}}
	call := app.ChatToolCall{Function: app.ChatToolCallFunction{Name: trusted.Function.Name, Arguments: `{"path":"docs/name ","content":"exact\n","if_sha256":"absent"}`}}
	result := ToolResultMessage(call, `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/name ","workspace_written":false}}`)
	change, ok := decodeStagedFileChange(trusted, call, result)
	if !ok || change.Path != "docs/name " {
		t.Fatalf("trailing-space staged path was retargeted: %#v ok=%v", change, ok)
	}
	out := &ExecutionOutput{Summary: "staged", ChangedArtifacts: []string{"docs/name "}, Verification: []string{"pending user Apply"}, NextSignal: "continue_execution"}
	if errs := validateExecutionWithStaged(out, []string{change.Path}); len(errs) != 0 {
		t.Fatalf("exact trailing-space claim rejected: %v", errs)
	}
	out.ChangedArtifacts = []string{"docs/name"}
	if errs := validateExecutionWithStaged(out, []string{change.Path}); !containsError(errs, "exactly match") {
		t.Fatalf("retargeted path claim accepted: %v", errs)
	}
}

func containsError(errs []string, needle string) bool {
	for _, err := range errs {
		if strings.Contains(err, needle) {
			return true
		}
	}
	return false
}
