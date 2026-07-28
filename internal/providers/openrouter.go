package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

const (
	maxModelsResponseSize    = 10 * 1024 * 1024
	maxCompletionResonseSize = 50 * 1024 * 1024
	maxRetryAfterDelay       = 5 * time.Second
	defaultOpenRouterTimeout = 120 * time.Second
)

type OpenRouterProvider struct {
	BaseURL        string
	Client         *http.Client
	APIKeyEnv      string
	APIKeyOptional bool
	// UseStoredCredential is enabled only for the official OpenRouter endpoint.
	// Custom OpenAI-compatible endpoints continue to use their configured env key.
	UseStoredCredential bool
}

func NewOpenRouterProvider(baseURL string) *OpenRouterProvider {
	provider := NewOpenAICompatibleProvider(baseURL, "OPENROUTER_API_KEY", IsLocalOpenAICompatibleBaseURL(baseURL))
	provider.UseStoredCredential = isOfficialOpenRouterBaseURL(provider.BaseURL)
	return provider
}

func NewOpenAICompatibleProvider(baseURL string, apiKeyEnv string, apiKeyOptional bool) *OpenRouterProvider {
	if baseURL == "" {
		baseURL = app.DefaultOpenRouterBaseURL
	}
	if apiKeyEnv == "" {
		apiKeyEnv = "OPENROUTER_API_KEY"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return &OpenRouterProvider{BaseURL: baseURL, Client: &http.Client{Timeout: defaultOpenRouterTimeout}, APIKeyEnv: apiKeyEnv, APIKeyOptional: apiKeyOptional || IsLocalOpenAICompatibleBaseURL(baseURL)}
}

func (p *OpenRouterProvider) ListModels(ctx context.Context) ([]string, error) {
	key, hasKey, err := p.bearerToken()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+"/models", nil)
	if err != nil {
		return nil, app.NewError(app.CategoryProvider, "request_build", err.Error(), err)
	}
	if hasKey {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := p.client().Do(req)
	if err != nil {
		return nil, providerTransportError(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, app.NewError(app.CategoryProvider, "auth", "provider authorization failed", nil)
	}
	if res.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil, app.NewError(app.CategoryProvider, "http", fmt.Sprintf("provider status %d", res.StatusCode), nil)
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxModelsResponseSize)).Decode(&parsed); err != nil {
		return nil, app.NewError(app.CategoryProvider, "malformed_response", err.Error(), err)
	}
	models := make([]string, 0, len(parsed.Data))
	for _, model := range parsed.Data {
		models = append(models, model.ID)
	}
	return models, nil
}

func (p *OpenRouterProvider) Complete(ctx context.Context, req CompletionRequest) (response CompletionResponse, retErr error) {
	req = applyInferencePolicy(ctx, req)
	if IsLocalOllamaBaseURL(p.BaseURL) {
		if ctxOpts, ok := OllamaOptionsFromContext(ctx); ok {
			if req.OllamaOptions == nil {
				req.OllamaOptions = map[string]any{}
			}
			for k, v := range ctxOpts {
				if _, exists := req.OllamaOptions[k]; !exists {
					req.OllamaOptions[k] = v
				}
			}
		}
		if req.OllamaOptions == nil {
			req.OllamaOptions = map[string]any{}
		}
		if _, ok := req.OllamaOptions["num_ctx"]; !ok {
			req.OllamaOptions["num_ctx"] = 2048
		}
	}
	finishTrace := observeCompletion(ctx, req)
	defer func() { finishTrace(retErr) }()
	onDelta, onReasoning, onStart, onDone := streamCallbacks(ctx, req)
	onStart()
	defer onDone()
	key, hasKey, err := p.bearerToken()
	if err != nil {
		return CompletionResponse{}, err
	}
	if req.Model == "" {
		return CompletionResponse{}, app.NewError(app.CategoryProvider, "missing_model", "active model is required", nil)
	}
	req.Messages = sanitizeMessages(req.Messages)
	body := map[string]any{
		"model":    req.Model,
		"messages": toOpenRouterMessages(req.Messages),
	}
	stream := (onDelta != nil || onReasoning != nil) && len(req.Tools) == 0
	if stream {
		body["stream"] = true
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
		if req.ToolChoice != nil {
			body["tool_choice"] = req.ToolChoice
		}
		if req.ParallelToolCalls != nil {
			body["parallel_tool_calls"] = *req.ParallelToolCalls
		}
	}
	if req.JSONMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		body["max_tokens"] = *req.MaxTokens
	}
	if req.ReasoningEffort != nil && IsLocalOllamaBaseURL(p.BaseURL) {
		body["reasoning_effort"] = *req.ReasoningEffort
	}
	if IsLocalOllamaBaseURL(p.BaseURL) && len(req.OllamaOptions) > 0 {
		body["options"] = req.OllamaOptions
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return CompletionResponse{}, app.NewError(app.CategoryProvider, "request_encode", err.Error(), err)
	}
	bodyBytes := buf.Bytes()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		response, retry, retryAfter, err := p.completeOnce(ctx, key, hasKey, req.Model, bodyBytes, onDelta, onReasoning, stream)
		if err == nil {
			response.RetryCount = attempt
			return response, nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			return CompletionResponse{}, err
		}
		backoff := time.Duration(attempt+1) * 100 * time.Millisecond
		if retryAfter > 0 {
			backoff = retryAfter
		}
		if backoff > maxRetryAfterDelay {
			backoff = maxRetryAfterDelay
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return CompletionResponse{}, app.NewError(app.CategoryProvider, "canceled", "provider request canceled", ctx.Err())
		case <-timer.C:
		}
	}
	if lastErr != nil {
		return CompletionResponse{}, lastErr
	}
	return CompletionResponse{}, app.NewError(app.CategoryProvider, "network", "provider request failed", nil)
}

func (p *OpenRouterProvider) completeOnce(ctx context.Context, key string, hasKey bool, model string, body []byte, onDelta func(string), onReasoning func(string), stream bool) (CompletionResponse, bool, time.Duration, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return CompletionResponse{}, false, 0, app.NewError(app.CategoryProvider, "request_build", err.Error(), err)
	}
	if hasKey {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpRes, err := p.client().Do(httpReq)
	if err != nil {
		return CompletionResponse{}, true, 0, providerTransportError(err)
	}
	defer httpRes.Body.Close()
	retryAfter := parseRetryAfter(httpRes.Header.Get("Retry-After"))
	if httpRes.StatusCode == http.StatusUnauthorized || httpRes.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, httpRes.Body)
		return CompletionResponse{}, false, 0, app.NewError(app.CategoryProvider, "auth", "provider authorization failed", nil)
	}
	if httpRes.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, httpRes.Body)
		return CompletionResponse{}, false, 0, app.NewError(app.CategoryProvider, "model_not_found", "model not found", nil)
	}
	if httpRes.StatusCode == http.StatusTooManyRequests || httpRes.StatusCode >= 500 {
		_, _ = io.Copy(io.Discard, httpRes.Body)
		return CompletionResponse{}, true, retryAfter, app.NewError(app.CategoryProvider, "temporary_http", fmt.Sprintf("provider status %d", httpRes.StatusCode), nil)
	}
	if httpRes.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, httpRes.Body)
		return CompletionResponse{}, false, 0, app.NewError(app.CategoryProvider, "http", fmt.Sprintf("provider status %d", httpRes.StatusCode), nil)
	}
	if stream && strings.Contains(strings.ToLower(httpRes.Header.Get("Content-Type")), "text/event-stream") {
		response, emitted, err := decodeStreamingCompletion(httpRes.Body, model, onDelta, onReasoning)
		if err != nil {
			return CompletionResponse{}, !emitted, 0, err
		}
		return response, false, 0, nil
	}
	response, err := decodeBufferedCompletion(httpRes.Body, model)
	if err != nil {
		return CompletionResponse{}, false, 0, err
	}
	return response, false, 0, nil
}

func decodeBufferedCompletion(body io.Reader, model string) (CompletionResponse, error) {
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content   string             `json:"content"`
				ToolCalls []app.ChatToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxCompletionResonseSize)).Decode(&parsed); err != nil {
		if transportErr := providerTransportError(err); transportErr.Code != "network" {
			return CompletionResponse{}, transportErr
		}
		return CompletionResponse{}, app.NewError(app.CategoryProvider, "malformed_response", err.Error(), err)
	}
	if len(parsed.Choices) == 0 {
		return CompletionResponse{}, app.NewError(app.CategoryProvider, "malformed_response", "missing choices", nil)
	}
	responseModel := parsed.Model
	if responseModel == "" {
		responseModel = model
	}
	response := newAssistantMessage(parsed.Choices[0].Message.Content, responseModel, parsed.ID)
	response.ToolCalls = append([]app.ChatToolCall(nil), parsed.Choices[0].Message.ToolCalls...)
	response.Message.ToolCalls = append([]app.ChatToolCall(nil), response.ToolCalls...)
	return response, nil
}

func decodeStreamingCompletion(body io.Reader, model string, onDelta func(string), onReasoning func(string)) (CompletionResponse, bool, error) {
	type streamChunk struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Delta struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
			} `json:"delta"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}

	scanner := bufio.NewScanner(io.LimitReader(body, maxCompletionResonseSize))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var content strings.Builder
	responseID := ""
	responseModel := model
	emitted := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return CompletionResponse{}, emitted, app.NewError(app.CategoryProvider, "malformed_response", err.Error(), err)
		}
		if chunk.Error != nil {
			return CompletionResponse{}, emitted, app.NewError(app.CategoryProvider, "http", chunk.Error.Message, nil)
		}
		if chunk.ID != "" {
			responseID = chunk.ID
		}
		if chunk.Model != "" {
			responseModel = chunk.Model
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Reasoning != "" && onReasoning != nil {
				onReasoning(choice.Delta.Reasoning)
			}
			if choice.Delta.Content == "" {
				continue
			}
			content.WriteString(choice.Delta.Content)
			emitted = true
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return CompletionResponse{}, emitted, providerTransportError(err)
	}
	return newAssistantMessage(content.String(), responseModel, responseID), emitted, nil
}

func parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func providerTransportError(err error) *app.Error {
	if errors.Is(err, context.Canceled) {
		return app.NewError(app.CategoryProvider, "canceled", "provider request canceled", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return app.NewError(app.CategoryProvider, "timeout", "provider request timed out", err)
	}
	return app.NewError(app.CategoryProvider, "network", err.Error(), err)
}

func (p *OpenRouterProvider) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return &http.Client{Timeout: defaultOpenRouterTimeout}
}

func (p *OpenRouterProvider) bearerToken() (string, bool, error) {
	keyEnv := strings.TrimSpace(p.APIKeyEnv)
	if keyEnv == "" {
		keyEnv = "OPENROUTER_API_KEY"
	}
	if p.UseStoredCredential && keyEnv == "OPENROUTER_API_KEY" {
		if key, ok, err := LoadUserCredential(); err != nil {
			return "", false, err
		} else if ok {
			return key, true, nil
		}
	}
	key := os.Getenv(keyEnv)
	if key != "" {
		return key, true, nil
	}
	if p.APIKeyOptional {
		return "", false, nil
	}
	return "", false, app.ErrorWithHint(app.CategoryProvider, "missing_api_key", keyEnv+" is required", "Set "+keyEnv+" in your shell before starting cw.", nil)
}

func isOfficialOpenRouterBaseURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "openrouter.ai" || host == "www.openrouter.ai"
}

func IsLocalOllamaBaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	if parsed.Port() != "11434" {
		return false
	}
	return isLoopbackProviderHost(parsed.Hostname())
}

func IsLocalOpenAICompatibleBaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	switch parsed.Port() {
	case "11434", "1234", "8080":
		return parsed.Scheme == "http" && isLoopbackProviderHost(parsed.Hostname())
	default:
		return false
	}
}

func isLoopbackProviderHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func toOpenRouterMessages(messages []app.ChatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		item := map[string]any{"role": string(msg.Role), "content": msg.Content}
		if msg.ToolCallID != "" {
			item["tool_call_id"] = msg.ToolCallID
		}
		if len(msg.ToolCalls) > 0 {
			item["tool_calls"] = msg.ToolCalls
		}
		out = append(out, item)
	}
	return out
}
