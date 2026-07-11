package process

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/providers"
)

const taskRouteJSON = `{"workflow":"task","action_kind":"plan_task","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":true,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":320,"temperature":0},"answer":{"reasoning_effort":"medium","max_tokens":1536,"temperature":0.3}},"reason":"repository implementation request"}`
const providerInfoRouteJSON = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":["cw__provider_info"],"classify_memory":false,"knowledge_status":"needs_tool","missing_information":["current selected model and loaded state"],"clarifying_question":"Which provider facts should be checked?","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":"current provider facts require live evidence"}`

func TestTurnRouterReturnsValidatedRoute(t *testing.T) {
	fake := providers.NewFakeProvider()
	fake.RouterResponse = taskRouteJSON
	router := &TurnRouter{Provider: fake, Model: "qwen3.5:9b"}

	route, err := router.Route(context.Background(), TurnRoutingInput{SessionID: "s1", UserInput: "implement feature", Action: ActionPlanTask})
	if err != nil {
		t.Fatal(err)
	}
	if route.Workflow != TurnWorkflowTask || route.ActionKind != ActionPlanTask || !route.ClassifyMemory || route.Inference.Answer.MaxTokens != 1536 {
		t.Fatalf("unexpected route: %+v", route)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 1 || calls[0].Purpose != providers.PurposeRouter || calls[0].TraceAttempt != 1 {
		t.Fatalf("unexpected router calls: %+v", calls)
	}
	if calls[0].ReasoningEffort == nil || *calls[0].ReasoningEffort != "none" || calls[0].MaxTokens == nil || *calls[0].MaxTokens != turnRouterMaxTokens {
		t.Fatalf("router must be bounded and non-thinking: %+v", calls[0])
	}
}

func TestTurnRouterPromptRequiresRAGForWorkspaceEvidence(t *testing.T) {
	prompt := turnRouterSystemPrompt()
	for _, want := range []string{
		"capabilities.rag_available=true means an indexed workspace exists",
		"Set use_rag=true whenever the answer depends on current workspace/repository evidence",
		"A user reference to \"workspace\"",
		"Use internal.reasoning_effort=none for straightforward chat and RAG turns",
		`User: "Согласно workspace, сколько LLM-вызовов ожидается для 2+2?"`,
		`User: "Сколько будет 2+2?"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("router prompt is missing workspace RAG rule %q", want)
		}
	}
}

func TestTurnRouterPromptMakesCurrentProviderToolMandatory(t *testing.T) {
	prompt := turnRouterSystemPrompt()
	for _, want := range []string{"MANDATORY CURRENT-PROVIDER RULE", `tools=["cw__provider_info"]`, "This rule is object-scoped", `"current workspace"`, "Never ask the user to name or confirm the current model", "For needs_tool and needs_rag", "application version VERSION", "Do not invent a specific project fact or answer in rag_query"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("router prompt missing provider evidence rule %q", want)
		}
	}
	if !strings.Contains(prompt, `User: "Какое значение PROJECT_BEACON указано в текущем workspace?"`) {
		t.Fatal("router prompt is missing current-workspace RAG precedence example")
	}
}

func TestTurnRouterAcceptsProviderToolRouteWithoutClarificationFields(t *testing.T) {
	raw := `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":["cw__provider_info"],"classify_memory":false,"knowledge_status":"needs_tool","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":"current provider facts require live evidence"}`
	route, err := decodeTurnRoute(raw, TurnCapabilities{Tools: []TurnToolCapability{ProviderInfoTurnCapability()}})
	if err != nil {
		t.Fatal(err)
	}
	if route.KnowledgeStatus != KnowledgeNeedsTool || len(route.Tools) != 1 || route.Tools[0] != ProviderInfoToolName {
		t.Fatalf("unexpected provider route: %+v", route)
	}
}

func TestTurnRouterReceivesProviderToolMetadataWithoutRuntimeFacts(t *testing.T) {
	fake := providers.NewFakeProvider()
	fake.RouterResponse = providerInfoRouteJSON
	router := &TurnRouter{Provider: fake, Model: "qwen3.5:9b"}

	if _, err := router.Route(context.Background(), TurnRoutingInput{
		SessionID: "runtime", UserInput: "Как проверить текущую модель?",
		Capabilities: TurnCapabilities{Tools: []TurnToolCapability{ProviderInfoTurnCapability()}},
	}); err != nil {
		t.Fatal(err)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 1 || len(calls[0].Messages) != 2 {
		t.Fatalf("unexpected router calls: %+v", calls)
	}
	payload := calls[0].Messages[1].Content
	for _, want := range []string{`"name":"cw__provider_info"`, `"permission":"read"`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("router payload missing %q: %s", want, payload)
		}
	}
	for _, forbidden := range []string{"qwen3.5:9b", "127.0.0.1:11434", `"provider":"ollama"`, "api_key", "authorization"} {
		if strings.Contains(strings.ToLower(payload), strings.ToLower(forbidden)) {
			t.Fatalf("router payload leaked runtime detail %q: %s", forbidden, payload)
		}
	}
}

func TestTurnRouterRejectsRemovedNeedsRuntimeStatus(t *testing.T) {
	raw := `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"needs_runtime","missing_information":["active endpoint"],"clarifying_question":"Which endpoint is active?","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":"runtime needed"}`
	if _, err := decodeTurnRoute(raw, TurnCapabilities{}); err == nil || !strings.Contains(err.Error(), "knowledge_status is invalid") {
		t.Fatalf("removed needs_runtime status must be rejected, got %v", err)
	}
}

func TestTurnRouterRejectsUnknownFieldsAndTools(t *testing.T) {
	capabilities := TurnCapabilities{Tools: []TurnToolCapability{{Name: "github__search"}}}
	cases := []string{
		`{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":1024,"temperature":0.2}},"reason":"ok","mode":"fast"}`,
		`{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":["github__missing"],"classify_memory":false,"knowledge_status":"needs_tool","missing_information":["repository search results"],"clarifying_question":"Which repository should I search?","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":1024,"temperature":0.2}},"reason":"bad tool"}`,
	}
	for _, raw := range cases {
		if _, err := decodeTurnRoute(raw, capabilities); err == nil || !strings.Contains(err.Error(), "invalid_turn_route") {
			t.Fatalf("expected invalid_turn_route for %s, got %v", raw, err)
		}
	}
}

func TestTurnRouterClampsInferenceAndHardDisablesRAG(t *testing.T) {
	raw := `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":true,"rag_query":"workspace query","tools":[],"classify_memory":false,"knowledge_status":"needs_rag","missing_information":["workspace evidence"],"clarifying_question":"Which workspace fact should I use?","inference":{"internal":{"reasoning_effort":"high","max_tokens":64,"temperature":-1},"answer":{"reasoning_effort":"low","max_tokens":128,"temperature":9}},"reason":"normalization"}`
	route, err := decodeTurnRoute(raw, TurnCapabilities{RAGAvailable: false})
	if err != nil {
		t.Fatal(err)
	}
	if route.UseRAG || route.RAGQuery != "" || route.KnowledgeStatus != KnowledgeNeedsUser || route.ActionKind != ActionAskClarification || len(route.Adjustments) != 3 {
		t.Fatalf("RAG hard disable not applied: %+v", route)
	}
	if route.Inference.Internal.ReasoningEffort != "none" || route.Inference.Internal.MaxTokens != 256 || route.Inference.Answer.MaxTokens != 512 || route.Inference.Answer.Temperature != 0.2 {
		t.Fatalf("inference not clamped: %+v", route.Inference)
	}
}

func TestTurnRouterTruncatesLongReason(t *testing.T) {
	raw := fmt.Sprintf(`{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":%q}`, strings.Repeat("x", 700))
	route, err := decodeTurnRoute(raw, TurnCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(route.Reason)) != 500 || !strings.Contains(strings.Join(route.Adjustments, ","), "reason_truncated") {
		t.Fatalf("long reason was not normalized: reason=%d adjustments=%v", len([]rune(route.Reason)), route.Adjustments)
	}
}

func TestSimpleChatUsesOnlyRouterAndPrimaryAnswer(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.ChatResponse = "4"

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "simple", Input: "2+2?"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "4" {
		t.Fatalf("unexpected answer: %q", result.Answer)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 2 || calls[0].Purpose != providers.PurposeRouter || calls[1].Purpose != providers.PurposeChat {
		t.Fatalf("simple chat must be router + answer only: %+v", calls)
	}
	if result.Proposal == nil || len(result.Proposal.Records) != 0 {
		t.Fatalf("memory classifier must be skipped: %+v", result.Proposal)
	}
}

func TestTurnRouterRetriesOnceThenFallsBackToMinimalChat(t *testing.T) {
	ctrl, fake, dir := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.RouterResponses = []string{`{"bad":1}`, `{"still":"bad"}`}
	fake.ChatResponse = "fallback answer"

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "fallback", Input: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "fallback answer" || !strings.Contains(strings.Join(result.Warnings, "\n"), "turn routing fallback") {
		t.Fatalf("fallback not applied: %+v", result)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 3 || calls[0].Purpose != providers.PurposeRouter || calls[1].Purpose != providers.PurposeRouter || calls[2].Purpose != providers.PurposeChat {
		t.Fatalf("want two router attempts then chat: %+v", calls)
	}
	if calls[0].TraceAttempt != 1 || calls[1].TraceAttempt != 2 {
		t.Fatalf("router attempts not traced: %+v", calls)
	}
	events, err := NewAuditStore(dir).Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if auditDecisionCount(events, "turn_route_fallback") != 1 {
		t.Fatalf("missing route fallback audit: %+v", events)
	}
}

func TestPreparedTurnPlansOnceAndAppliesInferencePolicy(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.RouterResponse = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"low","max_tokens":448,"temperature":0.1},"answer":{"reasoning_effort":"medium","max_tokens":1536,"temperature":0.3}},"reason":"prepared route"}`
	input := ExchangeInput{SessionID: "prepared", Input: "hello"}

	ctx, route, warnings, err := ctrl.PrepareTurn(context.Background(), input, TurnCapabilities{})
	if err != nil || len(warnings) != 0 || route.Workflow != TurnWorkflowChat {
		t.Fatalf("prepare failed: route=%+v warnings=%v err=%v", route, warnings, err)
	}
	if _, err := ctrl.RunExchange(ctx, input); err != nil {
		t.Fatal(err)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 2 || calls[0].Purpose != providers.PurposeRouter || calls[1].Purpose != providers.PurposeChat {
		t.Fatalf("prepared route must run once: %+v", calls)
	}
	if calls[1].ReasoningEffort == nil || *calls[1].ReasoningEffort != "medium" || calls[1].MaxTokens == nil || *calls[1].MaxTokens != 1536 {
		t.Fatalf("answer policy missing: %+v", calls[1])
	}
}

func TestChatRouteDoesNotMutateActiveTask(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	before, err := ctrl.Tasks.Start("existing coding task")
	if err != nil {
		t.Fatal(err)
	}
	fake.ChatResponse = "4"

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "detached", Input: "2+2?"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "4" {
		t.Fatalf("unexpected answer: %q", result.Answer)
	}
	after, err := ctrl.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != before.ID || after.Stage != before.Stage || after.LastSessionID != before.LastSessionID {
		t.Fatalf("chat route mutated active task: before=%+v after=%+v", before, after)
	}
}

func TestChatRouteOverridesDeterministicPlanningHeuristic(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.ChatResponse = "conceptual answer"

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "authoritative", Input: "implement feature? explain only"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "conceptual answer" {
		t.Fatalf("unexpected answer: %q", result.Answer)
	}
	if _, err := ctrl.Tasks.Current(); err == nil || !strings.Contains(err.Error(), "missing_current_task") {
		t.Fatalf("chat route unexpectedly created a task: %v", err)
	}
}

func TestDetachedChatRouteCanAskClarificationWithoutTask(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.RouterResponse = `{"workflow":"chat","action_kind":"ask_clarification","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"needs_user","missing_information":["result format"],"clarifying_question":"Какой формат результата вам нужен?","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":"one detail is required"}`

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "clarify_chat", Input: "Помоги с результатом"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "Какой формат результата вам нужен?" {
		t.Fatalf("unexpected clarification: %q", result.Answer)
	}
	if calls := fake.SnapshotCalls(); len(calls) != 1 || calls[0].Purpose != providers.PurposeRouter {
		t.Fatalf("clarification must use router only: %+v", calls)
	}
}

func TestClarificationDisablesMemoryClassification(t *testing.T) {
	raw := `{"workflow":"chat","action_kind":"ask_clarification","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":true,"knowledge_status":"needs_user","missing_information":["target action"],"clarifying_question":"Какое действие выполнить?","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"none","max_tokens":512,"temperature":0}},"reason":"target is ambiguous"}`
	route, err := decodeTurnRoute(raw, TurnCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if route.ClassifyMemory || !strings.Contains(strings.Join(route.Adjustments, ","), "chat_memory_disabled") {
		t.Fatalf("clarification memory must be disabled: %+v", route)
	}
}

func TestChatRouteAlwaysDisablesMemoryClassification(t *testing.T) {
	raw := `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":true,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"none","max_tokens":512,"temperature":0}},"reason":"general explanation"}`
	route, err := decodeTurnRoute(raw, TurnCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if route.ClassifyMemory || !strings.Contains(strings.Join(route.Adjustments, ","), "chat_memory_disabled") {
		t.Fatalf("chat memory must be disabled: %+v", route)
	}
}

func TestChatRouteMemoryNormalizationSkipsClassifierCall(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.RouterResponse = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":true,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"none","max_tokens":512,"temperature":0}},"reason":"general explanation"}`
	fake.ChatResponse = "Краткий ответ."

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{SessionID: "chat_memory_normalized", Input: "Объясни общий принцип."})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "Краткий ответ." {
		t.Fatalf("unexpected answer: %q", result.Answer)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 2 || calls[0].Purpose != providers.PurposeRouter || calls[1].Purpose != providers.PurposeChat {
		t.Fatalf("chat must be router + answer without classifier: %+v", calls)
	}
}

func TestRAGChatRouteRunsGroundingWithoutGeneralSemanticValidation(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	ctrl.SemanticValidator = NewSemanticValidator(fake, "fake/model")
	fake.RouterResponse = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":true,"rag_query":"RAG citation behavior","tools":[],"classify_memory":false,"knowledge_status":"needs_rag","missing_information":["workspace RAG citation behavior"],"clarifying_question":"Which workspace documentation should define citation behavior?","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":1024,"temperature":0.2}},"reason":"workspace evidence required"}`
	fake.ChatResponse = `{"answer":"RAG cites workspace evidence.","used_chunk_ids":["chunk-1"]}`
	fake.ValidatorResponse = `{"verdict":"pass","findings":[]}`

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{
		SessionID: "rag_route", Input: "How does RAG cite evidence?",
		TurnCapabilities: TurnCapabilities{RAGAvailable: true, RAGRewriteEnabled: true},
		RAGContext: app.RAGContext{Mode: "semantic", Chunks: []app.RAGChunk{{
			Source: "workspace", Path: "docs/rag.md", Section: "RAG", ChunkID: "chunk-1",
			Text: "RAG cites workspace evidence.", Score: 0.91,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Answer, "## Источники") {
		t.Fatalf("missing grounded answer: %q", result.Answer)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 3 || calls[0].Purpose != providers.PurposeRouter || calls[1].Purpose != providers.PurposeChat || calls[2].Purpose != providers.PurposeValidator {
		t.Fatalf("RAG chat must be router + answer + grounding: %+v", calls)
	}
	if !calls[1].JSONMode {
		t.Fatalf("RAG answer must use strict JSON mode: %+v", calls[1])
	}
}

func TestRAGRouteWithoutEvidenceAsksClarificationWithoutAnswerCall(t *testing.T) {
	ctrl, fake, _ := newTestController(t)
	ctrl.TurnRouter = &TurnRouter{Provider: fake, Model: "fake/model"}
	fake.RouterResponse = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":true,"rag_query":"missing workspace fact","tools":[],"classify_memory":false,"knowledge_status":"needs_rag","missing_information":["workspace evidence"],"clarifying_question":"Какой файл или раздел нужно проверить?","inference":{"internal":{"reasoning_effort":"none","max_tokens":512,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":1024,"temperature":0.2}},"reason":"workspace evidence required"}`

	result, err := ctrl.RunExchange(context.Background(), ExchangeInput{
		SessionID: "rag_missing", Input: "Что там сказано?",
		TurnCapabilities: TurnCapabilities{RAGAvailable: true},
		RAGContext:       app.RAGContext{Mode: "semantic"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "Какой файл или раздел нужно проверить?" {
		t.Fatalf("unexpected clarification: %q", result.Answer)
	}
	if calls := fake.SnapshotCalls(); len(calls) != 1 || calls[0].Purpose != providers.PurposeRouter {
		t.Fatalf("missing RAG evidence must stop before answer call: %+v", calls)
	}
}
