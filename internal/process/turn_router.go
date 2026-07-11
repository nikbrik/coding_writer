package process

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/providers"
)

const (
	turnRouterMaxTokens = 1024
	turnRouterAttempts  = 2
)

type TurnWorkflow string

const (
	TurnWorkflowChat TurnWorkflow = "chat"
	TurnWorkflowTask TurnWorkflow = "task"
)

type TurnToolCapability struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Permission  string `json:"permission,omitempty"`
}

type TurnCapabilities struct {
	RAGAvailable      bool                 `json:"rag_available"`
	RAGRewriteEnabled bool                 `json:"rag_rewrite_enabled"`
	Tools             []TurnToolCapability `json:"tools"`
}

type TurnKnowledgeStatus string

const (
	KnowledgeSufficient TurnKnowledgeStatus = "sufficient"
	KnowledgeNeedsRAG   TurnKnowledgeStatus = "needs_rag"
	KnowledgeNeedsTool  TurnKnowledgeStatus = "needs_tool"
	KnowledgeNeedsUser  TurnKnowledgeStatus = "needs_user"
)

type TurnRoutingInput struct {
	SessionID    string
	UserInput    string
	Stage        app.TaskStage
	Action       ActionKind
	Task         *app.TaskState
	Capabilities TurnCapabilities
}

type TurnRoute struct {
	Workflow           TurnWorkflow              `json:"workflow"`
	ActionKind         ActionKind                `json:"action_kind"`
	TransitionSignal   string                    `json:"transition_signal"`
	UseRAG             bool                      `json:"use_rag"`
	RAGQuery           string                    `json:"rag_query"`
	Tools              []string                  `json:"tools"`
	ClassifyMemory     bool                      `json:"classify_memory"`
	KnowledgeStatus    TurnKnowledgeStatus       `json:"knowledge_status"`
	MissingInfo        []string                  `json:"missing_information"`
	ClarifyingQuestion string                    `json:"clarifying_question"`
	Inference          providers.InferencePolicy `json:"inference"`
	Reason             string                    `json:"reason"`
	Fallback           bool                      `json:"-"`
	Adjustments        []string                  `json:"-"`
	Model              string                    `json:"-"`
}

type TurnRouter struct {
	Provider providers.LLMProvider
	Model    string
}

type turnRouteContextKey struct{}

func WithTurnRoute(ctx context.Context, route TurnRoute) context.Context {
	return context.WithValue(ctx, turnRouteContextKey{}, route)
}

func TurnRouteFromContext(ctx context.Context) (TurnRoute, bool) {
	route, ok := ctx.Value(turnRouteContextKey{}).(TurnRoute)
	return route, ok
}

type turnRouteWire struct {
	Workflow           *string            `json:"workflow"`
	ActionKind         *string            `json:"action_kind"`
	TransitionSignal   *string            `json:"transition_signal"`
	UseRAG             *bool              `json:"use_rag"`
	RAGQuery           *string            `json:"rag_query"`
	Tools              *[]string          `json:"tools"`
	ClassifyMemory     *bool              `json:"classify_memory"`
	KnowledgeStatus    *string            `json:"knowledge_status"`
	MissingInfo        *[]string          `json:"missing_information"`
	ClarifyingQuestion *string            `json:"clarifying_question"`
	Inference          *turnInferenceWire `json:"inference"`
	Reason             *string            `json:"reason"`
}

type turnInferenceWire struct {
	Internal inferenceSettingsWire `json:"internal"`
	Answer   inferenceSettingsWire `json:"answer"`
}

type inferenceSettingsWire struct {
	ReasoningEffort *string  `json:"reasoning_effort"`
	MaxTokens       *int     `json:"max_tokens"`
	Temperature     *float64 `json:"temperature"`
}

func (r *TurnRouter) Route(ctx context.Context, input TurnRoutingInput) (TurnRoute, error) {
	if r == nil || r.Provider == nil {
		return TurnRoute{}, app.NewError(app.CategoryInternal, "missing_turn_router", "turn router is required", nil)
	}
	if strings.TrimSpace(r.Model) == "" {
		return TurnRoute{}, app.NewError(app.CategoryProvider, "missing_model", "turn router model is required", nil)
	}
	payload, err := json.Marshal(map[string]any{
		"session_id":    input.SessionID,
		"user_input":    input.UserInput,
		"stage":         input.Stage,
		"deterministic": input.Action,
		"task":          input.Task,
		"capabilities":  input.Capabilities,
	})
	if err != nil {
		return TurnRoute{}, app.NewError(app.CategoryInternal, "turn_route_encode", err.Error(), err)
	}

	messages := []app.ChatMessage{
		{Role: app.RoleSystem, Content: turnRouterSystemPrompt()},
		{Role: app.RoleUser, Content: string(payload)},
	}
	var lastErr error
	for attempt := 1; attempt <= turnRouterAttempts; attempt++ {
		zero := 0.0
		reasoningNone := "none"
		maxTokens := turnRouterMaxTokens
		res, callErr := r.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose:         providers.PurposeRouter,
			Model:           r.Model,
			JSONMode:        true,
			ReasoningEffort: &reasoningNone,
			MaxTokens:       &maxTokens,
			Temperature:     &zero,
			TraceAttempt:    attempt,
			Messages:        messages,
		})
		if callErr == nil {
			route, decodeErr := decodeTurnRoute(res.Message.Content, input.Capabilities)
			if decodeErr == nil {
				route.Model = res.Model
				return route, nil
			}
			lastErr = decodeErr
		} else {
			lastErr = callErr
		}
		if attempt < turnRouterAttempts {
			messages = []app.ChatMessage{
				{Role: app.RoleSystem, Content: turnRouterSystemPrompt()},
				{Role: app.RoleUser, Content: string(payload) + "\n\nCORRECTION:\n" + turnRouterCorrectionPrompt(lastErr)},
			}
		}
	}
	return TurnRoute{}, lastErr
}

func turnRouterCorrectionPrompt(previous error) string {
	return "Previous route was invalid: " + previous.Error() + ". Return exactly one corrected JSON object matching the schema and routing policy. Do not omit fields or select unknown tools. Keep reason under 20 words."
}

func turnRouterSystemPrompt() string {
	return `Route this single turn for a terminal-first coding agent. Do not answer or solve the user request.
Return exactly one JSON object and no markdown:
{"workflow":"chat|task","action_kind":"answer_question|plan_task|ask_clarification|execute_plan_step|summarize_execution|review_output|verify_criteria|summarize_done|propose_transition","transition_signal":"none|approve_planning|reject_planning|ready_for_validation|ready_for_done","use_rag":false,"rag_query":"","tools":["server__tool"],"classify_memory":false,"knowledge_status":"sufficient|needs_rag|needs_tool|needs_user","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none|low|medium|high","max_tokens":256..2048,"temperature":0..1},"answer":{"reasoning_effort":"none|low|medium|high","max_tokens":512..8192,"temperature":0..2}},"reason":"short explanation"}
Use workflow=chat for general questions, arithmetic, explanations, and requests unrelated to coding task state. Use workflow=task only for planning, implementing, reviewing, validating, or continuing repository work.
capabilities.rag_available=true means an indexed workspace exists and can be searched. Never claim that the workspace is empty when this capability is true.
Set use_rag=true whenever the answer depends on current workspace/repository evidence, including questions about its files, symbols, configuration, documentation, implementation, or version. A user reference to "workspace", "repository", "repo", or a workspace file is an explicit request for that evidence. When true, provide a compact non-empty rag_query that preserves concrete names and requested facts. Expand the query with likely exact repository identifiers or conventional filenames when they help retrieval; include both the semantic concept and the identifier instead of replacing one with the other. For example, an application-version question should use a query such as "application version VERSION", while a dependency question may include likely manifest names only when the repository ecosystem is known from the user request. Do not invent a specific project fact or answer in rag_query. Set use_rag=false for self-contained or general-knowledge questions. If capabilities.rag_available=false, use_rag must be false and rag_query empty.
Select only exact tool names present in capabilities.tools and only when the request requires that tool. Most chat turns need no tools.
Use cw__provider_info only when the answer depends on cw's current, selected, configured, available, loaded, reachable, or API-capability facts. Do not select it for general LLM explanations or workspace questions. Provider/model/runtime details are unavailable until this tool is called.
MANDATORY CURRENT-PROVIDER RULE: In a user question about cw's provider, model, provider endpoint, provider API, or loaded/running model process, "current", "selected", "active", "configured", "loaded", or "running" refers to cw's active configuration and is not missing user information. If cw__provider_info is present in capabilities.tools, such a question MUST use workflow=chat, action_kind=answer_question, tools=["cw__provider_info"], knowledge_status=needs_tool, use_rag=false, and classify_memory=false. This rule is object-scoped: "current workspace", "current repository", "current file", and "current task" are repository/task concepts and MUST NOT select cw__provider_info. A workspace/repository question uses RAG or repo tools even when it contains the word "current". Never ask the user to name or confirm the current model. For needs_tool and needs_rag, missing_information may name the evidence to fetch, but clarifying_question should be empty because an automatic evidence source was selected.
For current or time-sensitive facts, select an exact evidence tool when one is available. If no suitable evidence source exists, use needs_user and state what cannot be verified. Do not treat pretrained knowledge as current evidence.
Set knowledge_status=sufficient when the answer can be produced from stable general knowledge or evidence already present in the user request. Then missing_information=[] and clarifying_question="".
Set knowledge_status=needs_rag only with use_rag=true. Set knowledge_status=needs_tool only with a non-empty tools list.
Set knowledge_status=needs_user and action_kind=ask_clarification only when a concrete ambiguity remains after considering RAG and available tools. List the missing facts and provide one concise clarifying_question. Do not use needs_user merely because the request is broad when a bounded useful answer is possible.
For needs_user, missing_information and clarifying_question must be non-empty. For needs_tool and needs_rag they are optional because the controller can fetch evidence or fail closed without user input.
For workflow=chat always set classify_memory=false. Memory classification is reserved for workflow=task and only for stable preferences, decisions, constraints, requirements, or meaningful task context.
For chat use action_kind=answer_question or ask_clarification and transition_signal=none.
Choose the smallest sufficient inference limits. Use internal.reasoning_effort=none for straightforward chat and RAG turns so strict-JSON internal validators have enough output budget. Reserve low/medium/high internal reasoning for genuinely complex task workflows. Prefer no/low answer reasoning for simple turns.
Examples when rag_available=true:
- User: "Согласно workspace, сколько LLM-вызовов ожидается для 2+2?" -> workflow=chat, action_kind=answer_question, use_rag=true, rag_query="expected LLM calls for simple 2+2 question", tools=[], classify_memory=false, inference.internal={"reasoning_effort":"none","max_tokens":512,"temperature":0}.
- User: "Сколько будет 2+2?" -> workflow=chat, action_kind=answer_question, use_rag=false, rag_query="", tools=[], classify_memory=false, knowledge_status=sufficient.
- User: "Какая модель сейчас выбрана и отвечает ли она?" with cw__provider_info available -> workflow=chat, action_kind=answer_question, use_rag=false, tools=["cw__provider_info"], knowledge_status=needs_tool.
- User: "Какое значение PROJECT_BEACON указано в текущем workspace?" with rag_available=true -> workflow=chat, action_kind=answer_question, use_rag=true, tools=[], knowledge_status=needs_rag.
- User: "Как вообще проверить локальную LLM через HTTP API?" -> workflow=chat, action_kind=answer_question, use_rag=false, tools=[], knowledge_status=sufficient.
- User: "Сделай это как раньше" with no resolvable referent -> workflow=chat, action_kind=ask_clarification, use_rag=false, tools=[], knowledge_status=needs_user, missing_information=["what action to repeat"], clarifying_question="Какое именно предыдущее действие нужно повторить?".`
}

func decodeTurnRoute(raw string, capabilities TurnCapabilities) (TurnRoute, error) {
	decoder := json.NewDecoder(bytes.NewBufferString(strings.TrimSpace(raw)))
	decoder.DisallowUnknownFields()
	var wire turnRouteWire
	if err := decoder.Decode(&wire); err != nil {
		return TurnRoute{}, invalidTurnRoute("turn route must be strict JSON: "+err.Error(), err)
	}
	if err := ensureTurnRouteEOF(decoder); err != nil {
		return TurnRoute{}, err
	}
	if wire.Workflow == nil || wire.ActionKind == nil || wire.TransitionSignal == nil || wire.UseRAG == nil || wire.RAGQuery == nil || wire.Tools == nil || wire.ClassifyMemory == nil || wire.KnowledgeStatus == nil || wire.MissingInfo == nil || wire.ClarifyingQuestion == nil || wire.Inference == nil || wire.Reason == nil {
		return TurnRoute{}, invalidTurnRoute("turn route requires every schema field", nil)
	}
	workflow := TurnWorkflow(strings.TrimSpace(*wire.Workflow))
	if workflow != TurnWorkflowChat && workflow != TurnWorkflowTask {
		return TurnRoute{}, invalidTurnRoute("workflow must be chat or task", nil)
	}
	action := ActionKind(strings.TrimSpace(*wire.ActionKind))
	if !action.Valid() {
		return TurnRoute{}, invalidTurnRoute("action_kind is invalid", nil)
	}
	signal := strings.TrimSpace(*wire.TransitionSignal)
	switch signal {
	case "none", "approve_planning", "reject_planning", "ready_for_validation", "ready_for_done":
	default:
		return TurnRoute{}, invalidTurnRoute("transition_signal is invalid", nil)
	}
	if workflow == TurnWorkflowChat {
		if action != ActionAnswerQuestion && action != ActionAskClarification {
			return TurnRoute{}, invalidTurnRoute("chat workflow requires answer_question or ask_clarification", nil)
		}
		if signal != "none" {
			return TurnRoute{}, invalidTurnRoute("chat workflow requires transition_signal=none", nil)
		}
	}
	internal, err := validateInferenceSettings("internal", wire.Inference.Internal, 256, 2048, 1)
	if err != nil {
		return TurnRoute{}, err
	}
	answer, err := validateInferenceSettings("answer", wire.Inference.Answer, 512, 8192, 0.2)
	if err != nil {
		return TurnRoute{}, err
	}
	adjustments := []string{}
	if workflow == TurnWorkflowChat && internal.ReasoningEffort != "none" {
		internal.ReasoningEffort = "none"
		adjustments = append(adjustments, "chat_internal_reasoning_disabled")
	}
	reason := strings.TrimSpace(*wire.Reason)
	if reason == "" {
		return TurnRoute{}, invalidTurnRoute("reason must not be empty", nil)
	}
	if runes := []rune(reason); len(runes) > 500 {
		reason = string(runes[:497]) + "..."
		adjustments = append(adjustments, "reason_truncated")
	}

	knownTools := make(map[string]bool, len(capabilities.Tools))
	for _, tool := range capabilities.Tools {
		knownTools[strings.TrimSpace(tool.Name)] = true
	}
	selected := make([]string, 0, len(*wire.Tools))
	seen := map[string]bool{}
	for _, rawName := range *wire.Tools {
		name := strings.TrimSpace(rawName)
		if name == "" || !knownTools[name] {
			return TurnRoute{}, invalidTurnRoute("tools contains an unknown name: "+name, nil)
		}
		if !seen[name] {
			selected = append(selected, name)
			seen[name] = true
		}
	}

	useRAG := *wire.UseRAG
	ragQuery := strings.TrimSpace(*wire.RAGQuery)
	ragDisabled := false
	if useRAG && !capabilities.RAGAvailable {
		useRAG = false
		ragQuery = ""
		ragDisabled = true
		adjustments = append(adjustments, "rag_disabled_by_config")
	}
	if useRAG && ragQuery == "" {
		return TurnRoute{}, invalidTurnRoute("rag_query is required when use_rag=true", nil)
	}
	if !useRAG && ragQuery != "" {
		return TurnRoute{}, invalidTurnRoute("rag_query must be empty when use_rag=false", nil)
	}

	knowledge := TurnKnowledgeStatus(strings.TrimSpace(*wire.KnowledgeStatus))
	switch knowledge {
	case KnowledgeSufficient, KnowledgeNeedsRAG, KnowledgeNeedsTool, KnowledgeNeedsUser:
	default:
		return TurnRoute{}, invalidTurnRoute("knowledge_status is invalid", nil)
	}
	missing := make([]string, 0, len(*wire.MissingInfo))
	seenMissing := map[string]bool{}
	for _, rawMissing := range *wire.MissingInfo {
		item := strings.TrimSpace(rawMissing)
		if item == "" {
			return TurnRoute{}, invalidTurnRoute("missing_information contains an empty item", nil)
		}
		if !seenMissing[item] {
			missing = append(missing, item)
			seenMissing[item] = true
		}
	}
	question := strings.TrimSpace(*wire.ClarifyingQuestion)
	if knowledge == KnowledgeSufficient {
		if len(missing) != 0 || question != "" {
			return TurnRoute{}, invalidTurnRoute("sufficient knowledge requires no missing information or clarifying question", nil)
		}
	} else if knowledge == KnowledgeNeedsUser && (len(missing) == 0 || question == "") {
		return TurnRoute{}, invalidTurnRoute("needs_user requires missing_information and clarifying_question", nil)
	}
	if knowledge == KnowledgeNeedsRAG && ragDisabled {
		knowledge = KnowledgeNeedsUser
		action = ActionAskClarification
		adjustments = append(adjustments, "rag_unavailable_requires_clarification")
	}
	if knowledge == KnowledgeNeedsRAG && !useRAG {
		return TurnRoute{}, invalidTurnRoute("needs_rag requires use_rag=true", nil)
	}
	if knowledge == KnowledgeNeedsTool && len(selected) == 0 {
		return TurnRoute{}, invalidTurnRoute("needs_tool requires selected tools", nil)
	}
	if knowledge == KnowledgeNeedsUser {
		if action != ActionAskClarification || useRAG || len(selected) != 0 {
			return TurnRoute{}, invalidTurnRoute("needs_user requires ask_clarification without RAG or tools", nil)
		}
	} else if action == ActionAskClarification {
		return TurnRoute{}, invalidTurnRoute("ask_clarification requires knowledge_status=needs_user", nil)
	}
	classifyMemory := *wire.ClassifyMemory
	if workflow == TurnWorkflowChat && classifyMemory {
		classifyMemory = false
		adjustments = append(adjustments, "chat_memory_disabled")
	}

	return TurnRoute{
		Workflow:           workflow,
		ActionKind:         action,
		TransitionSignal:   signal,
		UseRAG:             useRAG,
		RAGQuery:           ragQuery,
		Tools:              selected,
		ClassifyMemory:     classifyMemory,
		KnowledgeStatus:    knowledge,
		MissingInfo:        missing,
		ClarifyingQuestion: question,
		Inference:          providers.InferencePolicy{Internal: internal, Answer: answer},
		Reason:             reason,
		Adjustments:        adjustments,
	}, nil
}

func ensureTurnRouteEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("unexpected trailing JSON value")
		}
		return invalidTurnRoute("turn route must contain one JSON object: "+err.Error(), err)
	}
	return nil
}

func invalidTurnRoute(message string, cause error) error {
	return app.NewError(app.CategoryValidation, "invalid_turn_route", message, cause)
}

func validateInferenceSettings(name string, wire inferenceSettingsWire, minTokens, maxTokens int, maxTemperature float64) (providers.InferenceSettings, error) {
	if wire.ReasoningEffort == nil || wire.MaxTokens == nil || wire.Temperature == nil {
		return providers.InferenceSettings{}, invalidTurnRoute(name+" inference requires reasoning_effort, max_tokens, and temperature", nil)
	}
	effort := strings.ToLower(strings.TrimSpace(*wire.ReasoningEffort))
	switch effort {
	case "none", "low", "medium", "high":
	default:
		return providers.InferenceSettings{}, invalidTurnRoute(name+" reasoning_effort is invalid", nil)
	}
	if math.IsNaN(*wire.Temperature) || math.IsInf(*wire.Temperature, 0) {
		return providers.InferenceSettings{}, invalidTurnRoute(name+" temperature must be finite", nil)
	}
	maxTokenValue := *wire.MaxTokens
	if maxTokenValue < minTokens {
		maxTokenValue = minTokens
	} else if maxTokenValue > maxTokens {
		maxTokenValue = maxTokens
	}
	temperature := *wire.Temperature
	if temperature < 0 {
		temperature = 0
	} else if temperature > maxTemperature {
		temperature = maxTemperature
	}
	return providers.InferenceSettings{ReasoningEffort: effort, MaxTokens: maxTokenValue, Temperature: temperature}, nil
}

func DefaultInferencePolicy() providers.InferencePolicy {
	return providers.InferencePolicy{
		Internal: providers.InferenceSettings{ReasoningEffort: "none", MaxTokens: 512, Temperature: 0},
		Answer:   providers.InferenceSettings{ReasoningEffort: "medium", MaxTokens: 2048, Temperature: 0.2},
	}
}

func DefaultTurnRoute() TurnRoute {
	return TurnRoute{
		Workflow:         TurnWorkflowChat,
		ActionKind:       ActionAnswerQuestion,
		TransitionSignal: "none",
		KnowledgeStatus:  KnowledgeSufficient,
		Inference:        DefaultInferencePolicy(),
		Reason:           "router fallback after two failed attempts",
		Fallback:         true,
	}
}
