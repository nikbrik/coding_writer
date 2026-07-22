package providers

import (
	"context"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

type CompletionPurpose string

const (
	PurposeChat       CompletionPurpose = "chat"
	PurposeClassifier CompletionPurpose = "classifier"
	PurposeValidator  CompletionPurpose = "validator"
	PurposeRouter     CompletionPurpose = "router"
	PurposeReview     CompletionPurpose = "review"
)

type InferenceSettings struct {
	ReasoningEffort string  `json:"reasoning_effort"`
	MaxTokens       int     `json:"max_tokens"`
	Temperature     float64 `json:"temperature"`
}

type InferencePolicy struct {
	Internal InferenceSettings `json:"internal"`
	Answer   InferenceSettings `json:"answer"`
}

type inferencePolicyContextKey struct{}

func WithInferencePolicy(ctx context.Context, policy InferencePolicy) context.Context {
	return context.WithValue(ctx, inferencePolicyContextKey{}, policy)
}

func InferencePolicyFromContext(ctx context.Context) (InferencePolicy, bool) {
	policy, ok := ctx.Value(inferencePolicyContextKey{}).(InferencePolicy)
	return policy, ok
}

type ollamaOptionsContextKey struct{}

// WithOllamaOptions attaches Ollama runtime options (e.g. num_ctx) to the
// context so providers can apply them to local Ollama endpoints.
func WithOllamaOptions(ctx context.Context, options map[string]any) context.Context {
	if options == nil {
		return ctx
	}
	merged := make(map[string]any, len(options))
	for k, v := range options {
		merged[k] = v
	}
	return context.WithValue(ctx, ollamaOptionsContextKey{}, merged)
}

func OllamaOptionsFromContext(ctx context.Context) (map[string]any, bool) {
	opts, ok := ctx.Value(ollamaOptionsContextKey{}).(map[string]any)
	return opts, ok
}

// ollamaNumCtxFromRequest returns the num_ctx that will be sent to Ollama for
// the given request: an explicit value from OllamaOptions, or the Ollama
// default of 2048 when unset. Returns 0 when no Ollama options are present.
func ollamaNumCtxFromRequest(req CompletionRequest) int {
	if len(req.OllamaOptions) == 0 {
		return 0
	}
	if v, ok := req.OllamaOptions["num_ctx"]; ok {
		switch n := v.(type) {
		case int:
			return n
		case int64:
			return int(n)
		case float64:
			return int(n)
		}
	}
	return 2048
}

func applyInferencePolicy(ctx context.Context, req CompletionRequest) CompletionRequest {
	if req.Purpose == PurposeRouter || req.Purpose == PurposeReview {
		return req
	}
	policy, ok := InferencePolicyFromContext(ctx)
	if !ok {
		return req
	}
	settings := policy.Internal
	if req.Purpose == PurposeChat {
		settings = policy.Answer
	}
	reasoningEffort := settings.ReasoningEffort
	maxTokens := settings.MaxTokens
	temperature := settings.Temperature
	req.ReasoningEffort = &reasoningEffort
	req.MaxTokens = &maxTokens
	req.Temperature = &temperature
	return req
}

type StreamObserver struct {
	OnStart     func(CompletionPurpose)
	OnDelta     func(string)
	OnReasoning func(string)
	OnDone      func(CompletionPurpose)
}

type CompletionTrace struct {
	Purpose         CompletionPurpose
	Model           string
	Attempt         int
	StartedAt       time.Time
	Duration        time.Duration
	Successful      bool
	Temperature     *float64
	MaxTokens       *int
	ReasoningEffort string
	NumCtx          int
}

type CompletionObserver struct {
	OnDone func(CompletionTrace)
}

type completionObserverContextKey struct{}

func WithCompletionObserver(ctx context.Context, observer CompletionObserver) context.Context {
	return context.WithValue(ctx, completionObserverContextKey{}, observer)
}

func observeCompletion(ctx context.Context, req CompletionRequest) func(error) {
	observer, _ := ctx.Value(completionObserverContextKey{}).(CompletionObserver)
	started := time.Now()
	return func(err error) {
		if observer.OnDone == nil {
			return
		}
		attempt := req.TraceAttempt
		if attempt <= 0 {
			attempt = 1
		}
		var reasoningEffort string
		if req.ReasoningEffort != nil {
			reasoningEffort = *req.ReasoningEffort
		}
		observer.OnDone(CompletionTrace{
			Purpose:         req.Purpose,
			Model:           req.Model,
			Attempt:         attempt,
			StartedAt:       started,
			Duration:        time.Since(started),
			Successful:      err == nil,
			Temperature:     req.Temperature,
			MaxTokens:       req.MaxTokens,
			ReasoningEffort: reasoningEffort,
			NumCtx:          ollamaNumCtxFromRequest(req),
		})
	}
}

type streamObserverContextKey struct{}

func WithStreamObserver(ctx context.Context, observer StreamObserver) context.Context {
	return context.WithValue(ctx, streamObserverContextKey{}, observer)
}

func streamCallbacks(ctx context.Context, req CompletionRequest) (func(string), func(string), func(), func()) {
	observer, _ := ctx.Value(streamObserverContextKey{}).(StreamObserver)
	onDelta := req.OnDelta
	if onDelta == nil {
		onDelta = observer.OnDelta
	}
	onReasoning := req.OnReasoning
	if onReasoning == nil {
		onReasoning = observer.OnReasoning
	}
	onStart := func() {
		if observer.OnStart != nil {
			observer.OnStart(req.Purpose)
		}
	}
	onDone := func() {
		if observer.OnDone != nil {
			observer.OnDone(req.Purpose)
		}
	}
	return onDelta, onReasoning, onStart, onDone
}

type CompletionRequest struct {
	Purpose           CompletionPurpose `json:"purpose"`
	Model             string            `json:"model"`
	Messages          []app.ChatMessage `json:"messages"`
	JSONMode          bool              `json:"json_mode"`
	ReasoningEffort   *string           `json:"reasoning_effort,omitempty"`
	MaxTokens         *int              `json:"max_tokens,omitempty"`
	Temperature       *float64          `json:"temperature,omitempty"`
	Tools             []ToolDefinition  `json:"tools,omitempty"`
	ToolChoice        any               `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`
	TraceAttempt      int               `json:"-"`
	OnDelta           func(string)      `json:"-"`
	OnReasoning       func(string)      `json:"-"`
	OllamaOptions     map[string]any    `json:"-"`
}

type CompletionResponse struct {
	Message      app.ChatMessage    `json:"message"`
	ToolCalls    []app.ChatToolCall `json:"tool_calls,omitempty"`
	ProviderID   string             `json:"provider_id,omitempty"`
	Model        string             `json:"model"`
	RetryCount   int                `json:"retry_count"`
	UsageSummary string             `json:"usage_summary,omitempty"`
}

type ToolDefinition struct {
	Type       string         `json:"type"`
	Function   ToolFunction   `json:"function"`
	Permission ToolPermission `json:"-"`
	Trust      ToolTrust      `json:"-"`
}

// ToolPermission is application-owned metadata. It is intentionally excluded
// from provider payloads and lets the process controller enforce side-effect
// policy without parsing human-readable tool descriptions.
type ToolPermission string

const (
	ToolPermissionUnknown ToolPermission = ""
	ToolPermissionRead    ToolPermission = "read"
	ToolPermissionBrowser ToolPermission = "browser"
	ToolPermissionWrite   ToolPermission = "write"
)

// ToolTrust is application-owned provenance. It is never sent to providers;
// only trusted runtime wiring can assign it.
type ToolTrust string

const (
	ToolTrustUnknown        ToolTrust = ""
	ToolTrustWorkspaceStage ToolTrust = "workspace_stage"
)

type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type LLMProvider interface {
	ListModels(ctx context.Context) ([]string, error)
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

func newAssistantMessage(content, model, providerID string) CompletionResponse {
	return CompletionResponse{
		Message:    app.ChatMessage{ID: app.NewID("msg"), Role: app.RoleAssistant, Content: content, CreatedAt: time.Now().UTC()},
		Model:      model,
		ProviderID: providerID,
	}
}
