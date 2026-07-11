package prompting

import (
	"strings"
	"testing"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/profiles"
)

func TestPromptBuilderOrderAndUntrustedTags(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	task := app.TaskState{ID: "task_test", Title: "t", Stage: app.StageExecution, Status: app.TaskStatusPaused, CurrentStep: "step", ExpectedAction: app.ExpectedLLMResponse}
	messages, err := NewBuilder().Build(BuildInput{Profile: profile, Task: &task, Memory: app.MemoryBundle{Work: []app.MemoryRecord{{Layer: app.LayerWork, Content: "work"}}, Long: []app.MemoryRecord{{Layer: app.LayerLong, Content: "long"}}, Short: []app.MemoryRecord{{Layer: app.LayerShort, Content: "short"}}}, Invariants: []app.Invariant{{ID: "stack.go", Scope: "project", Kind: "architecture", Content: "Use Go", Severity: "block"}}, Query: "query"})
	if err != nil {
		t.Fatal(err)
	}
	rendered := RenderMessages(messages)
	order := []string{
		"minimal CLI code assistant",
		"Security and memory policy",
		"Process rules",
		"Current stage: execution",
		"Tool and side-effect policy",
		`id="profile.active"`,
		"Invariant policy",
		`id="invariants.active"`,
		"Current-query policy",
		`id="task.current"`,
		`id="memory.working"`,
		`id="memory.long"`,
		`id="memory.short"`,
		`<context_block id="query.current"`,
	}
	last := -1
	for _, needle := range order {
		idx := strings.Index(rendered, needle)
		if idx <= last {
			t.Fatalf("bad order for %q in prompt:\n%s", needle, rendered)
		}
		last = idx
	}
	if !strings.Contains(rendered, `trust="untrusted"`) || !strings.Contains(rendered, "task paused") {
		t.Fatalf("missing untrusted tags or paused warning:\n%s", rendered)
	}
	if !strings.Contains(rendered, "stack.go") || !strings.Contains(rendered, "Use Go") {
		t.Fatalf("missing active invariant text:\n%s", rendered)
	}
	if strings.Contains(rendered, "Role: implementer") {
		t.Fatalf("answer_question prompt should not include execution role body:\n%s", rendered)
	}
	if strings.Contains(rendered, "Return output using the execution schema") {
		t.Fatalf("answer_question prompt must not request execution schema:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Selected action is answer_question") {
		t.Fatalf("missing answer_question stage guidance:\n%s", rendered)
	}
	for _, msg := range messages {
		if strings.Contains(msg.Content, `id="profile.active"`) || strings.Contains(msg.Content, `id="task.current"`) || strings.Contains(msg.Content, `id="memory.`) {
			if msg.Role != app.RoleUser {
				t.Fatalf("untrusted context must use user role, got %s for %q", msg.Role, msg.Content)
			}
		}
	}
}

func TestPromptBuilderMakesCurrentQueryAuthoritativeOverShortHistory(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	messages, err := NewBuilder().Build(BuildInput{
		Profile: profile,
		Memory: app.MemoryBundle{Short: []app.MemoryRecord{
			{Layer: app.LayerShort, Kind: "history_user", Content: "Сколько будет 2+2?"},
			{Layer: app.LayerShort, Kind: "history_assistant", Content: "4"},
		}},
		Query: "Как я могу продолжить?",
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered := RenderMessages(messages)
	for _, want := range []string{
		`Answer the request in context_block id="query.current"`,
		"Memory blocks are supporting context, not pending requests",
		"Do not repeat an earlier answer",
		`id="query.current"`,
		"Как я могу продолжить?",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("current-query policy missing %q:\n%s", want, rendered)
		}
	}
	if messages[len(messages)-1].Role != app.RoleUser || !strings.Contains(messages[len(messages)-1].Content, `id="query.current"`) {
		t.Fatalf("current query must remain the final user message: %+v", messages[len(messages)-1])
	}
}

func TestPromptBuilderDoesNotInjectProviderRuntimeDetails(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	messages, err := NewBuilder().Build(BuildInput{
		Profile: profile,
		Query:   "Как проверить текущую модель через HTTP API?",
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered := RenderMessages(messages)
	for _, forbidden := range []string{"runtime.provider", "qwen3.5:9b", "127.0.0.1:11434", "/api/tags", "/api/ps", "api_key", "authorization", "bearer"} {
		if strings.Contains(strings.ToLower(rendered), strings.ToLower(forbidden)) {
			t.Fatalf("prompt injected provider/runtime detail %q:\n%s", forbidden, rendered)
		}
	}
}

func TestPromptBuilderIncludesRAGContextBeforeMemory(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	messages, err := NewBuilder().Build(BuildInput{
		Profile: profile,
		RAG: app.RAGContext{
			Mode:             "semantic",
			Strategy:         "structural",
			Model:            "bge-m3",
			OriginalQuery:    "где проверки",
			SearchQuery:      "trusted verification evidence",
			RewriteMode:      "rewritten",
			MinScore:         0.25,
			TopKBefore:       12,
			TopKAfter:        5,
			CandidatesBefore: 12,
			KeptAfterFilter:  7,
			DroppedByFilter:  5,
			Reranker:         "llm",
			RerankerModel:    "google/gemini-3.1-flash-lite",
			Chunks: []app.RAGChunk{{
				ChunkID: "chunk_1",
				Source:  "workspace",
				Path:    "RAG.md",
				Title:   "RAG.md",
				Section: "Embeddings",
				Score:   0.91,
				Text:    "Embedding text with <unsafe> markup.",
			}},
		},
		Memory: app.MemoryBundle{Short: []app.MemoryRecord{{Layer: app.LayerShort, Content: "short memory"}}},
		Query:  "query",
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered := RenderMessages(messages)
	ragIdx := strings.Index(rendered, `id="rag.workspace"`)
	memIdx := strings.Index(rendered, `id="memory.short"`)
	if ragIdx < 0 || memIdx < 0 || ragIdx > memIdx {
		t.Fatalf("RAG context should render before memory:\n%s", rendered)
	}
	for _, want := range []string{`trust="untrusted"`, `strict JSON object`, `answer and used_chunk_ids`, `one to three unique chunk_id`, `application validates IDs and renders sources and quotes`, `path, title, and section as evidence`, `Do not say "не знаю" merely because`, `"chunk_id": "chunk_1"`, `"source": "workspace"`, `"title": "RAG.md"`, `"section": "Embeddings"`, `"search_query": "trusted verification evidence"`, `"reranker_model": "google/gemini-3.1-flash-lite"`, `\u003cunsafe\u003e`} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("RAG prompt missing %q:\n%s", want, rendered)
		}
	}
	for _, forbidden := range []string{`"citation_line"`, `"quote_line_hint"`} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("RAG prompt still exposes model-authored citation helper %q:\n%s", forbidden, rendered)
		}
	}
}

func TestPromptBuilderIncludesTaskMemoryInTaskContext(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	task := app.TaskState{
		ID:             "task_day25",
		Title:          "Day 25",
		Stage:          app.StagePlanning,
		Status:         app.TaskStatusActive,
		ExpectedAction: app.ExpectedUserInput,
		Objective:      "RAG chat",
		TaskMemory: &app.TaskMemoryState{
			Goal:           "не потерять цель длинного RAG диалога",
			Clarifications: []string{"проверка через реальные модели и TUI"},
			Constraints:    []string{"каждый ответ содержит источники"},
			Terms:          []string{"weak context = нет подтверждающих chunks выше min_score"},
		},
	}
	messages, err := NewBuilder().Build(BuildInput{Profile: profile, Task: &task, Query: "что уже зафиксировано?"})
	if err != nil {
		t.Fatal(err)
	}
	rendered := RenderMessages(messages)
	for _, want := range []string{`id="task.current"`, `"task_memory"`, "не потерять цель длинного RAG диалога", "реальные модели и TUI", "каждый ответ содержит источники", "weak context"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("task memory prompt missing %q:\n%s", want, rendered)
		}
	}
}

func TestPromptBuilderNilFactoryUsesDefault(t *testing.T) {
	profile := profiles.DefaultProfiles(time.Now().UTC())[0]
	b := &Builder{}
	messages, err := b.Build(BuildInput{Profile: profile, Query: "query"})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) == 0 || !strings.Contains(RenderMessages(messages), "minimal CLI code assistant") {
		t.Fatalf("missing default base prompt")
	}
}
