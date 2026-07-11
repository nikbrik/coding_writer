package cli

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/ollama"
)

type ollamaAdminOptions struct {
	Addr      string
	OllamaURL string
	Model     string
}

func ollamaCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ollama",
		Short: "Manage local Ollama models",
	}
	adminOpts := &ollamaAdminOptions{}
	admin := &cobra.Command{
		Use:   "admin",
		Short: "Run local Ollama lifecycle admin UI",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOllamaAdmin(cmd, opts, adminOpts)
		},
	}
	admin.Flags().StringVar(&adminOpts.Addr, "addr", "127.0.0.1:8765", "local admin listen address")
	admin.Flags().StringVar(&adminOpts.OllamaURL, "ollama-url", "", "Ollama native API URL")
	admin.Flags().StringVar(&adminOpts.Model, "model", "", "default model for load/unload actions")
	cmd.AddCommand(admin)
	return cmd
}

func runOllamaAdmin(cmd *cobra.Command, opts *globalOptions, adminOpts *ollamaAdminOptions) error {
	if !ollama.IsLoopbackAddr(adminOpts.Addr) {
		return app.ErrorWithHint(app.CategoryValidation, "unsafe_admin_addr", "Ollama admin must bind to loopback", "use --addr 127.0.0.1:<port>", nil)
	}
	rt, err := newRuntime(cmd.Context(), opts)
	if err != nil {
		return err
	}
	baseURL := strings.TrimSpace(adminOpts.OllamaURL)
	if baseURL == "" {
		baseURL = app.DefaultOllamaBaseURL
		if app.NormalizeProviderID(rt.Config.ActiveProviderID) == app.ProviderOllama && strings.TrimSpace(rt.Config.OpenRouterBaseURL) != "" {
			baseURL = rt.Config.OpenRouterBaseURL
		}
	}
	defaultModel := strings.TrimSpace(adminOpts.Model)
	if defaultModel == "" && app.NormalizeProviderID(rt.Config.ActiveProviderID) == app.ProviderOllama {
		defaultModel = rt.Config.ActiveModel
	}
	if defaultModel == "" {
		defaultModel = "qwen3.5:9b"
	}
	adminServer := newOllamaAdminServer(ollama.NewClient(baseURL), defaultModel)
	server := &http.Server{
		Addr:              adminOpts.Addr,
		Handler:           adminServer.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Ollama admin: http://%s\nOllama API: %s\nDefault model: %s\nPress Ctrl+C to stop.\n", adminOpts.Addr, adminServer.client.BaseURL, defaultModel)
	return server.ListenAndServe()
}

type ollamaAdminServer struct {
	client       ollama.Client
	defaultModel string
}

func newOllamaAdminServer(client ollama.Client, defaultModel string) *ollamaAdminServer {
	return &ollamaAdminServer{client: client, defaultModel: defaultModel}
}

func (s *ollamaAdminServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/load", s.handleLoad)
	mux.HandleFunc("/api/unload", s.handleUnload)
	return mux
}

func (s *ollamaAdminServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ollamaAdminTemplate.Execute(w, map[string]string{
		"BaseURL":      s.client.BaseURL,
		"DefaultModel": s.defaultModel,
	})
}

func (s *ollamaAdminServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	status, err := s.client.Status(r.Context())
	if err != nil {
		writeOllamaAdminError(w, err)
		return
	}
	writeOllamaAdminJSON(w, status)
}

func (s *ollamaAdminServer) handleLoad(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	model := requestValue(r, "model")
	if model == "" {
		model = s.defaultModel
	}
	keepAlive := requestValue(r, "keep_alive")
	if keepAlive == "" {
		keepAlive = "1h"
	}
	if err := s.client.Load(r.Context(), model, keepAlive); err != nil {
		writeOllamaAdminError(w, err)
		return
	}
	writeOllamaAdminJSON(w, map[string]string{"ok": "true", "model": model, "keep_alive": keepAlive})
}

func (s *ollamaAdminServer) handleUnload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	model := requestValue(r, "model")
	if model == "" {
		model = s.defaultModel
	}
	if err := s.client.Unload(r.Context(), model); err != nil {
		writeOllamaAdminError(w, err)
		return
	}
	writeOllamaAdminJSON(w, map[string]string{"ok": "true", "model": model})
}

func requestValue(r *http.Request, key string) string {
	_ = r.ParseForm()
	return strings.TrimSpace(r.FormValue(key))
}

func writeOllamaAdminJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeOllamaAdminError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	appErr := app.AsError(err)
	if appErr.Category == app.CategoryValidation {
		status = http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": appErr.Message, "code": appErr.Code})
}

var ollamaAdminTemplate = template.Must(template.New("ollama-admin").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>cw Ollama Admin</title>
  <style>
    :root { color-scheme: light dark; font-family: Inter, ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
    body { margin: 0; background: #101418; color: #eef2f5; }
    main { max-width: 1120px; margin: 0 auto; padding: 24px; }
    header { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; margin-bottom: 20px; }
    h1 { margin: 0 0 8px; font-size: 26px; font-weight: 680; letter-spacing: 0; }
    .meta { color: #9aa6b2; font-size: 13px; line-height: 1.5; }
    .toolbar { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; }
    button, select, input { border: 1px solid #35414c; background: #18212a; color: #eef2f5; border-radius: 6px; padding: 8px 10px; font: inherit; }
    button { cursor: pointer; }
    button:hover { background: #22303b; }
    button.danger { border-color: #754046; color: #ffd7d7; }
    button.primary { border-color: #2b6d8f; color: #d9f3ff; }
    section { border-top: 1px solid #25313b; padding-top: 18px; margin-top: 18px; }
    table { width: 100%; border-collapse: collapse; }
    th, td { text-align: left; border-bottom: 1px solid #25313b; padding: 10px 8px; vertical-align: top; font-size: 14px; }
    th { color: #9aa6b2; font-weight: 600; }
    code { color: #b7e2ff; }
    .pill { display: inline-block; border: 1px solid #3e4c57; border-radius: 999px; padding: 2px 8px; font-size: 12px; color: #b8c4ce; }
    .running { color: #94f0b3; }
    .stopped { color: #a6b0ba; }
    .status { color: #b7e2ff; white-space: pre-wrap; }
    .error { color: #ffb4b4; white-space: pre-wrap; }
    .small { color: #9aa6b2; font-size: 12px; }
    @media (max-width: 760px) {
      main { padding: 16px; }
      header { display: block; }
      table, thead, tbody, tr, th, td { display: block; }
      thead { display: none; }
      td { border-bottom: 0; padding: 6px 0; }
      tr { border-bottom: 1px solid #25313b; padding: 10px 0; }
    }
  </style>
</head>
<body>
  <main>
    <header>
      <div>
        <h1>cw Ollama Admin</h1>
        <div class="meta">
          Ollama API: <code>{{.BaseURL}}</code><br>
          Default model: <code id="default-model">{{.DefaultModel}}</code><br>
          Local UI only. Chat proof still goes through <code>cw</code>.
        </div>
      </div>
      <div class="toolbar">
        <input id="manual-model" value="{{.DefaultModel}}" aria-label="Model">
        <select id="keep-alive" aria-label="Keep alive">
          <option value="15m">15m</option>
          <option value="1h" selected>1h</option>
          <option value="8h">8h</option>
          <option value="24h">24h</option>
        </select>
        <button class="primary" onclick="loadManual()">Load</button>
        <button class="danger" onclick="unloadManual()">Unload</button>
        <button onclick="refresh()">Refresh</button>
      </div>
    </header>

    <div id="error" class="error"></div>

    <section>
      <h2>Installed Models</h2>
      <table>
        <thead>
          <tr><th>Model</th><th>Status</th><th>Size</th><th>Details</th><th>Actions</th></tr>
        </thead>
        <tbody id="models"></tbody>
      </table>
    </section>

    <section>
      <h2>Running Models</h2>
      <table>
        <thead>
          <tr><th>Model</th><th>VRAM</th><th>Expires</th><th>Actions</th></tr>
        </thead>
        <tbody id="running"></tbody>
      </table>
    </section>
  </main>
  <script>
    let lastStatus = null;

    function fmtBytes(value) {
      if (!value) return "-";
      const units = ["B", "KB", "MB", "GB"];
      let n = value;
      let u = 0;
      while (n >= 1024 && u < units.length - 1) { n /= 1024; u++; }
      return n.toFixed(u === 0 ? 0 : 1) + " " + units[u];
    }

    function modelName(item) {
      return item.name || item.model || "";
    }

    function escapeHtml(value) {
      return String(value || "").replace(/[&<>"']/g, ch => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", "\"": "&quot;", "'": "&#39;" }[ch]));
    }

    async function post(path, fields) {
      const error = document.getElementById("error");
      const action = path === "/api/load" ? "Loading model... first load can take a few minutes" : "Unloading model...";
      error.className = "status";
      error.textContent = action;
      const body = new URLSearchParams(fields);
      try {
        const res = await fetch(path, { method: "POST", body });
        const json = await res.json().catch(() => ({}));
        if (!res.ok) throw new Error(json.error || (res.status + " " + res.statusText));
        await refresh();
      } catch (err) {
        error.className = "error";
        error.textContent = err.message;
      }
    }

    async function refresh() {
      const error = document.getElementById("error");
      error.className = "error";
      error.textContent = "";
      try {
        const res = await fetch("/api/status");
        const json = await res.json();
        if (!res.ok) throw new Error(json.error || (res.status + " " + res.statusText));
        lastStatus = json;
        render(json);
      } catch (err) {
        error.textContent = err.message;
      }
    }

    function render(status) {
      const running = new Map((status.running || []).map(item => [modelName(item), item]));
      const models = document.getElementById("models");
      models.innerHTML = "";
      for (const item of status.models || []) {
        const name = modelName(item);
        const active = running.has(name);
        const details = item.details || {};
        const detailText = [details.parameter_size, details.quantization_level, details.family].filter(Boolean).join(" / ");
        models.insertAdjacentHTML("beforeend",
          "<tr>" +
            "<td><code>" + escapeHtml(name) + "</code></td>" +
            "<td class=\"" + (active ? "running" : "stopped") + "\">" + (active ? "running" : "stopped") + "</td>" +
            "<td>" + fmtBytes(item.size) + "</td>" +
            "<td><span class=\"pill\">" + escapeHtml(detailText || "-") + "</span></td>" +
            "<td>" +
              "<button class=\"primary\" onclick=\"loadModel('" + escapeHtml(name) + "')\">Load</button> " +
              "<button class=\"danger\" onclick=\"unloadModel('" + escapeHtml(name) + "')\">Unload</button>" +
            "</td>" +
          "</tr>");
      }
      if (!status.models || status.models.length === 0) {
        models.innerHTML = "<tr><td colspan=\"5\" class=\"small\">No installed models from /api/tags.</td></tr>";
      }

      const runningBody = document.getElementById("running");
      runningBody.innerHTML = "";
      for (const item of status.running || []) {
        const name = modelName(item);
        runningBody.insertAdjacentHTML("beforeend",
          "<tr>" +
            "<td><code>" + escapeHtml(name) + "</code></td>" +
            "<td>" + fmtBytes(item.size_vram) + "</td>" +
            "<td>" + escapeHtml(item.expires_at || "-") + "</td>" +
            "<td><button class=\"danger\" onclick=\"unloadModel('" + escapeHtml(name) + "')\">Unload</button></td>" +
          "</tr>");
      }
      if (!status.running || status.running.length === 0) {
        runningBody.innerHTML = "<tr><td colspan=\"4\" class=\"small\">No loaded models from /api/ps.</td></tr>";
      }
    }

    function loadModel(model) {
      return post("/api/load", { model, keep_alive: document.getElementById("keep-alive").value });
    }

    function unloadModel(model) {
      return post("/api/unload", { model });
    }

    function loadManual() {
      return loadModel(document.getElementById("manual-model").value);
    }

    function unloadManual() {
      return unloadModel(document.getElementById("manual-model").value);
    }

    refresh();
    setInterval(refresh, 5000);
  </script>
</body>
</html>`))
