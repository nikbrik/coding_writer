package app

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nikbrik/coding_writer/internal/storage"
)

const (
	ProviderOpenRouter       = "openrouter"
	ProviderOpenAI           = "openai"
	ProviderOllama           = "ollama"
	ProviderLMStudio         = "lmstudio"
	ProviderLlamaCPP         = "llamacpp"
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	DefaultOpenAIBaseURL     = "https://api.openai.com/v1"
	DefaultOllamaBaseURL     = "http://127.0.0.1:11434/v1"
	DefaultLMStudioBaseURL   = "http://127.0.0.1:1234/v1"
	DefaultLlamaCPPBaseURL   = "http://127.0.0.1:8080/v1"
)

type ConfigOptions struct {
	StorageDir             string
	ActiveModel            string
	MemoryModel            string
	ActiveProfileID        string
	OpenRouterBaseURL      string
	TrustOpenRouterBaseURL bool
}

type ConfigManager struct {
	StorageDir string
}

func DefaultStorageDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "coding-writer-assistant"), nil
}

func ResolveStorageDir(flagValue string) (string, error) {
	if flagValue != "" {
		return filepath.Abs(flagValue)
	}
	if env := os.Getenv("ASSISTANT_STORAGE_DIR"); env != "" {
		return filepath.Abs(env)
	}
	return DefaultStorageDir()
}

func NewConfigManager(storageDir string) *ConfigManager {
	return &ConfigManager{StorageDir: storageDir}
}

func (m *ConfigManager) ConfigPath() (string, error) {
	path, err := storage.SafeJoin(m.StorageDir, "config.json")
	if err != nil {
		return "", NewError(CategoryValidation, "unsafe_storage_path", "unsafe config path", err)
	}
	return path, nil
}

func (m *ConfigManager) EnsureStorageTree() error {
	for _, dir := range []string{"profiles", "sessions", "tasks", "long_term", "logs", "invariants"} {
		path, err := storage.SafeJoin(m.StorageDir, dir)
		if err != nil {
			return NewError(CategoryValidation, "unsafe_storage_path", "unsafe storage path", err)
		}
		if err := storage.EnsureDir(path); err != nil {
			return NewError(CategoryStorage, "mkdir", err.Error(), err)
		}
	}
	return nil
}

func (m *ConfigManager) Load() (AppConfig, error) {
	cfg := AppConfig{StorageDir: m.StorageDir, ActiveProviderID: ProviderOpenRouter, OpenRouterBaseURL: DefaultOpenRouterBaseURL}
	configPath, err := m.ConfigPath()
	if err != nil {
		return cfg, err
	}
	if _, err := os.Stat(configPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, NewError(CategoryStorage, "config_stat", err.Error(), err)
	}
	if err := storage.ReadJSON(configPath, &cfg); err != nil {
		return cfg, NewError(CategoryStorage, "config_read", err.Error(), err)
	}
	if cfg.StorageDir == "" {
		cfg.StorageDir = m.StorageDir
	}
	if cfg.OpenRouterBaseURL == "" {
		cfg.OpenRouterBaseURL = DefaultOpenRouterBaseURL
	}
	normalizeProviderConfig(&cfg)
	return cfg, nil
}

func (m *ConfigManager) LoadEffective(opts ConfigOptions) (AppConfig, error) {
	cfg, err := m.Load()
	if err != nil {
		return cfg, err
	}
	explicitBaseURL := false
	if env := os.Getenv("ASSISTANT_MODEL"); env != "" {
		cfg.ActiveModel = env
	}
	if env := os.Getenv("ASSISTANT_MEMORY_MODEL"); env != "" {
		cfg.MemoryModel = env
	}
	if env := os.Getenv("ASSISTANT_PROFILE"); env != "" {
		cfg.ActiveProfileID = env
	}
	if env := os.Getenv("ASSISTANT_OPENROUTER_BASE_URL"); env != "" {
		cfg.OpenRouterBaseURL = env
		explicitBaseURL = true
	}
	if opts.ActiveModel != "" {
		cfg.ActiveModel = opts.ActiveModel
	}
	if opts.MemoryModel != "" {
		cfg.MemoryModel = opts.MemoryModel
	}
	if opts.ActiveProfileID != "" {
		cfg.ActiveProfileID = opts.ActiveProfileID
	}
	if opts.OpenRouterBaseURL != "" {
		cfg.OpenRouterBaseURL = opts.OpenRouterBaseURL
		explicitBaseURL = true
	}
	if opts.StorageDir != "" {
		cfg.StorageDir = opts.StorageDir
	} else if cfg.StorageDir == "" {
		cfg.StorageDir = m.StorageDir
	}
	if cfg.OpenRouterBaseURL == "" {
		cfg.OpenRouterBaseURL = DefaultOpenRouterBaseURL
	}
	normalizeProviderConfig(&cfg)
	inferredLocalProvider := inferLocalProviderFromBaseURL(cfg.OpenRouterBaseURL)
	allowPresetTrust := !explicitBaseURL && providerAllowsPersistedBaseURL(cfg)
	allowLoopbackHTTP := opts.TrustOpenRouterBaseURL || (!explicitBaseURL && providerAllowsLoopbackHTTP(cfg))
	if err := validateBaseURL(cfg.OpenRouterBaseURL, allowLoopbackHTTP); err != nil {
		return cfg, err
	}
	if err := validateTrustedBaseURL(cfg.OpenRouterBaseURL, cfg.TrustedOpenRouterBaseURLs, opts.TrustOpenRouterBaseURL || allowPresetTrust); err != nil {
		return cfg, err
	}
	if inferredLocalProvider != "" && opts.TrustOpenRouterBaseURL {
		cfg.ActiveProviderID = inferredLocalProvider
	}
	if cfg.MemoryModel == "" {
		cfg.MemoryModel = cfg.ActiveModel
	}
	return cfg, nil
}

func (m *ConfigManager) Save(cfg AppConfig) error {
	if err := m.EnsureStorageTree(); err != nil {
		return err
	}
	if cfg.StorageDir == "" {
		cfg.StorageDir = m.StorageDir
	}
	if cfg.OpenRouterBaseURL == "" {
		cfg.OpenRouterBaseURL = DefaultOpenRouterBaseURL
	}
	normalizeProviderConfig(&cfg)
	if err := validateBaseURL(cfg.OpenRouterBaseURL, providerAllowsLoopbackHTTP(cfg)); err != nil {
		return err
	}
	if err := validateTrustedBaseURL(cfg.OpenRouterBaseURL, cfg.TrustedOpenRouterBaseURLs, providerAllowsPersistedBaseURL(cfg)); err != nil {
		return err
	}
	configPath, err := m.ConfigPath()
	if err != nil {
		return err
	}
	if err := storage.AtomicWriteJSON(configPath, cfg); err != nil {
		return NewError(CategoryStorage, "config_write", err.Error(), err)
	}
	return nil
}

func normalizeProviderConfig(cfg *AppConfig) {
	if cfg == nil {
		return
	}
	cfg.ActiveProviderID = NormalizeProviderID(cfg.ActiveProviderID)
	if cfg.OpenRouterBaseURL == "" {
		cfg.OpenRouterBaseURL = DefaultProviderBaseURL(cfg.ActiveProviderID)
	}
}

func NormalizeProviderID(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", ProviderOpenRouter:
		return ProviderOpenRouter
	case ProviderOpenAI:
		return ProviderOpenAI
	case ProviderOllama:
		return ProviderOllama
	case ProviderLMStudio, "lm-studio":
		return ProviderLMStudio
	case ProviderLlamaCPP, "llama.cpp", "llama-cpp":
		return ProviderLlamaCPP
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func DefaultProviderBaseURL(provider string) string {
	switch NormalizeProviderID(provider) {
	case ProviderOpenAI:
		return DefaultOpenAIBaseURL
	case ProviderOllama:
		return DefaultOllamaBaseURL
	case ProviderLMStudio:
		return DefaultLMStudioBaseURL
	case ProviderLlamaCPP:
		return DefaultLlamaCPPBaseURL
	default:
		return DefaultOpenRouterBaseURL
	}
}

func providerAllowsLoopbackHTTP(cfg AppConfig) bool {
	switch cfg.ActiveProviderID {
	case ProviderOllama, ProviderLMStudio, ProviderLlamaCPP:
		return isKnownLocalProviderBaseURL(cfg.OpenRouterBaseURL)
	default:
		return false
	}
}

func providerAllowsPersistedBaseURL(cfg AppConfig) bool {
	return strings.TrimRight(cfg.OpenRouterBaseURL, "/") == strings.TrimRight(DefaultProviderBaseURL(cfg.ActiveProviderID), "/")
}

func isKnownLocalProviderBaseURL(raw string) bool {
	return inferLocalProviderFromBaseURL(raw) != ""
}

func inferLocalProviderFromBaseURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return ""
	}
	if parsed.Scheme != "http" || parsed.Path != "/v1" || !isLoopbackHost(parsed.Hostname()) {
		return ""
	}
	switch parsed.Port() {
	case "11434":
		return ProviderOllama
	case "1234":
		return ProviderLMStudio
	case "8080":
		return ProviderLlamaCPP
	default:
		return ""
	}
}

func validateBaseURL(raw string, allowLoopbackHTTP bool) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return NewError(CategoryValidation, "invalid_base_url", "OpenRouter base URL must be a valid HTTPS URL", err)
	}
	if parsed.Scheme == "http" && allowLoopbackHTTP && isLoopbackHost(parsed.Hostname()) {
		return nil
	}
	if parsed.Scheme != "https" {
		return NewError(CategoryValidation, "invalid_base_url", "OpenRouter base URL must use HTTPS", nil)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateTrustedBaseURL(raw string, trusted []string, oneShotTrust bool) error {
	if raw == "" || raw == DefaultOpenRouterBaseURL || oneShotTrust {
		return nil
	}
	for _, item := range trusted {
		if item == raw {
			return nil
		}
	}
	return NewError(CategoryValidation, "untrusted_base_url", "non-default OpenRouter base URL requires explicit trust", nil)
}

func (m *ConfigManager) Update(fn func(*AppConfig) error) (AppConfig, error) {
	cfg, err := m.Load()
	if err != nil {
		return cfg, err
	}
	if err := fn(&cfg); err != nil {
		return cfg, err
	}
	return cfg, m.Save(cfg)
}
