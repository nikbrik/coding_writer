package process

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/providers"
)

const ProviderInfoToolName = "cw__provider_info"

type ProviderInfoFact string

const (
	ProviderFactConnection      ProviderInfoFact = "connection"
	ProviderFactSelectedModel   ProviderInfoFact = "selected_model"
	ProviderFactAvailableModels ProviderInfoFact = "available_models"
	ProviderFactRuntimeStatus   ProviderInfoFact = "runtime_status"
	ProviderFactAPICapabilities ProviderInfoFact = "api_capabilities"
)

var providerInfoFacts = map[ProviderInfoFact]bool{
	ProviderFactConnection:      true,
	ProviderFactSelectedModel:   true,
	ProviderFactAvailableModels: true,
	ProviderFactRuntimeStatus:   true,
	ProviderFactAPICapabilities: true,
}

type ProviderInfoRequest struct {
	Facts []ProviderInfoFact `json:"facts"`
}

type ProviderFactError struct {
	Fact ProviderInfoFact `json:"fact"`
	Code string           `json:"code"`
}

type ProviderConnectionFact struct {
	Source           string `json:"source"`
	ProviderID       string `json:"provider_id"`
	BaseURL          string `json:"base_url"`
	Local            bool   `json:"local"`
	APICompatibility string `json:"api_compatibility"`
}

type ProviderSelectedModelFact struct {
	Source string `json:"source"`
	Model  string `json:"model"`
}

type ProviderAvailableModelsFact struct {
	Source    string   `json:"source"`
	Models    []string `json:"models"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
}

type ProviderRuntimeStatusFact struct {
	Source              string   `json:"source"`
	Reachable           bool     `json:"reachable"`
	LoadedModels        []string `json:"loaded_models,omitempty"`
	SelectedModelLoaded *bool    `json:"selected_model_loaded,omitempty"`
}

type ProviderAPIEndpoint struct {
	ID                 string   `json:"id"`
	Purpose            string   `json:"purpose"`
	Method             string   `json:"method"`
	URL                string   `json:"url"`
	QueryParameters    []string `json:"query_parameters"`
	RequiredHeaders    []string `json:"required_headers,omitempty"`
	RequiredJSONFields []string `json:"required_json_fields,omitempty"`
}

type ProviderAPICapabilitiesFact struct {
	Source    string                `json:"source"`
	Endpoints []ProviderAPIEndpoint `json:"endpoints"`
}

type ProviderInfoResult struct {
	IsError          bool                         `json:"isError"`
	Tool             string                       `json:"tool"`
	ProviderID       string                       `json:"provider_id,omitempty"`
	ObservedAt       string                       `json:"observed_at"`
	Connection       *ProviderConnectionFact      `json:"connection,omitempty"`
	SelectedModel    *ProviderSelectedModelFact   `json:"selected_model,omitempty"`
	AvailableModels  *ProviderAvailableModelsFact `json:"available_models,omitempty"`
	RuntimeStatus    *ProviderRuntimeStatusFact   `json:"runtime_status,omitempty"`
	APICapabilities  *ProviderAPICapabilitiesFact `json:"api_capabilities,omitempty"`
	UnsupportedFacts []string                     `json:"unsupported_facts,omitempty"`
	Errors           []ProviderFactError          `json:"errors,omitempty"`
	RequestedFacts   []ProviderInfoFact           `json:"-"`
}

func NewProviderInfoResult(providerID string) ProviderInfoResult {
	return ProviderInfoResult{
		Tool:       ProviderInfoToolName,
		ProviderID: strings.TrimSpace(providerID),
		ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func ProviderInfoToolDefinition() providers.ToolDefinition {
	facts := []string{
		string(ProviderFactConnection),
		string(ProviderFactSelectedModel),
		string(ProviderFactAvailableModels),
		string(ProviderFactRuntimeStatus),
		string(ProviderFactAPICapabilities),
	}
	return providers.ToolDefinition{
		Type: "function",
		Function: providers.ToolFunction{
			Name: ProviderInfoToolName,
			Description: "Return requested non-secret facts about cw's active provider connection and selected model. " +
				"Use it only for questions about the current, selected, configured, available, loaded, or reachable provider/model. " +
				"Request runtime_status for loaded/running/reachable state, available_models for installed/exposed models, and api_capabilities for HTTP URLs, methods, headers, or examples. " +
				"Do not use it for general LLM explanations or workspace questions.",
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"facts"},
				"properties": map[string]any{
					"facts": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string", "enum": facts},
						"minItems":    1,
						"maxItems":    len(facts),
						"uniqueItems": true,
					},
				},
			},
		},
	}
}

func ProviderInfoTurnCapability() TurnToolCapability {
	definition := ProviderInfoToolDefinition()
	return TurnToolCapability{
		Name:        definition.Function.Name,
		Description: definition.Function.Description,
		Permission:  "read",
	}
}

func DecodeProviderInfoRequest(raw string) (ProviderInfoRequest, error) {
	decoder := json.NewDecoder(bytes.NewBufferString(strings.TrimSpace(raw)))
	decoder.DisallowUnknownFields()
	var request ProviderInfoRequest
	if err := decoder.Decode(&request); err != nil {
		return ProviderInfoRequest{}, app.NewError(app.CategoryValidation, "provider_info_arguments", "provider info arguments must be strict JSON", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ProviderInfoRequest{}, app.NewError(app.CategoryValidation, "provider_info_arguments", "provider info arguments must contain one JSON object", err)
	}
	if len(request.Facts) == 0 {
		return ProviderInfoRequest{}, app.NewError(app.CategoryValidation, "provider_info_facts", "provider info requires at least one fact", nil)
	}
	seen := map[ProviderInfoFact]bool{}
	for _, fact := range request.Facts {
		if !providerInfoFacts[fact] {
			return ProviderInfoRequest{}, app.NewError(app.CategoryValidation, "provider_info_fact", fmt.Sprintf("unknown provider info fact %q", fact), nil)
		}
		if seen[fact] {
			return ProviderInfoRequest{}, app.NewError(app.CategoryValidation, "provider_info_fact", fmt.Sprintf("duplicate provider info fact %q", fact), nil)
		}
		seen[fact] = true
	}
	return request, nil
}

func DecodeProviderInfoResult(raw string) (ProviderInfoResult, error) {
	decoder := json.NewDecoder(bytes.NewBufferString(strings.TrimSpace(raw)))
	decoder.DisallowUnknownFields()
	var result ProviderInfoResult
	if err := decoder.Decode(&result); err != nil {
		return ProviderInfoResult{}, app.NewError(app.CategoryValidation, "provider_info_result", "provider info result must be strict JSON", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ProviderInfoResult{}, app.NewError(app.CategoryValidation, "provider_info_result", "provider info result must contain one JSON object", err)
	}
	if result.Tool != ProviderInfoToolName || strings.TrimSpace(result.ObservedAt) == "" {
		return ProviderInfoResult{}, app.NewError(app.CategoryValidation, "provider_info_result", "provider info result is missing trusted metadata", nil)
	}
	return result, nil
}

func (r ProviderInfoResult) HasEvidence() bool {
	return r.Connection != nil || r.SelectedModel != nil || r.AvailableModels != nil || r.RuntimeStatus != nil || r.APICapabilities != nil
}
