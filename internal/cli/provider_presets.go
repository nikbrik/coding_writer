package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/process"
)

type providerPreset struct {
	ID           string
	Label        string
	BaseURL      string
	APIKeyEnv    string
	DefaultModel string
	Local        bool
	Detail       string
}

type providerEndpointPreset struct {
	ID                 string
	Purpose            string
	Method             string
	Native             bool
	Path               string
	RequiredHeaders    []string
	RequiredJSONFields []string
}

func providerPresets() []providerPreset {
	return []providerPreset{
		{
			ID:           app.ProviderOpenRouter,
			Label:        "OpenRouter",
			BaseURL:      app.DefaultOpenRouterBaseURL,
			APIKeyEnv:    "OPENROUTER_API_KEY",
			DefaultModel: "openai/gpt-4.1-mini",
			Detail:       "cloud gateway; Anthropic/OpenAI/Google/Qwen/Mistral via one catalog",
		},
		{
			ID:           app.ProviderOpenAI,
			Label:        "OpenAI",
			BaseURL:      app.DefaultOpenAIBaseURL,
			APIKeyEnv:    "OPENAI_API_KEY",
			DefaultModel: "gpt-4.1-mini",
			Detail:       "direct OpenAI-compatible API",
		},
		{
			ID:           app.ProviderOllama,
			Label:        "Ollama",
			BaseURL:      app.DefaultOllamaBaseURL,
			DefaultModel: "qwen3.5:9b",
			Local:        true,
			Detail:       "local OpenAI-compatible API",
		},
		{
			ID:      app.ProviderLMStudio,
			Label:   "LM Studio",
			BaseURL: app.DefaultLMStudioBaseURL,
			Local:   true,
			Detail:  "local OpenAI-compatible API; choose loaded model with /model",
		},
		{
			ID:      app.ProviderLlamaCPP,
			Label:   "llama.cpp",
			BaseURL: app.DefaultLlamaCPPBaseURL,
			Local:   true,
			Detail:  "local OpenAI-compatible server; choose served model with /model",
		},
	}
}

func providerPresetByID(id string) (providerPreset, bool) {
	normalized := app.NormalizeProviderID(id)
	for _, preset := range providerPresets() {
		if preset.ID == normalized {
			return preset, true
		}
	}
	return providerPreset{}, false
}

func providerAPIKeyEnv(providerID string) string {
	if preset, ok := providerPresetByID(providerID); ok {
		return preset.APIKeyEnv
	}
	return "OPENROUTER_API_KEY"
}

func providerDefaultModels(providerID string) []string {
	if preset, ok := providerPresetByID(providerID); ok && strings.TrimSpace(preset.DefaultModel) != "" {
		return []string{preset.DefaultModel}
	}
	return nil
}

func providerEndpointPresets(providerID string) []providerEndpointPreset {
	endpoints := []providerEndpointPreset{
		{ID: "models", Purpose: "list models exposed by the OpenAI-compatible API; this does not prove a model is currently loaded", Method: "GET", Path: "/models"},
		{ID: "chat", Purpose: "send a chat completion and verify that the selected model produces an answer", Method: "POST", Path: "/chat/completions", RequiredHeaders: []string{"Content-Type: application/json"}, RequiredJSONFields: []string{"model", "messages"}},
	}
	if app.NormalizeProviderID(providerID) == app.ProviderOllama {
		endpoints = append(endpoints,
			providerEndpointPreset{ID: "installed_models", Purpose: "list models installed on disk; this does not prove they are loaded in memory; ollama pull only installs a model and does not load it", Method: "GET", Native: true, Path: "/api/tags"},
			providerEndpointPreset{ID: "running_models", Purpose: "list models currently loaded in memory; if a model is absent, a generation request, ollama run, or the cw admin Load action loads it", Method: "GET", Native: true, Path: "/api/ps"},
			providerEndpointPreset{ID: "generate", Purpose: "send a native generation request; a successful request loads the selected model according to keep_alive", Method: "POST", Native: true, Path: "/api/generate", RequiredHeaders: []string{"Content-Type: application/json"}, RequiredJSONFields: []string{"model"}},
		)
	}
	return endpoints
}

func providerRuntimeEndpoints(providerID, openAIBaseURL, nativeBaseURL string) []process.ProviderAPIEndpoint {
	endpoints := []process.ProviderAPIEndpoint{}
	for _, preset := range providerEndpointPresets(providerID) {
		base := openAIBaseURL
		if preset.Native {
			base = nativeBaseURL
		}
		if strings.TrimSpace(base) == "" {
			continue
		}
		endpoints = append(endpoints, process.ProviderAPIEndpoint{
			ID: preset.ID, Purpose: preset.Purpose, Method: preset.Method,
			URL:                strings.TrimRight(base, "/") + preset.Path,
			QueryParameters:    []string{},
			RequiredHeaders:    append([]string(nil), preset.RequiredHeaders...),
			RequiredJSONFields: append([]string(nil), preset.RequiredJSONFields...),
		})
	}
	return endpoints
}

func providerListText(active string) string {
	active = app.NormalizeProviderID(active)
	var b strings.Builder
	b.WriteString("providers:\n")
	for _, preset := range providerPresets() {
		marker := " "
		if preset.ID == active {
			marker = "*"
		}
		key := "no api key"
		if preset.APIKeyEnv != "" {
			key = preset.APIKeyEnv
		}
		b.WriteString(fmt.Sprintf("  %s %-10s %-28s %s\n", marker, preset.ID, key, preset.Detail))
		b.WriteString(fmt.Sprintf("      %s\n", preset.BaseURL))
	}
	b.WriteString("usage: /provider <openrouter|openai|ollama|lmstudio|llamacpp> | /provider auth | /provider check")
	return strings.TrimRight(b.String(), "\n")
}

func setActiveProvider(rt *runtime, diag io.Writer, providerID string) (app.AppConfig, error) {
	preset, ok := providerPresetByID(providerID)
	if !ok {
		return rt.Config, app.NewError(app.CategoryValidation, "unknown_provider", "unknown provider", nil)
	}
	nextModel := ""
	if app.NormalizeProviderID(rt.Config.ActiveProviderID) == preset.ID {
		nextModel = rt.Config.ActiveModel
	} else if modelLooksNativeToProvider(rt.Config.ActiveModel, preset.ID) {
		nextModel = rt.Config.ActiveModel
	} else if preset.DefaultModel != "" {
		nextModel = preset.DefaultModel
	}
	cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		cfg.ActiveProviderID = preset.ID
		cfg.OpenRouterBaseURL = preset.BaseURL
		cfg.ActiveModel = nextModel
		cfg.MemoryModel = nextModel
		return nil
	})
	if err != nil {
		return rt.Config, err
	}
	rt.Config = cfg
	rt.Provider = nil
	if rt.Process != nil {
		rt.Process.Provider = nil
		rt.Process.Model = cfg.ActiveModel
		rt.Process.MemoryModel = cfg.MemoryModel
	}
	if diag != nil {
		_, _ = fmt.Fprintf(diag, "active provider: %s\nbase_url: %s\nmodel: %s\n", preset.ID, preset.BaseURL, emptyDash(cfg.ActiveModel))
	}
	return cfg, nil
}

func modelLooksNativeToProvider(modelID, providerID string) bool {
	modelID = strings.TrimSpace(modelID)
	switch app.NormalizeProviderID(providerID) {
	case app.ProviderOllama:
		return modelID != "" && !strings.Contains(modelID, "/") && strings.Contains(modelID, ":")
	case app.ProviderLMStudio, app.ProviderLlamaCPP:
		return false
	case app.ProviderOpenAI:
		return modelID != "" && !strings.Contains(modelID, "/") && !strings.Contains(modelID, ":")
	case app.ProviderOpenRouter:
		return strings.Contains(modelID, "/")
	default:
		return modelID != ""
	}
}
