package process

import (
	"strings"
	"testing"
)

func TestProviderInfoToolDefinitionIsStrictAndReadOnly(t *testing.T) {
	definition := ProviderInfoToolDefinition()
	if definition.Function.Name != ProviderInfoToolName {
		t.Fatalf("unexpected tool name: %+v", definition)
	}
	if ProviderInfoTurnCapability().Permission != "read" {
		t.Fatalf("provider info must be read-only: %+v", ProviderInfoTurnCapability())
	}
	parameters, ok := definition.Function.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("provider info parameters must be an object: %T", definition.Function.Parameters)
	}
	if additional, ok := parameters["additionalProperties"].(bool); !ok || additional {
		t.Fatalf("provider info schema must reject extra properties: %+v", definition.Function.Parameters)
	}
}

func TestDecodeProviderInfoRequestRejectsUnknownDuplicateAndTrailingData(t *testing.T) {
	valid, err := DecodeProviderInfoRequest(`{"facts":["selected_model","runtime_status"]}`)
	if err != nil || len(valid.Facts) != 2 {
		t.Fatalf("valid request rejected: %+v err=%v", valid, err)
	}
	for _, raw := range []string{
		`{"facts":[]}`,
		`{"facts":["unknown"]}`,
		`{"facts":["connection","connection"]}`,
		`{"facts":["connection"],"extra":true}`,
		`{"facts":["connection"]} {}`,
	} {
		if _, err := DecodeProviderInfoRequest(raw); err == nil {
			t.Fatalf("invalid request accepted: %s", raw)
		}
	}
}

func TestDecodeProviderInfoResultRequiresMetadataAndSingleObject(t *testing.T) {
	valid := `{"isError":false,"tool":"cw__provider_info","observed_at":"2026-07-10T00:00:00Z","selected_model":{"source":"configuration","model":"qwen3.5:9b"}}`
	result, err := DecodeProviderInfoResult(valid)
	if err != nil || !result.HasEvidence() {
		t.Fatalf("valid result rejected: %+v err=%v", result, err)
	}
	for _, raw := range []string{
		`{"isError":false,"tool":"other","observed_at":"2026-07-10T00:00:00Z"}`,
		`{"isError":false,"tool":"cw__provider_info","observed_at":""}`,
		valid + ` {}`,
	} {
		if _, err := DecodeProviderInfoResult(raw); err == nil || !strings.Contains(err.Error(), "provider_info_result") {
			t.Fatalf("invalid result accepted: %s err=%v", raw, err)
		}
	}
}
