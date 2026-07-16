package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/mcp"
	"github.com/nikbrik/coding_writer/internal/memory"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/rag"
)

func moveRuntimeTaskToDone(t *testing.T, rt *runtime) app.TaskState {
	t.Helper()
	if _, err := rt.Tasks.Start("done task"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.RecordAcceptedValidation("ready_for_done", nil); err != nil {
		t.Fatal(err)
	}
	state, err := rt.Tasks.Move(app.StageDone)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestChatAuditEventsSinceReturnsOnlyCurrentTurn(t *testing.T) {
	storageDir := t.TempDir()
	store := process.NewAuditStore(storageDir)
	before := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	turnStartedAt := before.Add(time.Second)
	for _, event := range []process.ProcessAuditEvent{
		{SessionID: "session_current", Decision: "llm_call", CreatedAt: before},
		{SessionID: "session_other", Decision: "llm_call", CreatedAt: turnStartedAt.Add(time.Second)},
		{SessionID: "session_current", Decision: "turn_route_accepted", CreatedAt: turnStartedAt.Add(time.Second)},
		{SessionID: "session_current", Decision: "accepted", CreatedAt: turnStartedAt.Add(2 * time.Second)},
	} {
		if err := store.Save(event); err != nil {
			t.Fatal(err)
		}
	}

	events := chatAuditEventsSince(storageDir, "session_current", nil, turnStartedAt)
	if len(events) != 2 || events[0].Decision != "turn_route_accepted" || events[1].Decision != "accepted" {
		t.Fatalf("expected only current-turn audit events, got %#v", events)
	}
}

type blockingChatProvider struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once

	mu        sync.Mutex
	chatCalls int
}

func newBlockingChatProvider() *blockingChatProvider {
	return &blockingChatProvider{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (p *blockingChatProvider) ListModels(ctx context.Context) ([]string, error) {
	return []string{"fake/model"}, nil
}

func (p *blockingChatProvider) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	if req.Purpose != providers.PurposeChat {
		return providers.NewFakeProvider().Complete(ctx, req)
	}
	p.mu.Lock()
	p.chatCalls++
	call := p.chatCalls
	p.mu.Unlock()
	if call == 1 {
		p.once.Do(func() { close(p.started) })
		select {
		case <-ctx.Done():
			return providers.CompletionResponse{}, ctx.Err()
		case <-p.release:
		}
	}
	return providers.CompletionResponse{
		Message: app.ChatMessage{
			ID:      app.NewID("msg"),
			Role:    app.RoleAssistant,
			Content: `{"stage":"execution","summary":"trusted evidence accepted","deliverable":"prepared output","current_step":"review trusted evidence","completed_steps":["review trusted evidence"],"next_step":"","changed_artifacts":["artifact.txt"],"verification":["go version"],"blockers":[],"next_signal":"ready_for_validation"}`,
		},
		Model:      req.Model,
		ProviderID: "blocking_fake",
	}, nil
}

func (p *blockingChatProvider) ChatCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.chatCalls
}

type fakeCommandRunner struct {
	paths map[string]bool
	runs  []string
}

func (r *fakeCommandRunner) LookPath(file string) (string, error) {
	if r.paths[file] {
		return "/fake/bin/" + file, nil
	}
	return "", os.ErrNotExist
}

func (r *fakeCommandRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.runs = append(r.runs, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	if name == "ollama" && len(args) > 0 && args[0] == "list" {
		return rag.DefaultModel + ":latest\n", nil
	}
	return "ok\n", nil
}

type flakyOllamaRunner struct {
	paths     map[string]bool
	runs      []string
	listCalls int
}

func (r *flakyOllamaRunner) LookPath(file string) (string, error) {
	if r.paths[file] {
		return "/fake/bin/" + file, nil
	}
	return "", os.ErrNotExist
}

func (r *flakyOllamaRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.runs = append(r.runs, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	if name == "ollama" && len(args) > 0 && args[0] == "list" {
		r.listCalls++
		if r.listCalls == 1 {
			return "could not connect to ollama\n", fmt.Errorf("exit status 1")
		}
		return rag.DefaultModel + ":latest\n", nil
	}
	if name == "brew" && strings.Join(args, " ") == "list --versions ollama" {
		return "ollama 0.9.0\n", nil
	}
	if name == "brew" && strings.Join(args, " ") == "services start ollama" {
		return "started\n", nil
	}
	return "ok\n", nil
}

type fakeRAGEmbedder struct {
	model string
}

func (e fakeRAGEmbedder) Provider() string { return "fake" }
func (e fakeRAGEmbedder) Model() string    { return e.model }
func (e fakeRAGEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, 0, len(texts))
	for _, text := range texts {
		normalized := strings.ToLower(text)
		vec := []float64{1, 0, 0}
		if strings.Contains(normalized, "embedding") || strings.Contains(normalized, "vector") {
			vec = []float64{0, 1, 0}
		}
		if strings.Contains(normalized, "chunk") || strings.Contains(normalized, "section") {
			vec = []float64{0, 0, 1}
		}
		out = append(out, vec)
	}
	return out, nil
}

type deadlineCheckingRAGRunner struct {
	sawList bool
}

func (r *deadlineCheckingRAGRunner) LookPath(file string) (string, error) {
	if file == "ollama" {
		return "/fake/bin/ollama", nil
	}
	return "", os.ErrNotExist
}

func (r *deadlineCheckingRAGRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "ollama" && len(args) > 0 && args[0] == "list" {
		r.sawList = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 3*time.Second {
			return "", fmt.Errorf("ollama list missing short deadline")
		}
		return rag.DefaultModel + ":latest\n", nil
	}
	return "", nil
}

type nonHomebrewOllamaRunner struct {
	runs []string
}

func (r *nonHomebrewOllamaRunner) LookPath(file string) (string, error) {
	if file == "ollama" || file == "brew" {
		return "/fake/bin/" + file, nil
	}
	return "", os.ErrNotExist
}

func (r *nonHomebrewOllamaRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	run := strings.TrimSpace(name + " " + strings.Join(args, " "))
	r.runs = append(r.runs, run)
	if run == "brew list --versions ollama" {
		return "", fmt.Errorf("not installed by Homebrew")
	}
	return "ok\n", nil
}

func TestChatTurnsSerializeAndBlockStaleStateMutation(t *testing.T) {
	t.Setenv("ASSISTANT_LLM_VALIDATION", "off")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	provider := newBlockingChatProvider()
	rt.Provider = provider
	if _, err := rt.Tasks.Start("serialize terminal turn"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.MoveWithPlanningOutput("verify task", []string{"trusted evidence is reviewed"}, []string{"review trusted evidence"}, nil, app.StageExecution); err != nil {
		t.Fatal(err)
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := runChatExchange(context.Background(), rt, "session_overlap", "continue execution", false, true, "go version")
		firstErr <- err
	}()
	select {
	case <-provider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first turn did not reach provider")
	}

	secondErr := make(chan error, 1)
	go func() {
		_, err := runChatExchange(context.Background(), rt, "session_overlap", "verify and finish", false, true, "")
		secondErr <- err
	}()
	select {
	case err := <-secondErr:
		t.Fatalf("second turn completed while first turn was still mutating state: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if calls := provider.ChatCalls(); calls != 1 {
		t.Fatalf("overlapping turn reached provider before lock release; chat calls=%d", calls)
	}

	close(provider.release)
	if err := <-firstErr; err != nil {
		t.Fatalf("first turn failed: %v", err)
	}
	if err := <-secondErr; err != nil {
		t.Fatalf("second turn should act on fresh post-first state, got %v", err)
	}
	if calls := provider.ChatCalls(); calls != 1 {
		t.Fatalf("fresh queued second turn should not call stale execution provider, chat calls=%d", calls)
	}
	state, err := rt.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	if state.Stage != app.StageDone {
		t.Fatalf("queued turns should complete task without stale execution mutation, got stage %s", state.Stage)
	}
	_, err = runChatExchange(context.Background(), rt, "session_overlap", "implement another change", false, true, "")
	if app.AsError(err).Code != "task_done" {
		t.Fatalf("terminal task should reject later mutation, got %v", err)
	}
	if calls := provider.ChatCalls(); calls != 1 {
		t.Fatalf("terminal mutation attempt should not call provider, chat calls=%d", calls)
	}
}

func TestSlashHelpNewResumeAndPendingGuard(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	help, err := handleSlashResult(context.Background(), io.Discard, rt, "session_current", "/")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/new", "/resume <session_id>", "/task <task_id>", "/task resume", "/profile create <id>"} {
		if !strings.Contains(help.Output, want) {
			t.Fatalf("help missing %q:\n%s", want, help.Output)
		}
	}
	if _, err := rt.Tasks.Start("pending task"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SavePendingPlanningProposal("summary", []string{"criteria"}, []string{"step"}, nil); err != nil {
		t.Fatal(err)
	}
	blocked, err := handleSlashResult(context.Background(), io.Discard, rt, "session_current", "/new")
	if err != nil {
		t.Fatal(err)
	}
	if blocked.PendingBlocked == "" || !strings.Contains(blocked.Output, "pending planning") {
		t.Fatalf("pending guard did not block /new: %+v", blocked)
	}
	if _, err := rt.Tasks.RejectPendingPlanningProposal(); err != nil {
		t.Fatal(err)
	}
	next, err := handleSlashResult(context.Background(), io.Discard, rt, "session_current", "/new")
	if err != nil {
		t.Fatal(err)
	}
	if next.ActiveSessionID == "" || next.ActiveSessionID == "session_current" {
		t.Fatalf("/new did not return new session: %+v", next)
	}
	if next.ActiveTask == nil || next.ActiveTask.LastSessionID == next.ActiveSessionID {
		t.Fatalf("/new should not persist blank session into task metadata: %+v", next.ActiveTask)
	}
	blankListed, err := handleSlashResult(context.Background(), io.Discard, rt, next.ActiveSessionID, "/resume")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(blankListed.Output, next.ActiveSessionID) {
		t.Fatalf("/resume should not list blank /new session: %s", blankListed.Output)
	}
	if _, _, err := memory.NewManager(storageDir).SaveShortExchange(context.Background(), "session_old", "", "", "Починить TUI resume picker", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := memory.UpdateSessionDescription(storageDir, "session_old", "Починить TUI resume picker"); err != nil {
		t.Fatal(err)
	}
	listed, err := handleSlashResult(context.Background(), io.Discard, rt, next.ActiveSessionID, "/resume")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed.Output, "Починить TUI resume picker") || !strings.Contains(listed.Output, "Started ") {
		t.Fatalf("/resume list missing session description: %s", listed.Output)
	}
	resumed, err := handleSlashResult(context.Background(), io.Discard, rt, next.ActiveSessionID, "/resume session_old")
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ActiveSessionID != "session_old" || resumed.ActiveTask == nil || resumed.ActiveTask.LastSessionID != "session_old" {
		t.Fatalf("/resume did not switch session only: %+v", resumed)
	}
}

func TestRAGSetupRequiresApprovalThenIndexesWorkspace(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# RAG\n\nEmbeddings power vector search.\n\n## Chunking\n\nSections keep metadata."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	oldEmbedder := newRAGEmbedder
	fakeRunner := &fakeCommandRunner{paths: map[string]bool{"ollama": true, "brew": true}}
	ragRunner = fakeRunner
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() {
		ragRunner = oldRunner
		newRAGEmbedder = oldEmbedder
	})

	pending, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "setup"})
	if err != nil {
		t.Fatal(err)
	}
	if pending.PendingRAG == nil || pending.PendingRAG.Action != "setup" {
		t.Fatalf("/rag setup should require interactive approval: %+v", pending)
	}

	confirmed, err := runRAGPendingAction(context.Background(), io.Discard, rt, *pending.PendingRAG)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"rag setup started", "ollama pull " + rag.DefaultModel, "embedding smoke test passed", "rag setup complete", "RAG index pipeline", "accepted files: 1", "chunking: fixed + structural", "embeddings generated:", "storage: JSONL", "RAG index ready"} {
		if !strings.Contains(confirmed.Output, want) {
			t.Fatalf("setup output missing %q:\n%s", want, confirmed.Output)
		}
	}
	if !rt.Config.RAG.Enabled || rt.Config.RAG.Model != rag.DefaultModel {
		t.Fatalf("setup should enable RAG config: %+v", rt.Config.RAG)
	}
	manifest, err := (rag.Store{Root: filepath.Join(workspace, ".codingwriter")}).LoadManifest(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Documents != 1 || manifest.Strategies[rag.StrategyFixed].Chunks == 0 || manifest.Strategies[rag.StrategyStructural].Chunks == 0 {
		t.Fatalf("bad manifest: %+v", manifest)
	}
	joinedRuns := strings.Join(fakeRunner.runs, "\n")
	if !strings.Contains(joinedRuns, "ollama pull "+rag.DefaultModel) {
		t.Fatalf("setup did not pull model, runs=%v", fakeRunner.runs)
	}
	if !strings.Contains(joinedRuns, "ollama list") {
		t.Fatalf("setup did not verify ollama reachability, runs=%v", fakeRunner.runs)
	}
}

func TestRAGSetupStartsHomebrewOllamaServiceWhenUnreachable(t *testing.T) {
	oldRunner := ragRunner
	oldEmbedder := newRAGEmbedder
	fakeRunner := &flakyOllamaRunner{paths: map[string]bool{"ollama": true, "brew": true}}
	ragRunner = fakeRunner
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() {
		ragRunner = oldRunner
		newRAGEmbedder = oldEmbedder
	})

	out, err := ensureRAGSetup(context.Background())
	if err != nil {
		t.Fatalf("setup should retry after starting service: %v\n%s", err, out)
	}
	for _, want := range []string{"starting/verifying ollama", "brew services start ollama", "ollama service start requested", "ollama reachable", "ollama pull " + rag.DefaultModel, "embedding smoke test passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup output missing %q:\n%s", want, out)
		}
	}
	joinedRuns := strings.Join(fakeRunner.runs, "\n")
	firstList := strings.Index(joinedRuns, "ollama list")
	serviceStart := strings.Index(joinedRuns, "brew services start ollama")
	lastList := strings.LastIndex(joinedRuns, "ollama list")
	pull := strings.Index(joinedRuns, "ollama pull "+rag.DefaultModel)
	if firstList < 0 || serviceStart < 0 || lastList <= firstList || pull < lastList {
		t.Fatalf("unexpected setup command order:\n%s", joinedRuns)
	}
}

func TestRAGIndexPreservesDisabledState(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# RAG\n\nEmbeddings power vector search."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.RAG.Enabled = false
	rt.Config.RAG.Model = rag.DefaultModel

	oldEmbedder := newRAGEmbedder
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() { newRAGEmbedder = oldEmbedder })

	indexed, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "index"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG index pipeline", "scanning workspace", "filtering files", "extracting text", "accepted files: 1", "text corpus:", "chunking fixed:", "chunking structural:", "embeddings generated:", "saving JSONL index", "writing comparison report", "RAG index ready", "store: .codingwriter/rag/"} {
		if !strings.Contains(indexed.Output, want) {
			t.Fatalf("index output missing %q:\n%s", want, indexed.Output)
		}
	}
	if rt.Config.RAG.Enabled {
		t.Fatalf("/rag index should preserve disabled automatic retrieval: %+v", rt.Config.RAG)
	}
	if _, err := (rag.Store{Root: filepath.Join(workspace, ".codingwriter")}).LoadManifest(workspace); err != nil {
		t.Fatalf("/rag index should still write an index: %v", err)
	}
	report, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "report"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Chunking comparison", "fixed:", "structural:", "default search strategy: structural", "Observation:"} {
		if !strings.Contains(report.Output, want) {
			t.Fatalf("report output missing %q:\n%s", want, report.Output)
		}
	}
}

func TestRAGSearchFallsBackToLexicalWhenModelMissing(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# Trusted verification\n\ntrusted verification uses local evidence."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	storeRoot := filepath.Join(workspace, ".codingwriter")
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: storeRoot}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	ragRunner = &nonHomebrewOllamaRunner{}
	t.Cleanup(func() { ragRunner = oldRunner })

	status := ragStatusText(context.Background(), rt)
	for _, want := range []string{"index: ready", "model: bge-m3 missing", "reason: model missing: bge-m3", "next: /rag setup"} {
		if !strings.Contains(status, want) {
			t.Fatalf("missing-model status output missing %q:\n%s", want, status)
		}
	}

	out, err := ragSearchText(context.Background(), rt, "trusted verification", "enhanced")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG search", "mode: lexical_fallback", "reason: embedding model missing", "warning: semantic unavailable: embedding model missing", "notes.md", "score"} {
		if !strings.Contains(out, want) {
			t.Fatalf("fallback search output missing %q:\n%s", want, out)
		}
	}
}

func TestRAGSearchMissingIndexShowsNextAction(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	out, err := ragSearchText(context.Background(), rt, "trusted verification", "enhanced")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG search", "mode: skipped", "warning: index missing", "next: /rag index"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing-index search output missing %q:\n%s", want, out)
		}
	}
}

func TestRAGSearchRawCompareAndSettings(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# Trusted verification\n\ntrusted verification uses local evidence.\n\n## RAG\n\nretrieval context uses chunks."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.ActiveModel = "fake/model"
	rt.Config.OpenRouterBaseURL = "http://127.0.0.1:11434/v1"
	rt.Provider = providers.NewFakeProvider()
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: filepath.Join(workspace, ".codingwriter")}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}
	rt.Config.RAG.Model = rag.DefaultModel
	oldRunner := ragRunner
	ragRunner = &fakeCommandRunner{paths: map[string]bool{"ollama": true}}
	t.Cleanup(func() { ragRunner = oldRunner })
	oldEmbedder := newRAGEmbedder
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() { newRAGEmbedder = oldEmbedder })

	raw, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "search", "--raw", "trusted", "verification"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG search", "profile: raw"} {
		if !strings.Contains(raw.Output, want) {
			t.Fatalf("raw search missing %q:\n%s", want, raw.Output)
		}
	}

	compare, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "search", "--compare", "trusted", "verification"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG comparison", "RAW", "ENHANCED", "rewritten_query:", "reranker:"} {
		if !strings.Contains(compare.Output, want) {
			t.Fatalf("compare output missing %q:\n%s", want, compare.Output)
		}
	}

	settings, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "settings"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RAG settings", "rewrite: on", "rerank: off", "top_k_before:"} {
		if !strings.Contains(settings.Output, want) {
			t.Fatalf("settings output missing %q:\n%s", want, settings.Output)
		}
	}

	changed, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "settings", "min-score", "0.10"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(changed.Output, "min_score: 0.10") {
		t.Fatalf("settings change did not persist:\n%s", changed.Output)
	}
	if rt.Config.ActiveModel != "fake/model" {
		t.Fatalf("/rag settings should preserve active model, got %q", rt.Config.ActiveModel)
	}
	if rt.Config.OpenRouterBaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("/rag settings should preserve runtime base URL, got %q", rt.Config.OpenRouterBaseURL)
	}
	persisted, err := rt.ConfigMgr.Load()
	if err != nil {
		t.Fatal(err)
	}
	if persisted.OpenRouterBaseURL != app.DefaultOpenRouterBaseURL {
		t.Fatalf("/rag settings should not persist one-shot base URL, got %q", persisted.OpenRouterBaseURL)
	}
	rejected, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "settings", "top-k-after", "999"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rejected.Output, "RAG settings unchanged") {
		t.Fatalf("invalid setting should be rejected:\n%s", rejected.Output)
	}
}

func TestRetrieveRAGForChatUsesEnhancedMetadata(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# Trusted verification\n\ntrusted verification uses local evidence."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.RAG.Enabled = true
	rt.Config.RAG.Model = rag.DefaultModel
	rt.Config.ActiveModel = "fake/model"
	rt.Provider = providers.NewFakeProvider()
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: filepath.Join(workspace, ".codingwriter")}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}
	oldRunner := ragRunner
	ragRunner = &fakeCommandRunner{paths: map[string]bool{"ollama": true}}
	t.Cleanup(func() { ragRunner = oldRunner })
	oldEmbedder := newRAGEmbedder
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() { newRAGEmbedder = oldEmbedder })

	ctx, warnings := retrieveRAGForChat(context.Background(), rt, "где проверки", "trusted verification", false)
	if ctx.SearchQuery == "" || ctx.TopKBefore == 0 || ctx.Reranker == "" {
		t.Fatalf("expected enhanced RAG metadata: ctx=%+v warnings=%v", ctx, warnings)
	}
	if ctx.SearchQuery != "trusted verification" {
		t.Fatalf("router query was not used: %+v", ctx)
	}
	calls := rt.Provider.(*providers.FakeProvider).SnapshotCalls()
	for _, call := range calls {
		for _, message := range call.Messages {
			if strings.Contains(message.Content, "rewrite user questions into search queries") {
				t.Fatalf("automatic RAG retrieval performed a separate rewrite call: %+v", call)
			}
		}
	}
	if len(calls) != 0 {
		t.Fatalf("reranker must stay off unless rerank_enabled=true: %+v", calls)
	}
}

func TestFlexibleFloatAcceptsNumberOrString(t *testing.T) {
	var fromNumber flexibleFloat
	if err := json.Unmarshal([]byte(`0.87`), &fromNumber); err != nil {
		t.Fatal(err)
	}
	if fromNumber.Value != 0.87 {
		t.Fatalf("number relevance parsed as %v", fromNumber.Value)
	}
	var fromString flexibleFloat
	if err := json.Unmarshal([]byte(`"0.91"`), &fromString); err != nil {
		t.Fatal(err)
	}
	if fromString.Value != 0.91 {
		t.Fatalf("string relevance parsed as %v", fromString.Value)
	}
	var fromLabel flexibleFloat
	if err := json.Unmarshal([]byte(`"high"`), &fromLabel); err != nil {
		t.Fatal(err)
	}
	if fromLabel.Value != 0 {
		t.Fatalf("label relevance should not override score, got %v", fromLabel.Value)
	}
}

func TestFlexibleBoolAcceptsBooleanOrString(t *testing.T) {
	var fromBool flexibleBool
	if err := json.Unmarshal([]byte(`true`), &fromBool); err != nil {
		t.Fatal(err)
	}
	if !fromBool.Value {
		t.Fatal("boolean preserved_intent parsed as false")
	}
	var fromString flexibleBool
	if err := json.Unmarshal([]byte(`"true"`), &fromString); err != nil {
		t.Fatal(err)
	}
	if !fromString.Value {
		t.Fatal("string preserved_intent parsed as false")
	}
}

func TestRAGStatusUsesShortOllamaListTimeout(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	fakeRunner := &deadlineCheckingRAGRunner{}
	ragRunner = fakeRunner
	t.Cleanup(func() { ragRunner = oldRunner })

	out := ragStatusText(context.Background(), rt)
	if !fakeRunner.sawList {
		t.Fatal("status should query ollama list when ollama is available")
	}
	if !strings.Contains(out, "Ollama: reachable") || !strings.Contains(out, "model: bge-m3 ready") || !strings.Contains(out, "embedding: ok") {
		t.Fatalf("unexpected status output:\n%s", out)
	}
}

func TestRAGStatusShowsReadyIndexAndEmbeddings(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("# RAG\n\nEmbeddings power vector search."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.RAG.Enabled = true
	rt.Config.RAG.Model = rag.DefaultModel
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: filepath.Join(workspace, ".codingwriter")}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	ragRunner = &fakeCommandRunner{paths: map[string]bool{"ollama": true}}
	t.Cleanup(func() { ragRunner = oldRunner })

	out := ragStatusText(context.Background(), rt)
	for _, want := range []string{"RAG: on", "Ollama: reachable", "model: bge-m3 ready", "embedding: ok", "index: ready", "workspace: " + workspace, "documents: 1", "fixed chunks:", "structural chunks:", "embeddings: ready", "store: .codingwriter/rag/", "default strategy: structural", "last indexed:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestRAGResetIndexRequiresApprovalThenDeletes(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# RAG\n\nChunk metadata and embeddings."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	storeRoot := filepath.Join(workspace, ".codingwriter")
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: storeRoot}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}

	pending, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "reset", "index"})
	if err != nil {
		t.Fatal(err)
	}
	if pending.PendingRAG == nil || pending.PendingRAG.Action != "reset index" {
		t.Fatalf("/rag reset index should require approval: %+v", pending)
	}
	if _, err := (rag.Store{Root: storeRoot}).LoadManifest(workspace); err != nil {
		t.Fatalf("index should still exist before approval: %v", err)
	}

	if _, err := runRAGPendingAction(context.Background(), io.Discard, rt, *pending.PendingRAG); err != nil {
		t.Fatal(err)
	}
	if _, err := (rag.Store{Root: storeRoot}).LoadManifest(workspace); err == nil {
		t.Fatal("index should be deleted after approval")
	}
}

func TestRAGOnRequiresUsableIndexAndModel(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	fakeRunner := &fakeCommandRunner{paths: map[string]bool{"ollama": true}}
	ragRunner = fakeRunner
	t.Cleanup(func() { ragRunner = oldRunner })

	blocked, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "on"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(blocked.Output, "RAG cannot turn on") || !strings.Contains(blocked.Output, "index missing") {
		t.Fatalf("/rag on should reject missing index:\n%s", blocked.Output)
	}
	if rt.Config.RAG.Enabled {
		t.Fatalf("/rag on should keep RAG disabled without usable index: %+v", rt.Config.RAG)
	}

	if err := os.WriteFile(filepath.Join(workspace, "notes.md"), []byte("# RAG\n\nEmbeddings power vector search."), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: filepath.Join(workspace, ".codingwriter")}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}
	enabled, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "on"})
	if err != nil {
		t.Fatal(err)
	}
	if enabled.Output != "RAG: on" || !rt.Config.RAG.Enabled {
		t.Fatalf("/rag on should enable with usable model and index: output=%q config=%+v", enabled.Output, rt.Config.RAG)
	}
}

func TestRAGDeleteDoesNotUninstallNonHomebrewOllama(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	oldRunner := ragRunner
	fakeRunner := &nonHomebrewOllamaRunner{}
	ragRunner = fakeRunner
	t.Cleanup(func() { ragRunner = oldRunner })

	pending, err := handleRAGSlashResult(context.Background(), rt, []string{"/rag", "delete"})
	if err != nil {
		t.Fatal(err)
	}
	if pending.PendingRAG == nil || pending.PendingRAG.Confirm != "DELETE RAG" {
		t.Fatalf("/rag delete should require typed confirmation: %+v", pending.PendingRAG)
	}
	confirmed, err := runRAGPendingAction(context.Background(), io.Discard, rt, *pending.PendingRAG)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(fakeRunner.runs, "\n"), "brew uninstall ollama") {
		t.Fatalf("delete should not uninstall non-Homebrew Ollama, runs=%v", fakeRunner.runs)
	}
	if !strings.Contains(confirmed.Output, "manual Ollama uninstall required") {
		t.Fatalf("delete should warn about manual Ollama uninstall:\n%s", confirmed.Output)
	}
}

func TestRetrieveRAGForChatWarnsOnStaleIndex(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	notePath := filepath.Join(workspace, "notes.md")
	if err := os.WriteFile(notePath, []byte("# RAG\n\nEmbeddings power vector search."), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.RAG.Enabled = true
	rt.Config.RAG.Model = rag.DefaultModel
	if _, err := rag.BuildIndex(context.Background(), rag.IndexOptions{WorkspaceRoot: workspace, StorageRoot: filepath.Join(workspace, ".codingwriter")}, fakeRAGEmbedder{model: rag.DefaultModel}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notePath, []byte("# RAG\n\nChanged after indexing."), 0o644); err != nil {
		t.Fatal(err)
	}

	oldEmbedder := newRAGEmbedder
	newRAGEmbedder = func(model string) rag.Embedder { return fakeRAGEmbedder{model: model} }
	t.Cleanup(func() { newRAGEmbedder = oldEmbedder })

	ctx, warnings := retrieveRAGForChat(context.Background(), rt, "embedding search", "embedding search", false)
	if !strings.Contains(ctx.Warning, "stale index") {
		t.Fatalf("RAG context should warn about stale index: %+v", ctx)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "next: /rag index") {
		t.Fatalf("timeline warnings should suggest reindex: %v", warnings)
	}
}

func TestMCPSlashAddListAndRemoveServer(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}

	added, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp add github-api --command python3 --arg /tmp/server.py --allow-tool github_repo_info --auto-approve")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(added.Output, "mcp server registered: github-api") {
		t.Fatalf("unexpected add output: %q", added.Output)
	}
	if len(rt.Config.MCPServers) != 1 || rt.Config.MCPServers[0].Name != "github-api" || len(rt.Config.MCPServers[0].Tools) != 1 {
		t.Fatalf("server not persisted in runtime config: %+v", rt.Config.MCPServers)
	}
	if !rt.Config.MCPServers[0].Tools[0].AutoApprove {
		t.Fatalf("auto approve not applied: %+v", rt.Config.MCPServers[0].Tools[0])
	}

	listed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mcp servers:", "github-api", "github_repo_info", "/mcp remove"} {
		if !strings.Contains(listed.Output, want) {
			t.Fatalf("list output missing %q:\n%s", want, listed.Output)
		}
	}

	removed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp remove github-api")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(removed.Output, "mcp server removed: github-api") || len(rt.Config.MCPServers) != 0 {
		t.Fatalf("remove failed: output=%q config=%+v", removed.Output, rt.Config.MCPServers)
	}
}

func TestMCPSlashAllowPersistsToolPolicy(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp add filesystem --command npx --arg -y --arg @modelcontextprotocol/server-filesystem --arg .data/day20"); err != nil {
		t.Fatal(err)
	}
	allowed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp allow filesystem write_file --permission write --approval auto --path-prefix .data/day20")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(allowed.Output, "permission=write approval=auto") {
		t.Fatalf("unexpected allow output: %q", allowed.Output)
	}
	if len(rt.Config.MCPServers) != 1 || len(rt.Config.MCPServers[0].Tools) != 1 {
		t.Fatalf("tool policy not persisted: %+v", rt.Config.MCPServers)
	}
	tool := rt.Config.MCPServers[0].Tools[0]
	if tool.Name != "write_file" || tool.Permission != "write" || tool.Approval != "auto" || len(tool.PathPrefixes) != 1 || tool.PathPrefixes[0] != ".data/day20" {
		t.Fatalf("bad tool policy: %+v", tool)
	}
	listed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"filesystem", "enabled", "stdio", "write_file", "paths=.data/day20"} {
		if !strings.Contains(listed.Output, want) {
			t.Fatalf("list output missing %q:\n%s", want, listed.Output)
		}
	}
	if strings.Contains(listed.Output, "usage: /mcp connect <name>") {
		t.Fatalf("list output should not include the long usage line:\n%s", listed.Output)
	}
}

func TestMCPSlashPresetDay20RegistersMultiServerPolicy(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp preset day20")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mcp preset registered: day20", "github", "context7", "playwright", "filesystem"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("preset output missing %q:\n%s", want, res.Output)
		}
	}
	if len(rt.Config.MCPServers) != 4 {
		t.Fatalf("expected 4 preset servers, got %+v", rt.Config.MCPServers)
	}
	byName := map[string]app.MCPServerConfig{}
	for _, server := range rt.Config.MCPServers {
		byName[server.Name] = server
	}
	if got := byName["github"].EnvKeys; len(got) != 1 || got[0] != "GITHUB_PERSONAL_ACCESS_TOKEN" {
		t.Fatalf("github token must be env passthrough only, got %+v", got)
	}
	if !strings.HasSuffix(byName["github"].Command, filepath.Join(".codingwriter", "mcp-bin", "github-mcp-server")) {
		t.Fatalf("github command should use repo-local binary path, got %q", byName["github"].Command)
	}
	filesystemTools := byName["filesystem"].Tools
	if len(filesystemTools) != 1 || filesystemTools[0].Permission != "write" || filesystemTools[0].Approval != "auto" || len(filesystemTools[0].PathPrefixes) != 1 || filesystemTools[0].PathPrefixes[0] != ".data/day20" {
		t.Fatalf("bad filesystem write policy: %+v", filesystemTools)
	}
}

func TestMCPSlashConnectRegistersGenericNPMServer(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp connect context7 npm:@upstash/context7-mcp --allow resolve-library-id,get-library-docs")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "mcp server connected: context7") {
		t.Fatalf("unexpected connect output: %s", res.Output)
	}
	if len(rt.Config.MCPServers) != 1 {
		t.Fatalf("expected 1 server, got %+v", rt.Config.MCPServers)
	}
	server := rt.Config.MCPServers[0]
	if server.Command != "npx" || len(server.Args) != 2 || server.Args[0] != "-y" || server.Args[1] != "@upstash/context7-mcp" {
		t.Fatalf("bad npm source expansion: %+v", server)
	}
	if len(server.Tools) != 2 || server.Tools[0].Approval != "auto" || server.Tools[1].Permission != "read" {
		t.Fatalf("bad compact allow tools: %+v", server.Tools)
	}
}

func TestMCPSlashConnectRegistersWriteToolWithServerArgs(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handleSlashResult(context.Background(), io.Discard, rt, "session_mcp", "/mcp connect filesystem npm:@modelcontextprotocol/server-filesystem --allow write_file:write:auto:.data/day20 -- .data/day20")
	if err != nil {
		t.Fatal(err)
	}
	server := rt.Config.MCPServers[0]
	if got := strings.Join(server.Args, " "); got != "-y @modelcontextprotocol/server-filesystem .data/day20" {
		t.Fatalf("bad server args: %q", got)
	}
	if len(server.Tools) != 1 || server.Tools[0].Permission != "write" || server.Tools[0].Approval != "auto" || len(server.Tools[0].PathPrefixes) != 1 || server.Tools[0].PathPrefixes[0] != ".data/day20" {
		t.Fatalf("bad write policy: %+v", server.Tools)
	}
}

func TestMCPPresetCommandRegistersDay20(t *testing.T) {
	storageDir := t.TempDir()
	cmd := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"mcp", "preset", "day20"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"mcp preset registered: day20", "github", "context7", "playwright", "filesystem"} {
		if !strings.Contains(text, want) {
			t.Fatalf("preset command output missing %q:\n%s", want, text)
		}
	}

	list := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var listOut bytes.Buffer
	list.SetOut(&listOut)
	list.SetErr(io.Discard)
	list.SetArgs([]string{"mcp", "preset", "unknown"})
	if err := list.Execute(); app.AsError(err).Code != "unknown_mcp_preset" {
		t.Fatalf("expected unknown_mcp_preset, got %v", err)
	}
}

func TestMCPConnectCommandRegistersGenericBinaryServer(t *testing.T) {
	storageDir := t.TempDir()
	cmd := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"mcp", "connect", "github", "bin:.codingwriter/mcp-bin/github-mcp-server", "--env", "GITHUB_PERSONAL_ACCESS_TOKEN", "--allow", "search_repositories", "--", "stdio", "--read-only", "--toolsets", "repos"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"mcp server connected: github", "cmd=github-mcp-server", "search_repositories"} {
		if !strings.Contains(text, want) {
			t.Fatalf("connect output missing %q:\n%s", want, text)
		}
	}
}

func TestAppMCPToolRunnerBlocksWriteOutsideAllowedPrefix(t *testing.T) {
	allowedDir := filepath.Join(t.TempDir(), ".data", "day20")
	runner := newAppMCPToolRunner([]app.MCPServerConfig{{
		Name:    "filesystem",
		Enabled: true,
		Tools: []app.MCPToolConfig{{
			Name:         "write_file",
			Permission:   "write",
			Approval:     "auto",
			PathPrefixes: []string{allowedDir},
		}},
	}})
	// Seed the binding directly so this test isolates the policy gate from server discovery.
	appRunner := runner.(*appMCPToolRunner)
	appRunner.bindings = map[string]mcpToolBinding{
		"filesystem__write_file": {
			Server: app.MCPServerConfig{Name: "filesystem"},
			Config: app.MCPToolConfig{Name: "write_file", Permission: "write", Approval: "auto", PathPrefixes: []string{allowedDir}},
			Tool:   mcp.Tool{Name: "write_file"},
		},
	}
	msg, err := appRunner.Run(context.Background(), app.ChatToolCall{
		ID:   "call_1",
		Type: "function",
		Function: app.ChatToolCallFunction{
			Name:      "filesystem__write_file",
			Arguments: `{"path":"../outside.md","content":"no"}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg.Content, "mcp_write_path_denied") {
		t.Fatalf("expected path denial, got %s", msg.Content)
	}
}

func TestMCPRemoveCommandRemovesConfiguredServer(t *testing.T) {
	storageDir := t.TempDir()
	addOpts := &globalOptions{StorageDir: storageDir, Model: "fake/model"}
	add := newRootCommandForInvocation(addOpts, "cw")
	var addOut bytes.Buffer
	add.SetOut(&addOut)
	add.SetErr(io.Discard)
	add.SetArgs([]string{"--storage-dir", storageDir, "mcp", "add", "github-api", "--command", "python3", "--arg", "/tmp/server.py", "--allow-tool", "github_repo_info", "--auto-approve"})
	if err := add.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(addOut.String(), "mcp server registered: github-api") {
		t.Fatalf("unexpected add output: %s", addOut.String())
	}
	loaded, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.MCPServers) != 1 || len(loaded.MCPServers[0].Tools) != 1 {
		t.Fatalf("MCP server was not persisted: %+v", loaded.MCPServers)
	}
	if got := normalizeMCPToolConfig(loaded.MCPServers[0].Tools[0]).Approval; got != mcpToolApprovalAuto {
		t.Fatalf("--auto-approve persisted approval=%q, want auto", got)
	}

	remove := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var removeOut bytes.Buffer
	remove.SetOut(&removeOut)
	remove.SetErr(io.Discard)
	remove.SetArgs([]string{"--storage-dir", storageDir, "mcp", "remove", "github-api"})
	if err := remove.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(removeOut.String(), "mcp server removed: github-api") {
		t.Fatalf("unexpected remove output: %s", removeOut.String())
	}

	removeAgain := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	removeAgain.SetOut(io.Discard)
	removeAgain.SetErr(io.Discard)
	removeAgain.SetArgs([]string{"--storage-dir", storageDir, "mcp", "remove", "github-api"})
	if err := removeAgain.Execute(); app.AsError(err).Code != "mcp_server_missing" {
		t.Fatalf("expected mcp_server_missing after remove, got %v", err)
	}
}

func TestMCPCallTextPrintsRepositoryFields(t *testing.T) {
	result := mcp.ToolResult{
		Content: []mcp.ToolContent{{Type: "text", Text: `{"full_name":"nikbrik/coding_writer","description":null,"html_url":"https://github.com/nikbrik/coding_writer","default_branch":"main","language":"Go","stars":1,"forks":2,"open_issues":3,"visibility":"public","updated_at":"2026-06-21T14:48:46Z"}`}},
	}
	text := mcpCallText("github-api", "github_repo_info", result, parseMCPFirstTextJSON(result))
	for _, want := range []string{
		"status: ok",
		"full_name: nikbrik/coding_writer",
		"description: -",
		"html_url: https://github.com/nikbrik/coding_writer",
		"default_branch: main",
		"language: Go",
		"stars: 1",
		"forks: 2",
		"open_issues: 3",
		"visibility: public",
		"updated_at: 2026-06-21T14:48:46Z",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("mcp call text missing %q:\n%s", want, text)
		}
	}
}

func TestMCPCallCommandAcceptsPositionalToolArgs(t *testing.T) {
	t.Setenv("GO_WANT_MCP_WATCH_HELPER", "1")
	storageDir := t.TempDir()
	add := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	add.SetOut(io.Discard)
	add.SetErr(io.Discard)
	add.SetArgs([]string{
		"--model", "fake/model",
		"mcp", "add", "github-api",
		"--command", os.Args[0],
		"--arg=-test.run=^TestMCPWatchHelperProcess$",
		"--env-key=GO_WANT_MCP_WATCH_HELPER",
		"--allow-tool", "github_repo_info",
		"--auto-approve",
	})
	if err := add.Execute(); err != nil {
		t.Fatal(err)
	}

	call := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var out bytes.Buffer
	call.SetOut(&out)
	call.SetErr(io.Discard)
	call.SetArgs([]string{"mcp", "call", "github-api", "github_repo_info", "owner=nikbrik", "repo=coding_writer"})
	if err := call.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"mcp call: github-api github_repo_info",
		"status: ok",
		"full_name: nikbrik/coding_writer",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("mcp call output missing %q:\n%s", want, text)
		}
	}
}

func TestMCPWatchCommandCallsToolRepeatedly(t *testing.T) {
	t.Setenv("GO_WANT_MCP_WATCH_HELPER", "1")
	storageDir := t.TempDir()
	add := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	add.SetOut(io.Discard)
	add.SetErr(io.Discard)
	add.SetArgs([]string{
		"mcp", "add", "github-api",
		"--command", os.Args[0],
		"--arg=-test.run=^TestMCPWatchHelperProcess$",
		"--env-key=GO_WANT_MCP_WATCH_HELPER",
		"--allow-tool", "github_repo_info",
		"--auto-approve",
	})
	if err := add.Execute(); err != nil {
		t.Fatal(err)
	}

	watchOpts := &globalOptions{StorageDir: storageDir, Model: "fake/model"}
	watch := newRootCommandForInvocation(watchOpts, "cw")
	var out bytes.Buffer
	watch.SetOut(&out)
	watch.SetErr(io.Discard)
	watch.SetArgs([]string{
		"mcp", "watch", "github-api", "github_repo_info",
		"--arg", "owner=nikbrik",
		"--arg", "repo=coding_writer",
		"--interval", "1ms",
		"--max-runs", "2",
	})
	if err := watch.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"[watch] run=1 server=github-api tool=github_repo_info",
		"[watch] run=2 server=github-api tool=github_repo_info",
		"status: ok",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("watch output missing %q:\n%s", want, text)
		}
	}
}

func TestAppMCPToolRunnerSkipsBrokenServerWhenAnotherServerWorks(t *testing.T) {
	t.Setenv("GO_WANT_MCP_WATCH_HELPER", "1")
	runner := newAppMCPToolRunner([]app.MCPServerConfig{
		{
			Name:    "stale-test-helper",
			Command: filepath.Join(t.TempDir(), "missing-cli-test"),
			Enabled: true,
			Tools:   []app.MCPToolConfig{{Name: "github_repo_info", AutoApprove: true, ReadOnly: true}},
		},
		{
			Name:    "github-api",
			Command: os.Args[0],
			Args:    []string{"-test.run=^TestMCPWatchHelperProcess$"},
			EnvKeys: []string{"GO_WANT_MCP_WATCH_HELPER"},
			Enabled: true,
			Tools:   []app.MCPToolConfig{{Name: "github_repo_info", AutoApprove: true, ReadOnly: true}},
		},
	})

	tools, err := runner.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Function.Name != "github_api__github_repo_info" {
		t.Fatalf("expected working server tool despite stale server, got %+v", tools)
	}
}

func TestAppMCPToolRunnerStartsOnlyRouterSelectedServer(t *testing.T) {
	t.Setenv("GO_WANT_MCP_WATCH_HELPER", "1")
	servers := []app.MCPServerConfig{
		{
			Name: "must-not-start", Command: filepath.Join(t.TempDir(), "missing-server"), Enabled: true,
			Tools: []app.MCPToolConfig{{Name: "wrong_tool", Approval: "auto", Permission: "read"}},
		},
		{
			Name: "github-api", Command: os.Args[0], Args: []string{"-test.run=^TestMCPWatchHelperProcess$"},
			EnvKeys: []string{"GO_WANT_MCP_WATCH_HELPER"}, Enabled: true,
			Tools: []app.MCPToolConfig{{Name: "github_repo_info", Approval: "auto", Permission: "read"}},
		},
	}
	runner := newAppMCPToolRunner(servers, []string{"github_api__github_repo_info"})
	tools, err := runner.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Function.Name != "github_api__github_repo_info" {
		t.Fatalf("unexpected selected tools: %+v", tools)
	}

	empty := newAppMCPToolRunner(servers, []string{})
	tools, err = empty.Tools(context.Background())
	if err != nil || len(tools) != 0 {
		t.Fatalf("empty route must not start servers or expose tools: tools=%+v err=%v", tools, err)
	}
}

func TestRouterToolCapabilitiesIncludeOnlyAutoApprovedTools(t *testing.T) {
	tools := routerToolCapabilities([]app.MCPServerConfig{{
		Name: "github-api", Enabled: true,
		Tools: []app.MCPToolConfig{
			{Name: "search", Approval: "auto", Permission: "read"},
			{Name: "delete", Approval: "ask", Permission: "write"},
		},
	}})
	if len(tools) != 2 || tools[0].Name != process.ProviderInfoToolName || tools[1].Name != "github_api__search" {
		t.Fatalf("router catalog must contain only auto tools: %+v", tools)
	}
}

func TestProjectRouterToolCapabilitiesExcludeOtherServersAndProviderInfo(t *testing.T) {
	tools := projectRouterToolCapabilities([]app.MCPServerConfig{
		{Name: "project-git", Enabled: true, Tools: []app.MCPToolConfig{{Name: "git_branch", Approval: "auto", Permission: "read"}}},
		{Name: "other", Enabled: true, Tools: []app.MCPToolConfig{{Name: "unrelated", Approval: "auto", Permission: "read"}}},
	}, "project-git")
	if len(tools) != 1 || tools[0].Name != "project_git__git_branch" {
		t.Fatalf("project-help router exposed unexpected tools: %+v", tools)
	}
}

func TestLLMCallAuditCountsEveryCompletion(t *testing.T) {
	dir := t.TempDir()
	rt := &runtime{AuditStore: process.NewAuditStore(dir)}
	ctx := withLLMCallAudit(context.Background(), rt, "trace_session")
	fake := providers.NewFakeProvider()
	if _, err := fake.Complete(ctx, providers.CompletionRequest{Purpose: providers.PurposeRouter, Model: "fake/model", TraceAttempt: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Complete(ctx, providers.CompletionRequest{Purpose: providers.PurposeChat, Model: "fake/model"}); err != nil {
		t.Fatal(err)
	}
	events, err := rt.AuditStore.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Decision != "llm_call" || events[0].LLMOrdinal != 1 || events[0].LLMAttempt != 2 || events[1].LLMOrdinal != 2 {
		t.Fatalf("unexpected LLM trace events: %+v", events)
	}
}

func TestParseMCPToolArgsParsesJSONValues(t *testing.T) {
	args, err := parseMCPToolArgs([]string{
		"limit=2",
		"include_archived=true",
		"owner=nikbrik",
		"quoted=\"coding_writer\"",
		"empty=null",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := args["limit"].(float64); !ok || got != 2 {
		t.Fatalf("limit parsed as %#v, want JSON number 2", args["limit"])
	}
	if got, ok := args["include_archived"].(bool); !ok || !got {
		t.Fatalf("include_archived parsed as %#v, want true", args["include_archived"])
	}
	if got := args["owner"]; got != "nikbrik" {
		t.Fatalf("owner parsed as %#v, want plain string", got)
	}
	if got := args["quoted"]; got != "coding_writer" {
		t.Fatalf("quoted parsed as %#v, want JSON string", got)
	}
	if got, ok := args["empty"]; !ok || got != nil {
		t.Fatalf("empty parsed as %#v, want nil", got)
	}
}

func TestMCPWatchAgentCommandCallsToolAndLLM(t *testing.T) {
	t.Setenv("GO_WANT_MCP_WATCH_HELPER", "1")
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	if err := app.NewConfigManager(storageDir).Save(app.AppConfig{StorageDir: storageDir, ActiveModel: "fake/model", MemoryModel: "fake/model"}); err != nil {
		t.Fatal(err)
	}
	add := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	add.SetOut(io.Discard)
	add.SetErr(io.Discard)
	add.SetArgs([]string{
		"mcp", "add", "github-api",
		"--command", os.Args[0],
		"--arg=-test.run=^TestMCPWatchHelperProcess$",
		"--env-key=GO_WANT_MCP_WATCH_HELPER",
		"--allow-tool", "github_watch_summary",
		"--auto-approve",
	})
	if err := add.Execute(); err != nil {
		t.Fatal(err)
	}

	watch := newRootCommandForInvocation(&globalOptions{StorageDir: storageDir, Model: "fake/model"}, "cw")
	var out bytes.Buffer
	watch.SetOut(&out)
	watch.SetErr(io.Discard)
	watch.SetArgs([]string{
		"--model", "fake/model",
		"mcp", "watch-agent", "github-api", "github_watch_summary",
		"--interval", "1ms",
		"--max-runs", "1",
	})
	if err := watch.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"[agent] run=1 server=github-api tool=github_watch_summary model=",
		"mcp_status: ok",
		"llm_summary:",
		"fake assistant response",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("watch-agent output missing %q:\n%s", want, text)
		}
	}
}

func TestMCPWatchHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_WATCH_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			writeMCPWatchHelperRPC(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
			continue
		}
		id, hasID := msg["id"]
		if !hasID {
			continue
		}
		method, _ := msg["method"].(string)
		switch method {
		case "initialize":
			writeMCPWatchHelperRPC(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"protocolVersion": mcp.DefaultProtocolVersion,
				"serverInfo":      map[string]any{"name": "test-github-api", "version": "0.1.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			}})
		case "tools/list":
			writeMCPWatchHelperRPC(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"tools": []map[string]any{
					{
						"name":        "github_repo_info",
						"description": "Fetch summary information for a public GitHub repository.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					{
						"name":        "github_watch_summary",
						"description": "Read scheduled monitor summary.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
				},
			}})
		case "tools/call":
			writeMCPWatchHelperToolResult(id, map[string]any{"full_name": "nikbrik/coding_writer", "default_branch": "main", "language": "Go"}, false)
		default:
			writeMCPWatchHelperRPC(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown method %s", method)}})
		}
	}
	os.Exit(0)
}

func writeMCPWatchHelperToolResult(id any, payload map[string]any, isError bool) {
	data, _ := json.Marshal(payload)
	writeMCPWatchHelperRPC(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(data)}},
		"isError": isError,
	}})
}

func writeMCPWatchHelperRPC(msg map[string]any) {
	data, _ := json.Marshal(msg)
	fmt.Fprintln(os.Stdout, string(data))
}

func TestMCPWatchTextPrintsDay18Aggregate(t *testing.T) {
	result := mcp.ToolResult{
		Content: []mcp.ToolContent{{Type: "text", Text: `{"summary_text":"nikbrik/coding_writer: samples=2/2, stars=1, forks=0, open_issues=3, delta_stars=0, worker=healthy","repo":"nikbrik/coding_writer","health":"healthy","total_runs":2,"ok_runs":2,"error_runs":0,"interval":"5s","last_run_at":"2026-06-26T10:00:00Z","next_run_at":"2026-06-26T10:00:05Z","latest":{"stars":1,"forks":0,"open_issues":3,"updated_at":"2026-06-26T09:59:00Z"},"delta":{"stars":0,"forks":0,"open_issues":0}}`}},
	}
	text := mcpWatchText("day18-github-watch", "github_watch_summary", 1, time.Date(2026, 6, 26, 10, 0, 1, 0, time.UTC), result, parseMCPFirstTextJSON(result))
	for _, want := range []string{
		"[watch] run=1 server=day18-github-watch tool=github_watch_summary time=2026-06-26T10:00:01Z",
		"summary: nikbrik/coding_writer: samples=2/2",
		"repo: nikbrik/coding_writer",
		"health: healthy",
		"total_runs: 2",
		"latest.stars: 1",
		"delta.open_issues: 0",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("watch text missing %q:\n%s", want, text)
		}
	}
}

func TestVersionOutputIncludesBuildMetadata(t *testing.T) {
	oldVersion, oldCommit, oldBuildDate := Version, Commit, BuildDate
	Version = "1.2.3"
	Commit = "abc123def456"
	BuildDate = "2026-06-21T10:00:00Z"
	t.Cleanup(func() {
		Version, Commit, BuildDate = oldVersion, oldCommit, oldBuildDate
	})

	cmd := newRootCommandForInvocation(&globalOptions{}, "cw")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"cw version 1.2.3", "commit: abc123def456", "built: 2026-06-21T10:00:00Z"} {
		if !strings.Contains(got, want) {
			t.Fatalf("version output missing %q: %s", want, got)
		}
	}
}

func TestTUIBackendContextPickerActionsUseCurrentSessionForPendingGuard(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	if err := memory.TouchSessionActivity(storageDir, "session_old"); err != nil {
		t.Fatal(err)
	}
	proposal := app.MemoryProposal{
		ID:        "proposal_current",
		SessionID: "session_current",
		Records: []app.ProposedMemoryRecord{
			{ID: "record_current", Layer: app.ProposedLayerShort, Kind: "context", Content: "pending", Reason: "test", Status: app.ProposalPending},
		},
	}
	if err := rt.Proposals.Save(context.Background(), proposal); err != nil {
		t.Fatal(err)
	}
	backend := newChatBackendFromRuntime(rt)
	for name, run := range map[string]func() (string, error){
		"select session": func() (string, error) {
			resp, err := backend.SelectSession(context.Background(), "session_old", "session_current")
			return resp.PendingBlocked, err
		},
		"clear task": func() (string, error) {
			resp, err := backend.ClearTask(context.Background(), "session_current")
			return resp.PendingBlocked, err
		},
		"archive task": func() (string, error) {
			resp, err := backend.ArchiveTask(context.Background(), "task_missing", "session_current")
			return resp.PendingBlocked, err
		},
		"select profile": func() (string, error) {
			resp, err := backend.SelectProfile(context.Background(), "student", "session_current")
			return resp.PendingBlocked, err
		},
		"create profile": func() (string, error) {
			resp, err := backend.CreateProfile(context.Background(), "custom", "session_current")
			return resp.PendingBlocked, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			blocked, err := run()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(blocked, "pending memory proposal") {
				t.Fatalf("context picker action did not use current session pending guard: %q", blocked)
			}
		})
	}
}

func TestSlashTaskFocusArchiveRestoreAndProfileDefaults(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	taskState, err := rt.Tasks.Start("task one")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Tasks.ClearCurrentFocus(); err != nil {
		t.Fatal(err)
	}
	listed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_one", "/task")
	if err != nil {
		t.Fatal(err)
	}
	if listed.Picker == nil || listed.Picker.Kind != "tasks" || !strings.Contains(listed.Output, taskState.ID) {
		t.Fatalf("/task list missing task: %+v output=%s", listed.Picker, listed.Output)
	}
	selected, err := handleSlashResult(context.Background(), io.Discard, rt, "session_one", "/task "+taskState.ID)
	if err != nil {
		t.Fatal(err)
	}
	if selected.ActiveTask == nil || selected.ActiveTask.ID != taskState.ID || selected.ActiveTask.LastSessionID != "session_one" {
		t.Fatalf("/task select failed: %+v", selected.ActiveTask)
	}
	closed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_one", "/task close")
	if err != nil {
		t.Fatal(err)
	}
	if !closed.TaskCleared {
		t.Fatalf("/task close did not clear focus: %+v", closed)
	}
	archived, err := handleSlashResult(context.Background(), io.Discard, rt, "session_one", "/task archive "+taskState.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !archived.TaskCleared {
		t.Fatalf("/task archive should clear focus: %+v", archived)
	}
	if _, err := handleSlashResult(context.Background(), io.Discard, rt, "session_one", "/task "+taskState.ID); err == nil || !strings.Contains(err.Error(), "task_archived") {
		t.Fatalf("archived direct select should fail, got %v", err)
	}
	restored, err := handleSlashResult(context.Background(), io.Discard, rt, "session_two", "/task restore "+taskState.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.ActiveTask == nil || restored.ActiveTask.LastSessionID != "session_two" {
		t.Fatalf("/task restore did not make current: %+v", restored.ActiveTask)
	}
	profile, err := handleSlashResult(context.Background(), io.Discard, rt, "session_two", "/profile create custom")
	if err != nil {
		t.Fatal(err)
	}
	if profile.ActiveProfile == nil || profile.ActiveProfile.ID != "custom" || profile.ActiveProfile.DefaultModel != "" {
		t.Fatalf("profile create failed: %+v", profile.ActiveProfile)
	}
	if strings.Join(profile.ActiveProfile.Constraints, "|") != "follow user preferences|do not inherit hidden state|do not copy long memory" {
		t.Fatalf("profile constraints not exact: %+v", profile.ActiveProfile.Constraints)
	}
	if _, err := handleSlashResult(context.Background(), io.Discard, rt, "session_two", "/profile create new"); err == nil || !strings.Contains(err.Error(), "reserved_profile_id") {
		t.Fatalf("reserved profile id should fail, got %v", err)
	}
}

func TestChatOnceRenderPromptJSONUsesFakeProviderAndProfile(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	opts := &globalOptions{}
	cmd := newRootCommand(opts)
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "Объясни memory layers", "--render-prompt"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v stderr=%s", err, stderr.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("bad JSON: %v output=%s", err, out.String())
	}
	if parsed["ok"] != true || !strings.Contains(out.String(), "profile.active") || !strings.Contains(out.String(), "memory.working") {
		t.Fatalf("bad chat render output: %s", out.String())
	}
}

func TestCWOnceJSONUsesTopLevelEntrypoint(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	opts := &globalOptions{}
	cmd := newRootCommandForInvocation(opts, "cw")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "--once", "--input", "Объясни memory layers"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v output=%s", err, out.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("bad JSON: %v output=%s", err, out.String())
	}
	if parsed["ok"] != true || parsed["session_id"] == "" {
		t.Fatalf("bad cw JSON output: %s", out.String())
	}
}

func TestCWNonInteractiveTUIRequiresTerminal(t *testing.T) {
	storageDir := t.TempDir()
	opts := &globalOptions{}
	cmd := newRootCommandForInvocation(opts, "cw")
	var out, stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--tui"})
	err := cmd.Execute()
	if app.AsError(err).Code != "tui_requires_terminal" {
		t.Fatalf("expected tui_requires_terminal, got %v", err)
	}
}

func TestCWPlainUsesLegacyREPLFallback(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	opts := &globalOptions{}
	cmd := newRootCommandForInvocation(opts, "cw")
	var out bytes.Buffer
	cmd.SetIn(strings.NewReader("/exit\n"))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--plain"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("plain repl failed: %v", err)
	}
}

func TestChatOnceJSONDoesNotExposeRawPromptByDefault(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "Объясни memory layers"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v output=%s", err, out.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("bad JSON: %v output=%s", err, out.String())
	}
	if parsed["rendered_prompt_id"] == nil || parsed["rendered_prompt"] != nil || parsed["messages"] != nil {
		t.Fatalf("raw prompt leaked in default JSON: %s", out.String())
	}
}

func TestChatOnceHumanOutputIsNotJSON(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "chat", "--once", "--input", "Объясни memory layers"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v output=%s", err, out.String())
	}
	if json.Valid(out.Bytes()) {
		t.Fatalf("human output must not be raw JSON: %s", out.String())
	}
	text := out.String()
	if !strings.Contains(text, "== Assistant ==") {
		t.Fatalf("missing readable assistant section: %s", text)
	}
	if strings.ContainsRune(text, rune(0x1b)) {
		t.Fatalf("non-TTY test output must not contain ANSI escapes: %q", text)
	}
}

func TestChatHumanRendererFormatsStageJSON(t *testing.T) {
	state := app.TaskState{
		ID:                 "task_demo",
		Stage:              app.StageValidation,
		ExpectedAction:     app.ExpectedUserInput,
		Status:             app.TaskStatusActive,
		CurrentStep:        "проверить критерии",
		ValidationEvidence: []string{"app:evidence:v2:demo"},
	}
	result := chatResult{
		OK:     true,
		Answer: `{"stage":"planning","summary":"Проверить пакет.","assumptions":["пакет уже существует"],"acceptance_criteria":["go test ./pkg passes"],"plan":["Запустить проверку"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`,
		Transition: &process.TransitionResult{
			Moved: true,
			From:  app.StagePlanning,
			To:    app.StageValidation,
			State: state,
		},
		AppliedArtifacts: []string{"manual_scratch/day15_contains_duplicate/contains_duplicate.go"},
		Warnings:         []string{"auto verification: go test ./pkg", "memory proposal skipped: invalid_json"},
		Task:             &state,
	}
	text := textChatResult(result)
	for _, want := range []string{"== Assistant ==", "Acceptance criteria:", "1. go test ./pkg passes", "== Task ==", "== Transition ==", "== Files ==", "applied: manual_scratch/day15_contains_duplicate/contains_duplicate.go", "== Evidence ==", "auto verification: go test ./pkg", "== Warnings =="} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"stage"`) || strings.Contains(text, `"acceptance_criteria"`) {
		t.Fatalf("human renderer leaked raw schema JSON:\n%s", text)
	}
}

func TestChatHumanRendererColorModeHighlightsSectionsAndLabels(t *testing.T) {
	state := app.TaskState{
		ID:             "task_demo",
		Stage:          app.StageExecution,
		ExpectedAction: app.ExpectedUserInput,
		Status:         app.TaskStatusActive,
		CurrentStep:    "run tests",
	}
	text := renderChatResult(chatResult{
		OK:       true,
		Answer:   `{"stage":"execution","summary":"ready","deliverable":"checked","current_step":"run tests","completed_steps":[],"next_step":"review","changed_artifacts":[],"verification":["go test"],"blockers":[],"next_signal":"ready_for_validation"}`,
		Task:     &state,
		Warnings: []string{"auto verification: go test ./pkg"},
	}, chatRenderOptions{Color: true})
	for _, want := range []string{
		"\x1b[1;36m== Assistant ==\x1b[0m",
		"\x1b[1mSummary\x1b[0m",
		"\x1b[1;36m== Task ==\x1b[0m",
		"\x1b[1mstage\x1b[0m",
		"\x1b[1;36m== Evidence ==\x1b[0m",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("color renderer missing %q in:\n%q", want, text)
		}
	}
}

func TestChatHumanRendererColorModeHighlightsGoCodeBlocks(t *testing.T) {
	text := renderChatResult(chatResult{
		OK:     true,
		Answer: "```go\nfunc ContainsDuplicate(nums []int) bool {\n\treturn false\n}\n```",
	}, chatRenderOptions{Color: true})
	for _, want := range []string{
		"\x1b[2m```go\x1b[0m",
		"\x1b[38;5;81mfunc\x1b[0m",
		"\x1b[38;5;81mreturn\x1b[0m",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing syntax highlight %q in:\n%q", want, text)
		}
	}

	plain := textChatResult(chatResult{
		OK:     true,
		Answer: "```go\nfunc ContainsDuplicate(nums []int) bool {\n\treturn false\n}\n```",
	})
	if strings.ContainsRune(plain, rune(0x1b)) {
		t.Fatalf("plain renderer must not contain ANSI escapes: %q", plain)
	}
}

func TestChatHumanRendererShowsPlanningSwarmSummaries(t *testing.T) {
	text := textChatResult(chatResult{
		OK:     true,
		Answer: `{"stage":"planning","summary":"plan","assumptions":[],"acceptance_criteria":["criteria"],"plan":["step"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`,
		AuditEvents: []process.ProcessAuditEvent{
			{SessionID: "s1", TaskID: "t1", Decision: "planning_specialist_summary", AgentRole: "requirements_specialist", Reason: "summary=requirements reviewed;findings=0;plan_items=1;criteria=0;proposed_plan=Add explicit package path."},
			{SessionID: "s1", TaskID: "t1", Decision: "planning_specialist_summary", AgentRole: "code_research_specialist", Reason: "summary=code surface reviewed;findings=1;plan_items=0;criteria=0;top_finding=medium package: missing package name -> add package containsduplicate"},
		},
	})
	for _, want := range []string{
		"== Planning swarm ==",
		"requirements_specialist: requirements reviewed (findings=0, plan proposals=1, criteria proposals=0)",
		"proposed plan: Add explicit package path.",
		"code_research_specialist: code surface reviewed (findings=1, plan proposals=0, criteria proposals=0)",
		"finding: medium package: missing package name -> add package containsduplicate",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
}

func TestChatHumanRendererDoesNotRepeatPlanningSwarmAfterPlanning(t *testing.T) {
	text := textChatResult(chatResult{
		OK:     true,
		Answer: `{"stage":"validation","summary":"verified","checks":["tests passed"],"findings":[],"missing_evidence":[],"verdict":"pass","ready_for_done":true}`,
		AuditEvents: []process.ProcessAuditEvent{
			{SessionID: "s1", TaskID: "t1", Decision: "planning_specialist_summary", AgentRole: "requirements_specialist", Reason: "requirements reviewed;findings=0"},
		},
	})
	if strings.Contains(text, "== Planning swarm ==") {
		t.Fatalf("planning swarm should not repeat after planning:\n%s", text)
	}
}

func TestChatHumanRendererFormatsMultipleStageJSONDocuments(t *testing.T) {
	result := chatResult{
		OK: true,
		Answer: `{"stage":"execution","summary":"step one","deliverable":"first","current_step":"one","completed_steps":[],"next_step":"two","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}

{"stage":"execution","summary":"step two","deliverable":"second","current_step":"two","completed_steps":["one"],"next_step":"verify","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`,
	}
	text := textChatResult(result)
	for _, want := range []string{"Stage output 1:", "Summary: step one", "Stage output 2:", "Summary: step two", "Deliverable:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"stage"`) || strings.Contains(text, `"next_signal"`) {
		t.Fatalf("human renderer leaked raw multi-json schema:\n%s", text)
	}
}

func TestExplicitTrustedVerificationKeepsExactCommandGeneric(t *testing.T) {
	task := app.TaskState{
		ID:        "task_verify",
		Stage:     app.StageExecution,
		Status:    app.TaskStatusActive,
		Objective: "Verify Go package manual_scratch/day14_stock_profit with standard tests.",
		Plan: []string{
			"Execute 'go test -v ./...' to run existing unit tests.",
		},
	}
	got := explicitTrustedVerificationCommand(task)
	if got != "go test -v ./..." {
		t.Fatalf("exact command must not be specialized from package context, got %q", got)
	}

	task.Plan = []string{"Run `npm run test:unit -- --runInBand` as trusted verification."}
	got = explicitTrustedVerificationCommand(task)
	if got != "npm run test:unit -- --runInBand" {
		t.Fatalf("generic exact command not extracted, got %q", got)
	}

	task.Plan = []string{"run go test ./manual_scratch/day15_contains_duplicate as trusted verification"}
	got = explicitTrustedVerificationCommand(task)
	if got != "go test ./manual_scratch/day15_contains_duplicate" {
		t.Fatalf("unquoted command with trailing prose not extracted, got %q", got)
	}

	tokens := normalizeTrustedVerificationTokens([]string{"go", "test", "-v", "manual_scratch/day15_contains_duplicate/"})
	if strings.Join(tokens, " ") != "go test -v ./manual_scratch/day15_contains_duplicate" {
		t.Fatalf("go package command should be normalized, got %q", strings.Join(tokens, " "))
	}
}

func TestVerificationPlannerFallbackIsLanguageAgnostic(t *testing.T) {
	task := app.TaskState{
		ID:        "task_verify",
		Stage:     app.StageExecution,
		Status:    app.TaskStatusActive,
		Objective: "Implement Contains Duplicate in manual_scratch/day15_contains_duplicate.",
		AcceptanceCriteria: []string{
			"ContainsDuplicate uses an O(n) map approach.",
			"All tests pass successfully within the directory manual_scratch/day15_contains_duplicate.",
		},
		Plan: []string{
			"Verify the implementation by running tests in the directory.",
		},
	}
	fake := providers.NewFakeProvider()
	fake.ValidatorResponse = `{"command":"go test -v manual_scratch/day15_contains_duplicate/.","confidence":0.96,"reason":"test package"}`
	rt := &runtime{Config: app.AppConfig{ActiveModel: "fake/model"}, Provider: fake}
	got, err := resolveTrustedVerificationCommand(context.Background(), rt, task)
	if err != nil {
		t.Fatal(err)
	}
	if got != "go test -v ./manual_scratch/day15_contains_duplicate" {
		t.Fatalf("planner should choose exact verification command, got %q", got)
	}
}

func TestVerificationResolverDoesNotInferFromPathOrNaturalLanguage(t *testing.T) {
	task := app.TaskState{
		ID:        "task_verify",
		Stage:     app.StageExecution,
		Status:    app.TaskStatusActive,
		Objective: "Implement Contains Duplicate in manual_scratch/day15_contains_duplicate.",
		AcceptanceCriteria: []string{
			"The function 'ContainsDuplicate(nums []int) bool' is implemented in 'manual_scratch/day15_contains_duplicate'.",
			"Tests pass successfully when executed via standard go test commands.",
		},
		Plan: []string{
			"Create 'contains.go' implementing the function.",
			"Verify the implementation passes all tests.",
		},
	}
	if got := explicitTrustedVerificationCommand(task); got != "" {
		t.Fatalf("natural-language command fragment must not execute, got %q", got)
	}
	fake := providers.NewFakeProvider()
	fake.ValidatorResponse = `{"command":"go test commands","confidence":0.99,"reason":"invalid natural language"}`
	rt := &runtime{Config: app.AppConfig{ActiveModel: "fake/model"}, Provider: fake}
	got, err := resolveTrustedVerificationCommand(context.Background(), rt, task)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("invalid planner command must no-op, got %q", got)
	}
}

func TestAutoVerificationRequiresSemanticIntent(t *testing.T) {
	task := app.TaskState{
		ID:             "task_verify",
		Stage:          app.StageExecution,
		Status:         app.TaskStatusActive,
		ExpectedAction: app.ExpectedUserInput,
		Plan:           []string{"Run `go test ./manual_scratch/day14_stock_profit`."},
	}
	fake := providers.NewFakeProvider()
	validator := process.NewSemanticValidator(fake, "fake/model")
	fake.ValidatorResponse = `{"action_kind":"answer_question","transition_signal":"none","confidence":0.93,"reason":"user is asking a question, not requesting validation"}`
	got, err := autoTrustedVerificationCommand(context.Background(), nil, "session_semantic_auto_verify", "Готово к проверке?", task, false, validator)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("semantic validator returned no transition signal; auto verification must not run, got %q", got)
	}

	got, err = autoTrustedVerificationCommand(context.Background(), nil, "session_fallback_auto_verify", "Готово к проверке?", task, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("auto verification must not use keyword fallback when semantic validator is unavailable, got %q", got)
	}

	fake.ValidatorResponse = `{"action_kind":"summarize_execution","transition_signal":"none","confidence":0.91,"reason":"user asks the assistant to check the current result"}`
	got, err = autoTrustedVerificationCommand(context.Background(), nil, "session_semantic_review_auto_verify", "Проверь результат текущего шага.", task, false, validator)
	if err != nil {
		t.Fatal(err)
	}
	if got != "go test ./manual_scratch/day14_stock_profit" {
		t.Fatalf("semantic summarize_execution intent should trigger auto verification, got %q", got)
	}
}

func TestAutoVerificationSkipsReadyValidationEvidence(t *testing.T) {
	got, err := autoTrustedVerificationCommand(context.Background(), nil, "session_ready_done", "finish", app.TaskState{
		ID:                 "task_ready",
		Stage:              app.StageValidation,
		Status:             app.TaskStatusActive,
		ValidationStatus:   "ready_for_done",
		ValidationEvidence: []string{"app:evidence:v2:e1"},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("ready validation evidence should not rerun verification, got %q", got)
	}
}

func TestExtractDeliverableFileBlocksUsesSingleTaskDirectory(t *testing.T) {
	task := app.TaskState{
		ID:        "task_1",
		Objective: "Implement ContainsDuplicate in manual_scratch/day15_contains_duplicate.",
		Plan:      []string{"Provide contains_duplicate.go", "Provide contains_duplicate_test.go"},
	}
	deliverable := "### contains_duplicate.go\n```go\npackage day15_contains_duplicate\n```\n\n### contains_duplicate_test.go\n```go\npackage day15_contains_duplicate\n```\n"

	blocks := extractDeliverableFileBlocks(deliverable, task)
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %#v", blocks)
	}
	if blocks[0].Path != "manual_scratch/day15_contains_duplicate/contains_duplicate.go" {
		t.Fatalf("unexpected first path: %#v", blocks[0])
	}
	if blocks[1].Path != "manual_scratch/day15_contains_duplicate/contains_duplicate_test.go" {
		t.Fatalf("unexpected second path: %#v", blocks[1])
	}
}

func TestSafeWorkspacePathRejectsTraversal(t *testing.T) {
	cwd := t.TempDir()
	if _, err := safeWorkspacePath(cwd, "../outside.go"); err == nil || app.AsError(err).Code != "unsafe_artifact_path" {
		t.Fatalf("want unsafe_artifact_path, got %v", err)
	}
}

func TestMaterializeExecutionDeliverableWritesFiles(t *testing.T) {
	cwd := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	task := app.TaskState{
		ID:        "task_1",
		Objective: "Implement ContainsDuplicate in manual_scratch/day15_contains_duplicate.",
	}
	answer := `{"stage":"execution","summary":"prepared","deliverable":"### contains_duplicate.go\n` + "```go" + `\npackage day15_contains_duplicate\n` + "```" + `","current_step":"implement","completed_steps":[],"next_step":"tests","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	written, err := materializeExecutionDeliverable(&process.ExchangeResult{Answer: answer}, task)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 || written[0] != "manual_scratch/day15_contains_duplicate/contains_duplicate.go" {
		t.Fatalf("unexpected written paths: %#v", written)
	}
	data, err := os.ReadFile(filepath.Join(cwd, written[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package day15_contains_duplicate\n" {
		t.Fatalf("unexpected file content: %q", string(data))
	}
}

func TestMaterializeExecutionDeliverableHandlesCombinedExecutionAnswers(t *testing.T) {
	cwd := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	task := app.TaskState{ID: "task_1", Objective: "Implement in manual_scratch/day15_contains_duplicate."}
	first := `{"stage":"execution","summary":"one","deliverable":"### contains_duplicate.go\n` + "```go" + `\npackage containsduplicate\n` + "```" + `","current_step":"one","completed_steps":[],"next_step":"two","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	second := `{"stage":"execution","summary":"two","deliverable":"### contains_duplicate_test.go\n` + "```go" + `\npackage containsduplicate\n` + "```" + `","current_step":"two","completed_steps":[],"next_step":"verify","changed_artifacts":[],"verification":["not run"],"blockers":["Need tests"],"next_signal":"continue_execution"}`

	written, err := materializeExecutionDeliverable(&process.ExchangeResult{Answer: first + "\n\n" + second}, task)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 2 {
		t.Fatalf("want 2 materialized files, got %#v", written)
	}
}

func TestMaterializeExecutionDeliverableNormalizesGoPackageInDirectory(t *testing.T) {
	cwd := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	task := app.TaskState{ID: "task_1", Objective: "Implement in manual_scratch/day15_contains_duplicate."}
	first := `{"stage":"execution","summary":"one","deliverable":"### manual_scratch/day15_contains_duplicate/contains_duplicate.go\n` + "```go" + `\npackage containsduplicate\n\nfunc ContainsDuplicate(nums []int) bool { return false }\n` + "```" + `","current_step":"one","completed_steps":[],"next_step":"two","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`
	second := `{"stage":"execution","summary":"two","deliverable":"### manual_scratch/day15_contains_duplicate/contains_duplicate_test.go\n` + "```go" + `\npackage day15_contains_duplicate\n\nfunc TestPackageNamePlaceholder() {}\n` + "```" + `","current_step":"two","completed_steps":[],"next_step":"verify","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`

	if _, err := materializeExecutionDeliverable(&process.ExchangeResult{Answer: first + "\n\n" + second}, task); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cwd, "manual_scratch/day15_contains_duplicate/contains_duplicate_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "package containsduplicate") {
		t.Fatalf("package was not normalized:\n%s", string(data))
	}
}

func TestMaterializeExecutionDeliverableDoesNotNormalizeNonGoFiles(t *testing.T) {
	cwd := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	dir := filepath.Join(cwd, "manual_scratch/day15_contains_duplicate")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "contains_duplicate.go"), []byte("package day15_contains_duplicate\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := app.TaskState{ID: "task_1", Objective: "Implement in manual_scratch/day15_contains_duplicate."}
	answer := `{"stage":"execution","summary":"docs","deliverable":"### manual_scratch/day15_contains_duplicate/README.txt\n` + "```text" + `\npackage containsduplicate\n` + "```" + `","current_step":"docs","completed_steps":[],"next_step":"verify","changed_artifacts":[],"verification":["not run"],"blockers":[],"next_signal":"continue_execution"}`

	written, err := materializeExecutionDeliverable(&process.ExchangeResult{Answer: answer}, task)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 || written[0] != "manual_scratch/day15_contains_duplicate/README.txt" {
		t.Fatalf("unexpected written paths: %#v", written)
	}
	data, err := os.ReadFile(filepath.Join(cwd, written[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package containsduplicate\n" {
		t.Fatalf("non-Go artifact was normalized: %q", string(data))
	}
}

func TestStartAPIProgressWritesHumanReadableStatus(t *testing.T) {
	var diag bytes.Buffer
	stop := startAPIProgress(&diag, true)
	stop()
	text := diag.String()
	if !strings.Contains(text, "[api] запрос к модели") || !strings.Contains(text, "[api] ответ получен") {
		t.Fatalf("missing progress messages: %q", text)
	}
}

func TestCLIP0DayFlowsUseScriptableCommands(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	runJSON := func(args ...string) map[string]any {
		t.Helper()
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		base := []string{"--storage-dir", storageDir, "--model", "fake/model", "--json"}
		cmd.SetArgs(append(base, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v output=%s", args, err, out.String())
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("bad JSON for %v: %v output=%s", args, err, out.String())
		}
		return parsed
	}

	chat := runJSON("chat", "--once", "--input", "Спланируй модуль памяти. Требование: CLI должен поддерживать выбор модели OpenRouter. Я предпочитаю короткие ответы на русском.")
	proposal, ok := chat["proposal"].(map[string]any)
	if !ok || proposal["id"] == "" || chat["rendered_prompt"] != nil || chat["rendered_prompt_id"] == nil {
		t.Fatalf("bad chat/proposal JSON: %+v", chat)
	}
	transition, ok := chat["transition"].(map[string]any)
	if !ok || transition["To"] != "planning" {
		t.Fatalf("chat did not auto-start Day 11 planning task: %+v", chat)
	}
	proposalID := proposal["id"].(string)
	apply := runJSON("memory", "apply", "--proposal", proposalID, "--accept", "all")
	if apply["ok"] != true {
		t.Fatalf("apply failed: %+v", apply)
	}
	work := runJSON("memory", "list", "work")
	long := runJSON("memory", "list", "long")
	if !strings.Contains(fmt.Sprint(work["records"]), "выбор модели OpenRouter") || !strings.Contains(fmt.Sprint(long["records"]), "короткие ответы на русском") {
		t.Fatalf("memory apply/list did not expose Day 11 records: work=%+v long=%+v", work, long)
	}

	runJSON("profiles", "set", "student")
	student := runJSON("chat", "--once", "--input", "Объясни архитектуру memory layers.", "--render-prompt")
	runJSON("profiles", "set", "senior")
	senior := runJSON("chat", "--once", "--input", "Объясни архитектуру memory layers.", "--render-prompt")
	if student["rendered_prompt"] == senior["rendered_prompt"] || !strings.Contains(fmt.Sprint(student["rendered_prompt"]), "profile.active") || !strings.Contains(fmt.Sprint(senior["rendered_prompt"]), "profile.active") {
		t.Fatalf("profile prompts did not differ: student=%+v senior=%+v", student, senior)
	}

	runJSON("task", "step", "реализовать MemoryManager")
	runJSON("task", "plan", "реализовать MemoryManager")
	runJSON("task", "criteria", "state persists")
	runJSON("task", "expect", "llm_response")
	runJSON("task", "move", "execution")
	runJSON("task", "pause")
	resumed := runJSON("task", "resume")
	if !strings.Contains(fmt.Sprint(resumed["task"]), "реализовать MemoryManager") || !strings.Contains(fmt.Sprint(resumed["task"]), "llm_response") {
		t.Fatalf("resume did not preserve Day 13 state: %+v", resumed)
	}
}

func TestCLIDay13AgentDrivenFSM(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	t.Setenv("ASSISTANT_LLM_VALIDATION", "1")
	storageDir := t.TempDir()
	runJSON := func(args ...string) map[string]any {
		t.Helper()
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		base := []string{"--storage-dir", storageDir, "--model", "fake/model", "--json"}
		cmd.SetArgs(append(base, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v output=%s", args, err, out.String())
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("bad JSON for %v: %v output=%s", args, err, out.String())
		}
		return parsed
	}

	plan := runJSON("chat", "--once", "--input", "Спланируй пользовательскую задачу: проверить команду go version. Цель: убедиться, что go version проходит. Предложи план проверки и критерии готовности.")
	if transition, _ := plan["transition"].(map[string]any); transition["To"] != "planning" {
		t.Fatalf("planning intent did not auto-start task: %+v", plan)
	}
	approve := runJSON("chat", "--once", "--input", "Да, план принят. Приступай к выполнению первого шага.")
	if transition, _ := approve["transition"].(map[string]any); transition["To"] != "validation" {
		t.Fatalf("approval did not auto-run trusted verification into validation: %+v", approve)
	}
	if warnings, _ := approve["warnings"].([]any); len(warnings) == 0 || !strings.Contains(fmt.Sprint(warnings), "auto verification") {
		t.Fatalf("approval step did not auto-run verification: %+v", approve)
	}
	ready := runJSON("chat", "--once", "--input", "Готово к проверке: проверь результат.")
	if _, ok := ready["transition"]; ok {
		t.Fatalf("validation review should not move lifecycle: %+v", ready)
	}
	review := runJSON("chat", "--once", "--input", "Проверь критерии по evidence, но пока не завершай задачу; дай validation review.")
	if _, ok := review["transition"]; ok {
		t.Fatalf("validation review should not finish task: %+v", review)
	}
	done := runJSON("chat", "--once", "--input", "Проверь критерии и заверши задачу, если evidence подтверждает go test.")
	if transition, _ := done["transition"].(map[string]any); transition["To"] != "done" {
		t.Fatalf("trusted validation did not auto-finish task: %+v", done)
	}
}

func TestChatVerifyRequiresOnce(t *testing.T) {
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"chat", "--verify", "go version"})
	if err := cmd.Execute(); err == nil || app.AsError(err).Code != "verify_requires_once" {
		t.Fatalf("want verify_requires_once, got %v", err)
	}
}

func TestTrustedVerificationPolicy(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := rt.Tasks.Start("verify task")
	if err != nil {
		t.Fatal(err)
	}
	sessionID := "session_verify_policy"
	evidence, err := runTrustedVerification(context.Background(), storageDir, task.ID, sessionID, "go version", false)
	if err != nil {
		t.Fatalf("go version should be trusted verification: %v", err)
	}
	if len(evidence) != 1 || !strings.HasPrefix(evidence[0], "app:evidence:v2:") {
		t.Fatalf("bad trusted evidence: %+v", evidence)
	}
	records, err := process.NewTrustedEvidenceStore(storageDir).Validate(task.ID, sessionID, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Source != "go version" {
		t.Fatalf("bad trusted evidence record: %+v", records)
	}

	for _, command := range []string{
		"go test ./...",
		"go test ./manual_scratch/day15_contains_duplicate -run TestContainsDuplicate",
		"npm test",
		"npm run test:unit -- --runInBand",
		"python -m pytest",
		"pytest ./tests -k duplicate",
		"pytest ./tests",
		"cargo test",
		"dotnet test",
		"mvn test",
	} {
		tokens, err := parseTrustedVerificationCommand(command)
		if err != nil {
			t.Fatalf("%q should be in trusted verification allowlist: %v", command, err)
		}
		if !trustedVerificationCandidateUsable(tokens) {
			t.Fatalf("%q should be usable as an exact verification command", command)
		}
	}
	for _, command := range []string{
		"go test",
		"go test -run TestContainsDuplicate",
		"go test commands",
		"pytest commands",
		"npm run build",
	} {
		tokens, err := parseTrustedVerificationCommand(command)
		if err == nil && trustedVerificationCandidateUsable(tokens) {
			t.Fatalf("%q must not be usable as trusted auto-verification", command)
		}
	}

	if _, err := runTrustedVerification(context.Background(), storageDir, task.ID, sessionID, "go version; printenv OPENROUTER_API_KEY", false); err == nil || app.AsError(err).Code != "unsafe_verification_command" {
		t.Fatalf("want unsafe_verification_command for shell syntax, got %v", err)
	}
	if _, err := runTrustedVerification(context.Background(), storageDir, task.ID, sessionID, "sh -c 'go version'", false); err == nil || app.AsError(err).Code != "unsafe_verification_command" {
		t.Fatalf("want unsafe_verification_command for shell executable, got %v", err)
	}
	if _, err := runTrustedVerification(context.Background(), storageDir, task.ID, sessionID, "go test ./definitely_missing_package", false); err == nil || app.AsError(err).Code != "verification_failed" {
		t.Fatalf("want verification_failed for non-zero command, got %v", err)
	}
}

func TestCLIJSONErrorEnvelope(t *testing.T) {
	storageDir := t.TempDir()
	opts := &globalOptions{}
	cmd := newRootCommand(opts)
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "chat", "--once"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error")
	}
	printError(&stderr, err, true)
	if !strings.Contains(stderr.String(), `"ok":false`) && !strings.Contains(stderr.String(), `"ok": false`) {
		t.Fatalf("missing JSON error envelope: %s", stderr.String())
	}
}

func TestInvalidModelSlashDoesNotMutateConfig(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", "/model missing/model"); err == nil {
		t.Fatal("expected invalid model error")
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveModel != "" {
		t.Fatalf("flag model persisted into config: %+v", cfg)
	}
}

func TestModelSlashPersistsActiveModel(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", "/model fake/model"); err != nil {
		t.Fatal(err)
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveModel != "fake/model" || cfg.MemoryModel != "fake/model" {
		t.Fatalf("model slash did not persist active model: %+v", cfg)
	}
}

func TestInvalidModelFlagDoesNotMutateConfig(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "missing/model", "chat", "--once", "--input", "hi"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid_model") {
		t.Fatalf("want invalid_model, got %v", err)
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveModel != "" {
		t.Fatalf("model flag persisted into config: %+v", cfg)
	}
}

func TestInitPersistsValidatedModel(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveModel != "fake/model" || cfg.MemoryModel != "fake/model" {
		t.Fatalf("model not persisted by init: %+v", cfg)
	}
	if _, err := os.Stat(filepath.Join(storageDir, "invariants", "project.jsonl")); err != nil {
		t.Fatalf("init did not persist invariants: %v", err)
	}
}

func TestCLIInvariantsListAndAddJSON(t *testing.T) {
	storageDir := t.TempDir()
	run := func(args ...string) map[string]any {
		t.Helper()
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		base := []string{"--storage-dir", storageDir, "--json"}
		cmd.SetArgs(append(base, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v output=%s", args, err, out.String())
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("bad JSON: %v output=%s", err, out.String())
		}
		return parsed
	}
	list := run("invariants", "list")
	if !strings.Contains(fmt.Sprint(list["invariants"]), "stack.go") {
		t.Fatalf("defaults missing: %+v", list)
	}
	add := run("invariants", "add", "custom.rule", "--kind", "business", "--content", "No beta", "--forbid", "beta")
	if !strings.Contains(fmt.Sprint(add["invariant"]), "custom.rule") {
		t.Fatalf("add missing invariant: %+v", add)
	}
	list = run("invariants", "list")
	if !strings.Contains(fmt.Sprint(list["invariants"]), "custom.rule") {
		t.Fatalf("custom invariant not persisted: %+v", list)
	}
}

func TestCLIInvariantConflictJSONIncludesViolations(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "предложи переписать MVP на Python"})
	err := cmd.Execute()
	if err == nil || app.AsError(err).Code != "invariant_conflict" {
		t.Fatalf("want invariant_conflict, got %v output=%s", err, out.String())
	}
	printError(&stderr, err, true)
	if !strings.Contains(stderr.String(), `"violations"`) || !strings.Contains(stderr.String(), `"invariant_id":"stack.go"`) && !strings.Contains(stderr.String(), `"invariant_id": "stack.go"`) {
		t.Fatalf("missing structured violations: %s", stderr.String())
	}
}

func TestREPLInvariantsListAndAdd(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", "/invariants"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stack.go") {
		t.Fatalf("defaults missing from /invariants: %s", out.String())
	}
	if strings.Contains(strings.ToLower(out.String()), "openrouter_api_key") {
		t.Fatalf("secret-like invariant pattern leaked in terminal output: %s", out.String())
	}
	out.Reset()
	line := `/invariants add custom.no_beta --kind business --content "Do not propose beta stack" --forbid "beta stack"`
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", line); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "custom.no_beta") {
		t.Fatalf("added invariant missing: %s", out.String())
	}
	out.Reset()
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", "/invariants"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "custom.no_beta") || !strings.Contains(out.String(), "beta stack") {
		t.Fatalf("custom invariant not persisted/listed: %s", out.String())
	}
}

func TestInitRequiresModel(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	t.Setenv("ASSISTANT_MODEL", "")
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", t.TempDir(), "init"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "missing_model") {
		t.Fatalf("want missing_model, got %v", err)
	}
}

func TestMalformedModelSyntaxRejectedWithoutProviderCall(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	if _, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "bad model"}); err == nil || !strings.Contains(err.Error(), "invalid_model") {
		t.Fatalf("want invalid_model, got %v", err)
	}
}

func TestProviderListedModelWithoutSlashIsAccepted(t *testing.T) {
	fake := providers.NewFakeProvider()
	fake.Models = []string{"qwen2.5:0.5b"}
	if err := validateModelID(context.Background(), fake, "qwen2.5:0.5b"); err != nil {
		t.Fatal(err)
	}
	if err := validateModelID(context.Background(), fake, "missingmodel"); err == nil || !strings.Contains(err.Error(), "invalid_model") {
		t.Fatalf("want invalid_model for unknown non-slash model, got %v", err)
	}
}

func TestPausedTaskAllowsSafeQuestionAndBlocksMutations(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	args := [][]string{
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "start", "CLI assistant MVP"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "step", "реализовать MemoryManager"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "plan", "реализовать MemoryManager"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "criteria", "state persists"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "expect", "llm_response"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "move", "execution"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "pause"},
	}
	for _, arg := range args {
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(arg)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v", arg, err)
		}
	}
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "Объясни memory layers."})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("safe informational chat should be allowed while paused, got %v output=%s", err, out.String())
	}
	var parsed chatResult
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("bad chat JSON: %v output=%s", err, out.String())
	}
	shortRecords, err := memory.NewManager(storageDir).List(context.Background(), app.LayerShort, parsed.SessionID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(shortRecords) != 2 || shortRecords[0].TaskID != "" || shortRecords[1].TaskID != "" {
		t.Fatalf("paused informational chat should save taskless short memory: %+v", shortRecords)
	}
	proposal, err := memory.NewProposalStore(storageDir, memory.NewManager(storageDir)).Latest(context.Background(), parsed.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	blockedWork := false
	for _, record := range proposal.Records {
		if record.Layer == app.ProposedLayerWork && record.Status == app.ProposalBlocked {
			blockedWork = true
		}
	}
	if !blockedWork {
		t.Fatalf("paused informational proposal should block work memory: %+v", proposal.Records)
	}
	cmd = newRootCommand(&globalOptions{})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "продолжай задачу"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "task_paused") {
		t.Fatalf("want task_paused for task continuation while paused, got %v", err)
	}
	cmd = newRootCommand(&globalOptions{})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "memory", "apply", "--accept", "all"})
	err = cmd.Execute()
	if err != nil {
		t.Fatalf("paused memory apply should save non-work records only, got %v output=%s", err, out.String())
	}
	workFiles, err := filepath.Glob(filepath.Join(storageDir, "tasks", "*", "work_memory.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(workFiles) != 0 {
		t.Fatalf("paused memory apply saved work memory files: %+v", workFiles)
	}
}

func TestSaveWorkRejectsDoneTask(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	state := moveRuntimeTaskToDone(t, rt)
	var out, diag bytes.Buffer
	_, err = handleSlash(context.Background(), &out, &diag, rt, "session_done_save", "/save work should not save")
	if err == nil || app.AsError(err).Code != "task_done" {
		t.Fatalf("want task_done, got %v out=%s diag=%s", err, out.String(), diag.String())
	}
	records, err := rt.Memory.List(context.Background(), app.LayerWork, "", state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("done task received work memory: %+v", records)
	}
}

func TestMemoryApplyRejectsWorkProposalForDoneTaskWithoutPartialWrites(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	state := moveRuntimeTaskToDone(t, rt)
	proposal := app.MemoryProposal{ID: "proposal_done_work", SessionID: "session_done_work", Records: []app.ProposedMemoryRecord{
		{ID: "r_short", Layer: app.ProposedLayerShort, Kind: "context", Content: "short", Reason: "short", Status: app.ProposalPending},
		{ID: "r_work", Layer: app.ProposedLayerWork, Kind: "requirement", Content: "work", Reason: "work", Status: app.ProposalPending},
		{ID: "r_long", Layer: app.ProposedLayerLong, Kind: "preference", Content: "long", ProfileID: "student", Reason: "long", Status: app.ProposalPending},
	}, CreatedAt: state.UpdatedAt}
	if err := rt.Proposals.Save(context.Background(), proposal); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "memory", "apply", "--proposal", proposal.ID, "--accept", "all"})
	err = cmd.Execute()
	if err == nil || app.AsError(err).Code != "task_done" {
		t.Fatalf("want task_done, got %v output=%s", err, out.String())
	}
	shortRecords, err := rt.Memory.List(context.Background(), app.LayerShort, "session_done_work", "")
	if err != nil {
		t.Fatal(err)
	}
	workRecords, err := rt.Memory.List(context.Background(), app.LayerWork, "", state.ID)
	if err != nil {
		t.Fatal(err)
	}
	longRecords, err := rt.Memory.List(context.Background(), app.LayerLong, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(shortRecords) != 0 || len(workRecords) != 0 || len(longRecords) != 0 {
		t.Fatalf("apply failure wrote partial records: short=%+v work=%+v long=%+v", shortRecords, workRecords, longRecords)
	}
}

func TestPausedTaskHardGateBeforeModelValidation(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	args := [][]string{
		{"--storage-dir", storageDir, "--json", "task", "start", "CLI assistant MVP"},
		{"--storage-dir", storageDir, "--json", "task", "pause"},
	}
	for _, arg := range args {
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(arg)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v", arg, err)
		}
	}
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "missing/model", "--json", "chat", "--once", "--input", "продолжай задачу"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "task_paused") {
		t.Fatalf("want task_paused before invalid_model, got %v output=%s", err, out.String())
	}
}

func TestPausedTaskHardGateBeforeProviderDisclosure(t *testing.T) {
	storageDir := t.TempDir()
	args := [][]string{
		{"--storage-dir", storageDir, "--json", "task", "start", "CLI assistant MVP"},
		{"--storage-dir", storageDir, "--json", "task", "pause"},
	}
	for _, arg := range args {
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(arg)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v", arg, err)
		}
	}
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "openai/gpt-4.1-mini", "chat", "--once", "--input", "продолжай задачу"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "task_paused") {
		t.Fatalf("want task_paused, got %v output=%s", err, out.String())
	}
	if strings.Contains(stderr.String(), "Provider disclosure") {
		t.Fatalf("provider disclosure happened before hard gate: %s", stderr.String())
	}
}

func TestSecretInputHardGateBeforeProviderValidation(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "missing/model", "chat", "--once", "--input", "OPENROUTER_API_KEY=sk-secret123456789"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "secret_blocked") {
		t.Fatalf("want secret_blocked before invalid_model, got %v", err)
	}
}

func TestTopLevelTaskPlanCriteriaCommandsPersistState(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "start", "CLI assistant MVP"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, arg := range [][]string{
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "plan", "build memory manager"},
		{"--storage-dir", storageDir, "--model", "fake/model", "--json", "task", "criteria", "memory layers are separate files"},
	} {
		cmd := newRootCommand(&globalOptions{})
		cmd.SetArgs(arg)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("top-level task plan/criteria command failed: %v err=%v", arg, err)
		}
	}
}

func TestChatTextShowsProposalRecords(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "chat", "--once", "--input", "Спланируй модуль памяти"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "== Memory proposal ==") || !strings.Contains(out.String(), "[work] pending") || !strings.Contains(out.String(), "== Next ==") || !strings.Contains(out.String(), "assistant memory apply --proposal") {
		t.Fatalf("proposal records not visible: %s", out.String())
	}
	matches, err := filepath.Glob(filepath.Join(storageDir, "sessions", "*", "prompts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("raw prompt audit should be opt-in, found: %v", matches)
	}
}

func TestMemoryApplyCLIRequiresExplicitAction(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", t.TempDir(), "--model", "fake/model", "--json", "memory", "apply"})
	if err := cmd.Execute(); err == nil || app.AsError(err).Code != "missing_apply_action" {
		t.Fatalf("want missing_apply_action, got %v", err)
	}
}

func TestClassifierFailureFailsClosed(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Provider = providers.NewFakeProvider()
	rt.Provider.(*providers.FakeProvider).ClassifierResponse = `not-json`
	result, err := runChatExchange(context.Background(), rt, "session_classifier_fail", "hello", false, true, "")
	if err == nil || app.AsError(err).Category != app.CategoryClassifier {
		t.Fatalf("want classifier error, got err=%v result=%+v", err, result)
	}
}

func TestRunChatExchangeIgnoreCurrentTaskDoesNotReturnOldTask(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	t.Setenv("ASSISTANT_LLM_VALIDATION", "off")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	fake := providers.NewFakeProvider()
	fake.ClassifierResponse = `{"action_kind":"answer_question","transition_signal":"none","confidence":0.93,"reason":"fresh chat asks for an informational MCP pipeline"}`
	fake.ChatResponse = "report saved"
	rt.Provider = fake
	rt.Classifier = memory.NewClassifier(fake)
	if _, err := rt.Tasks.Start("Contains Duplicate"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.MoveWithPlanningOutput("solve task", []string{"criteria"}, []string{"step"}, nil, app.StageExecution); err != nil {
		t.Fatal(err)
	}

	result, err := runChatExchange(context.Background(), rt, "fresh_session", "Найди GitHub репозитории про mcp server python и сохрани отчет", false, false, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Task != nil {
		t.Fatalf("fresh chat result should not reattach old task: %+v", result.Task)
	}
	for _, event := range result.AuditEvents {
		if event.SessionID == "fresh_session" && event.TaskID != "" {
			t.Fatalf("fresh chat audit should not show old task context: %+v", event)
		}
	}
}

func TestChatOnceJSONFailsWhenClassifierFails(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Provider = providers.NewFakeProvider()
	rt.Provider.(*providers.FakeProvider).ClassifierResponse = `not-json`
	result, err := runChatExchange(context.Background(), rt, "session_classifier_fail_json", "hello", false, true, "")
	if err == nil || app.AsError(err).Category != app.CategoryClassifier {
		t.Fatalf("want classifier error, got err=%v result=%+v", err, result)
	}
}

func TestRunChatExchangeRejectsRawTrustedEvidence(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	fake := providers.NewFakeProvider()
	fake.ChatResponse = `{"stage":"validation","findings":[],"passed_checks":["tests passed"],"missing_evidence":[],"residual_risks":[],"verdict":"ready_for_done"}`
	rt.Provider = fake
	if _, err := rt.Tasks.Start("validation task"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	pc := rt.attachProviderToProcess()
	_, err = pc.RunExchange(context.Background(), process.ExchangeInput{SessionID: "session_validation_done", Input: "проверь", TrustedEvidence: []string{"go test ./... passed"}, RequireMemoryProposal: true})
	if err == nil || app.AsError(err).Code != "transition_precondition_failed" {
		t.Fatalf("raw trusted evidence should not pass validation: %v", err)
	}

	fake = providers.NewFakeProvider()
	fake.ChatResponse = `{"stage":"validation","findings":[],"passed_checks":["tests passed"],"missing_evidence":[],"residual_risks":[],"verdict":"ready_for_done"}`
	rt.Provider = fake
	pc = rt.attachProviderToProcess()
	result, err := pc.RunExchange(context.Background(), process.ExchangeInput{SessionID: "session_validation_done_2", Input: "проверь", TrustedEvidence: []string{process.NewTrustedEvidence("go test ./...", 0, "ok")}, RequireMemoryProposal: true})
	if err == nil {
		t.Fatalf("forgeable structured trusted evidence should not finish task: %+v", result)
	}
	if app.AsError(err).Code != "validation_failed" && app.AsError(err).Code != "transition_precondition_failed" {
		t.Fatalf("want trusted evidence rejection, got %v", err)
	}
}

func TestAttachProviderEnablesTurnRouterForEveryRealProvider(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "qwen3.5:9b"})
	if err != nil {
		t.Fatal(err)
	}

	rt.Provider = providers.NewOpenAICompatibleProvider("http://127.0.0.1:11434/v1", "", true)
	if router := rt.attachProviderToProcess().TurnRouter; router == nil {
		t.Fatal("local Ollama must enable turn routing")
	}

	rt.Provider = providers.NewOpenAICompatibleProvider("https://openrouter.ai/api/v1", "OPENROUTER_API_KEY", false)
	if router := rt.attachProviderToProcess().TurnRouter; router == nil {
		t.Fatal("cloud OpenRouter must use the same turn router")
	}

	rt.Provider = providers.NewFakeProvider()
	if router := rt.attachProviderToProcess().TurnRouter; router != nil {
		t.Fatal("internal fake provider must remain explicitly scripted")
	}
}

func TestCloudOpenRouterSimpleChatUsesRouterAndAnswerOnly(t *testing.T) {
	const model = "cloud/test-model"
	var completionCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": model}}})
		case r.Method == http.MethodPost && r.URL.Path == "/chat/completions":
			call := completionCalls.Add(1)
			content := "4"
			if call == 1 {
				content = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":[],"classify_memory":false,"knowledge_status":"sufficient","missing_information":[],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"none","max_tokens":512,"temperature":0}},"reason":"simple arithmetic"}`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "response", "model": model,
				"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: model})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.ActiveProviderID = app.ProviderOpenRouter
	rt.Config.OpenRouterBaseURL = server.URL
	rt.Provider = providers.NewOpenAICompatibleProvider(server.URL, "", true)

	result, err := runChatExchange(context.Background(), rt, "cloud_simple", "Сколько будет 2+2?", false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if calls := completionCalls.Load(); result.Answer != "4" || calls != 2 {
		t.Fatalf("cloud simple chat must be router + answer: answer=%q calls=%d", result.Answer, calls)
	}
	for _, event := range result.AuditEvents {
		if event.Decision == "prompt_improvement_call" || event.Decision == "semantic_intent_call" || event.LLMPurpose == string(providers.PurposeClassifier) {
			t.Fatalf("legacy pipeline leaked into routed cloud chat: %+v", event)
		}
	}
}

func TestCloudOpenRouterProviderQuestionCallsProviderInfo(t *testing.T) {
	const model = "cloud/test-model"
	var completionCalls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": model}}})
		case r.Method == http.MethodPost && r.URL.Path == "/chat/completions":
			call := completionCalls.Add(1)
			message := map[string]any{"content": ""}
			switch call {
			case 1:
				message["content"] = `{"workflow":"chat","action_kind":"answer_question","transition_signal":"none","use_rag":false,"rag_query":"","tools":["cw__provider_info"],"classify_memory":false,"knowledge_status":"needs_tool","missing_information":["current provider facts"],"clarifying_question":"","inference":{"internal":{"reasoning_effort":"none","max_tokens":256,"temperature":0},"answer":{"reasoning_effort":"low","max_tokens":512,"temperature":0}},"reason":"live provider evidence required"}`
			case 2:
				message["content"] = "I ignored the forced tool choice."
			case 3:
				message["content"] = fmt.Sprintf("Выбрана модель %s. Provider доступен, но состояние загрузки облачной модели не поддерживается. HTTP endpoint: %s/chat/completions.", model, server.URL)
			default:
				http.Error(w, "unexpected completion", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "response", "model": model,
				"choices": []any{map[string]any{"message": message}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: model})
	if err != nil {
		t.Fatal(err)
	}
	rt.Config.ActiveProviderID = app.ProviderOpenRouter
	rt.Config.OpenRouterBaseURL = server.URL
	rt.Provider = providers.NewOpenAICompatibleProvider(server.URL, "", true)

	result, err := runChatExchange(context.Background(), rt, "cloud_provider", "Какая модель сейчас выбрана и загружена ли она? Используй live-проверку.", false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if calls := completionCalls.Load(); calls != 3 || !strings.Contains(result.Answer, model) || !strings.Contains(result.Answer, "runtime_status.loaded_models unsupported") {
		t.Fatalf("cloud provider route did not use typed evidence: answer=%q calls=%d", result.Answer, calls)
	}
	toolCall, toolResult := false, false
	recovered := false
	for _, event := range result.AuditEvents {
		toolCall = toolCall || event.Decision == "tool_call"
		toolResult = toolResult || event.Decision == "tool_result"
		recovered = recovered || event.Decision == "required_tool_call_recovered"
	}
	if !toolCall || !toolResult || !recovered {
		t.Fatalf("provider tool audit missing: %+v", result.AuditEvents)
	}
}

func TestProviderEndpointCatalogContainsOnlyNonSecretFacts(t *testing.T) {
	endpoints := providerRuntimeEndpoints(app.ProviderOllama, app.DefaultOllamaBaseURL, "http://127.0.0.1:11434")
	endpointByID := map[string]process.ProviderAPIEndpoint{}
	for _, endpoint := range endpoints {
		endpointByID[endpoint.ID] = endpoint
	}
	for id, want := range map[string]struct{ method, url string }{
		"installed_models": {method: "GET", url: "http://127.0.0.1:11434/api/tags"},
		"running_models":   {method: "GET", url: "http://127.0.0.1:11434/api/ps"},
		"chat":             {method: "POST", url: "http://127.0.0.1:11434/v1/chat/completions"},
	} {
		endpoint := endpointByID[id]
		if endpoint.Method != want.method || endpoint.URL != want.url {
			t.Fatalf("unexpected %s endpoint: %+v", id, endpoint)
		}
	}
	data, err := json.Marshal(endpoints)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"api_key", "token", "authorization", "bearer"} {
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			t.Fatalf("provider endpoint catalog contains secret-related field %q: %s", forbidden, data)
		}
	}
}

func TestCustomOpenRouterBaseURLRequiresTrustAndDoesNotPersist(t *testing.T) {
	storageDir := t.TempDir()
	_, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "openai/gpt-4.1-mini", OpenRouterBaseURL: "https://gateway.example/api"})
	if err == nil || !strings.Contains(err.Error(), "untrusted_base_url") {
		t.Fatalf("want untrusted_base_url, got %v", err)
	}
	if _, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "openai/gpt-4.1-mini", OpenRouterBaseURL: "https://gateway.example/api", TrustOpenRouterBaseURL: true}); err != nil {
		t.Fatal(err)
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OpenRouterBaseURL != app.DefaultOpenRouterBaseURL {
		t.Fatalf("trusted one-shot base URL persisted: %+v", cfg)
	}
}

func TestProviderSlashListsAndPersistsOllamaPreset(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "openai/gpt-4.1-mini"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := handleSlashResult(context.Background(), io.Discard, rt, "session_test", "/provider")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "openrouter") || !strings.Contains(result.Output, "ollama") || !strings.Contains(result.Output, "lmstudio") {
		t.Fatalf("provider list missing presets: %s", result.Output)
	}
	var diag bytes.Buffer
	result, err = handleSlashResult(context.Background(), &diag, rt, "session_test", "/provider ollama")
	if err != nil {
		t.Fatal(err)
	}
	if result.ActiveConfig == nil {
		t.Fatal("provider switch should return active config")
	}
	if rt.Config.ActiveProviderID != app.ProviderOllama {
		t.Fatalf("provider not switched: %+v", rt.Config)
	}
	if rt.Config.OpenRouterBaseURL != app.DefaultOllamaBaseURL {
		t.Fatalf("ollama base URL not set: %+v", rt.Config)
	}
	if rt.Config.ActiveModel != "qwen3.5:9b" || rt.Config.MemoryModel != "qwen3.5:9b" {
		t.Fatalf("ollama default model not set: %+v", rt.Config)
	}
	if !strings.Contains(diag.String(), "active provider: ollama") {
		t.Fatalf("diagnostic missing provider switch: %s", diag.String())
	}
	persisted, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if persisted.ActiveProviderID != app.ProviderOllama || persisted.OpenRouterBaseURL != app.DefaultOllamaBaseURL || persisted.ActiveModel != "qwen3.5:9b" {
		t.Fatalf("ollama preset not persisted: %+v", persisted)
	}
	reloaded, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir})
	if err != nil {
		t.Fatal(err)
	}
	provider := reloaded.ensureProvider()
	openaiCompatible, ok := provider.(*providers.OpenRouterProvider)
	if !ok {
		t.Fatalf("expected OpenAI-compatible provider, got %T", provider)
	}
	if !openaiCompatible.APIKeyOptional || openaiCompatible.BaseURL != app.DefaultOllamaBaseURL {
		t.Fatalf("ollama provider not keyless/local: %+v", openaiCompatible)
	}
}

func TestProviderSlashPersistsOpenAIPresetWithOwnKeyEnv(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "qwen3.5:9b", OpenRouterBaseURL: app.DefaultOllamaBaseURL, TrustOpenRouterBaseURL: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleSlashResult(context.Background(), io.Discard, rt, "session_test", "/provider openai"); err != nil {
		t.Fatal(err)
	}
	if rt.Config.ActiveProviderID != app.ProviderOpenAI || rt.Config.OpenRouterBaseURL != app.DefaultOpenAIBaseURL {
		t.Fatalf("openai preset not set: %+v", rt.Config)
	}
	if rt.Config.ActiveModel != "gpt-4.1-mini" {
		t.Fatalf("openai default model not set: %+v", rt.Config)
	}
	openaiCompatible := rt.ensureProvider().(*providers.OpenRouterProvider)
	if openaiCompatible.APIKeyEnv != "OPENAI_API_KEY" || openaiCompatible.APIKeyOptional {
		t.Fatalf("openai key env not configured: %+v", openaiCompatible)
	}
}

func TestModelSlashPreservesOneShotLocalBaseURLInRuntime(t *testing.T) {
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{
		StorageDir:             storageDir,
		Model:                  "qwen3.5:9b",
		OpenRouterBaseURL:      "http://127.0.0.1:11434/v1",
		TrustOpenRouterBaseURL: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := providers.NewFakeProvider()
	fake.Models = []string{"qwen3.5:9b"}
	rt.Provider = fake
	var out, diag bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &diag, rt, "session_test", "/model qwen3.5:9b"); err != nil {
		t.Fatal(err)
	}
	if rt.Config.OpenRouterBaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("runtime local base URL was not preserved: %+v", rt.Config)
	}
	persisted, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if persisted.OpenRouterBaseURL != app.DefaultOpenRouterBaseURL {
		t.Fatalf("one-shot local base URL persisted: %+v", persisted)
	}
	if persisted.ActiveModel != "qwen3.5:9b" || persisted.MemoryModel != "qwen3.5:9b" {
		t.Fatalf("local model was not persisted: %+v", persisted)
	}
}

func TestProfilesCreateSetShowCommands(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "profiles", "create", "custom", "--display-name", "Custom", "--style", "language=en", "--format", "structure=bullets", "--constraint", "be exact"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cmd = newRootCommand(&globalOptions{})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "profiles", "set", "custom"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cmd = newRootCommand(&globalOptions{})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "profiles", "show"})
	if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), `"id": "custom"`) {
		t.Fatalf("show active profile failed: err=%v out=%s", err, out.String())
	}
}

func TestProfileFlagAffectsRenderedPromptWithoutPersisting(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--profile", "senior", "--json", "chat", "--once", "--render-prompt", "--input", "Объясни memory layers"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Profile: senior") || !strings.Contains(out.String(), "prefer_tradeoffs") {
		t.Fatalf("senior profile override missing from prompt: %s", out.String())
	}
	cfg, err := app.NewConfigManager(storageDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfileID != "" {
		t.Fatalf("profile flag persisted unexpectedly: %+v", cfg)
	}
}

func TestProfileFlagMemoryProposalAppliesToGenerationProfile(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := newRootCommand(&globalOptions{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"--storage-dir", storageDir}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v output=%s", args, err, out.String())
		}
		return out.String()
	}
	run("task", "start", "profile memory")
	run("--model", "fake/model", "--profile", "senior", "--json", "chat", "--once", "--input", "Запомни: я предпочитаю короткие ответы на русском")
	run("--model", "fake/model", "--json", "memory", "apply", "--accept", "all")
	records, err := memory.NewManager(storageDir).List(context.Background(), app.LayerLong, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if strings.Contains(record.Content, "короткие ответы на русском") {
			if record.ProfileID != "senior" || record.Scope != "profile" {
				t.Fatalf("long preference used wrong profile: %+v", record)
			}
			return
		}
	}
	t.Fatalf("long preference was not saved: %+v", records)
}

func TestREPLProfileSwitchAffectsNextExchange(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	input := strings.NewReader("/profile senior\nОбъясни memory layers\n/exit\n")
	if err := runREPL(context.Background(), input, &out, &diag, rt); err != nil {
		t.Fatalf("repl failed: %v diag=%s out=%s", err, diag.String(), out.String())
	}
	text := out.String()
	if !strings.Contains(text, "active profile: senior") || !strings.Contains(text, "senior profile") {
		t.Fatalf("profile switch did not affect next exchange: out=%s diag=%s", text, diag.String())
	}
}

func TestREPLProfileCreateActivatesProfile(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	input := strings.NewReader("/profile create custom\n/profile\n/exit\n")
	if err := runREPL(context.Background(), input, &out, &diag, rt); err != nil {
		t.Fatalf("repl failed: %v diag=%s out=%s", err, diag.String(), out.String())
	}
	text := out.String()
	if !strings.Contains(text, "created and active profile: custom") || !strings.Contains(text, "active profile: custom") {
		t.Fatalf("created profile was not active: out=%s diag=%s", text, diag.String())
	}
}

func TestNonInteractiveREPLExitPreservesPriorFailure(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	input := strings.NewReader("/unknown\n/task status\n/exit\n")
	err = runREPL(context.Background(), input, &out, &diag, rt)
	if err == nil || app.AsError(err).Code != "batch_failed" {
		t.Fatalf("want batch_failed after prior slash error, got %v out=%s diag=%s", err, out.String(), diag.String())
	}
	if !strings.Contains(diag.String(), "unknown slash command") || !strings.Contains(diag.String(), "missing_current_task") {
		t.Fatalf("REPL did not continue before batch failure: out=%s diag=%s", out.String(), diag.String())
	}
}

func TestTextProfilesShowIncludesPreferences(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", t.TempDir(), "profiles", "show", "student"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "style:") || !strings.Contains(text, "response_format:") || !strings.Contains(text, "constraints:") {
		t.Fatalf("profile details missing from text output: %s", text)
	}
}

func TestMemoryListLongFiltersActiveProfileByDefault(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	mem := memory.NewManager(storageDir)
	if _, err := mem.Save(context.Background(), memory.SaveInput{Layer: app.LayerLong, Kind: "preference", Content: "student only", ProfileID: "student"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Save(context.Background(), memory.SaveInput{Layer: app.LayerLong, Kind: "preference", Content: "senior only", ProfileID: "senior"}); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--profile", "student", "memory", "list", "long"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "student only") || strings.Contains(out.String(), "senior only") {
		t.Fatalf("profile filter failed: %s", out.String())
	}
	cmd = newRootCommand(&globalOptions{})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--profile", "student", "memory", "list", "long", "--all-profiles"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "student only") || !strings.Contains(out.String(), "senior only") {
		t.Fatalf("all profile listing failed: %s", out.String())
	}
}

func TestMemoryApplyRawParsesProposalID(t *testing.T) {
	opts, err := parseMemoryApplyArgsRaw("/memory apply --proposal proposal_1 --accept all")
	if err != nil {
		t.Fatal(err)
	}
	if opts.ProposalID != "proposal_1" || !opts.AcceptAll {
		t.Fatalf("bad parse: %+v", opts)
	}
}

func TestInitMissingModelDoesNotCreateStorage(t *testing.T) {
	t.Setenv("ASSISTANT_MODEL", "")
	t.Setenv("ASSISTANT_MEMORY_MODEL", "")
	storageDir := filepath.Join(t.TempDir(), "missing")
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", storageDir, "init"})
	if err := cmd.Execute(); err == nil || app.AsError(err).Code != "missing_model" {
		t.Fatalf("want missing_model, got %v", err)
	}
	if _, err := os.Stat(storageDir); !os.IsNotExist(err) {
		t.Fatalf("storage created before validation: %v", err)
	}
}

func TestPrintErrorTextIncludesHint(t *testing.T) {
	var out bytes.Buffer
	printError(&out, app.ErrorWithHint(app.CategoryCLI, "bad", "bad input", "do this", nil), false)
	if !strings.Contains(out.String(), "hint: do this") {
		t.Fatalf("hint missing: %s", out.String())
	}
}

func TestTopLevelInvalidCommandCanEmitJSONError(t *testing.T) {
	opts := &globalOptions{}
	args := []string{"--json", "definitely-not-a-command"}
	cmd := newRootCommand(opts)
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected invalid command error")
	}
	var stderr bytes.Buffer
	normalized := normalizeTopLevelCLIError(err)
	printError(&stderr, normalized, opts.JSON || argvRequestsJSON(args))
	if app.AsError(normalized).Code != "command_error" || app.ExitCode(normalized) != 2 {
		t.Fatalf("bad normalized error: %v", normalized)
	}
	var payload struct {
		OK    bool      `json:"ok"`
		Error app.Error `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
		t.Fatalf("stderr is not JSON: %q err=%v", stderr.String(), err)
	}
	if payload.OK || payload.Error.Category != app.CategoryCLI || payload.Error.Code != "command_error" {
		t.Fatalf("bad JSON error payload: %+v raw=%s", payload, stderr.String())
	}
}

func TestJSONREPLRejectedAndBatchErrorsUseStderrAndNonZero(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "chat"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "json_repl_unsupported") {
		t.Fatalf("want json_repl_unsupported, got %v", err)
	}
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	err = runREPL(context.Background(), strings.NewReader("/unknown\n"), &out, &diag, rt)
	if err == nil || !strings.Contains(err.Error(), "batch_failed") || out.Len() != 0 || !strings.Contains(diag.String(), "unknown slash command") {
		t.Fatalf("bad batch error routing err=%v out=%q diag=%q", err, out.String(), diag.String())
	}
}

func TestParseEditPreservesCommaContent(t *testing.T) {
	id, edit, err := parseEdit("rec1:layer=long,content=foo, bar, baz")
	if err != nil {
		t.Fatal(err)
	}
	if id != "rec1" || edit.Layer != app.ProposedLayerLong || edit.Content != "foo, bar, baz" {
		t.Fatalf("bad edit parse: id=%s edit=%+v", id, edit)
	}
}

func TestTextOutputEscapesControlCharacters(t *testing.T) {
	text := memoryText([]app.MemoryRecord{{Layer: app.LayerShort, Kind: "context", Content: "hello\x1b[31m\u200d"}})
	if strings.ContainsRune(text, rune(0x1b)) || strings.ContainsRune(text, '\u200d') || !strings.Contains(text, `\x1b`) || !strings.Contains(text, `\u200d`) {
		t.Fatalf("control char not escaped: %q", text)
	}
	task := taskText(app.TaskState{ID: "task_test", Title: "bad\x1btitle", Stage: app.StagePlanning, CurrentStep: "step\x1b[31m", ExpectedAction: app.ExpectedUserInput, Status: app.TaskStatusActive})
	if strings.ContainsRune(task, rune(0x1b)) || !strings.Contains(task, `\x1b`) {
		t.Fatalf("task text control char not escaped: %q", task)
	}
}

func TestTaskTextShowsTaskMemory(t *testing.T) {
	task := taskText(app.TaskState{
		ID:             "task_test",
		Title:          "day 25",
		Stage:          app.StagePlanning,
		ExpectedAction: app.ExpectedUserInput,
		Status:         app.TaskStatusActive,
		TaskMemory: &app.TaskMemoryState{
			Goal:           "держать цель RAG диалога",
			Clarifications: []string{"проверка через TUI"},
			Constraints:    []string{"ответы с источниками"},
			Terms:          []string{"task memory = state"},
		},
	})
	for _, want := range []string{"Task memory goal", "держать цель RAG", "Task memory clarifications", "проверка через TUI", "ответы с источниками", "task memory = state"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task text missing %q:\n%s", want, task)
		}
	}
}

func TestProviderDisclosurePrintedOnceForOpenRouter(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "openai/gpt-4.1-mini"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Provider = providers.NewOpenRouterProvider(rt.Config.OpenRouterBaseURL)
	var out bytes.Buffer
	ensureProviderDisclosure(&out, rt)
	ensureProviderDisclosure(&out, rt)
	if strings.Count(out.String(), "Provider disclosure:") != 1 || !strings.Contains(out.String(), "Provider API key") {
		t.Fatalf("bad disclosure output: %q", out.String())
	}
}

func TestProviderDisclosureLabelsLocalOllama(t *testing.T) {
	text := providerDisclosureText("http://127.0.0.1:11434/v1")
	for _, want := range []string{"Local provider disclosure:", "local OpenAI-compatible provider", "API key is not required"} {
		if !strings.Contains(text, want) {
			t.Fatalf("local disclosure missing %q: %s", want, text)
		}
	}
}

func TestSemanticValidationEnabledDefaultsAndOverrides(t *testing.T) {
	t.Setenv("ASSISTANT_LLM_VALIDATION", "")
	if semanticValidationEnabled(providers.NewFakeProvider()) {
		t.Fatal("fake provider should not enable semantic validation by default")
	}
	if !semanticValidationEnabled(providers.NewOpenRouterProvider(app.DefaultOpenRouterBaseURL)) {
		t.Fatal("openrouter provider should enable semantic validation by default")
	}
	t.Setenv("ASSISTANT_LLM_VALIDATION", "off")
	if semanticValidationEnabled(providers.NewOpenRouterProvider(app.DefaultOpenRouterBaseURL)) {
		t.Fatal("off override should disable semantic validation")
	}
	t.Setenv("ASSISTANT_LLM_VALIDATION", "on")
	if !semanticValidationEnabled(providers.NewFakeProvider()) {
		t.Fatal("on override should enable semantic validation")
	}
}

func TestInitDoesNotRequireProviderLookup(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", t.TempDir(), "--model", "openai/gpt-4.1-mini", "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v output=%s stderr=%s", err, out.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "Provider disclosure:") {
		t.Fatalf("init should not contact provider or print disclosure: %q", stderr.String())
	}
}

func TestMemoryProposeDisclosesProviderBeforeModelLookup(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	storageDir := t.TempDir()
	mem := memory.NewManager(storageDir)
	if _, _, err := mem.SaveShortExchange(context.Background(), "session_disclose", "student", "", "hello", "hi"); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "openai/gpt-4.1-mini", "memory", "propose"})
	if err := cmd.Execute(); err == nil || app.AsError(err).Code != "missing_api_key" {
		t.Fatalf("want missing_api_key after disclosure, got %v", err)
	}
	if !strings.Contains(stderr.String(), "Provider disclosure:") {
		t.Fatalf("provider disclosure missing: %q", stderr.String())
	}
}

func TestSlashModelDisclosesProviderBeforeLookup(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "openai/gpt-4.1-mini"})
	if err != nil {
		t.Fatal(err)
	}
	rt.Provider = providers.NewOpenRouterProvider(rt.Config.OpenRouterBaseURL)
	var out, diag bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &diag, rt, "session_test", "/model openai/gpt-4.1-mini"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diag.String(), "Provider disclosure:") {
		t.Fatalf("provider disclosure missing: %q", diag.String())
	}
}

func TestPromptAuditMetadataOnlyUnlessRawOptIn(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	t.Setenv("ASSISTANT_PROMPT_AUDIT", "1")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "chat", "--once", "--input", "hello"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(storageDir, "sessions", "*", "prompts.jsonl"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("prompt audit missing matches=%v err=%v", matches, err)
	}
	body, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, "rendered_prompt_sha256") || strings.Contains(text, `"rendered_prompt":`) || strings.Contains(text, `"messages":`) {
		t.Fatalf("metadata audit leaked raw prompt/messages: %s", text)
	}
}

func TestQuietSuppressesNonessentialWarnings(t *testing.T) {
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Quiet {
		t.Fatal("quiet flag not propagated into runtime")
	}
}

func TestChatBlocksSecretsBeforeProviderCall(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runChatExchange(context.Background(), rt, "session_secret", "OPENROUTER_API_KEY=sk-secret123456789", false, false, "")
	if err == nil || !strings.Contains(err.Error(), "secret_blocked") {
		t.Fatalf("want secret_blocked, got %v", err)
	}
}

func TestFakeClassifierResponseEnvKeepsChatVisible(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	t.Setenv("ASSISTANT_FAKE_CLASSIFIER_RESPONSE", "not-json")
	storageDir := t.TempDir()
	cmd := newRootCommand(&globalOptions{})
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--model", "fake/model", "--json", "chat", "--once", "--input", "объясни Go MVP"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("chat should survive classifier failure: %v stderr=%s out=%s", err, stderr.String(), out.String())
	}
	if !strings.Contains(out.String(), `"ok": true`) || !strings.Contains(out.String(), "memory proposal skipped: invalid_json") {
		t.Fatalf("classifier failure did not preserve answer with warning: out=%s stderr=%s", out.String(), stderr.String())
	}
}

func TestPausedTaskBlocksWorkSaveSlash(t *testing.T) {
	t.Setenv("ASSISTANT_PROVIDER", "fake")
	storageDir := t.TempDir()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleSlash(context.Background(), &out, &out, rt, "session_test", "/save work must not save"); err == nil || !strings.Contains(err.Error(), "task_paused") {
		t.Fatalf("want task_paused, got %v", err)
	}
}

func TestPrivacyPurgeRemovesAuditAndTranscriptsOnly(t *testing.T) {
	storageDir := t.TempDir()
	sessionDir := filepath.Join(storageDir, "sessions", "session_test")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"memory_proposals.jsonl": "{}\n",
		"prompts.jsonl":          "{}\n",
		"transcript.md":          "raw transcript",
		"short_term.jsonl":       "{}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(sessionDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(storageDir, "process_audit.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCommand(&globalOptions{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "privacy", "purge", "--audit", "--transcripts", "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "memory_proposals.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("audit not purged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "prompts.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("prompt audit not purged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storageDir, "process_audit.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("process audit not purged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "transcript.md")); !os.IsNotExist(err) {
		t.Fatalf("transcript not purged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "short_term.jsonl")); err != nil {
		t.Fatalf("memory layer removed unexpectedly: %v", err)
	}
}

func TestPrivacyPurgeRejectsSymlinkAuditFile(t *testing.T) {
	storageDir := t.TempDir()
	sessionDir := filepath.Join(storageDir, "sessions", "session_test")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(storageDir, "outside.jsonl")
	if err := os.WriteFile(target, []byte("secret audit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(sessionDir, "memory_proposals.jsonl")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	cmd := newRootCommand(&globalOptions{})
	cmd.SetArgs([]string{"--storage-dir", storageDir, "--json", "privacy", "purge", "--audit", "--yes"})
	if err := cmd.Execute(); err == nil || app.AsError(err).Code != "privacy_purge" {
		t.Fatalf("want privacy_purge symlink rejection, got %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("purge followed symlink target: %v", err)
	}
}

func TestProjectHelpQuestion(t *testing.T) {
	question, ok := projectHelpQuestion(" /help Как устроен проект? ")
	if !ok || question != "Как устроен проект?" {
		t.Fatalf("project help parse = %q, %v", question, ok)
	}
	if _, ok := projectHelpQuestion("/help"); ok {
		t.Fatal("bare help must remain a slash command")
	}
}

func TestEnsureProjectGitMCPIsIdempotent(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	name, err := ensureProjectGitMCP(rt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ensureProjectGitMCP(rt); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, server := range rt.Config.MCPServers {
		if server.Name == name {
			count++
			if server.Command == "" || len(server.Args) < 4 || server.Args[0] != "mcp" || server.Args[1] != "serve-project" {
				t.Fatalf("bad project server: %+v", server)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one project server, got %d: %+v", count, rt.Config.MCPServers)
	}
}

func TestProjectHelpRequiresIndexedRAG(t *testing.T) {
	storageDir := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(workspace)
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runChatExchange(context.Background(), rt, "session_help", "/help Как устроен проект?", false, false, "")
	if app.AsError(err).Code != "project_help_rag_unavailable" {
		t.Fatalf("expected project help RAG error, got %v", err)
	}
}
