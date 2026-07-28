package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestInferencePolicyAppliesSettingsByPurpose(t *testing.T) {
	fake := NewFakeProvider()
	ctx := WithInferencePolicy(context.Background(), InferencePolicy{
		Internal: InferenceSettings{ReasoningEffort: "none", MaxTokens: 256, Temperature: 0},
		Answer:   InferenceSettings{ReasoningEffort: "high", MaxTokens: 4096, Temperature: 0.4},
	})
	if _, err := fake.Complete(ctx, CompletionRequest{Purpose: PurposeValidator, Model: "fake/model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Complete(ctx, CompletionRequest{Purpose: PurposeChat, Model: "fake/model"}); err != nil {
		t.Fatal(err)
	}
	calls := fake.SnapshotCalls()
	if len(calls) != 2 || calls[0].MaxTokens == nil || *calls[0].MaxTokens != 256 || calls[1].MaxTokens == nil || *calls[1].MaxTokens != 4096 {
		t.Fatalf("policy not applied by purpose: %+v", calls)
	}
}

func TestSaveUserCredentialRejectsEmptyKey(t *testing.T) {
	err := SaveUserCredential(" \t\n")
	if err == nil || app.AsError(err).Code != "missing_api_key" {
		t.Fatalf("want missing_api_key, got %v", err)
	}
}

func TestOpenRouterSendsOllamaInferenceParameters(t *testing.T) {
	var requestBody map[string]any
	provider := NewOpenAICompatibleProvider("http://127.0.0.1:11434/v1", "", true)
	provider.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&requestBody); err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"local","model":"qwen3.5:9b","choices":[{"message":{"content":"ok"}}]}`)),
		}, nil
	})}
	effort := "medium"
	maxTokens := 1536
	temperature := 0.3
	if _, err := provider.Complete(context.Background(), CompletionRequest{
		Purpose:         PurposeChat,
		Model:           "qwen3.5:9b",
		ReasoningEffort: &effort,
		MaxTokens:       &maxTokens,
		Temperature:     &temperature,
		Messages:        []app.ChatMessage{{Role: app.RoleUser, Content: "hello"}},
	}); err != nil {
		t.Fatal(err)
	}
	if requestBody["reasoning_effort"] != "medium" || requestBody["max_tokens"] != float64(1536) || requestBody["temperature"] != 0.3 {
		t.Fatalf("missing Ollama inference parameters: %+v", requestBody)
	}
}

func TestOpenRouterDoesNotSendOllamaReasoningFieldToCloud(t *testing.T) {
	var requestBody map[string]any
	provider := NewOpenAICompatibleProvider("https://api.example.com/v1", "", true)
	provider.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&requestBody); err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"cloud","model":"cloud/model","choices":[{"message":{"content":"ok"}}]}`)),
		}, nil
	})}
	effort := "high"
	maxTokens := 2048
	if _, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "cloud/model", ReasoningEffort: &effort, MaxTokens: &maxTokens}); err != nil {
		t.Fatal(err)
	}
	if _, exists := requestBody["reasoning_effort"]; exists {
		t.Fatalf("cloud request received Ollama-only reasoning field: %+v", requestBody)
	}
	if requestBody["max_tokens"] != float64(2048) {
		t.Fatalf("max_tokens missing from cloud request: %+v", requestBody)
	}
}

func TestOpenRouterMissingAPIKeyDoesNotCallHTTP(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	_, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "missing_api_key") {
		t.Fatalf("want missing key error, got %v", err)
	}
	if called {
		t.Fatal("HTTP called without API key")
	}
}

func TestOpenRouterLocalOllamaDoesNotRequireAPIKey(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"completion_local","model":"qwen3.5:9b","choices":[{"message":{"content":"local ok"}}]}`))
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	provider.APIKeyOptional = true
	res, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "qwen3.5:9b", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if authHeader != "" {
		t.Fatalf("local ollama request should not send authorization header, got %q", authHeader)
	}
	if res.Message.Content != "local ok" || res.Model != "qwen3.5:9b" {
		t.Fatalf("bad local response: %+v", res)
	}
}

func TestOpenRouterStreamsChatCompletionDeltas(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"stream_1\",\"model\":\"qwen3.5:9b\",\"choices\":[{\"delta\":{\"content\":\"\",\"reasoning\":\"Thinking\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"stream_1\",\"model\":\"qwen3.5:9b\",\"choices\":[{\"delta\":{\"content\":\"При\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"stream_1\",\"model\":\"qwen3.5:9b\",\"choices\":[{\"delta\":{\"content\":\"вет\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	provider := NewOpenRouterProvider(server.URL)
	provider.APIKeyOptional = true
	var deltas []string
	var reasoning []string
	res, err := provider.Complete(context.Background(), CompletionRequest{
		Purpose:     PurposeChat,
		Model:       "qwen3.5:9b",
		Messages:    []app.ChatMessage{{Role: app.RoleUser, Content: "Привет"}},
		OnDelta:     func(delta string) { deltas = append(deltas, delta) },
		OnReasoning: func(delta string) { reasoning = append(reasoning, delta) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if requestBody["stream"] != true {
		t.Fatalf("stream flag missing: %+v", requestBody)
	}
	if got := strings.Join(deltas, ""); got != "Привет" {
		t.Fatalf("bad streamed deltas: %q", got)
	}
	if got := strings.Join(reasoning, ""); got != "Thinking" {
		t.Fatalf("reasoning stream was not reported: %q", got)
	}
	if res.Message.Content != "Привет" || res.ProviderID != "stream_1" || res.Model != "qwen3.5:9b" {
		t.Fatalf("bad final streamed response: %+v", res)
	}
}

func TestStreamObserverStreamsInternalValidatorCall(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"validator_stream\",\"model\":\"qwen3.5:9b\",\"choices\":[{\"delta\":{\"reasoning\":\"check\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"validator_stream\",\"model\":\"qwen3.5:9b\",\"choices\":[{\"delta\":{\"content\":\"{\\\"verdict\\\":\\\"pass\\\"}\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	var starts, dones []CompletionPurpose
	var reasoning, output strings.Builder
	ctx := WithStreamObserver(context.Background(), StreamObserver{
		OnStart:     func(purpose CompletionPurpose) { starts = append(starts, purpose) },
		OnReasoning: func(delta string) { reasoning.WriteString(delta) },
		OnDelta:     func(delta string) { output.WriteString(delta) },
		OnDone:      func(purpose CompletionPurpose) { dones = append(dones, purpose) },
	})
	provider := NewOpenRouterProvider(server.URL)
	provider.APIKeyOptional = true
	res, err := provider.Complete(ctx, CompletionRequest{
		Purpose:  PurposeValidator,
		Model:    "qwen3.5:9b",
		JSONMode: true,
		Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "validate"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || starts[0] != PurposeValidator || len(dones) != 1 || dones[0] != PurposeValidator {
		t.Fatalf("observer lifecycle mismatch: starts=%v dones=%v", starts, dones)
	}
	if reasoning.String() != "check" || output.String() != `{"verdict":"pass"}` {
		t.Fatalf("observer stream mismatch: reasoning=%q output=%q", reasoning.String(), output.String())
	}
	if res.Message.Content != `{"verdict":"pass"}` {
		t.Fatalf("bad validator response: %q", res.Message.Content)
	}
}

func TestOpenAICompatibleProviderUsesConfiguredAPIKeyEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "openai-test-key")
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"completion_openai","model":"gpt-4.1-mini","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()
	provider := NewOpenAICompatibleProvider(server.URL, "OPENAI_API_KEY", false)
	if _, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "gpt-4.1-mini", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if authHeader != "Bearer openai-test-key" {
		t.Fatalf("wrong auth header: %q", authHeader)
	}
}

func TestOpenRouterDetectsLocalOllamaBaseURL(t *testing.T) {
	if !IsLocalOllamaBaseURL("http://127.0.0.1:11434/v1") || !IsLocalOllamaBaseURL("http://localhost:11434/v1") {
		t.Fatal("local ollama base URL was not detected")
	}
	if IsLocalOllamaBaseURL("http://127.0.0.1:12345/v1") || IsLocalOllamaBaseURL("https://openrouter.ai/api/v1") {
		t.Fatal("non-ollama base URL detected as local ollama")
	}
	if !IsLocalOpenAICompatibleBaseURL("http://127.0.0.1:1234/v1") || IsLocalOpenAICompatibleBaseURL("https://api.openai.com/v1") {
		t.Fatal("local OpenAI-compatible base URL detection failed")
	}
}

func TestOpenRouterTimeoutErrorTyped(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"id":"late"}`))
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	provider.Client = &http.Client{Timeout: 5 * time.Millisecond}
	_, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout error, got %v", err)
	}
}

func TestOpenRouterBodyReadTimeoutErrorTyped(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"id":"late"}`))
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	provider.Client = &http.Client{Timeout: 5 * time.Millisecond}
	_, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout error, got %v", err)
	}
}

func TestOpenRouterAuthErrorTyped(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	_, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "auth") {
		t.Fatalf("want auth error, got %v", err)
	}
}

func TestFakeProviderRedactsSecretsBeforeRecordingCalls(t *testing.T) {
	provider := NewFakeProvider()
	_, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "Bearer abcdefghijklmnop"}}})
	if err != nil {
		t.Fatal(err)
	}
	calls := provider.SnapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("want one call, got %d", len(calls))
	}
	if strings.Contains(calls[0].Messages[0].Content, "abcdefghijklmnop") || !strings.Contains(calls[0].Messages[0].Content, "[REDACTED_SECRET]") {
		t.Fatalf("secret not redacted: %+v", calls[0].Messages[0].Content)
	}
}

func TestOpenRouterRetriesTemporaryHTTP(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"completion_test","model":"fake/model","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	res, err := provider.Complete(context.Background(), CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || res.RetryCount != 1 || res.Message.Content != "ok" {
		t.Fatalf("bad retry result calls=%d retry=%d res=%+v", calls, res.RetryCount, res)
	}
}

func TestOpenRouterSendsToolsAndParsesToolCalls(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"completion_tool","model":"fake/model","choices":[{"message":{"content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"github_api__github_repo_info","arguments":"{\"owner\":\"nikbrik\",\"repo\":\"coding_writer\"}"}}]}}]}`))
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	parallel := false
	res, err := provider.Complete(context.Background(), CompletionRequest{
		Purpose:           PurposeChat,
		Model:             "fake/model",
		Messages:          []app.ChatMessage{{Role: app.RoleUser, Content: "repo info"}},
		Tools:             []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "github_api__github_repo_info", Parameters: map[string]any{"type": "object"}}}},
		ToolChoice:        "auto",
		ParallelToolCalls: &parallel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(requestBody["tools"].([]any)) != 1 || requestBody["tool_choice"] != "auto" || requestBody["parallel_tool_calls"] != false {
		t.Fatalf("bad tool request: %+v", requestBody)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "github_api__github_repo_info" {
		t.Fatalf("bad tool calls: %+v", res.ToolCalls)
	}
}

func TestToolDefinitionTrustIsNotSerialized(t *testing.T) {
	data, err := json.Marshal(ToolDefinition{
		Type:       "function",
		Permission: ToolPermissionRead,
		Trust:      ToolTrustWorkspaceStage,
		Function:   ToolFunction{Name: "project_workspace_deadbeef__stage_file_change"},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(data)
	if strings.Contains(encoded, "workspace_stage") || strings.Contains(encoded, "trust") || strings.Contains(encoded, "permission") {
		t.Fatalf("internal tool metadata leaked to provider payload: %s", encoded)
	}
}

func TestOpenRouterRetryBackoffRespectsCancellation(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	provider := NewOpenRouterProvider(server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := provider.Complete(ctx, CompletionRequest{Purpose: PurposeChat, Model: "fake/model", Messages: []app.ChatMessage{{Role: app.RoleUser, Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("want canceled error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 80*time.Millisecond {
		t.Fatalf("cancellation waited for full backoff: %s", elapsed)
	}
}
