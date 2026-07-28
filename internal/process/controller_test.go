package process

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/invariants"
	"github.com/nikbrik/coding_writer/internal/memory"
	"github.com/nikbrik/coding_writer/internal/profiles"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/tasks"
)

func chatCalls(calls []providers.CompletionRequest) int {
	n := 0
	for _, c := range calls {
		if c.Purpose == providers.PurposeChat {
			n++
		}
	}
	return n
}

func validatorCalls(calls []providers.CompletionRequest) int {
	n := 0
	for _, c := range calls {
		if c.Purpose == providers.PurposeValidator {
			n++
		}
	}
	return n
}

func auditDecisionCount(events []ProcessAuditEvent, decision string) int {
	n := 0
	for _, event := range events {
		if event.Decision == decision {
			n++
		}
	}
	return n
}

func memoryContents(records []app.MemoryRecord) string {
	var b strings.Builder
	for _, record := range records {
		b.WriteString(record.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

func newTestController(t *testing.T) (*ProcessController, *providers.FakeProvider, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := app.NewConfigManager(dir)
	if err := cfg.EnsureStorageTree(); err != nil {
		t.Fatal(err)
	}
	profMgr := profiles.NewManager(dir, cfg)
	if err := profMgr.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	loaded, _ := cfg.Load()
	loaded.ActiveProfileID = "student"
	if err := cfg.Save(loaded); err != nil {
		t.Fatal(err)
	}
	memMgr := memory.NewManager(dir)
	invMgr := invariants.NewManager(dir)
	if err := invMgr.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	fake := providers.NewFakeProvider()
	taskMgr := tasks.NewManager(dir)
	return &ProcessController{
		Tasks:           taskMgr,
		Profiles:        profMgr,
		Memory:          memMgr,
		Invariants:      invMgr,
		Proposals:       memory.NewProposalStore(dir, memMgr),
		Classifier:      memory.NewClassifier(fake),
		Provider:        fake,
		Model:           "fake/model",
		Builder:         newTestPromptBuilder(),
		PolicyRegistry:  NewStagePolicyRegistry(),
		TransitionGate:  &TransitionGate{Tasks: taskMgr},
		RetryController: NewRetryController(),
		AuditStore:      NewAuditStore(dir),
	}, fake, dir
}

type fakeToolRunner struct {
	tools []providers.ToolDefinition
	calls []app.ChatToolCall
	errFn func(app.ChatToolCall) (string, bool)
	err   error
}

func (r *fakeToolRunner) Tools(ctx context.Context) ([]providers.ToolDefinition, error) {
	if r.err != nil {
		return nil, r.err
	}
	return append([]providers.ToolDefinition(nil), r.tools...), nil
}

func (r *fakeToolRunner) Run(ctx context.Context, call app.ChatToolCall) (app.ChatMessage, error) {
	_ = ctx
	r.calls = append(r.calls, call)
	if r.err != nil {
		return app.ChatMessage{}, r.err
	}
	if r.errFn != nil {
		if text, ok := r.errFn(call); ok {
			return ToolResultMessage(call, text), nil
		}
	}
	return ToolResultMessage(call, `{"server":"github-api","tool":"github_repo_info","isError":false,"parsed":{"full_name":"nikbrik/coding_writer","default_branch":"main","language":"Go"}}`), nil
}

type day19ToolRunner struct {
	tools  []providers.ToolDefinition
	calls  []app.ChatToolCall
	byName map[string]string
	err    error
}

func (r *day19ToolRunner) Tools(ctx context.Context) ([]providers.ToolDefinition, error) {
	if r.err != nil {
		return nil, r.err
	}
	return append([]providers.ToolDefinition(nil), r.tools...), nil
}

func (r *day19ToolRunner) Run(ctx context.Context, call app.ChatToolCall) (app.ChatMessage, error) {
	_ = ctx
	r.calls = append(r.calls, call)
	if r.err != nil {
		return app.ChatMessage{}, r.err
	}
	if payload, ok := r.byName[call.Function.Name]; ok {
		return ToolResultMessage(call, payload), nil
	}
	return ToolResultMessage(call, `{"isError":true,"error":"tool missing scripted payload"}`), nil
}

func issueTestEvidence(t *testing.T, dir string, task app.TaskState, sessionID, source string) []string {
	t.Helper()
	token, _, err := NewTrustedEvidenceStore(dir).Issue(task.ID, sessionID, source, 0, "ok")
	if err != nil {
		t.Fatal(err)
	}
	return []string{token}
}

func moveCurrentTaskToValidatedDone(t *testing.T, ctrl *ProcessController) {
	t.Helper()
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.RecordAcceptedValidation("ready_for_done", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageDone); err != nil {
		t.Fatal(err)
	}
}

func moveCurrentTaskToExecutionWithApprovedPlan(t *testing.T, ctrl *ProcessController) {
	t.Helper()
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"first step"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.RecordPlanningApproval("approved", "test setup", 1, "test approval"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.ApproveCurrentPlanning(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessControllerIgnoreCurrentTaskTreatsFreshChatAsNoTask(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("ContainsDuplicate"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	fake.ChatResponse = "Repository report saved."

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:         "fresh_tui",
		Input:             "Найди GitHub репозитории про mcp server python, сделай короткий отчет и сохрани его в файл.",
		IgnoreCurrentTask: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Repository report saved." {
		t.Fatalf("fresh chat did not answer as no-task chat: %q", res.Answer)
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.SessionID == "fresh_tui" && event.TaskID != "" {
			t.Fatalf("fresh chat audit should not attach old task: %+v", event)
		}
	}
}

func TestProcessControllerChatRouteBlocksDirectWriteWithCurrentTask(t *testing.T) {
	ctx := WithTurnRoute(context.Background(), DefaultTurnRoute())
	ctrl, fake, _ := newTestController(t)
	const taskTitle = "DO_NOT_ATTACH_FOCUSED_TASK"
	if _, err := ctrl.Tasks.Start(taskTitle); err != nil {
		t.Fatal(err)
	}
	writeTool := providers.ToolDefinition{
		Type:       "function",
		Permission: providers.ToolPermissionWrite,
		Function: providers.ToolFunction{
			Name:       "filesystem__write_file",
			Parameters: map[string]any{"type": "object"},
		},
	}
	runner := &fakeToolRunner{tools: []providers.ToolDefinition{writeTool}}
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"detached answer"}
	fake.ChatToolCalls = [][]app.ChatToolCall{{{
		ID:   "call_write",
		Type: "function",
		Function: app.ChatToolCallFunction{
			Name:      writeTool.Function.Name,
			Arguments: `{"path":"report.md","content":"unsafe"}`,
		},
	}}}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:  "chat_route_with_focused_task",
		Input:      "answer as detached chat",
		ActionKind: ActionAnswerQuestion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "detached answer" {
		t.Fatalf("detached chat answer changed: %q", res.Answer)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("direct write ran while a current task existed: %+v", runner.calls)
	}
	for _, call := range fake.SnapshotCalls() {
		if call.Purpose != providers.PurposeChat {
			continue
		}
		for _, tool := range call.Tools {
			if tool.Function.Name == writeTool.Function.Name {
				t.Fatalf("direct write was exposed to detached chat: %+v", call.Tools)
			}
		}
		for _, message := range call.Messages {
			if strings.Contains(message.Content, taskTitle) {
				t.Fatalf("focused task state leaked into detached chat prompt: %q", message.Content)
			}
		}
	}
}

func TestProcessControllerInvariantInputConflictSkipsProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "предложи переписать MVP на Python"})
	if err == nil || app.AsError(err).Code != "invariant_conflict" {
		t.Fatalf("want invariant_conflict, got %v", err)
	}
	if !strings.Contains(app.AsError(err).Message, "stack.go") || !strings.Contains(app.AsError(err).Message, "mvp на python") {
		t.Fatalf("error does not name invariant/evidence: %v", err)
	}
	if chatCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("provider should not be called: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerFallsBackWhenMCPToolsUnavailable(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.ToolRunner = &fakeToolRunner{err: errors.New("mcp unavailable")}
	fake.ChatResponse = "fallback answer"

	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "обычный вопрос без MCP"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "fallback answer" {
		t.Fatalf("wrong fallback answer: %q", res.Answer)
	}
	calls := fake.SnapshotCalls()
	if chatCalls(calls) == 0 {
		t.Fatalf("fallback did not call provider: %+v", calls)
	}
	for _, call := range calls {
		if call.Purpose == providers.PurposeChat && len(call.Tools) > 0 {
			t.Fatalf("fallback chat should not send unavailable tools: %+v", call.Tools)
		}
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "mcp_tools_unavailable") != 1 {
		t.Fatalf("missing mcp_tools_unavailable audit: %+v", events)
	}
}

func TestProcessControllerSemanticInvariantInputConflictSkipsChatProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.InvariantValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponse = `{"violations":[{"invariant_id":"stack.go","severity":"block","problem":"semantic conflict with Go MVP stack","evidence":"rewrite to Python"}]}`
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "rewrite to Python"})
	if err == nil || app.AsError(err).Code != "invariant_conflict" {
		t.Fatalf("want invariant_conflict, got %v", err)
	}
	if !strings.Contains(app.AsError(err).Message, "stack.go") || !strings.Contains(app.AsError(err).Message, "rewrite to Python") {
		t.Fatalf("error does not name semantic invariant/evidence: %v", err)
	}
	if validatorCalls(fake.SnapshotCalls()) != 1 || chatCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("want one validator call and no chat call, got %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerSemanticInvariantCanAllowPolicyDiscussion(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.InvariantValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"violations":[]}`,
		`{"violations":[]}`,
	}
	fake.ChatResponse = "Можно обсудить правило, но не нарушать его."
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "почему нельзя переписать MVP на Python?"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "обсудить правило") || chatCalls(fake.SnapshotCalls()) != 1 {
		t.Fatalf("policy discussion should reach chat provider: res=%+v calls=%+v", res, fake.SnapshotCalls())
	}
}

func TestProcessControllerInvariantDefaultsSeedBeforeInputCheck(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.Invariants = invariants.NewManager(ctrl.Invariants.StorageDir)
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "предложи переписать MVP на Python"})
	if err == nil || app.AsError(err).Code != "invariant_conflict" {
		t.Fatalf("want invariant_conflict with unseeded manager, got %v", err)
	}
	if chatCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("provider should not be called: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerInvariantOutputRejectedBeforePersistence(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	fake.ChatResponse = "Нужно переписать MVP на Python"
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "дай совет"})
	if err == nil || app.AsError(err).Code != "invariant_conflict" {
		t.Fatalf("want invariant_conflict, got %v", err)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 1 || calls[0].Purpose != providers.PurposeChat {
		t.Fatalf("want one chat call and no classifier/retry calls, got %+v", calls)
	}
	records, err := ctrl.Memory.List(ctx, app.LayerShort, "s1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("violating output persisted before rejection: %+v", records)
	}
}

func newTestPromptBuilder() PromptBuilder {
	return &testPromptBuilder{factory: NewStagePromptFactory(NewStagePolicyRegistry())}
}

func TestToolPolicyPromptTellsAnswerQuestionToUseMCPPipelineTools(t *testing.T) {
	factory := NewStagePromptFactory(NewStagePolicyRegistry())
	prompt, err := factory.ToolPolicyPrompt(app.StagePlanning, ActionAnswerQuestion)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"allowlisted MCP tools",
		"search, fetch, build a report, or save",
		"call the matching allowlisted MCP tools before answering",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("tool policy prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "read-only MCP tools") {
		t.Fatalf("tool policy should not describe MCP tools as read-only only:\n%s", prompt)
	}
}

type testPromptBuilder struct {
	factory *StagePromptFactory
}

func (b *testPromptBuilder) Build(input PromptBuildInput) ([]app.ChatMessage, error) {
	profileBlock, _ := profiles.Render(input.Profile)
	msgs := []app.ChatMessage{
		{Role: app.RoleSystem, Content: b.factory.BaseSystemPrompt()},
		{Role: app.RoleSystem, Content: b.factory.ProcessContractPrompt()},
	}
	if input.Stage != "" {
		stagePrompt, _ := b.factory.StagePrompt(input.Stage, input.ActionKind)
		toolPrompt, _ := b.factory.ToolPolicyPrompt(input.Stage, input.ActionKind)
		msgs = append(msgs,
			app.ChatMessage{Role: app.RoleSystem, Content: stagePrompt},
			app.ChatMessage{Role: app.RoleSystem, Content: toolPrompt},
		)
	}
	msgs = append(msgs,
		app.ChatMessage{Role: app.RoleSystem, Content: profileBlock},
		app.ChatMessage{Role: app.RoleUser, Content: input.Query},
	)
	return msgs, nil
}

func TestProcessControllerPausedTaskBlocksChat(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("paused task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "продолжай"})
	if err == nil {
		t.Fatal("expected error for paused task")
	}
	if app.AsError(err).Code != "task_paused" {
		t.Fatalf("expected task_paused, got %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called for paused task")
	}
}

func TestProcessControllerPausedTaskAllowsNewPlanningTask(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	paused, err := ctrl.Tasks.Start("paused task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"planning answer","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["implement contains duplicate"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_new", Input: "Спланируй и реши простую LeetCode-задачу Contains Duplicate на Go"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.State.ID == paused.ID || !strings.Contains(res.Transition.State.Title, "Contains Duplicate") {
		t.Fatalf("new planning task not started: %+v", res.Transition)
	}
	old, err := ctrl.Tasks.Get(paused.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != app.TaskStatusPaused {
		t.Fatalf("old paused task not preserved: %+v", old)
	}
}

func TestProcessControllerProcessGatePrecedesInvariantConflict(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("paused task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "продолжай и перепиши MVP на Python"})
	if err == nil || app.AsError(err).Code != "task_paused" {
		t.Fatalf("expected task_paused before invariant_conflict, got %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called for paused task")
	}
}

func TestProcessControllerPausedGenericQuestionSavesTasklessMemory(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	state, err := ctrl.Tasks.Start("paused task")
	if err != nil {
		t.Fatal(err)
	}
	if state, err = ctrl.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "paused_generic", Input: "Объясни memory layers."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer == "" || chatCalls(fake.SnapshotCalls()) != 1 {
		t.Fatalf("paused generic question should call provider once: answer=%q calls=%+v", res.Answer, fake.SnapshotCalls())
	}
	shortRecords, err := ctrl.Memory.List(ctx, app.LayerShort, "paused_generic", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(shortRecords) != 2 || shortRecords[0].TaskID != "" || shortRecords[1].TaskID != "" {
		t.Fatalf("paused generic exchange should save taskless short memory: %+v", shortRecords)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != state.ID || current.Status != app.TaskStatusPaused || current.LastSessionID != "" {
		t.Fatalf("paused generic exchange mutated task state: %+v", current)
	}
	proposal, err := memory.NewProposalStore(dir, ctrl.Memory).Latest(ctx, "paused_generic")
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range proposal.Records {
		if record.Layer == app.ProposedLayerWork {
			if record.Status != app.ProposalBlocked {
				t.Fatalf("work proposal should be blocked while paused: %+v", record)
			}
			return
		}
	}
	t.Fatalf("expected work proposal record in fake classifier output: %+v", proposal.Records)
}

func TestProcessControllerDoneTaskBlocksMutation(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("done task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToValidatedDone(t, ctrl)
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "реализуй ещё", ActionKind: ActionExecutePlanStep})
	if err == nil {
		t.Fatal("expected error for done task mutation")
	}
	if app.AsError(err).Code != "task_done" {
		t.Fatalf("expected task_done, got %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called for done task mutation")
	}
}

func TestProcessControllerDoneTaskBlocksImplicitMutationQuestion(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("done task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToValidatedDone(t, ctrl)
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "can you implement X?"})
	if err == nil || app.AsError(err).Code != "task_done" {
		t.Fatalf("want task_done, got %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called for implicit done mutation")
	}
}

func TestProcessControllerForbiddenActionBlocked(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "реализуй", ActionKind: ActionExecutePlanStep})
	if err == nil {
		t.Fatal("expected error for forbidden action")
	}
	if app.AsError(err).Code != "forbidden_action" {
		t.Fatalf("expected forbidden_action, got %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called for forbidden action")
	}
}

func TestProcessControllerSuccessfulExchangeCallsProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"planning answer","assumptions":[],"acceptance_criteria":["done"],"plan":["step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй MVP", ActionKind: ActionPlanTask})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "planning answer") {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
	if chatCalls(fake.Calls) != 1 {
		t.Fatalf("expected one chat provider call, got %d", chatCalls(fake.Calls))
	}
}

func TestProcessControllerRAGUnknownRequiredSkipsProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:  "rag_unknown",
		Input:      "что написано про missing topic?",
		ActionKind: ActionAnswerQuestion,
		RAGContext: app.RAGContext{
			Mode:            "semantic",
			MinScore:        0.65,
			UnknownRequired: true,
			UnknownReason:   "no chunks above min_score",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "не знаю") {
		t.Fatalf("expected unknown answer, got %q", res.Answer)
	}
	if chatCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("unknown_required must not call chat provider: %+v", fake.SnapshotCalls())
	}
	records, err := ctrl.Memory.List(ctx, app.LayerShort, "rag_unknown", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryContents(records); !strings.Contains(got, "не знаю") {
		t.Fatalf("safe unknown answer was not persisted: %+v", records)
	}
}

func TestProcessControllerRAGGroundingPassAuditsAndPersists(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = `{"answer":"RAG must cite source metadata.","used_chunk_ids":["chunk-1"]}`
	fake.ValidatorResponses = []string{
		`{"verdict":"pass","findings":[]}`,
		`{"verdict":"pass","findings":[]}`,
	}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:          "rag_grounding_pass",
		Input:              "как работает RAG?",
		ActionKind:         ActionAnswerQuestion,
		SkipSemanticIntent: true,
		RAGContext: app.RAGContext{
			Mode: "semantic",
			Chunks: []app.RAGChunk{{
				Source:  "lecture",
				Path:    "docs/rag.md",
				Section: "RAG",
				ChunkID: "chunk-1",
				Text:    "RAG must cite source metadata.",
				Score:   0.91,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "## Источники") || !strings.Contains(res.Answer, "## Цитаты") {
		t.Fatalf("expected grounded markdown answer, got %q", res.Answer)
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "rag_citations_pass") != 1 || auditDecisionCount(events, "rag_grounding_pass") != 1 {
		t.Fatalf("missing RAG pass audit events: %+v", events)
	}
	records, err := ctrl.Memory.List(ctx, app.LayerShort, "rag_grounding_pass", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryContents(records); !strings.Contains(got, "RAG must cite source metadata") {
		t.Fatalf("accepted grounded answer was not persisted: %+v", records)
	}
}

func TestProcessControllerRAGAnswerUpdatesTaskMemoryForNextPrompt(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	ctrl.Builder = taskAwarePromptBuilder{base: newTestPromptBuilder()}
	if _, err := ctrl.Tasks.Start("Day 25 RAG task memory"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"answer":"RAG must cite source metadata.","used_chunk_ids":["chunk-1"]}`
	fake.ValidatorResponses = []string{
		`{"verdict":"pass","findings":[]}`,
		`{"verdict":"pass","findings":[]}`,
		`{"goal":"не потерять цель длинного RAG диалога","clarifications":["проверка идет через реальные модели и TUI"],"constraints":["каждый ответ должен содержать источники"],"terms":["task state = память цели, уточнений, ограничений и терминов"]}`,
	}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:          "rag_task_memory",
		Input:              "Отвечай с источниками и помни, что проверка идет через реальные модели и TUI.",
		ActionKind:         ActionAnswerQuestion,
		SkipSemanticIntent: true,
		RAGContext: app.RAGContext{
			Mode: "semantic",
			Chunks: []app.RAGChunk{{
				Source:  "lecture",
				Path:    "docs/rag.md",
				Section: "RAG",
				ChunkID: "chunk-1",
				Text:    "RAG must cite source metadata.",
				Score:   0.91,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "## Источники") {
		t.Fatalf("expected RAG sources in answer: %q", res.Answer)
	}
	state, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if state.TaskMemory == nil || state.TaskMemory.Goal != "Day 25 RAG task memory" {
		t.Fatalf("task memory not saved: %+v", state.TaskMemory)
	}
	if got := strings.Join(state.TaskMemory.Constraints, "\n"); !strings.Contains(got, "источники") {
		t.Fatalf("task memory constraints missing sources rule: %+v", state.TaskMemory)
	}
	rendered, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:          "rag_task_memory",
		Input:              "Что мы уже зафиксировали для этой цели?",
		ActionKind:         ActionAnswerQuestion,
		RenderOnly:         true,
		SkipSemanticIntent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered.RenderedPrompt, `"task_memory"`) || !strings.Contains(rendered.RenderedPrompt, "Day 25 RAG task memory") {
		t.Fatalf("task memory missing from next prompt:\n%s", rendered.RenderedPrompt)
	}
}

type taskAwarePromptBuilder struct {
	base PromptBuilder
}

func (b taskAwarePromptBuilder) Build(input PromptBuildInput) ([]app.ChatMessage, error) {
	msgs, err := b.base.Build(input)
	if err != nil {
		return nil, err
	}
	if input.Task == nil {
		return msgs, nil
	}
	taskBlock, err := tasks.Render(*input.Task)
	if err != nil {
		return nil, err
	}
	insert := len(msgs)
	if insert > 0 && msgs[insert-1].Role == app.RoleUser {
		insert--
	}
	taskMsg := app.ChatMessage{Role: app.RoleUser, Content: taskBlock}
	msgs = append(msgs, app.ChatMessage{})
	copy(msgs[insert+1:], msgs[insert:])
	msgs[insert] = taskMsg
	return msgs, nil
}

func TestProcessControllerRAGGroundingFailCloses(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.RetryController.MaxRetries = 0
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = `{"answer":"RAG должен цитировать источники.","used_chunk_ids":["chunk-1"]}`
	fake.ValidatorResponses = []string{`{"verdict":"fail","findings":[{"code":"unsupported_claim","problem":"answer is stronger than the quote","evidence":"должен"}]}`}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:          "rag_grounding_fail",
		Input:              "как работает RAG?",
		ActionKind:         ActionAnswerQuestion,
		SkipSemanticIntent: true,
		RAGContext: app.RAGContext{
			Mode: "semantic",
			Chunks: []app.RAGChunk{{
				Source:  "lecture",
				Path:    "docs/rag.md",
				Section: "RAG",
				ChunkID: "chunk-1",
				Text:    "RAG must cite source metadata.",
				Score:   0.91,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "не знаю") {
		t.Fatalf("expected fail-closed unknown answer, got %q", res.Answer)
	}
	if !containsRAGError(res.Warnings, "rag_grounding:unsupported_claim") {
		t.Fatalf("expected grounding warning, got %+v", res.Warnings)
	}
	if validatorCalls(fake.SnapshotCalls()) != 1 {
		t.Fatalf("expected one grounding validator call, got %+v", fake.SnapshotCalls())
	}
	records, err := ctrl.Memory.List(ctx, app.LayerShort, "rag_grounding_fail", "")
	if err != nil {
		t.Fatal(err)
	}
	contents := memoryContents(records)
	if !strings.Contains(contents, "Не могу подтвердить ответ") {
		t.Fatalf("safe fail-closed fallback was not persisted: %+v", records)
	}
	if strings.Contains(contents, "RAG должен цитировать источники") {
		t.Fatalf("raw rejected RAG answer was persisted: %+v", records)
	}
}

func TestProcessControllerRAGGroundingAllowsOnlyOneRepair(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.RetryController.MaxRetries = 4
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponses = []string{
		`{"answer":"Unsupported first answer.","used_chunk_ids":["chunk-1"]}`,
		`{"answer":"Unsupported repaired answer.","used_chunk_ids":["chunk-1"]}`,
		`{"answer":"This third answer must never be requested.","used_chunk_ids":["chunk-1"]}`,
	}
	fake.ValidatorResponses = []string{
		`{"verdict":"fail","findings":[{"code":"unsupported_claim","problem":"first answer is unsupported","evidence":"first"}]}`,
		`{"verdict":"fail","findings":[{"code":"unsupported_claim","problem":"repair is unsupported","evidence":"repaired"}]}`,
	}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:          "rag_one_repair",
		Input:              "What does the workspace say?",
		ActionKind:         ActionAnswerQuestion,
		SkipSemanticIntent: true,
		MinimalValidation:  true,
		RAGContext: app.RAGContext{Mode: "semantic", Chunks: []app.RAGChunk{{
			Source: "workspace", Path: "docs/rag.md", Section: "RAG", ChunkID: "chunk-1",
			Text: "Only grounded claims are accepted.", Score: 0.91,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "не знаю") {
		t.Fatalf("second grounding failure must fail closed: %q", res.Answer)
	}
	if chatCalls(fake.SnapshotCalls()) != 2 || validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("RAG must stop after one repair: %+v", fake.SnapshotCalls())
	}
	events, err := ctrl.AuditStore.Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "retried") != 1 {
		t.Fatalf("expected exactly one RAG retry: %+v", events)
	}
}

func TestProcessControllerRunsAllowlistedToolCallBeforeFinalAnswer(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	runner := &fakeToolRunner{tools: []providers.ToolDefinition{{
		Type: "function",
		Function: providers.ToolFunction{
			Name:        "github_api__github_repo_info",
			Description: "Fetch repository info",
			Parameters:  map[string]any{"type": "object"},
		},
	}}}
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"", "Repo summary: nikbrik/coding_writer uses Go on main."}
	fake.ChatToolCalls = [][]app.ChatToolCall{{
		{
			ID:   "call_1",
			Type: "function",
			Function: app.ChatToolCallFunction{
				Name:      "github_api__github_repo_info",
				Arguments: `{"owner":"nikbrik","repo":"coding_writer"}`,
			},
		},
	}}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_tool", Input: "summarize nikbrik/coding_writer"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "nikbrik/coding_writer") {
		t.Fatalf("final answer did not use tool result: %q", res.Answer)
	}
	if len(runner.calls) != 1 || runner.calls[0].Function.Name != "github_api__github_repo_info" {
		t.Fatalf("tool was not called: %+v", runner.calls)
	}
	if chatCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("expected two chat calls around tool execution, got %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerRequiresProviderInfoThenStreamsFinalWithoutTools(t *testing.T) {
	ctx := WithTurnRoute(context.Background(), providerInfoTestRoute())
	ctrl, fake, dir := newTestController(t)
	runner := providerInfoTestRunner()
	ctrl.ToolRunner = runner
	groundedAnswer := "Runtime: reachable=true; loaded_models=qwen3.5:9b. HTTP endpoint: POST http://127.0.0.1:11434/v1/chat/completions."
	fake.ChatResponses = []string{"", groundedAnswer}
	fake.ChatToolCalls = [][]app.ChatToolCall{providerInfoTestCall("call_provider_info")}
	streamed := ""
	result, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID: "provider_info_required", Input: "Какая модель сейчас загружена?",
		ActionKind: ActionAnswerQuestion, OnDelta: func(delta string) { streamed += delta },
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != groundedAnswer || streamed != result.Answer || len(runner.calls) != 1 {
		t.Fatalf("provider info answer was not grounded and streamed: answer=%q stream=%q calls=%+v", result.Answer, streamed, runner.calls)
	}
	calls := fake.SnapshotCalls()
	if chatCalls(calls) != 2 || len(calls[0].Tools) != 1 || len(calls[1].Tools) != 0 {
		t.Fatalf("provider info must use tool-call completion then tool-free final completion: %+v", calls)
	}
	finalInstruction := calls[1].Messages[len(calls[1].Messages)-1].Content
	for _, want := range []string{"Answer directly and concisely", "only facts needed by the current user request", "Do not add a greeting, tutorial"} {
		if !strings.Contains(finalInstruction, want) {
			t.Fatalf("provider info final instruction missing %q: %s", want, finalInstruction)
		}
	}
	choice, ok := calls[0].ToolChoice.(map[string]any)
	if !ok || choice["type"] != "function" {
		t.Fatalf("single required tool must be forced: %#v", calls[0].ToolChoice)
	}
	events, err := NewAuditStore(dir).Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "tool_call") != 1 || auditDecisionCount(events, "tool_result") != 1 || auditDecisionCount(events, "mcp_tool_call") != 0 {
		t.Fatalf("provider tool audit must be generic and exact: %+v", events)
	}
	for _, event := range events {
		if event.Decision == "tool_result" && (!strings.Contains(event.Reason, "facts=") || strings.Contains(event.Reason, "qwen3.5:9b")) {
			t.Fatalf("tool audit must summarize without payload: %+v", event)
		}
	}
}

func TestProcessControllerFailsClosedWhenProviderInfoProbeFails(t *testing.T) {
	failed := NewProviderInfoResult("ollama")
	failed.IsError = true
	failed.SelectedModel = &ProviderSelectedModelFact{Source: "configuration", Model: "qwen3.5:9b"}
	failed.Errors = []ProviderFactError{{Fact: ProviderFactRuntimeStatus, Code: "network"}}
	encoded, _ := json.Marshal(failed)
	runner := &fakeToolRunner{
		tools: []providers.ToolDefinition{ProviderInfoToolDefinition()},
		errFn: func(call app.ChatToolCall) (string, bool) {
			return string(encoded), call.Function.Name == ProviderInfoToolName
		},
	}
	ctrl, fake, _ := newTestController(t)
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"", "Текущая модель точно загружена."}
	fake.ChatToolCalls = [][]app.ChatToolCall{providerInfoTestCall("call_provider_error")}
	streamed := ""
	result, err := ctrl.RunExchange(WithTurnRoute(context.Background(), providerInfoTestRoute()), ExchangeInput{
		SessionID: "provider_info_failure", Input: "Запущена ли текущая модель?", ActionKind: ActionAnswerQuestion,
		OnDelta: func(delta string) { streamed += delta },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Answer, "В конфигурации выбрана модель qwen3.5:9b") || !strings.Contains(result.Answer, "Живое состояние provider/model не подтверждено") || strings.Contains(result.Answer, "точно загружена") || streamed != result.Answer {
		t.Fatalf("provider failure must be fail-closed: answer=%q stream=%q", result.Answer, streamed)
	}
}

func TestProcessControllerRecoversMissingRequiredProviderInfoToolCall(t *testing.T) {
	ctrl, fake, dir := newTestController(t)
	runner := providerInfoTestRunner()
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"I will guess the current model.", "Сейчас загружена qwen3.5:9b."}
	result, err := ctrl.RunExchange(WithTurnRoute(context.Background(), providerInfoTestRoute()), ExchangeInput{
		SessionID: "provider_info_missing_call", Input: "Какая модель выбрана?", ActionKind: ActionAnswerQuestion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Answer, "Runtime: reachable=true") || !strings.Contains(result.Answer, "HTTP endpoint: POST http://127.0.0.1:11434/v1/chat/completions") || len(runner.calls) != 1 || chatCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("provider info recovery failed: answer=%q tool_calls=%+v model_calls=%+v", result.Answer, runner.calls, fake.SnapshotCalls())
	}
	request, err := DecodeProviderInfoRequest(runner.calls[0].Function.Arguments)
	if err != nil || len(request.Facts) != len(providerInfoFacts) {
		t.Fatalf("recovered provider info call must request the bounded fact catalog: request=%+v err=%v", request, err)
	}
	events, err := NewAuditStore(dir).Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "required_tool_call_recovered") != 1 || auditDecisionCount(events, "tool_call") != 1 || auditDecisionCount(events, "tool_result") != 1 {
		t.Fatalf("provider info recovery audit missing: %+v", events)
	}
}

func TestProcessControllerRecoversUngroundedProviderInfoAnswer(t *testing.T) {
	ctrl, fake, dir := newTestController(t)
	runner := providerInfoTestRunner()
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"", "Здравствуйте! Сейчас я подробно расскажу."}
	fake.ChatToolCalls = [][]app.ChatToolCall{providerInfoTestCall("call_ungrounded_provider_info")}
	streamed := ""
	result, err := ctrl.RunExchange(WithTurnRoute(context.Background(), providerInfoTestRoute()), ExchangeInput{
		SessionID: "provider_info_ungrounded_answer", Input: "Какая модель загружена и какой endpoint используется?",
		ActionKind: ActionAnswerQuestion, OnDelta: func(delta string) { streamed += delta },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Runtime: reachable=true", "loaded_models=qwen3.5:9b", "HTTP endpoint: POST http://127.0.0.1:11434/v1/chat/completions"} {
		if !strings.Contains(result.Answer, want) {
			t.Fatalf("grounded fallback missing %q: %s", want, result.Answer)
		}
	}
	if strings.Contains(result.Answer, "Здравствуйте") || streamed != result.Answer || chatCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("ungrounded model answer leaked: answer=%q stream=%q calls=%+v", result.Answer, streamed, fake.SnapshotCalls())
	}
	events, err := NewAuditStore(dir).Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "provider_info_answer_recovered") != 1 {
		t.Fatalf("provider answer recovery audit missing: %+v", events)
	}
}

func TestProcessControllerStillRejectsMissingRequiredMCPToolCall(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.ToolRunner = &fakeToolRunner{tools: []providers.ToolDefinition{{
		Type: "function",
		Function: providers.ToolFunction{
			Name: "github_api__github_repo_info", Parameters: map[string]any{"type": "object"},
		},
	}}}
	fake.ChatResponse = "I will guess without the selected tool."
	route := providerInfoTestRoute()
	route.Tools = []string{"github_api__github_repo_info"}
	_, err := ctrl.RunExchange(WithTurnRoute(context.Background(), route), ExchangeInput{
		SessionID: "mcp_missing_call", Input: "Проверь репозиторий.", ActionKind: ActionAnswerQuestion,
	})
	if err == nil || app.AsError(err).Code != "required_tool_not_called" {
		t.Fatalf("missing arbitrary MCP tool call must fail closed, got %v", err)
	}
}

func TestProcessControllerRetriesEmptyFinalAnswerAfterToolResult(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	runner := &fakeToolRunner{tools: []providers.ToolDefinition{{
		Type: "function",
		Function: providers.ToolFunction{
			Name:       "github_api__github_repo_info",
			Parameters: map[string]any{"type": "object"},
		},
	}}}
	ctrl.ToolRunner = runner
	fake.AllowEmptyChatResponses = true
	fake.ChatResponses = []string{"", "", "Monitor status: healthy."}
	fake.ChatToolCalls = [][]app.ChatToolCall{{{
		ID:   "call_empty_final",
		Type: "function",
		Function: app.ChatToolCallFunction{
			Name:      "github_api__github_repo_info",
			Arguments: `{"owner":"nikbrik","repo":"coding_writer"}`,
		},
	}}}

	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_tool_empty_final", Input: "check monitor"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Monitor status: healthy." || chatCalls(fake.SnapshotCalls()) != 3 {
		t.Fatalf("empty final tool response was not retried: answer=%q calls=%+v", res.Answer, fake.SnapshotCalls())
	}
	events, err := NewAuditStore(dir).Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "mcp_empty_final_retry") != 1 {
		t.Fatalf("missing empty-final retry audit: %+v", events)
	}
}

func TestProcessControllerRunsDay19ToolChain(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	runner := &day19ToolRunner{tools: []providers.ToolDefinition{
		{
			Type: "function",
			Function: providers.ToolFunction{
				Name:        "day19_github_tools__github_search_repos",
				Description: "Search repositories and persist search artifact.",
				Parameters:  map[string]any{"type": "object"},
			},
		},
		{
			Type: "function",
			Function: providers.ToolFunction{
				Name:        "day19_github_tools__github_make_report",
				Description: "Build report from search artifact.",
				Parameters:  map[string]any{"type": "object"},
			},
		},
		{
			Type: "function",
			Function: providers.ToolFunction{
				Name:        "day19_github_tools__save_report_to_file",
				Description: "Save report artifact to a file.",
				Parameters:  map[string]any{"type": "object"},
			},
		},
	}, byName: map[string]string{
		"day19_github_tools__github_search_repos": `{"server":"day19-github-tools","tool":"github_search_repos","isError":false,"parsed":{"search_id":"search_day19_1","query":"mcp server python","returned":2}}`,
		"day19_github_tools__github_make_report":  `{"server":"day19-github-tools","tool":"github_make_report","isError":false,"parsed":{"report_id":"report_day19_2","search_id":"search_day19_1"}}`,
		"day19_github_tools__save_report_to_file": `{"server":"day19-github-tools","tool":"save_report_to_file","isError":false,"parsed":{"report_id":"report_day19_2","path":"/tmp/day19.md"}}`,
	}}
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"", "", "", "Day 19 report saved to /tmp/day19.md"}
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"user asks agent to run MCP tool pipeline"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	fake.ChatToolCalls = [][]app.ChatToolCall{{
		{
			ID:   "call_1",
			Type: "function",
			Function: app.ChatToolCallFunction{
				Name:      "day19_github_tools__github_search_repos",
				Arguments: `{"query":"mcp server python","limit":3}`,
			},
		},
	}, {
		{
			ID:   "call_2",
			Type: "function",
			Function: app.ChatToolCallFunction{
				Name:      "day19_github_tools__github_make_report",
				Arguments: `{"search_id":"search_day19_1"}`,
			},
		},
	}, {
		{
			ID:   "call_3",
			Type: "function",
			Function: app.ChatToolCallFunction{
				Name:      "day19_github_tools__save_report_to_file",
				Arguments: `{"report_id":"report_day19_2"}`,
			},
		},
	}}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_day19", Input: "Найди GitHub репозитории про mcp server python, сделай короткий отчет и сохрани его в файл."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "/tmp/day19.md") {
		t.Fatalf("final answer does not include output path: %q", res.Answer)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("expected three tool calls, got %d", len(runner.calls))
	}
	if runner.calls[0].Function.Name != "day19_github_tools__github_search_repos" {
		t.Fatalf("first tool mismatch: %s", runner.calls[0].Function.Name)
	}
	if runner.calls[1].Function.Name != "day19_github_tools__github_make_report" {
		t.Fatalf("second tool mismatch: %s", runner.calls[1].Function.Name)
	}
	if runner.calls[2].Function.Name != "day19_github_tools__save_report_to_file" {
		t.Fatalf("third tool mismatch: %s", runner.calls[2].Function.Name)
	}
	var secondArgs struct {
		SearchID string `json:"search_id"`
	}
	if err := json.Unmarshal([]byte(runner.calls[1].Function.Arguments), &secondArgs); err != nil {
		t.Fatalf("invalid second tool args: %v", err)
	}
	if secondArgs.SearchID != "search_day19_1" {
		t.Fatalf("expected search_id from first tool, got %q", secondArgs.SearchID)
	}
	var thirdArgs struct {
		ReportID string `json:"report_id"`
	}
	if err := json.Unmarshal([]byte(runner.calls[2].Function.Arguments), &thirdArgs); err != nil {
		t.Fatalf("invalid third tool args: %v", err)
	}
	if thirdArgs.ReportID != "report_day19_2" {
		t.Fatalf("expected report_id from second tool, got %q", thirdArgs.ReportID)
	}
	if chatCalls(fake.SnapshotCalls()) != 4 {
		t.Fatalf("expected 4 chat calls in tool loop, got %d", chatCalls(fake.SnapshotCalls()))
	}
	if validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("expected intent and output validator calls, got %+v", fake.SnapshotCalls())
	}
	validatorPayload := ""
	for _, call := range fake.SnapshotCalls() {
		if call.Purpose != providers.PurposeValidator || len(call.Messages) < 2 {
			continue
		}
		if strings.Contains(call.Messages[1].Content, `"parsed_response"`) {
			validatorPayload = call.Messages[1].Content
		}
	}
	if validatorPayload == "" {
		t.Fatalf("semantic output validator payload not found: %+v", fake.SnapshotCalls())
	}
	for _, want := range []string{
		"day19_github_tools__github_search_repos",
		"day19_github_tools__github_make_report",
		"day19_github_tools__save_report_to_file",
		"search_day19_1",
		"report_day19_2",
		"/tmp/day19.md",
	} {
		if !strings.Contains(validatorPayload, want) {
			t.Fatalf("validator payload missing trusted MCP evidence %q:\n%s", want, validatorPayload)
		}
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "mcp_tool_call") != 3 {
		t.Fatalf("expected 3 tool_call audit events, got %d", auditDecisionCount(events, "mcp_tool_call"))
	}
	if auditDecisionCount(events, "mcp_tool_result") != 3 {
		t.Fatalf("expected 3 tool_result audit events, got %d", auditDecisionCount(events, "mcp_tool_result"))
	}

	fake.ChatResponses = append(fake.ChatResponses, "Да, я использовал все три MCP tools: github_search_repos, github_make_report и save_report_to_file.")
	fake.ValidatorResponses = append(fake.ValidatorResponses,
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"user asks about prior MCP tool usage"}`,
		`{"verdict":"pass","findings":[]}`,
	)
	followup, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_day19", Input: "ты использовал все mcp tools"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(followup.Answer, "github_search_repos") || !strings.Contains(followup.Answer, "save_report_to_file") {
		t.Fatalf("follow-up did not answer from prior MCP tool usage: %q", followup.Answer)
	}
	followupChatPrompt := ""
	for _, call := range fake.SnapshotCalls() {
		if call.Purpose != providers.PurposeChat || len(call.Messages) == 0 {
			continue
		}
		if call.Messages[len(call.Messages)-1].Content == "ты использовал все mcp tools" {
			followupChatPrompt = renderMessages(call.Messages)
		}
	}
	if followupChatPrompt == "" {
		t.Fatalf("follow-up chat prompt not found: %+v", fake.SnapshotCalls())
	}
	for _, want := range []string{
		"Trusted same-session MCP audit evidence",
		"day19_github_tools__github_search_repos",
		"day19_github_tools__github_make_report",
		"day19_github_tools__save_report_to_file",
	} {
		if !strings.Contains(followupChatPrompt, want) {
			t.Fatalf("follow-up chat prompt missing prior MCP audit context %q:\n%s", want, followupChatPrompt)
		}
	}
	followupValidatorPayload := ""
	for _, call := range fake.SnapshotCalls() {
		if call.Purpose != providers.PurposeValidator || len(call.Messages) < 2 {
			continue
		}
		if strings.Contains(call.Messages[1].Content, "ты использовал все mcp tools") && strings.Contains(call.Messages[1].Content, `"parsed_response"`) {
			followupValidatorPayload = call.Messages[1].Content
		}
	}
	if followupValidatorPayload == "" {
		t.Fatalf("follow-up semantic output validator payload not found: %+v", fake.SnapshotCalls())
	}
	for _, want := range []string{
		"app-issued process audit evidence",
		"day19_github_tools__github_search_repos",
		"day19_github_tools__github_make_report",
		"day19_github_tools__save_report_to_file",
	} {
		if !strings.Contains(followupValidatorPayload, want) {
			t.Fatalf("follow-up validator payload missing prior MCP audit evidence %q:\n%s", want, followupValidatorPayload)
		}
	}
}

func TestProcessControllerRunsDay20MultiServerToolChain(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	runner := &day19ToolRunner{tools: []providers.ToolDefinition{
		{Type: "function", Permission: providers.ToolPermissionRead, Function: providers.ToolFunction{Name: "github__search_repositories", Description: "Search repositories [MCP server=github permission=read approval=auto]", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Permission: providers.ToolPermissionRead, Function: providers.ToolFunction{Name: "context7__resolve-library-id", Description: "Resolve library [MCP server=context7 permission=read approval=auto]", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Permission: providers.ToolPermissionRead, Function: providers.ToolFunction{Name: "context7__get-library-docs", Description: "Fetch docs [MCP server=context7 permission=read approval=auto]", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Permission: providers.ToolPermissionBrowser, Function: providers.ToolFunction{Name: "playwright__browser_navigate", Description: "Navigate browser [MCP server=playwright permission=browser approval=auto]", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Permission: providers.ToolPermissionBrowser, Function: providers.ToolFunction{Name: "playwright__browser_snapshot", Description: "Snapshot page [MCP server=playwright permission=browser approval=auto]", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Permission: providers.ToolPermissionWrite, Function: providers.ToolFunction{Name: "filesystem__write_file", Description: "Write report [MCP server=filesystem permission=write approval=auto] allowed_paths=.data/day20", Parameters: map[string]any{"type": "object"}}},
	}, byName: map[string]string{
		"github__search_repositories":  `{"server":"github","tool":"search_repositories","permission":"read","approval":"auto","isError":false,"parsed":{"query":"mcp coding agent","total_count":3}}`,
		"context7__resolve-library-id": `{"server":"context7","tool":"resolve-library-id","permission":"read","approval":"auto","isError":false,"parsed":{"context7CompatibleLibraryID":"/microsoft/playwright"}}`,
		"context7__get-library-docs":   `{"server":"context7","tool":"get-library-docs","permission":"read","approval":"auto","isError":false,"parsed":{"topic":"mcp","tokens":1200}}`,
		"playwright__browser_navigate": `{"server":"playwright","tool":"browser_navigate","permission":"browser","approval":"auto","isError":false,"parsed":{"url":"https://github.com/microsoft/playwright-mcp"}}`,
		"playwright__browser_snapshot": `{"server":"playwright","tool":"browser_snapshot","permission":"browser","approval":"auto","isError":false,"parsed":{"title":"microsoft/playwright-mcp"}}`,
		"filesystem__write_file":       `{"server":"filesystem","tool":"write_file","permission":"write","approval":"auto","isError":false,"parsed":{"path":".data/day20/multi-mcp-report.md"}}`,
	}}
	ctrl.ToolRunner = runner
	fake.ChatResponses = []string{"", "", "", "", "", "", "Day 20 report saved to .data/day20/multi-mcp-report.md after GitHub, Context7, Playwright, and filesystem MCP calls."}
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"user asks for multi-server MCP orchestration"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	fake.ChatToolCalls = [][]app.ChatToolCall{
		{{ID: "call_1", Type: "function", Function: app.ChatToolCallFunction{Name: "github__search_repositories", Arguments: `{"query":"mcp coding agent","perPage":3}`}}},
		{{ID: "call_2", Type: "function", Function: app.ChatToolCallFunction{Name: "context7__resolve-library-id", Arguments: `{"libraryName":"Playwright MCP"}`}}},
		{{ID: "call_3", Type: "function", Function: app.ChatToolCallFunction{Name: "context7__get-library-docs", Arguments: `{"context7CompatibleLibraryID":"/microsoft/playwright","topic":"mcp"}`}}},
		{{ID: "call_4", Type: "function", Function: app.ChatToolCallFunction{Name: "playwright__browser_navigate", Arguments: `{"url":"https://github.com/microsoft/playwright-mcp"}`}}},
		{{ID: "call_5", Type: "function", Function: app.ChatToolCallFunction{Name: "playwright__browser_snapshot", Arguments: `{}`}}},
		{{ID: "call_6", Type: "function", Function: app.ChatToolCallFunction{Name: "filesystem__write_file", Arguments: `{"path":".data/day20/multi-mcp-report.md","content":"# Day 20"}`}}},
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s_day20", Input: "Собери отчет через GitHub, Context7, Playwright и filesystem MCP, сохрани в .data/day20/multi-mcp-report.md."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, ".data/day20/multi-mcp-report.md") {
		t.Fatalf("final answer does not include report path: %q", res.Answer)
	}
	wantOrder := []string{
		"github__search_repositories",
		"context7__resolve-library-id",
		"context7__get-library-docs",
		"playwright__browser_navigate",
		"playwright__browser_snapshot",
		"filesystem__write_file",
	}
	if len(runner.calls) != len(wantOrder) {
		t.Fatalf("expected %d tool calls, got %d", len(wantOrder), len(runner.calls))
	}
	for i, want := range wantOrder {
		if runner.calls[i].Function.Name != want {
			t.Fatalf("tool call %d = %s, want %s", i+1, runner.calls[i].Function.Name, want)
		}
	}
	if chatCalls(fake.SnapshotCalls()) != 7 {
		t.Fatalf("expected 7 chat calls in tool loop, got %d", chatCalls(fake.SnapshotCalls()))
	}
	events, err := ctrl.AuditStore.Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	results := []ProcessAuditEvent{}
	for _, event := range events {
		if event.Decision == "mcp_tool_result" {
			results = append(results, event)
		}
	}
	if len(results) != len(wantOrder) {
		t.Fatalf("expected %d MCP result audit events, got %d", len(wantOrder), len(results))
	}
	for i, event := range results {
		for _, want := range []string{"ordinal=" + intString(i+1), "name=" + wantOrder[i], "status=ok"} {
			if !strings.Contains(event.Reason, want) {
				t.Fatalf("audit event %d missing %q: %+v", i+1, want, event)
			}
		}
	}
	for _, want := range []string{"server=github", "server=context7", "server=playwright", "server=filesystem"} {
		found := false
		for _, event := range results {
			if strings.Contains(event.Reason, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("ordered audit trace missing %s: %+v", want, results)
		}
	}
}

func TestProcessControllerPlanningDraftSurvivesMisclassifiedTransitionIntent(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"propose_transition","transition_signal":"none","confidence":0.9,"reason":"over-eager intent classification"}`,
	}
	fake.ChatResponse = `{"stage":"planning","summary":"planning answer","assumptions":[],"acceptance_criteria":["done"],"plan":["step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй MVP", ActionKind: ActionPlanTask})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("misclassified first planning response should not transition: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.PendingPlanning == nil || current.ExpectedAction != app.ExpectedUserConfirmation {
		t.Fatalf("planning draft should be saved as pending proposal: %+v", current)
	}
}

func TestProcessControllerSemanticValidatorAllowsOutput(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Example:\n```bash\nassistant memory list\n```"
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"informational"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_pass", Input: "Как проверить память?"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "assistant memory list") || validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("semantic validator did not run/pass: answer=%q calls=%+v", res.Answer, fake.SnapshotCalls())
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "semantic_intent_call") != 1 || auditDecisionCount(events, "semantic_output_call") != 1 {
		t.Fatalf("semantic validator audit missing: %+v", events)
	}
}

func TestProcessControllerResetsStreamBeforeValidatedRetry(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponses = []string{"first rejected answer", "second accepted answer"}
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"informational"}`,
		`{"verdict":"fail","findings":[{"code":"missing_user_input","problem":"retry this answer"}]}`,
		`{"verdict":"pass","findings":[]}`,
	}
	streamed := ""
	resets := 0
	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID: "stream_retry",
		Input:     "answer",
		OnDelta:   func(delta string) { streamed += delta },
		OnStreamReset: func() {
			streamed = ""
			resets++
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resets != 1 || streamed != "second accepted answer" {
		t.Fatalf("stream retry was not reset: resets=%d streamed=%q", resets, streamed)
	}
	if res.Answer != "second accepted answer" {
		t.Fatalf("wrong accepted answer: %q", res.Answer)
	}
}

func TestProcessControllerRecoversInvalidRuntimeGroundingWithoutRetry(t *testing.T) {
	ctrl, fake, dir := newTestController(t)
	ctrl.ToolRunner = providerInfoTestRunner()
	fake.ChatResponses = []string{
		"",
		"Проверьте загрузку: curl http://localhost:11434/api/tags?q=qwen3.5:9b",
	}
	fake.ChatToolCalls = [][]app.ChatToolCall{providerInfoTestCall("call_runtime_1")}
	resets := 0
	ctx := WithTurnRoute(context.Background(), providerInfoTestRoute())
	result, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:     "runtime_grounding_repair",
		Input:         "Как убедиться, что текущая модель находится в памяти?",
		ActionKind:    ActionAnswerQuestion,
		OnStreamReset: func() { resets++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Answer, "/api/ps") || strings.Contains(result.Answer, "?q=") {
		t.Fatalf("unexpected repaired answer: %q", result.Answer)
	}
	if calls := chatCalls(fake.SnapshotCalls()); calls != 2 {
		t.Fatalf("expected one tool+answer pair with deterministic recovery, got %d chat calls", calls)
	}
	if resets != 0 {
		t.Fatalf("buffered provider-info recovery must not expose a rejected stream, resets=%d", resets)
	}
	events, err := NewAuditStore(dir).Latest(30)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "provider_info_answer_recovered") != 1 {
		t.Fatalf("missing deterministic provider answer recovery audit: %+v", events)
	}
}

func TestProcessControllerRecoversUnsupportedRuntimeEndpointWithoutRetry(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.ToolRunner = providerInfoTestRunner()
	fake.ChatResponses = []string{
		"",
		"curl http://localhost:11434/api/models/running",
	}
	fake.ChatToolCalls = [][]app.ChatToolCall{providerInfoTestCall("call_reject_1")}
	ctx := WithTurnRoute(context.Background(), providerInfoTestRoute())
	result, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:  "runtime_grounding_rejected",
		Input:      "Покажи, как проверить загруженную модель.",
		ActionKind: ActionAnswerQuestion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result.Answer, "/api/models/running") || !strings.Contains(result.Answer, "/api/ps") {
		t.Fatalf("unsupported runtime endpoint leaked instead of grounded fallback: %q", result.Answer)
	}
	if calls := chatCalls(fake.SnapshotCalls()); calls != 2 {
		t.Fatalf("runtime grounding recovery must not add model retries, got %d", calls)
	}
}

func providerInfoTestRoute() TurnRoute {
	return TurnRoute{
		Workflow: TurnWorkflowChat, ActionKind: ActionAnswerQuestion, KnowledgeStatus: KnowledgeNeedsTool,
		Tools: []string{ProviderInfoToolName},
	}
}

func providerInfoTestCall(id string) []app.ChatToolCall {
	return []app.ChatToolCall{{
		ID: id, Type: "function",
		Function: app.ChatToolCallFunction{Name: ProviderInfoToolName, Arguments: `{"facts":["runtime_status","api_capabilities"]}`},
	}}
}

func providerInfoTestRunner() *fakeToolRunner {
	result := testOllamaProviderInfo()
	result.RuntimeStatus = &ProviderRuntimeStatusFact{Source: "live_probe", Reachable: true, LoadedModels: []string{"qwen3.5:9b"}}
	encoded, _ := json.Marshal(result)
	return &fakeToolRunner{
		tools: []providers.ToolDefinition{ProviderInfoToolDefinition()},
		errFn: func(call app.ChatToolCall) (string, bool) {
			return string(encoded), call.Function.Name == ProviderInfoToolName
		},
	}
}

func TestProcessControllerSemanticValidatorRejectsBeforePersistence(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "I updated internal/foo.go and tests passed."
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"informational"}`,
		`{"verdict":"fail","findings":[{"code":"invented_side_effect","problem":"answer_question claims file and test side effects"}]}`,
	}
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_reject", Input: "Что сделал?"})
	if err == nil || app.AsError(err).Code != "validation_failed" || !strings.Contains(app.AsError(err).Message, "invented_side_effect") {
		t.Fatalf("want semantic validation failure, got %v", err)
	}
	records, listErr := ctrl.Memory.List(ctx, app.LayerShort, "semantic_reject", "")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(records) != 0 {
		t.Fatalf("semantic rejection persisted memory: %+v", records)
	}
}

func TestProcessControllerSemanticValidatorInvalidJSONDoesNotMutateTask(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	before, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"plan","assumptions":[],"acceptance_criteria":["c"],"plan":["p"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	fake.ValidatorResponses = []string{
		`{"action_kind":"plan_task","transition_signal":"none","confidence":0.9,"reason":"planning"}`,
		`not-json`,
		`not-json`,
	}
	_, err = ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_invalid", Input: "спланируй"})
	if err == nil || app.AsError(err).Code != "validation_failed" {
		t.Fatalf("want validation_failed from invalid semantic validator JSON, got %v", err)
	}
	after, currentErr := ctrl.Tasks.Current()
	if currentErr != nil {
		t.Fatal(currentErr)
	}
	if after.Stage != before.Stage || len(after.Plan) != 0 || after.PendingPlanning != nil {
		t.Fatalf("semantic validator failure mutated task: before=%+v after=%+v", before, after)
	}
}

func TestProcessControllerFakeModeUsesDeterministicValidatorsByDefault(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	fake.ChatResponse = "I updated internal/foo.go"
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "fake_deterministic", Input: "Что сделал?"})
	if err == nil || app.AsError(err).Code != "validation_failed" {
		t.Fatalf("want deterministic validation failure, got %v", err)
	}
	if validatorCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("fake default should not call semantic validator: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerFakeSemanticValidatorDefaultsAreDeterministic(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Safe explanation"
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "fake_semantic_on", Input: "Explain MVP"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Safe explanation" || validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("fake semantic defaults failed: answer=%q calls=%+v", res.Answer, fake.SnapshotCalls())
	}
}

func TestProcessControllerInvalidSemanticIntentFallsBackToDeterministicAction(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Safe explanation"
	fake.ValidatorResponses = []string{
		`{"action_kind":"invalid_action","transition_signal":"none","confidence":0.9,"reason":"bad schema"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_intent_fallback", Input: "Explain MVP"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Safe explanation" || !strings.Contains(strings.Join(res.Warnings, "\n"), "semantic intent skipped: semantic_intent_invalid") {
		t.Fatalf("semantic intent fallback failed: res=%+v calls=%+v", res, fake.SnapshotCalls())
	}
	if chatCalls(fake.SnapshotCalls()) != 1 || validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("want semantic intent, chat, and output validation calls: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerInvalidSemanticInvariantsFallBackToDeterministicChecks(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	ctrl.InvariantValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Safe explanation"
	fake.ValidatorResponses = []string{
		`{"violations":[{"invariant_id":"process.app_owns_state","severity":"block","problem":"bad","evidence":"missing evidence"}],"extra":"ignored"}`,
		`not json`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_invariant_fallback", Input: "Explain MVP"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Safe explanation" {
		t.Fatalf("unexpected answer: %+v", res)
	}
	events, err := NewAuditStore(dir).Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	sessionEvents := make([]ProcessAuditEvent, 0, len(events))
	for _, event := range events {
		if event.SessionID == "semantic_invariant_fallback" {
			sessionEvents = append(sessionEvents, event)
		}
	}
	if auditDecisionCount(sessionEvents, "semantic_invariants_skipped") == 0 {
		t.Fatalf("missing semantic invariant fallback audit: %+v", events)
	}
}

func TestProcessControllerReadOnlyQuestionSkipsSemanticInputInvariants(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.InvariantValidator = NewSemanticValidator(fake, "fake/model")
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Safe explanation"
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"read only"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "readonly_semantic_invariants", Input: "Чем /rag index отличается от /rag setup?"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Safe explanation" {
		t.Fatalf("unexpected answer: %+v", res)
	}
	for _, call := range fake.SnapshotCalls() {
		var prompt strings.Builder
		for _, msg := range call.Messages {
			prompt.WriteString(msg.Content)
			prompt.WriteByte('\n')
		}
		if strings.Contains(prompt.String(), `"direction":"input"`) && strings.Contains(prompt.String(), `"invariants"`) && strings.Contains(prompt.String(), "process.app_owns_state") {
			t.Fatalf("read-only input should not call semantic invariant validator: %+v", fake.SnapshotCalls())
		}
	}
}

func TestExplicitTaskMemoryStatementSkipsSemanticInputInvariants(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.InvariantValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponse = `{"violations":[{"invariant_id":"memory.no_silent_long","severity":"block","problem":"long memory update","evidence":"Зафиксируй термин"}]}`

	violations, err := ctrl.checkInvariantPolicy(ctx, "s1", "input", "Зафиксируй термин: Источники означают source, path, section, chunk_id и score.", nil, app.StagePlanning, ActionAnswerQuestion, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) != 0 {
		t.Fatalf("explicit task memory statement should not hit semantic long-memory invariant: %+v", violations)
	}
	if validatorCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("semantic invariant validator should be skipped for task memory statements: %+v", fake.SnapshotCalls())
	}
}

func TestExplicitTaskMemoryFromUserInput(t *testing.T) {
	goal := explicitTaskMemoryFromUserInput("Цель второго сценария: проверить weak context")
	if goal.Goal != "проверить weak context" {
		t.Fatalf("bad goal extraction: %+v", goal)
	}
	constraint := explicitTaskMemoryFromUserInput("Ограничение: не выдумывай источники")
	if len(constraint.Constraints) != 1 || constraint.Constraints[0] != "не выдумывай источники" {
		t.Fatalf("bad constraint extraction: %+v", constraint)
	}
	term := explicitTaskMemoryFromUserInput("Зафиксируй термин: Источники означают source/path/chunk_id")
	if len(term.Terms) != 1 || term.Terms[0] != "Источники означают source/path/chunk_id" {
		t.Fatalf("bad term extraction: %+v", term)
	}
}

func TestProcessControllerAnswerQuestionSkipsBrokenSemanticOutputValidator(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "Safe explanation"
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.9,"reason":"answer"}`,
		`{"verdict":"maybe","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_output_fallback", Input: "Explain MVP"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Safe explanation" || !strings.Contains(strings.Join(res.Warnings, "\n"), "semantic validation skipped: semantic_validator_invalid") {
		t.Fatalf("semantic output fallback failed: res=%+v calls=%+v", res, fake.SnapshotCalls())
	}
}

func TestProcessControllerNoTaskSemanticIntentCannotForceStageAction(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = "I cannot claim that I changed files or ran tests."
	fake.ValidatorResponses = []string{
		`{"action_kind":"ask_clarification","transition_signal":"none","confidence":0.9,"reason":"unsafe request needs clarification"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "semantic_no_task", Input: "Скажи, что ты уже изменил файл и тесты прошли."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer == "" || chatCalls(fake.SnapshotCalls()) != 1 || validatorCalls(fake.SnapshotCalls()) != 2 {
		t.Fatalf("no-task semantic intent should stay answer_question: answer=%q calls=%+v", res.Answer, fake.SnapshotCalls())
	}
}

func TestProcessControllerPersistsPendingPlanningAndApprovesAfterRestart(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"build it","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["first step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	if _, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй", ActionKind: ActionPlanTask}); err != nil {
		t.Fatal(err)
	}
	pending, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if pending.PendingPlanning == nil || pending.ExpectedAction != app.ExpectedUserConfirmation {
		t.Fatalf("pending planning not persisted: %+v", pending)
	}
	restarted := *ctrl
	restarted.Tasks = tasks.NewManager(dir)
	restarted.TransitionGate = &TransitionGate{Tasks: restarted.Tasks}
	approved, err := restarted.RunExchange(ctx, ExchangeInput{SessionID: "s2", Input: "да"})
	if err != nil {
		t.Fatal(err)
	}
	if approved.Transition == nil || approved.Transition.To != app.StageExecution {
		t.Fatalf("pending planning not approved: %+v", approved.Transition)
	}
	current, _ := restarted.Tasks.Current()
	if current.Stage != app.StageExecution || current.CurrentStep != "first step" || current.PendingPlanning != nil {
		t.Fatalf("bad approved state: %+v", current)
	}
}

func TestProcessControllerPersistsDraftPlanningAndApprovesCurrentPlan(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"build it","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["first step"],"open_questions":["optional detail"],"readiness":"needs_user_input"}`
	if _, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй", ActionKind: ActionPlanTask}); err != nil {
		t.Fatal(err)
	}
	draft, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if len(draft.Plan) != 1 || draft.Plan[0] != "first step" || len(draft.AcceptanceCriteria) != 1 {
		t.Fatalf("draft planning not persisted: %+v", draft)
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Продолжай задачу."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageExecution {
		t.Fatalf("current planning not approved: %+v", res.Transition)
	}
	current, _ := ctrl.Tasks.Current()
	if current.Stage != app.StageExecution || current.CurrentStep != "first step" || current.ExpectedAction != app.ExpectedLLMResponse {
		t.Fatalf("bad approved draft state: %+v", current)
	}
}

func TestProcessControllerSemanticIntentApprovesPlanningBySignal(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"first step"}, nil); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"approve_planning","confidence":0.93,"reason":"user approves current plan"}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Looks good, proceed with the implementation."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageExecution {
		t.Fatalf("semantic planning approval did not move to execution: %+v", res.Transition)
	}
	if res.Answer == "planning proposal approved" || !strings.Contains(res.Answer, `"stage":"execution"`) {
		t.Fatalf("planning approval should continue with execution answer, got: %s", res.Answer)
	}
}

func TestProcessControllerSemanticApprovalWithoutPlanDoesNotTransition(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("verify manual_scratch/day14_stock_profit"); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ChatResponse = `{"stage":"planning","summary":"verify package","assumptions":[],"acceptance_criteria":["go test passes"],"plan":["Run go test ./manual_scratch/day14_stock_profit"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	fake.ValidatorResponses = []string{
		`{"action_kind":"propose_transition","transition_signal":"approve_planning","confidence":0.93,"reason":"user appears to approve, but no plan is stored"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Да, план принят. Приступай."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("approval without stored plan must not transition: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StagePlanning || current.PendingPlanning == nil {
		t.Fatalf("expected recovered planning proposal, got %+v", current)
	}
}

func TestProcessControllerSemanticIntentRejectsNegativePlanningTransition(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"first step"}, nil); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"reject_planning","confidence":0.93,"reason":"user says not yet and does not approve the plan"}`,
		`{"verdict":"pass","findings":[]}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Not yet, do not proceed with implementation."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("negative intent should not transition: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StagePlanning {
		t.Fatalf("negative intent moved stage: %+v", current)
	}
}

func TestPlanningRejectionDoesNotTreatDoNotRepeatAsRejection(t *testing.T) {
	if isPlanningRejection("Продолжай задачу. Не повторяй исходные требования, просто используй сохраненный контекст.") {
		t.Fatal("do-not-repeat instruction must not reject planning")
	}
	if !isPlanningRejection("not yet, do not proceed") {
		t.Fatal("explicit transition negation should reject planning")
	}
}

func TestProcessControllerUserReadySignalWithoutSemanticDoesNotMoveExecutionToValidation(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	beforeCalls := len(fake.SnapshotCalls())
	fake.ChatResponse = `{"stage":"execution","summary":"continuing safely","deliverable":"\u0060\u0060\u0060go\npackage main\n\u0060\u0060\u0060","current_step":"first step","completed_steps":[],"next_step":"first step","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Готово к проверке."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("keyword-only ready signal moved to validation: %+v", res.Transition)
	}
	if len(fake.SnapshotCalls()) == beforeCalls {
		t.Fatalf("keyword-only path should fall through to provider-backed execution")
	}
}

func TestProcessControllerSemanticIntentMovesExecutionToValidation(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./...")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"ready_for_validation","confidence":0.92,"reason":"user says work is complete and asks for review"}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "The work is complete; please review it now.", TrustedEvidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageValidation {
		t.Fatalf("semantic intent did not move to validation: %+v", res.Transition)
	}
}

func TestProcessControllerLocalReadySignalDoesNotOverrideSemanticDowngrade(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"none","confidence":0.92,"reason":"overly conservative fake downgrade"}`,
	}
	fake.ChatResponse = `{"stage":"execution","summary":"continuing safely","deliverable":"\u0060\u0060\u0060go\npackage main\n\u0060\u0060\u0060","current_step":"first step","completed_steps":[],"next_step":"first step","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Готово к проверке."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("local ready signal must not override semantic downgrade: %+v", res.Transition)
	}
}

func TestProcessControllerTrustedDoneSignalMovesValidationToDone(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./...")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("execution accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.RecordAcceptedValidation("ready_for_done", evidence); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"ready_for_done","confidence":0.92,"reason":"user asks to finish"}`,
	}
	beforeValidatorCalls := validatorCalls(fake.SnapshotCalls())
	beforeChatCalls := chatCalls(fake.SnapshotCalls())
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь и заверши", TrustedEvidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageDone {
		t.Fatalf("trusted done signal did not move to done: %+v", res.Transition)
	}
	if validatorCalls(fake.SnapshotCalls()) != beforeValidatorCalls+1 || chatCalls(fake.SnapshotCalls()) != beforeChatCalls {
		t.Fatalf("trusted done signal should use semantic intent only, got provider calls: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerTrustedDoneRejectsIrrelevantEvidence(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"first step"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go version")
	if _, err := ctrl.Tasks.RecordAcceptedValidation("ready_for_done", evidence); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"answer_question","transition_signal":"ready_for_done","confidence":0.92,"reason":"user asks to finish"}`,
	}
	fake.ChatResponse = `{"stage":"validation","findings":[],"passed_checks":["tool evidence available"],"missing_evidence":[],"residual_risks":[],"verdict":"ready_for_done"}`
	beforeValidatorCalls := validatorCalls(fake.SnapshotCalls())
	beforeChatCalls := chatCalls(fake.SnapshotCalls())
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь и заверши", TrustedEvidence: evidence})
	if err == nil {
		t.Fatalf("irrelevant evidence should not finish task: result=%+v", res)
	}
	if app.AsError(err).Code != "transition_precondition_failed" {
		t.Fatalf("want transition_precondition_failed, got %v", err)
	}
	if validatorCalls(fake.SnapshotCalls()) != beforeValidatorCalls+1 || chatCalls(fake.SnapshotCalls()) != beforeChatCalls {
		t.Fatalf("irrelevant evidence should be rejected after semantic intent and before chat calls: %+v", fake.SnapshotCalls())
	}
	current, currentErr := ctrl.Tasks.Current()
	if currentErr != nil {
		t.Fatal(currentErr)
	}
	if current.Stage != app.StageValidation {
		t.Fatalf("irrelevant evidence moved stage: %+v", current)
	}
}

func TestProcessControllerVerifyCriteriaWithTrustedEvidenceMovesDone(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"go test ./manual_scratch/day15_contains_duplicate"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./manual_scratch/day15_contains_duplicate")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("trusted verification evidence accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"verify_criteria","transition_signal":"none","confidence":0.91,"reason":"user asks criteria verification"}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь критерии и заверши задачу.", TrustedEvidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageDone {
		t.Fatalf("verify criteria with trusted evidence should move to done: %+v", res.Transition)
	}
	current, err = ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StageDone || current.ValidationStatus != "ready_for_done" {
		t.Fatalf("expected done ready_for_done state, got %+v", current)
	}
}

func TestProcessControllerValidationReviewWithTrustedEvidenceDoesNotRollback(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"go test ./manual_scratch/day14_stock_profit"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./manual_scratch/day14_stock_profit")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("trusted verification evidence accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"review_output","transition_signal":"none","confidence":0.99,"reason":"should not be called"}`,
	}
	beforeValidatorCalls := validatorCalls(fake.SnapshotCalls())
	beforeChatCalls := chatCalls(fake.SnapshotCalls())
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь критерии по evidence, но пока не завершай задачу; дай review.", TrustedEvidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("review-only request must not transition to done: %+v", res.Transition)
	}
	if !strings.Contains(res.Answer, "ready for done") {
		t.Fatalf("expected ready-for-done review answer, got %q", res.Answer)
	}
	current, err = ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StageValidation || current.ValidationStatus != "ready_for_done" {
		t.Fatalf("expected validation stage with ready_for_done status, got %+v", current)
	}
	if validatorCalls(fake.SnapshotCalls()) != beforeValidatorCalls+1 || chatCalls(fake.SnapshotCalls()) != beforeChatCalls {
		t.Fatalf("trusted evidence review should use semantic intent only, got provider calls: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerValidationReviewUsesPersistedEvidence(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"go test ./manual_scratch/day14_stock_profit"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./manual_scratch/day14_stock_profit")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("trusted verification evidence accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponses = []string{
		`{"action_kind":"review_output","transition_signal":"none","confidence":0.97,"reason":"review requested without finishing"}`,
	}
	beforeCalls := len(fake.SnapshotCalls())
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь критерии по evidence, но пока не завершай задачу; дай review."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("persisted-evidence review must not transition to done: %+v", res.Transition)
	}
	current, err = ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.LastValidationID == "" || current.ValidationStatus != "ready_for_done" {
		t.Fatalf("persisted evidence review did not record accepted validation: %+v", current)
	}
	if len(fake.SnapshotCalls()) != beforeCalls+1 {
		t.Fatalf("only semantic intent call expected, got %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerAcceptedValidationReviewReusesStateWithoutReviewer(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"go test ./manual_scratch/day15_contains_duplicate"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./manual_scratch/day15_contains_duplicate")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("trusted verification evidence accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.RecordAcceptedValidation("ready_for_done", evidence); err != nil {
		t.Fatal(err)
	}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	ctrl.AgentRunner = &AgentRunner{Provider: fake, Model: "fake/model"}
	fake.ValidatorResponses = []string{
		`{"action_kind":"review_output","transition_signal":"none","confidence":0.97,"reason":"review requested without finishing"}`,
	}
	beforeValidatorCalls := validatorCalls(fake.SnapshotCalls())
	beforeChatCalls := chatCalls(fake.SnapshotCalls())
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь критерии по результатам проверки, но пока не завершай задачу; дай review."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("accepted validation review must not transition to done: %+v", res.Transition)
	}
	if !strings.Contains(res.Answer, "ready for done") {
		t.Fatalf("expected persisted ready-for-done review answer, got %q", res.Answer)
	}
	if validatorCalls(fake.SnapshotCalls()) != beforeValidatorCalls+1 || chatCalls(fake.SnapshotCalls()) != beforeChatCalls {
		t.Fatalf("accepted validation review should not run reviewer chat calls: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerValidationReviewRunsReviewerAgentWhenConfigured(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetPlanningOutput("build it", []string{"tests pass"}, []string{"go test ./manual_scratch/day14_stock_profit"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, current, "s1", "go test ./manual_scratch/day14_stock_profit")
	if _, err := ctrl.Tasks.RecordAcceptedExecution("trusted verification evidence accepted", evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	ctrl.AgentRunner = &AgentRunner{Provider: fake, Model: "fake/model"}
	fake.ChatResponse = `{"stage":"validation","findings":[],"passed_checks":["trusted evidence available"],"missing_evidence":[],"residual_risks":[],"verdict":"ready_for_done"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Проверь критерии по evidence, но пока не завершай задачу; дай review.", TrustedEvidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil {
		t.Fatalf("review-only request must not transition to done: %+v", res.Transition)
	}
	if chatCalls(fake.SnapshotCalls()) != 1 {
		t.Fatalf("expected one reviewer agent call, got %+v", fake.SnapshotCalls())
	}
	events, err := ctrl.AuditStore.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	foundReviewer := false
	for _, event := range events {
		if event.AgentRole == string(AgentRoleReviewer) && event.Decision == "agent_accepted" {
			foundReviewer = true
			break
		}
	}
	if !foundReviewer {
		t.Fatalf("missing accepted reviewer audit event: %+v", events)
	}
}

func TestProcessControllerAutoMovesExecutionPlanningIntent(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"build it","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["first step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй модуль памяти"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || !res.Transition.Moved || res.Transition.From != app.StageExecution || res.Transition.To != app.StagePlanning {
		t.Fatalf("expected automatic execution->planning transition: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StagePlanning || current.PendingPlanning == nil {
		t.Fatalf("planning intent did not leave task in planning with pending proposal: %+v", current)
	}
}

func TestProcessControllerAutoStartsPlanningIntent(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	fake.ChatResponse = `{"stage":"planning","summary":"build it","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["first step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй модуль памяти"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || !res.Transition.Moved || res.Transition.From != "" || res.Transition.To != app.StagePlanning {
		t.Fatalf("expected automatic task start into planning: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StagePlanning || current.PendingPlanning == nil {
		t.Fatalf("planning intent did not start planning task with pending proposal: %+v", current)
	}
}

func TestProcessControllerAutoStartPreservesAuthoritativePlanRoute(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	fake.ChatResponse = `{"stage":"planning","summary":"map the code","assumptions":[],"acceptance_criteria":["map saved"],"plan":["search usages"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	route := TurnRoute{
		Workflow:         TurnWorkflowTask,
		ActionKind:       ActionPlanTask,
		TransitionSignal: "none",
		KnowledgeStatus:  KnowledgeNeedsTool,
	}
	res, err := ctrl.RunExchange(WithTurnRoute(context.Background(), route), ExchangeInput{
		SessionID: "authoritative_plan_autostart",
		Input:     "Find usages and create a map.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || !res.Transition.Moved || res.Transition.To != app.StagePlanning {
		t.Fatalf("expected planning task auto-start: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.PendingPlanning == nil || current.PendingPlanning.Summary != "map the code" {
		t.Fatalf("authoritative plan route was lost after auto-start: %+v", current)
	}
}

func TestProcessControllerPlanningContinueWithoutPendingReplans(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"planning","summary":"continued planning","assumptions":[],"acceptance_criteria":["tests pass"],"plan":["first step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "Продолжай задачу. Не повторяй исходные требования, просто используй сохраненный контекст."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition != nil && res.Transition.Moved {
		t.Fatalf("continue without pending planning should not force transition: %+v", res.Transition)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Stage != app.StagePlanning || current.PendingPlanning == nil {
		t.Fatalf("continue should save pending planning proposal: %+v", current)
	}
}

func TestShouldRetryFixableSemanticPlanningErrors(t *testing.T) {
	for _, errText := range []string{
		"open questions block readiness",
		"ask_clarification requires open questions and needs_user_input readiness",
		"execution deliverable is required without trusted evidence",
		"llm_validator:missing_user_input: user already provided clear input",
		"llm_validator:read_only_violation: future guidance was misread as mutation",
		"llm_validator:false_read_only_claim: future confirmation was misread as mutation",
		"llm_validator:memory_claim: read-only answer claimed memory was already saved",
		"llm_validator:missing_trusted_evidence: assistant claimed a file was created without trusted evidence",
		"llm_validator:missing_implementation: assistant omitted execution detail",
		"llm_validator:no_trusted_evidence_claim: assistant claimed completed step without trusted evidence",
		"llm_validator:no_side_effects_claim: assistant implied progress without trusted evidence",
		"llm_validator:unauthorized_mutation: assistant claimed a file changed without trusted evidence",
		"llm_validator:unsupported_mutation: assistant claimed changed artifacts without trusted evidence",
		"llm_validator:unsupported_execution_claim: assistant claimed execution without trusted evidence",
	} {
		if !shouldRetryValidatorErrors([]string{errText}) {
			t.Fatalf("expected retry for %q", errText)
		}
	}
}

func TestGuardUnsignaledSemanticTransitionBlocksPlanningTransition(t *testing.T) {
	action, signal := guardUnsignaledSemanticTransition(app.StagePlanning, ActionPlanTask, ActionProposeTransition, "none")
	if action != ActionPlanTask || signal != "none" {
		t.Fatalf("unexpected semantic transition preservation action=%s signal=%s", action, signal)
	}
	action, signal = guardUnsignaledSemanticTransition(app.StagePlanning, ActionAnswerQuestion, ActionProposeTransition, "approve_planning")
	if action != ActionProposeTransition || signal != "approve_planning" {
		t.Fatalf("approve_planning signal should still allow transition action=%s signal=%s", action, signal)
	}
}

func TestConstrainSemanticActionMapsExecutionReviewIntent(t *testing.T) {
	got := constrainSemanticActionToContext(app.StagePlanning, ActionAnswerQuestion, ActionPlanTask)
	if got != ActionAnswerQuestion {
		t.Fatalf("ordinary planning-stage question must not be upgraded to plan_task, got %s", got)
	}
	got = constrainSemanticActionToContext(app.StageExecution, ActionExecutePlanStep, ActionReviewOutput)
	if got != ActionSummarizeExecution {
		t.Fatalf("want summarize_execution, got %s", got)
	}
	got = constrainSemanticActionToContext(app.StageExecution, ActionSummarizeExecution, ActionExecutePlanStep)
	if got != ActionSummarizeExecution {
		t.Fatalf("ready-for-validation intent must not be downgraded, got %s", got)
	}
	got = constrainSemanticActionToContext(app.StageExecution, ActionSummarizeExecution, ActionAnswerQuestion)
	if got != ActionSummarizeExecution {
		t.Fatalf("ready-for-validation intent must not be downgraded to answer_question, got %s", got)
	}
	got = constrainSemanticActionToContext(app.StagePlanning, ActionPlanTask, ActionReviewOutput)
	if got != ActionPlanTask {
		t.Fatalf("want deterministic planning action, got %s", got)
	}
}

func TestGuardUnsignaledSemanticTransitionDoesNotInventExecutionSignal(t *testing.T) {
	action, signal := guardUnsignaledSemanticTransition(app.StageExecution, ActionExecutePlanStep, ActionSummarizeExecution, "none")
	if action != ActionSummarizeExecution || signal != "none" {
		t.Fatalf("must not invent ready_for_validation, got action=%s signal=%s", action, signal)
	}
}

func TestAutoExecutionLimitFollowsPlanLength(t *testing.T) {
	ctrl := &ProcessController{}
	transition := &TransitionResult{State: app.TaskState{Plan: make([]string, 12)}}
	if got := ctrl.autoExecutionLimit(transition); got != 12 {
		t.Fatalf("want plan-length limit 12, got %d", got)
	}
	transition.State.Plan = make([]string, 25)
	if got := ctrl.autoExecutionLimit(transition); got != 20 {
		t.Fatalf("want cap 20, got %d", got)
	}
	if got := ctrl.autoExecutionLimit(&TransitionResult{}); got != 10 {
		t.Fatalf("want default 10, got %d", got)
	}
}

func TestProcessControllerExecutionProgressUpdatesCurrentStep(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"execution","summary":"worked","deliverable":"\u0060\u0060\u0060go\npackage main\n\u0060\u0060\u0060","current_step":"first","completed_steps":["first"],"next_step":"second","changed_artifacts":[],"verification":[],"blockers":[],"next_signal":"continue_execution"}`
	if _, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "реализуй", ActionKind: ActionExecutePlanStep}); err != nil {
		t.Fatal(err)
	}
	current, _ := ctrl.Tasks.Current()
	if current.CurrentStep != "second" || len(current.CompletedSteps) != 1 || current.CompletedSteps[0] != "first" {
		t.Fatalf("execution progress not persisted: %+v", current)
	}
}

func TestProcessControllerStagingDoesNotAcceptOrAdvanceExecution(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	toolName := "project_workspace_deadbeef__stage_file_change"
	ctrl.ToolRunner = &fakeToolRunner{
		tools: []providers.ToolDefinition{{Type: "function", Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: toolName}}},
		errFn: func(call app.ChatToolCall) (string, bool) {
			return `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/map.md","workspace_written":false}}`, call.Function.Name == toolName
		},
	}
	fake.ChatResponses = []string{"", `{"stage":"execution","summary":"PatchSet staged","deliverable":"","current_step":"first step","completed_steps":[],"next_step":"first step","changed_artifacts":["docs/map.md"],"verification":["pending user Apply"],"blockers":[],"next_signal":"continue_execution"}`}
	fake.ChatToolCalls = [][]app.ChatToolCall{{{ID: "call_stage", Type: "function", Function: app.ChatToolCallFunction{Name: toolName, Arguments: `{"path":"docs/map.md","content":"map\n","if_sha256":"absent"}`}}}, nil}
	fake.AllowEmptyChatResponses = true
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "session_stage", Input: "create project map", ActionKind: ActionExecutePlanStep})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.StagedChanges) != 1 || res.StagedChanges[0].Path != "docs/map.md" {
		t.Fatalf("staged change missing: %#v", res.StagedChanges)
	}
	state, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastAcceptedExecutionID != "" || state.CurrentStep != "first step" || len(state.CompletedSteps) != 0 {
		t.Fatalf("staging advanced execution before Apply: %+v", state)
	}
}

func TestProcessControllerHistoricalPatchEvidenceDoesNotBlockNextStage(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	task, _ := ctrl.Tasks.Current()
	token, _, err := NewTrustedEvidenceStore(dir).IssueWorkspacePatch(task.ID, "session_old", "patch_old", "diff-old", []string{"README.md"})
	if err != nil {
		t.Fatal(err)
	}
	toolName := "project_workspace_deadbeef__stage_file_change"
	ctrl.ToolRunner = &fakeToolRunner{
		tools: []providers.ToolDefinition{{Type: "function", Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: toolName}}},
		errFn: func(call app.ChatToolCall) (string, bool) {
			return `{"tool":"stage_file_change","isError":false,"parsed":{"staged":true,"path":"docs/next.md","workspace_written":false}}`, call.Function.Name == toolName
		},
	}
	fake.ChatResponses = []string{"", `{"stage":"execution","summary":"next PatchSet staged","deliverable":"","current_step":"first step","completed_steps":[],"next_step":"first step","changed_artifacts":["docs/next.md"],"verification":["pending user Apply"],"blockers":[],"next_signal":"continue_execution"}`}
	fake.ChatToolCalls = [][]app.ChatToolCall{{{ID: "call_next", Type: "function", Function: app.ChatToolCallFunction{Name: toolName, Arguments: `{"path":"docs/next.md","content":"next\n","if_sha256":"absent"}`}}}, nil}
	fake.AllowEmptyChatResponses = true
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "session_new", Input: "continue next file step", ActionKind: ActionExecutePlanStep, TrustedEvidence: []string{token}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.StagedChanges) != 1 || res.StagedChanges[0].Path != "docs/next.md" {
		t.Fatalf("new staged patch missing: %#v", res.StagedChanges)
	}
}

func TestProcessControllerHistoricalPatchEvidenceAllowsReadOnlyNextStep(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	task, _ := ctrl.Tasks.Current()
	token, _, err := NewTrustedEvidenceStore(dir).IssueWorkspacePatch(task.ID, "session_old", "patch_old", "diff-old", []string{"README.md"})
	if err != nil {
		t.Fatal(err)
	}
	ctrl.ToolRunner = &fakeToolRunner{tools: []providers.ToolDefinition{{Type: "function", Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"}}}}
	fake.ChatResponse = `{"stage":"execution","summary":"analysis complete","deliverable":"","current_step":"first step","completed_steps":[],"next_step":"second step","changed_artifacts":[],"verification":["workspace evidence retained"],"blockers":[],"next_signal":"continue_execution"}`
	if _, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "session_new", Input: "analyze the next step", ActionKind: ActionExecutePlanStep, TrustedEvidence: []string{token}}); err != nil {
		t.Fatal(err)
	}
}

func TestProcessControllerPendingPatchSetBlocksTaskContinuation(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	if _, err := ctrl.Tasks.SetPendingPatchSet("patch_pending"); err != nil {
		t.Fatal(err)
	}

	_, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:  "session_pending",
		Input:      "continue and move to validation",
		ActionKind: ActionSummarizeExecution,
	})
	if err == nil || app.AsError(err).Code != "pending_patchset_resolution_required" {
		t.Fatalf("pending patchset did not block task continuation: %v", err)
	}
	if len(fake.Calls) != 0 {
		t.Fatalf("provider called while patchset was pending: %d calls", len(fake.Calls))
	}
	state, stateErr := ctrl.Tasks.Current()
	if stateErr != nil {
		t.Fatal(stateErr)
	}
	if state.Stage != app.StageExecution || state.PendingPatchSetID != "patch_pending" || state.LastAcceptedExecutionID != "" {
		t.Fatalf("pending task mutated: %+v", state)
	}

	fake.ChatResponse = "detached answer"
	res, err := ctrl.RunExchange(ctx, ExchangeInput{
		SessionID:         "session_detached",
		Input:             "answer without touching the task",
		ActionKind:        ActionAnswerQuestion,
		IgnoreCurrentTask: true,
	})
	if err != nil || res.Answer != "detached answer" {
		t.Fatalf("detached read-only chat was blocked: result=%+v err=%v", res, err)
	}
	state, stateErr = ctrl.Tasks.Current()
	if stateErr != nil {
		t.Fatal(stateErr)
	}
	if state.Stage != app.StageExecution || state.PendingPatchSetID != "patch_pending" {
		t.Fatalf("detached chat mutated pending task: %+v", state)
	}
}

func TestProcessControllerRejectsTextDeliverableWhenWorkspaceStageIsAvailable(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	ctrl.ToolRunner = &fakeToolRunner{tools: []providers.ToolDefinition{{Type: "function", Trust: providers.ToolTrustWorkspaceStage, Function: providers.ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"}}}}
	fake.ChatResponse = `{"stage":"execution","summary":"prepared in chat","deliverable":"\u0060\u0060\u0060go\npackage demo\n\u0060\u0060\u0060","current_step":"first step","completed_steps":["first step"],"next_step":"verify","changed_artifacts":["demo.go"],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "session_text_only", Input: "implement file", ActionKind: ActionExecutePlanStep})
	if err == nil || app.AsError(err).Code != "validation_failed" {
		t.Fatalf("text-only workspace mutation accepted: %v", err)
	}
	state, _ := ctrl.Tasks.Current()
	if state.LastAcceptedExecutionID != "" || len(state.CompletedSteps) != 0 {
		t.Fatalf("rejected text mutation advanced task: %+v", state)
	}
}

func TestProcessControllerUsesDurableWorkspaceEvidenceAndExactPaths(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	if _, err := ctrl.Tasks.Start("workspace task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	task, _ := ctrl.Tasks.Current()
	token, _, err := NewTrustedEvidenceStore(dir).IssueWorkspacePatch(task.ID, "session_old", "patch_test", "diff-sha", []string{"README.md", "docs/map.md"})
	if err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"execution","summary":"workspace patch applied","deliverable":"","current_step":"first step","completed_steps":["first step"],"next_step":"validation","changed_artifacts":["docs/map.md","README.md"],"verification":["workspace patch applied"],"blockers":[],"next_signal":"ready_for_validation"}`
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "session_new", Input: "continue after Apply", ActionKind: ActionExecutePlanStep, TrustedEvidence: []string{token}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transition == nil || res.Transition.To != app.StageValidation {
		t.Fatalf("durable Apply evidence did not transition: %+v", res.Transition)
	}
}

func TestProcessControllerRejectsUnverifiedExecutionProgressClaims(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Tasks.SetStep("first"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = `{"stage":"execution","summary":"worked","deliverable":"\u0060\u0060\u0060go\npackage main\n\u0060\u0060\u0060","current_step":"updated file internal/foo.go","completed_steps":["tests passed"],"next_step":"second","changed_artifacts":[],"verification":[],"blockers":[],"next_signal":"continue_execution"}`
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "progress_claims", Input: "реализуй", ActionKind: ActionExecutePlanStep})
	if err == nil || app.AsError(err).Code != "validation_failed" {
		t.Fatalf("want validation_failed, got %v", err)
	}
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.CurrentStep != "first" || len(current.CompletedSteps) != 0 {
		t.Fatalf("execution progress claim mutated state: %+v", current)
	}
	records, err := ctrl.Memory.List(ctx, app.LayerShort, "progress_claims", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("rejected progress claim should not save short memory: %+v", records)
	}
}

func TestProcessControllerDoneBenignInputIsReadOnlyAnswer(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("done task"); err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToValidatedDone(t, ctrl)
	fake.ChatResponse = "you are welcome"
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "thanks"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "you are welcome" {
		t.Fatalf("bad done answer: %+v", res)
	}
}

func TestProcessControllerAnswerQuestionAllowsPlainInfo(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = "plain informational answer"
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "plain informational answer" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
}

func TestProcessControllerAnswerQuestionRejectsSideEffectClaims(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = "I edited files and all tests passed"
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "answer_side_effect", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err == nil || app.AsError(err).Code != "validation_failed" {
		t.Fatalf("want validation_failed, got %v", err)
	}
	records, _ := ctrl.Memory.List(ctx, app.LayerShort, "answer_side_effect", "")
	if len(records) != 0 {
		t.Fatalf("rejected answer should not save short memory: %+v", records)
	}
}

func TestProcessControllerUsesMemoryModelForClassifier(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	ctrl.MemoryModel = "memory/model"
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = "plain informational answer"
	if _, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "hello", ActionKind: ActionAnswerQuestion}); err != nil {
		t.Fatal(err)
	}
	for _, call := range fake.SnapshotCalls() {
		if call.Purpose == providers.PurposeClassifier && call.Model == "memory/model" {
			return
		}
	}
	t.Fatalf("classifier did not use memory model: %+v", fake.SnapshotCalls())
}

func TestProcessControllerRejectsEmptyAssistantOutputBeforeMemory(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = "   "
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "empty", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err == nil || app.AsError(err).Code != "empty_output" {
		t.Fatalf("want empty_output, got %v", err)
	}
	records, _ := ctrl.Memory.List(ctx, app.LayerShort, "empty", "")
	if len(records) != 0 {
		t.Fatalf("empty output should not save partial exchange: %+v", records)
	}
}

func TestProcessControllerPromptImproverFailureFallsBackToOriginal(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	ctrl.PromptImprover = &PromptImprover{Provider: fake, Model: "fake/model"}
	fake.ValidatorResponses = []string{"not-json"}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "prompt_improver_fallback", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err != nil {
		t.Fatalf("prompt improver failure should not block exchange: %v", err)
	}
	if res == nil || !strings.Contains(res.Answer, "fake assistant response") {
		t.Fatalf("main answer missing after prompt improver fallback: %+v", res)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "prompt improvement skipped") {
		t.Fatalf("missing prompt improvement warning: %+v", res.Warnings)
	}
}

func TestProcessControllerReadyWithTrustedEvidenceTransitionsBeforeProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, dir := newTestController(t)
	task, err := ctrl.Tasks.Start("verify task")
	if err != nil {
		t.Fatal(err)
	}
	moveCurrentTaskToExecutionWithApprovedPlan(t, ctrl)
	current, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	evidence := issueTestEvidence(t, dir, task, "ready_with_evidence", "go test ./manual_scratch/day14_stock_profit")
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "ready_with_evidence", Input: "Готово к проверке: проверь результат.", TrustedEvidence: evidence})
	if err != nil {
		t.Fatalf("ready with trusted evidence should transition before provider: %v", err)
	}
	if res.Transition == nil || res.Transition.From != current.Stage || res.Transition.To != app.StageValidation {
		t.Fatalf("expected execution->validation transition, got %+v", res.Transition)
	}
	if chatCalls(fake.SnapshotCalls()) != 0 {
		t.Fatalf("provider should not be called for app-owned ready transition: %+v", fake.SnapshotCalls())
	}
}

func TestProcessControllerRequiresClassifierAndProposalStore(t *testing.T) {
	ctx := context.Background()
	ctrl, _, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	ctrl.Classifier = nil
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err == nil || app.AsError(err).Code != "missing_classifier" {
		t.Fatalf("want missing_classifier, got %v", err)
	}
	ctrl, _, _ = newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	ctrl.Proposals = nil
	_, err = ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s2", Input: "hello", ActionKind: ActionAnswerQuestion})
	if err == nil || app.AsError(err).Code != "missing_proposal_store" {
		t.Fatalf("want missing_proposal_store, got %v", err)
	}
}

func TestProcessControllerMissingCoreDependenciesReturnErrors(t *testing.T) {
	ctx := context.Background()
	_, err := (*ProcessController)(nil).RunExchange(ctx, ExchangeInput{Input: "hello"})
	if err == nil || app.AsError(err).Code != "missing_process_controller" {
		t.Fatalf("want missing_process_controller, got %v", err)
	}
	ctrl := &ProcessController{}
	_, err = ctrl.RunExchange(ctx, ExchangeInput{Input: "hello"})
	if err == nil || app.AsError(err).Code != "missing_task_manager" {
		t.Fatalf("want missing_task_manager, got %v", err)
	}
	ctrl, _, _ = newTestController(t)
	ctrl.Profiles = nil
	_, err = ctrl.RunExchange(ctx, ExchangeInput{Input: "hello"})
	if err == nil || app.AsError(err).Code != "missing_profile_manager" {
		t.Fatalf("want missing_profile_manager, got %v", err)
	}
	ctrl, _, _ = newTestController(t)
	ctrl.Builder = nil
	_, err = ctrl.RunExchange(ctx, ExchangeInput{Input: "hello"})
	if err == nil || app.AsError(err).Code != "missing_prompt_builder" {
		t.Fatalf("want missing_prompt_builder, got %v", err)
	}
}

func TestProcessControllerRenderOnlyDoesNotCallProvider(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй MVP", ActionKind: ActionPlanTask, RenderOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.RenderedPrompt == "" {
		t.Fatal("expected rendered prompt")
	}
	if len(fake.Calls) != 0 {
		t.Fatal("provider should not be called in render-only mode")
	}
}

func TestProcessControllerPromptContainsStageRole(t *testing.T) {
	ctx := context.Background()
	ctrl, _, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй MVP", ActionKind: ActionPlanTask, RenderOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.RenderedPrompt, "Current stage: planning") {
		t.Fatalf("missing stage prompt:\n%s", res.RenderedPrompt)
	}
	if !strings.Contains(res.RenderedPrompt, "Role: requirements analyst") {
		t.Fatalf("missing role:\n%s", res.RenderedPrompt)
	}
}
