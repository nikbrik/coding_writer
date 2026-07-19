package cli

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/ollama"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/validation"
)

const providerInfoModelLimit = 100

type providerInfoToolRunner struct {
	config   app.AppConfig
	provider providers.LLMProvider
}

func newProviderInfoToolRunner(config app.AppConfig, provider providers.LLMProvider) process.ToolRunner {
	return &providerInfoToolRunner{config: config, provider: provider}
}

func (r *providerInfoToolRunner) Tools(context.Context) ([]providers.ToolDefinition, error) {
	return []providers.ToolDefinition{process.ProviderInfoToolDefinition()}, nil
}

func (r *providerInfoToolRunner) Run(ctx context.Context, call app.ChatToolCall) (app.ChatMessage, error) {
	if call.Function.Name != process.ProviderInfoToolName {
		return process.ToolResultMessage(call, providerInfoErrorResult("unknown_tool", "")), nil
	}
	request, err := process.DecodeProviderInfoRequest(call.Function.Arguments)
	if err != nil {
		return process.ToolResultMessage(call, providerInfoErrorResult(app.AsError(err).Code, "")), nil
	}
	result := r.inspect(ctx, request)
	encoded, err := json.Marshal(result)
	if err != nil {
		return app.ChatMessage{}, app.NewError(app.CategoryInternal, "provider_info_encode", err.Error(), err)
	}
	return process.ToolResultMessage(call, string(encoded)), nil
}

func (r *providerInfoToolRunner) inspect(ctx context.Context, request process.ProviderInfoRequest) process.ProviderInfoResult {
	providerID := app.NormalizeProviderID(r.config.ActiveProviderID)
	result := process.NewProviderInfoResult(redactProviderInfoText(providerID))
	baseURL := providerInfoSafeBaseURL(r.config.OpenRouterBaseURL)
	model := redactProviderInfoText(strings.TrimSpace(r.config.ActiveModel))

	var models []string
	var modelsErr error
	modelsLoaded := false
	loadModels := func() ([]string, error) {
		if modelsLoaded {
			return models, modelsErr
		}
		modelsLoaded = true
		if r.provider == nil {
			modelsErr = app.NewError(app.CategoryProvider, "missing_provider", "provider is unavailable", nil)
			return nil, modelsErr
		}
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		models, modelsErr = r.provider.ListModels(probeCtx)
		return models, modelsErr
	}

	for _, fact := range request.Facts {
		switch fact {
		case process.ProviderFactConnection:
			if baseURL == "" {
				appendProviderInfoError(&result, fact, "invalid_base_url")
				continue
			}
			result.Connection = &process.ProviderConnectionFact{
				Source: "configuration", ProviderID: result.ProviderID, BaseURL: baseURL,
				Local: providers.IsLocalOpenAICompatibleBaseURL(baseURL), APICompatibility: "openai-compatible",
			}
		case process.ProviderFactSelectedModel:
			if model == "" {
				appendProviderInfoError(&result, fact, "missing_model")
				continue
			}
			result.SelectedModel = &process.ProviderSelectedModelFact{Source: "configuration", Model: model}
		case process.ProviderFactAvailableModels:
			var available []string
			var err error
			if providerID == app.ProviderOllama {
				available, err = inspectOllamaInstalled(ctx, baseURL)
			} else {
				available, err = loadModels()
			}
			if err != nil {
				appendProviderInfoError(&result, fact, app.AsError(err).Code)
				continue
			}
			available = normalizedProviderInfoModels(available)
			total := len(available)
			truncated := total > providerInfoModelLimit
			if truncated {
				available = available[:providerInfoModelLimit]
			}
			result.AvailableModels = &process.ProviderAvailableModelsFact{
				Source: "live_probe", Models: available, Total: total, Truncated: truncated,
			}
		case process.ProviderFactRuntimeStatus:
			if providerID == app.ProviderOllama {
				running, err := inspectOllamaRunning(ctx, baseURL)
				if err != nil {
					appendProviderInfoError(&result, fact, app.AsError(err).Code)
					continue
				}
				loaded := make([]string, 0, len(running))
				for _, item := range running {
					loaded = append(loaded, redactProviderInfoText(firstNonEmpty(item.Name, item.Model)))
				}
				loaded = normalizedProviderInfoModels(loaded)
				selectedLoaded := providerInfoModelPresent(loaded, model)
				result.RuntimeStatus = &process.ProviderRuntimeStatusFact{
					Source: "live_probe", Reachable: true, LoadedModels: loaded, SelectedModelLoaded: &selectedLoaded,
				}
				continue
			}
			available, err := loadModels()
			if err != nil {
				appendProviderInfoError(&result, fact, app.AsError(err).Code)
				continue
			}
			if providerID == app.ProviderLMStudio || providerID == app.ProviderLlamaCPP {
				loaded := normalizedProviderInfoModels(available)
				selectedLoaded := providerInfoModelPresent(loaded, model)
				result.RuntimeStatus = &process.ProviderRuntimeStatusFact{
					Source: "live_probe", Reachable: true, LoadedModels: loaded, SelectedModelLoaded: &selectedLoaded,
				}
				continue
			}
			result.RuntimeStatus = &process.ProviderRuntimeStatusFact{Source: "live_probe", Reachable: true}
			result.UnsupportedFacts = append(result.UnsupportedFacts, "runtime_status.loaded_models")
		case process.ProviderFactAPICapabilities:
			if baseURL == "" {
				appendProviderInfoError(&result, fact, "invalid_base_url")
				continue
			}
			nativeBaseURL := ""
			if providerID == app.ProviderOllama {
				nativeBaseURL = ollama.NormalizeBaseURL(baseURL)
			}
			result.APICapabilities = &process.ProviderAPICapabilitiesFact{
				Source: "configuration", Endpoints: providerRuntimeEndpoints(providerID, baseURL, nativeBaseURL),
			}
		}
	}
	result.IsError = len(result.Errors) > 0
	return result
}

func inspectOllamaRunning(ctx context.Context, baseURL string) ([]ollama.RunningModel, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return ollama.NewClient(baseURL).ListRunning(probeCtx)
}

func inspectOllamaInstalled(ctx context.Context, baseURL string) ([]string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	installed, err := ollama.NewClient(baseURL).ListModels(probeCtx)
	if err != nil {
		return nil, err
	}
	models := make([]string, 0, len(installed))
	for _, item := range installed {
		models = append(models, firstNonEmpty(item.Name, item.Model))
	}
	return models, nil
}

func appendProviderInfoError(result *process.ProviderInfoResult, fact process.ProviderInfoFact, code string) {
	result.Errors = append(result.Errors, process.ProviderFactError{Fact: fact, Code: redactProviderInfoText(code)})
}

func providerInfoErrorResult(code, providerID string) string {
	result := process.NewProviderInfoResult(redactProviderInfoText(providerID))
	result.IsError = true
	result.Errors = []process.ProviderFactError{{Code: redactProviderInfoText(code)}}
	encoded, _ := json.Marshal(result)
	return string(encoded)
}

func providerInfoSafeBaseURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return strings.TrimRight(parsed.String(), "/")
}

func normalizedProviderInfoModels(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = redactProviderInfoText(strings.TrimSpace(value))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func providerInfoModelPresent(models []string, selected string) bool {
	selected = strings.TrimSpace(selected)
	for _, model := range models {
		if model == selected {
			return true
		}
	}
	return false
}

func redactProviderInfoText(value string) string {
	redacted, _ := validation.RedactText(value)
	return redacted
}

type combinedToolRunner struct {
	runners  []process.ToolRunner
	mu       sync.Mutex
	bindings map[string]process.ToolRunner
}

func newCombinedToolRunner(runners ...process.ToolRunner) process.ToolRunner {
	filtered := make([]process.ToolRunner, 0, len(runners))
	for _, runner := range runners {
		if runner != nil {
			filtered = append(filtered, runner)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return &combinedToolRunner{runners: filtered}
}

func (r *combinedToolRunner) Tools(ctx context.Context) ([]providers.ToolDefinition, error) {
	definitions := []providers.ToolDefinition{}
	bindings := map[string]process.ToolRunner{}
	for _, runner := range r.runners {
		items, err := runner.Tools(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			name := strings.TrimSpace(item.Function.Name)
			if name == "" || bindings[name] != nil {
				return nil, app.NewError(app.CategoryValidation, "duplicate_tool", "tool catalog contains a duplicate name", nil)
			}
			bindings[name] = runner
			definitions = append(definitions, item)
		}
	}
	r.mu.Lock()
	r.bindings = bindings
	r.mu.Unlock()
	return definitions, nil
}

func (r *combinedToolRunner) Run(ctx context.Context, call app.ChatToolCall) (app.ChatMessage, error) {
	r.mu.Lock()
	runner := r.bindings[call.Function.Name]
	r.mu.Unlock()
	if runner == nil {
		return process.ToolResultMessage(call, `{"isError":true,"code":"unknown_tool"}`), nil
	}
	return runner.Run(ctx, call)
}

func selectedToolRunner(rt *runtime, selected []string) process.ToolRunner {
	if rt == nil {
		return nil
	}
	return selectedToolRunnerWithServers(rt, selected, rt.Config.MCPServers)
}

func selectedToolRunnerWithServers(rt *runtime, selected []string, servers []app.MCPServerConfig) process.ToolRunner {
	if rt == nil {
		return nil
	}
	selectedSet := map[string]bool{}
	mcpTools := []string{}
	for _, name := range selected {
		name = strings.TrimSpace(name)
		selectedSet[name] = true
		if name != process.ProviderInfoToolName {
			mcpTools = append(mcpTools, name)
		}
	}
	runners := []process.ToolRunner{}
	if selectedSet[process.ProviderInfoToolName] {
		runners = append(runners, newProviderInfoToolRunner(rt.Config, rt.ensureProvider()))
	}
	if len(mcpTools) > 0 {
		runners = append(runners, newAppMCPToolRunner(servers, mcpTools))
	}
	return newCombinedToolRunner(runners...)
}
