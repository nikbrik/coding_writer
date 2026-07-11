package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeBaseURLStripsOpenAIPath(t *testing.T) {
	if got := NormalizeBaseURL("http://127.0.0.1:11434/v1"); got != "http://127.0.0.1:11434" {
		t.Fatalf("bad base URL: %s", got)
	}
}

func TestClientStatusLoadAndUnload(t *testing.T) {
	var generatePayloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.31.1"}`))
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3.5:9b","size":6594474711,"details":{"parameter_size":"9.7B","quantization_level":"Q4_K_M"}}]}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3.5:9b","size_vram":1234,"expires_at":"2026-07-09T18:00:00Z"}]}`))
		case "/api/generate":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			generatePayloads = append(generatePayloads, payload)
			_, _ = w.Write([]byte(`{"done":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL + "/v1")
	status, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != "0.31.1" || len(status.Models) != 1 || len(status.Running) != 1 {
		t.Fatalf("bad status: %+v", status)
	}
	if err := client.Load(context.Background(), "qwen3.5:9b", "1h"); err != nil {
		t.Fatal(err)
	}
	if err := client.Unload(context.Background(), "qwen3.5:9b"); err != nil {
		t.Fatal(err)
	}
	if len(generatePayloads) != 2 {
		t.Fatalf("expected load and unload payloads, got %+v", generatePayloads)
	}
	if generatePayloads[0]["keep_alive"] != "1h" || generatePayloads[1]["keep_alive"] != float64(0) {
		t.Fatalf("bad keep_alive payloads: %+v", generatePayloads)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	if !IsLoopbackAddr("127.0.0.1:8765") || !IsLoopbackAddr("localhost:8765") {
		t.Fatal("loopback addr not detected")
	}
	if IsLoopbackAddr("0.0.0.0:8765") {
		t.Fatal("wildcard addr should not be allowed")
	}
}
