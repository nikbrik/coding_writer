package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/providers"
)

func TestProviderInfoToolOllamaDistinguishesInstalledAndLoaded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3.5:9b"},{"name":"phi4:latest"}]}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3.5:9b"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runner := newProviderInfoToolRunner(app.AppConfig{
		ActiveProviderID: app.ProviderOllama, ActiveModel: "qwen3.5:9b", OpenRouterBaseURL: server.URL + "/v1",
	}, providers.NewFakeProvider())
	result := runProviderInfoTool(t, runner, `{"facts":["connection","selected_model","available_models","runtime_status","api_capabilities"]}`)
	if result.AvailableModels == nil || result.AvailableModels.Source != "live_probe" || result.AvailableModels.Total != 2 {
		t.Fatalf("installed models were not probed through Ollama: %+v", result)
	}
	if result.RuntimeStatus == nil || len(result.RuntimeStatus.LoadedModels) != 1 || result.RuntimeStatus.LoadedModels[0] != "qwen3.5:9b" || result.RuntimeStatus.SelectedModelLoaded == nil || !*result.RuntimeStatus.SelectedModelLoaded {
		t.Fatalf("loaded state was not distinguished: %+v", result.RuntimeStatus)
	}
	if result.Connection == nil || result.Connection.Source != "configuration" || result.Connection.BaseURL != server.URL+"/v1" {
		t.Fatalf("connection provenance is wrong: %+v", result.Connection)
	}
	endpointIDs := map[string]bool{}
	for _, endpoint := range result.APICapabilities.Endpoints {
		endpointIDs[endpoint.ID] = true
	}
	for _, id := range []string{"models", "chat", "installed_models", "running_models", "generate"} {
		if !endpointIDs[id] {
			t.Fatalf("missing Ollama API capability %s: %+v", id, result.APICapabilities)
		}
	}
}

func TestProviderInfoToolCloudMarksLoadedStateUnsupported(t *testing.T) {
	fake := providers.NewFakeProvider()
	fake.Models = []string{"gpt-test"}
	runner := newProviderInfoToolRunner(app.AppConfig{
		ActiveProviderID: app.ProviderOpenAI, ActiveModel: "gpt-test", OpenRouterBaseURL: app.DefaultOpenAIBaseURL,
	}, fake)
	result := runProviderInfoTool(t, runner, `{"facts":["available_models","runtime_status"]}`)
	if result.IsError || result.RuntimeStatus == nil || !result.RuntimeStatus.Reachable || len(result.RuntimeStatus.LoadedModels) != 0 {
		t.Fatalf("unexpected cloud runtime result: %+v", result)
	}
	if len(result.UnsupportedFacts) != 1 || result.UnsupportedFacts[0] != "runtime_status.loaded_models" {
		t.Fatalf("loaded state must be unsupported: %+v", result.UnsupportedFacts)
	}
}

func TestProviderInfoToolRedactsCredentialsAndProviderErrors(t *testing.T) {
	fake := providers.NewFakeProvider()
	fake.Err = errors.New("Authorization: Bearer super-secret-token")
	runner := newProviderInfoToolRunner(app.AppConfig{
		ActiveProviderID:  app.ProviderOpenAI,
		ActiveModel:       "gpt-test",
		OpenRouterBaseURL: "https://user:password@example.com/v1?token=super-secret-token#private",
	}, fake)
	result := runProviderInfoTool(t, runner, `{"facts":["connection","available_models"]}`)
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(encoded))
	for _, forbidden := range []string{"user", "password", "super-secret-token", "authorization", "bearer"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("provider info leaked %q: %s", forbidden, encoded)
		}
	}
	if result.Connection == nil || result.Connection.BaseURL != "https://example.com/v1" || !result.IsError || len(result.Errors) != 1 {
		t.Fatalf("unexpected redacted error result: %+v", result)
	}
}

func TestSelectedToolRunnerExposesOnlySelectedTools(t *testing.T) {
	rt := &runtime{Config: app.AppConfig{ActiveProviderID: app.ProviderOpenAI, OpenRouterBaseURL: app.DefaultOpenAIBaseURL}, Provider: providers.NewFakeProvider()}
	runner := selectedToolRunner(rt, []string{process.ProviderInfoToolName})
	tools, err := runner.Tools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Function.Name != process.ProviderInfoToolName {
		t.Fatalf("selected runner exposed wrong tools: %+v err=%v", tools, err)
	}
	if selectedToolRunner(rt, nil) != nil {
		t.Fatal("empty route must not create a tool runner")
	}
}

func runProviderInfoTool(t *testing.T, runner process.ToolRunner, arguments string) process.ProviderInfoResult {
	t.Helper()
	message, err := runner.Run(context.Background(), app.ChatToolCall{
		ID: "call_provider_info", Type: "function",
		Function: app.ChatToolCallFunction{Name: process.ProviderInfoToolName, Arguments: arguments},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := process.DecodeProviderInfoResult(message.Content)
	if err != nil {
		t.Fatalf("invalid provider info result: %s err=%v", message.Content, err)
	}
	return result
}
