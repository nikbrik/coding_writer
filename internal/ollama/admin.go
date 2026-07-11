package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

const maxOllamaResponseSize = 10 * 1024 * 1024
const ollamaLoadTimeout = 10 * time.Minute

type Client struct {
	BaseURL string
	HTTP    *http.Client
}

type ModelDetails struct {
	Format            string `json:"format,omitempty"`
	Family            string `json:"family,omitempty"`
	ParameterSize     string `json:"parameter_size,omitempty"`
	QuantizationLevel string `json:"quantization_level,omitempty"`
	ContextLength     int    `json:"context_length,omitempty"`
	EmbeddingLength   int    `json:"embedding_length,omitempty"`
}

type InstalledModel struct {
	Name         string       `json:"name"`
	Model        string       `json:"model,omitempty"`
	ModifiedAt   string       `json:"modified_at,omitempty"`
	Size         int64        `json:"size,omitempty"`
	Digest       string       `json:"digest,omitempty"`
	Details      ModelDetails `json:"details,omitempty"`
	Capabilities []string     `json:"capabilities,omitempty"`
}

type RunningModel struct {
	Name      string       `json:"name"`
	Model     string       `json:"model,omitempty"`
	Size      int64        `json:"size,omitempty"`
	SizeVRAM  int64        `json:"size_vram,omitempty"`
	ExpiresAt string       `json:"expires_at,omitempty"`
	Details   ModelDetails `json:"details,omitempty"`
}

type Status struct {
	BaseURL   string           `json:"base_url"`
	Version   string           `json:"version,omitempty"`
	Models    []InstalledModel `json:"models"`
	Running   []RunningModel   `json:"running"`
	UpdatedAt string           `json:"updated_at"`
}

func NewClient(baseURL string) Client {
	return Client{
		BaseURL: NormalizeBaseURL(baseURL),
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

func NormalizeBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "http://127.0.0.1:11434"
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	if strings.TrimRight(parsed.Path, "/") == "/v1" {
		parsed.Path = ""
		parsed.RawPath = ""
	}
	return strings.TrimRight(parsed.String(), "/")
}

func (c Client) Status(ctx context.Context) (Status, error) {
	version, _ := c.Version(ctx)
	models, err := c.ListModels(ctx)
	if err != nil {
		return Status{}, err
	}
	running, err := c.ListRunning(ctx)
	if err != nil {
		return Status{}, err
	}
	return Status{
		BaseURL:   c.baseURL(),
		Version:   version,
		Models:    models,
		Running:   running,
		UpdatedAt: time.Now().Format(time.RFC3339),
	}, nil
}

func (c Client) Version(ctx context.Context) (string, error) {
	var parsed struct {
		Version string `json:"version"`
	}
	if err := c.getJSON(ctx, "/api/version", &parsed); err != nil {
		return "", err
	}
	return parsed.Version, nil
}

func (c Client) ListModels(ctx context.Context) ([]InstalledModel, error) {
	var parsed struct {
		Models []InstalledModel `json:"models"`
	}
	if err := c.getJSON(ctx, "/api/tags", &parsed); err != nil {
		return nil, err
	}
	return parsed.Models, nil
}

func (c Client) ListRunning(ctx context.Context) ([]RunningModel, error) {
	var parsed struct {
		Models []RunningModel `json:"models"`
	}
	if err := c.getJSON(ctx, "/api/ps", &parsed); err != nil {
		return nil, err
	}
	return parsed.Models, nil
}

func (c Client) Load(ctx context.Context, model string, keepAlive string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return app.NewError(app.CategoryValidation, "missing_model", "model is required", nil)
	}
	if strings.TrimSpace(keepAlive) == "" {
		keepAlive = "1h"
	}
	return c.generateKeepAlive(ctx, model, keepAlive)
}

func (c Client) Unload(ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return app.NewError(app.CategoryValidation, "missing_model", "model is required", nil)
	}
	return c.generateKeepAlive(ctx, model, 0)
}

func (c Client) generateKeepAlive(ctx context.Context, model string, keepAlive any) error {
	body := map[string]any{
		"model":      model,
		"prompt":     "",
		"stream":     false,
		"keep_alive": keepAlive,
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return app.NewError(app.CategoryProvider, "request_encode", err.Error(), err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL()+"/api/generate", &buf)
	if err != nil {
		return app.NewError(app.CategoryProvider, "request_build", err.Error(), err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.client()
	if keepAlive != 0 {
		client = &http.Client{Timeout: ollamaLoadTimeout}
	}
	res, err := client.Do(req)
	if err != nil {
		return app.NewError(app.CategoryProvider, "network", err.Error(), err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		message := readOllamaError(res.Body)
		if message == "" {
			message = fmt.Sprintf("Ollama status %d", res.StatusCode)
		}
		return app.NewError(app.CategoryProvider, "http", message, nil)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxOllamaResponseSize))
	return nil
}

func (c Client) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+path, nil)
	if err != nil {
		return app.NewError(app.CategoryProvider, "request_build", err.Error(), err)
	}
	res, err := c.client().Do(req)
	if err != nil {
		return app.NewError(app.CategoryProvider, "network", err.Error(), err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		message := readOllamaError(res.Body)
		if message == "" {
			message = fmt.Sprintf("Ollama status %d", res.StatusCode)
		}
		return app.NewError(app.CategoryProvider, "http", message, nil)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxOllamaResponseSize)).Decode(dst); err != nil {
		return app.NewError(app.CategoryProvider, "malformed_response", err.Error(), err)
	}
	return nil
}

func (c Client) baseURL() string {
	return strings.TrimRight(NormalizeBaseURL(c.BaseURL), "/")
}

func (c Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func readOllamaError(body io.Reader) string {
	var parsed struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(body, 64*1024)).Decode(&parsed); err != nil {
		return ""
	}
	return parsed.Error
}

func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
