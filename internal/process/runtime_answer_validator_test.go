package process

import (
	"strings"
	"testing"
)

func testOllamaProviderInfo() ProviderInfoResult {
	return ProviderInfoResult{
		Tool:       ProviderInfoToolName,
		ObservedAt: "2026-07-10T00:00:00Z",
		Connection: &ProviderConnectionFact{Source: "configuration", ProviderID: "ollama", BaseURL: "http://127.0.0.1:11434/v1", Local: true, APICompatibility: "openai-compatible"},
		APICapabilities: &ProviderAPICapabilitiesFact{Source: "configuration", Endpoints: []ProviderAPIEndpoint{
			{ID: "models", Purpose: "list models", Method: "GET", URL: "http://127.0.0.1:11434/v1/models", QueryParameters: []string{}},
			{ID: "chat", Purpose: "send chat", Method: "POST", URL: "http://127.0.0.1:11434/v1/chat/completions", QueryParameters: []string{}, RequiredHeaders: []string{"Content-Type: application/json"}, RequiredJSONFields: []string{"model", "messages"}},
			{ID: "installed_models", Purpose: "list installed", Method: "GET", URL: "http://127.0.0.1:11434/api/tags", QueryParameters: []string{}},
			{ID: "running_models", Purpose: "list loaded", Method: "GET", URL: "http://127.0.0.1:11434/api/ps", QueryParameters: []string{}},
		}},
	}
}

func TestValidateRuntimeAnswerAcceptsProviderEvidenceExamples(t *testing.T) {
	raw := "`curl http://localhost:11434/api/tags`\n" +
		"GET HTTP://127.0.0.1:11434/api/ps\n" +
		`curl -X POST http://127.0.0.1:11434/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"qwen3.5:9b","messages":[{"role":"user","content":"ping"}]}'`
	if errors := ValidateRuntimeAnswer(raw, testOllamaProviderInfo()); len(errors) != 0 {
		t.Fatalf("valid provider answer rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRequiresRequestedTypedFacts(t *testing.T) {
	evidence := testOllamaProviderInfo()
	evidence.SelectedModel = &ProviderSelectedModelFact{Source: "configuration", Model: "qwen3.5:9b"}
	evidence.RuntimeStatus = &ProviderRuntimeStatusFact{Source: "live_probe", Reachable: true, LoadedModels: []string{"qwen3.5:9b"}}
	evidence.RequestedFacts = []ProviderInfoFact{
		ProviderFactConnection,
		ProviderFactSelectedModel,
		ProviderFactRuntimeStatus,
		ProviderFactAPICapabilities,
	}
	errors := ValidateRuntimeAnswer("Здравствуйте! Сейчас я подробно расскажу.", evidence)
	for _, code := range []string{"missing_selected_model", "missing_connection", "missing_runtime_status", "missing_api_endpoint"} {
		if !containsRuntimeError(errors, code) {
			t.Fatalf("missing requested fact error %q: %+v", code, errors)
		}
	}
	if errors := ValidateRuntimeAnswer("", evidence); !containsRuntimeError(errors, "empty_answer") {
		t.Fatalf("empty provider answer must fail grounding: %+v", errors)
	}
	grounded := groundedProviderInfoAnswer(evidence)
	if errors := ValidateRuntimeAnswer(grounded, evidence); len(errors) != 0 {
		t.Fatalf("deterministic grounded answer rejected: answer=%q errors=%+v", grounded, errors)
	}
}

func TestValidateRuntimeAnswerAcceptsEndpointDescriptionWithoutRequestDetails(t *testing.T) {
	answers := []string{
		"cw подключен через http://127.0.0.1:11434/v1/chat/completions.",
		"POST http://127.0.0.1:11434/v1/chat/completions — endpoint для чата.",
	}
	for _, raw := range answers {
		if errors := ValidateRuntimeAnswer(raw, testOllamaProviderInfo()); len(errors) != 0 {
			t.Fatalf("endpoint description rejected: raw=%q errors=%+v", raw, errors)
		}
	}
}

func TestValidateRuntimeAnswerRejectsUnsupportedQuery(t *testing.T) {
	errors := ValidateRuntimeAnswer("curl http://localhost:11434/api/tags?q=qwen3.5:9b", testOllamaProviderInfo())
	if len(errors) != 1 || !strings.Contains(errors[0], "unsupported_query") {
		t.Fatalf("unsupported query was not rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRejectsUnknownPath(t *testing.T) {
	errors := ValidateRuntimeAnswer("GET http://127.0.0.1:11434/api/models/running", testOllamaProviderInfo())
	if len(errors) != 1 || !strings.Contains(errors[0], "unsupported_endpoint") {
		t.Fatalf("unknown endpoint was not rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRejectsWrongMethod(t *testing.T) {
	raw := `GET http://127.0.0.1:11434/v1/chat/completions Content-Type: application/json {"model":"qwen3.5:9b","messages":[]}`
	errors := ValidateRuntimeAnswer(raw, testOllamaProviderInfo())
	if !containsRuntimeError(errors, "method_mismatch") {
		t.Fatalf("wrong method was not rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRejectsMissingHeaderAndInvalidJSON(t *testing.T) {
	raw := `POST http://127.0.0.1:11434/v1/chat/completions -d '{model:"qwen3.5:9b",messages:[]}'`
	errors := ValidateRuntimeAnswer(raw, testOllamaProviderInfo())
	if !containsRuntimeError(errors, "missing_header") || !containsRuntimeError(errors, "invalid_json") {
		t.Fatalf("invalid HTTP example was not rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRejectsRelativeProviderEndpoint(t *testing.T) {
	errors := ValidateRuntimeAnswer("POST /v1/chat/completions", testOllamaProviderInfo())
	if !containsRuntimeError(errors, "relative_endpoint") {
		t.Fatalf("relative endpoint was not rejected: %+v", errors)
	}
}

func TestValidateRuntimeAnswerAllowsBaseExternalAndNoEvidence(t *testing.T) {
	raw := "Provider base: http://127.0.0.1:11434/v1. External: https://example.com/docs?q=1."
	if errors := ValidateRuntimeAnswer(raw, testOllamaProviderInfo()); len(errors) != 0 {
		t.Fatalf("base or external URL rejected: %+v", errors)
	}
	if errors := ValidateRuntimeAnswer("POST /v1/chat/completions", ProviderInfoResult{}); len(errors) != 0 {
		t.Fatalf("validator must not run without provider evidence: %+v", errors)
	}
}

func TestValidateRuntimeAnswerRejectsSchemeMismatch(t *testing.T) {
	errors := ValidateRuntimeAnswer("GET https://localhost:11434/api/ps", testOllamaProviderInfo())
	if len(errors) != 1 || !strings.Contains(errors[0], "scheme_mismatch") {
		t.Fatalf("scheme mismatch was not rejected: %+v", errors)
	}
}

func containsRuntimeError(errors []string, code string) bool {
	for _, item := range errors {
		if strings.Contains(item, code) {
			return true
		}
	}
	return false
}
