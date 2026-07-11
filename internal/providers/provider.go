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

func applyInferencePolicy(ctx context.Context, req CompletionRequest) CompletionRequest {
	if req.Purpose == PurposeRouter {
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
	Purpose    CompletionPurpose
	Model      string
	Attempt    int
	StartedAt  time.Time
	Duration   time.Duration
	Successful bool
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
		observer.OnDone(CompletionTrace{
			Purpose:    req.Purpose,
			Model:      req.Model,
			Attempt:    attempt,
			StartedAt:  started,
			Duration:   time.Since(started),
			Successful: err == nil,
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
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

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
