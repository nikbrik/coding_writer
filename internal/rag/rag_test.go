package rag

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestScanWorkspaceIgnoresUnsafeAndFindsDocsCode(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "README.md", "# Title\nhello world")
	writeFile(t, root, "internal/app.go", "package internal\n\nfunc Run() {}\n")
	writeFile(t, root, "VERSION", "0.15.1\n")
	writeFile(t, root, ".git/config", "secret")
	writeFile(t, root, ".codingwriter/rag/index.jsonl", "ignore")
	writeFile(t, root, ".tmp/go-cache/cache.json", `{"ignore":true}`)
	writeFile(t, root, "image.png", "\x00\x01")

	docs, ignored, err := ScanWorkspace(ScanOptions{WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 3 {
		t.Fatalf("expected 3 docs, got %d: %#v ignored=%v", len(docs), docs, ignored)
	}
	paths := []string{docs[0].Path, docs[1].Path}
	for _, doc := range docs[2:] {
		paths = append(paths, doc.Path)
	}
	if !contains(paths, "README.md") || !contains(paths, "internal/app.go") || !contains(paths, "VERSION") {
		t.Fatalf("missing expected paths: %v", paths)
	}
}

func TestScanWorkspaceSkipsSymlinkFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeFile(t, root, "README.md", "# Title\nhello world")
	writeFile(t, outside, "outside.md", "# Outside\nmust not be indexed")
	if err := os.Symlink(filepath.Join(outside, "outside.md"), filepath.Join(root, "linked.md")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	docs, ignored, err := ScanWorkspace(ScanOptions{WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Path != "README.md" {
		t.Fatalf("symlink target should not be indexed: docs=%#v ignored=%v", docs, ignored)
	}
	if !contains(ignored, "linked.md") {
		t.Fatalf("symlink should be reported ignored: %v", ignored)
	}
}

func TestChunkersProduceRequiredMetadataAndSections(t *testing.T) {
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	docs := []Document{{
		Source: "workspace",
		Path:   "README.md",
		Title:  "README.md",
		Text:   "# Intro\none two three\n## Details\nfour five six seven eight nine ten",
		Lines:  splitLines("# Intro\none two three\n## Details\nfour five six seven eight nine ten"),
		SHA256: "doc",
	}, {
		Source: "workspace",
		Path:   "internal/demo.go",
		Title:  "demo.go",
		Text:   "package demo\n\ntype Thing struct{}\n\nfunc Run() {}\n",
		Lines:  splitLines("package demo\n\ntype Thing struct{}\n\nfunc Run() {}\n"),
		SHA256: "go",
	}}
	fixed := FixedChunks(docs, 4, 1, now)
	structural := StructuralChunks(docs, 20, 2, now)
	if len(fixed) < 3 {
		t.Fatalf("expected fixed overlap chunks, got %d", len(fixed))
	}
	for _, ch := range append(fixed, structural...) {
		if ch.ChunkID == "" || ch.Source == "" || ch.Title == "" || ch.Section == "" || ch.Path == "" || ch.ContentSHA256 == "" {
			t.Fatalf("chunk missing metadata: %#v", ch)
		}
		if ch.StartLine <= 0 || ch.EndLine < ch.StartLine || ch.TokenCountEstimate <= 0 {
			t.Fatalf("chunk has invalid range/tokens: %#v", ch)
		}
	}
	if !hasSection(structural, "Intro") || !hasSection(structural, "Details") || !hasSection(structural, "Thing") || !hasSection(structural, "Run") {
		t.Fatalf("structural sections missing: %#v", sections(structural))
	}
}

func TestFixedChunksAlwaysMakesProgressWithLargeOverlap(t *testing.T) {
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	doc := Document{
		Source: "workspace",
		Path:   "progress.md",
		Title:  "progress.md",
		Text:   "a b c d e f g h i\nj k\nl m n o p q r s t",
		Lines:  splitLines("a b c d e f g h i\nj k\nl m n o p q r s t"),
	}
	chunks := FixedChunks([]Document{doc}, 10, 9, now)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %#v", chunks)
	}
	lastStart := 0
	for _, ch := range chunks {
		if ch.StartLine <= lastStart {
			t.Fatalf("chunk starts should strictly progress: %#v", chunks)
		}
		lastStart = ch.StartLine
	}
}

func TestBuildIndexStoreAndSearch(t *testing.T) {
	root := t.TempDir()
	storageRoot := filepath.Join(root, "storage")
	workspace := filepath.Join(root, "workspace")
	writeFile(t, workspace, "README.md", "# Trusted verification\ntrusted evidence validates commands\n")
	writeFile(t, workspace, "internal/controller.go", "package internal\n\nfunc RunExchange() {}\n")

	result, err := BuildIndex(context.Background(), IndexOptions{
		WorkspaceRoot: workspace,
		StorageRoot:   storageRoot,
		Model:         "fake/bge-m3",
		Provider:      "fake",
		FixedTokens:   8,
		OverlapTokens: 2,
		Now:           time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC),
	}, FakeEmbedder{ModelID: "fake/bge-m3", Dim: 8})
	if err != nil {
		t.Fatal(err)
	}
	if result.Report.Fixed.Chunks == 0 || result.Report.Structural.Chunks == 0 {
		t.Fatalf("missing strategy chunks: %#v", result.Report)
	}
	store := Store{Root: storageRoot}
	chunks, err := store.LoadChunks(workspace, StrategyStructural)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected stored chunks")
	}
	semantic, err := store.Search(context.Background(), workspace, StrategyStructural, "trusted verification", FakeEmbedder{ModelID: "fake/bge-m3", Dim: 8}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if semantic.Mode != ModeSemantic || len(semantic.Results) == 0 {
		t.Fatalf("expected semantic results: %#v", semantic)
	}
	fallback, err := store.Search(context.Background(), workspace, StrategyStructural, "trusted verification", nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	if fallback.Mode != ModeLexicalFallback || !strings.Contains(fallback.Warning, "semantic unavailable") || len(fallback.Results) == 0 {
		t.Fatalf("expected lexical fallback: %#v", fallback)
	}
}

func TestOllamaEmbedderIncludesHTTPErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embed":
			http.Error(w, `{"error":"batch input rejected"}`, http.StatusBadRequest)
		case "/api/embeddings":
			http.Error(w, `{"error":"legacy unavailable"}`, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	embedder := &OllamaEmbedder{BaseURL: server.URL, ModelID: "bge-m3", Client: server.Client()}
	_, err := embedder.Embed(context.Background(), []string{"smoke test"})
	if err == nil {
		t.Fatal("expected embed error")
	}
	got := err.Error()
	for _, want := range []string{"ollama /api/embed status 400", "batch input rejected", "legacy /api/embeddings fallback failed", "legacy unavailable"} {
		if !strings.Contains(got, want) {
			t.Fatalf("error missing %q: %s", want, got)
		}
	}
}

func TestOllamaEmbedderFallsBackToLegacyEmbeddings(t *testing.T) {
	legacyCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embed":
			http.Error(w, `{"error":"new endpoint unavailable"}`, http.StatusBadRequest)
		case "/api/embeddings":
			legacyCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"embedding":[3,4]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	embedder := &OllamaEmbedder{BaseURL: server.URL, ModelID: "bge-m3", Client: server.Client()}
	vectors, err := embedder.Embed(context.Background(), []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	if legacyCalls != 2 {
		t.Fatalf("expected one legacy call per input, got %d", legacyCalls)
	}
	if len(vectors) != 2 || len(vectors[0]) != 2 || math.Abs(vectors[0][0]-0.6) > 1e-9 || math.Abs(vectors[0][1]-0.8) > 1e-9 {
		t.Fatalf("unexpected normalized vectors: %#v", vectors)
	}
}

func TestOllamaEmbedderTruncatesOversizedInputs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Input) != 1 {
			t.Fatalf("unexpected input count: %d", len(body.Input))
		}
		if got := len([]rune(body.Input[0])); got != ollamaEmbeddingMaxRunes {
			t.Fatalf("expected truncated input length %d, got %d", ollamaEmbeddingMaxRunes, got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[[1,0]]}`))
	}))
	t.Cleanup(server.Close)

	embedder := &OllamaEmbedder{BaseURL: server.URL, ModelID: "bge-m3", Client: server.Client()}
	vectors, err := embedder.Embed(context.Background(), []string{strings.Repeat("x", ollamaEmbeddingMaxRunes+100)})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 1 || len(vectors[0]) != 2 {
		t.Fatalf("unexpected vectors: %#v", vectors)
	}
}

func TestSearchWithOptionsFiltersAndLimitsTopK(t *testing.T) {
	root := t.TempDir()
	storageRoot := filepath.Join(root, "storage")
	workspace := filepath.Join(root, "workspace")
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	chunks := []Chunk{
		testChunk("chunk_a", "a.md", "A", now),
		testChunk("chunk_b", "b.md", "B", now),
		testChunk("chunk_c", "c.md", "C", now),
	}
	embeddings := []Embedding{
		testEmbedding("chunk_a", []float64{1, 0}, now),
		testEmbedding("chunk_b", []float64{0.8, 0.2}, now),
		testEmbedding("chunk_c", []float64{0, 1}, now),
	}
	if _, err := (Store{Root: storageRoot}).WriteIndex(context.Background(), IndexOptions{WorkspaceRoot: workspace, StorageRoot: storageRoot, Now: now}, []Document{{Path: "a.md", SHA256: "a"}}, chunks, chunks, embeddings, embeddings, Report{}); err != nil {
		t.Fatal(err)
	}
	ctx, err := (Store{Root: storageRoot}).SearchWithOptions(context.Background(), SearchOptions{
		WorkspaceRoot: workspace,
		Strategy:      StrategyStructural,
		Query:         "alpha",
		SearchQuery:   "alpha",
		Embedder:      staticEmbedder{vec: []float64{1, 0}},
		TopKBefore:    3,
		TopKAfter:     1,
		MinScore:      0.75,
		RerankEnabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Mode != ModeSemantic || ctx.CandidatesBefore != 3 || ctx.KeptAfterFilter != 2 || ctx.DroppedByFilter != 1 {
		t.Fatalf("bad filter metadata: %#v", ctx)
	}
	if len(ctx.Results) != 1 || ctx.Results[0].Chunk.ChunkID != "chunk_a" {
		t.Fatalf("expected top filtered result chunk_a, got %#v", ctx.Results)
	}
}

func TestSearchWithOptionsRerankerFailureFallsBackToMMR(t *testing.T) {
	root := t.TempDir()
	storageRoot := filepath.Join(root, "storage")
	workspace := filepath.Join(root, "workspace")
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	chunks := []Chunk{
		testChunk("chunk_a", "a.md", "A", now),
		testChunk("chunk_b", "b.md", "B", now),
	}
	embeddings := []Embedding{
		testEmbedding("chunk_a", []float64{1, 0}, now),
		testEmbedding("chunk_b", []float64{0.9, 0.1}, now),
	}
	if _, err := (Store{Root: storageRoot}).WriteIndex(context.Background(), IndexOptions{WorkspaceRoot: workspace, StorageRoot: storageRoot, Now: now}, []Document{{Path: "a.md", SHA256: "a"}}, chunks, chunks, embeddings, embeddings, Report{}); err != nil {
		t.Fatal(err)
	}
	ctx, err := (Store{Root: storageRoot}).SearchWithOptions(context.Background(), SearchOptions{
		WorkspaceRoot: workspace,
		Strategy:      StrategyStructural,
		Query:         "alpha",
		SearchQuery:   "alpha",
		Embedder:      staticEmbedder{vec: []float64{1, 0}},
		TopKBefore:    2,
		TopKAfter:     2,
		MinScore:      0.1,
		RerankEnabled: true,
		Reranker:      failingReranker{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Reranker != "mmr" || ctx.RerankerFallback != "llm_failed" || len(ctx.Results) != 2 {
		t.Fatalf("expected MMR fallback, got %#v", ctx)
	}
}

func TestEmbedChunksBatchesLargeChunkSets(t *testing.T) {
	chunks := make([]Chunk, 0, embeddingBatchSize+3)
	for i := 0; i < embeddingBatchSize+3; i++ {
		chunks = append(chunks, Chunk{
			ChunkID:       "chunk_" + strconv.Itoa(i),
			Path:          "VERSION",
			Title:         "VERSION",
			Section:       "VERSION",
			Text:          "chunk text " + strconv.Itoa(i),
			ContentSHA256: "sum_" + strconv.Itoa(i),
		})
	}
	embedder := &batchRecordingEmbedder{}
	embeddings, err := embedChunks(context.Background(), chunks, embedder, time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(embeddings) != len(chunks) {
		t.Fatalf("expected %d embeddings, got %d", len(chunks), len(embeddings))
	}
	if len(embedder.calls) != 2 {
		t.Fatalf("expected batched embed calls, got %v", embedder.calls)
	}
	if embedder.calls[0] != embeddingBatchSize || embedder.calls[1] != 3 {
		t.Fatalf("unexpected batch sizes: %v", embedder.calls)
	}
	if len(embedder.texts) == 0 || !strings.Contains(embedder.texts[0], "path: VERSION\ntitle: VERSION\nsection: VERSION") {
		t.Fatalf("embedding input must include chunk metadata: %#v", embedder.texts)
	}
	for i, emb := range embeddings {
		if emb.ChunkID != chunks[i].ChunkID || emb.Model != "test/bge-m3" || emb.Provider != "test" {
			t.Fatalf("bad embedding metadata at %d: %#v", i, emb)
		}
	}
}

func TestStoreIsStaleWhenIndexedFileDeleted(t *testing.T) {
	root := t.TempDir()
	storageRoot := filepath.Join(root, "storage")
	workspace := filepath.Join(root, "workspace")
	indexedPath := filepath.Join(workspace, "README.md")
	writeFile(t, workspace, "README.md", "# Trusted verification\ntrusted evidence validates commands\n")

	if _, err := BuildIndex(context.Background(), IndexOptions{
		WorkspaceRoot: workspace,
		StorageRoot:   storageRoot,
		Model:         "fake/bge-m3",
		Provider:      "fake",
		FixedTokens:   8,
		OverlapTokens: 2,
		Now:           time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC),
	}, FakeEmbedder{ModelID: "fake/bge-m3", Dim: 8}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(indexedPath); err != nil {
		t.Fatal(err)
	}
	stale, reason := (Store{Root: storageRoot}).IsStale(workspace)
	if !stale || !strings.Contains(reason, "workspace files changed") {
		t.Fatalf("deleted indexed file should make index stale: stale=%v reason=%q", stale, reason)
	}
}

func TestStoreIsStaleWhenIndexFormatChanges(t *testing.T) {
	root := t.TempDir()
	storageRoot := filepath.Join(root, "storage")
	workspace := filepath.Join(root, "workspace")
	writeFile(t, workspace, "VERSION", "0.15.1\n")

	if _, err := BuildIndex(context.Background(), IndexOptions{
		WorkspaceRoot: workspace,
		StorageRoot:   storageRoot,
		Model:         "fake/bge-m3",
		Provider:      "fake",
		Now:           time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
	}, FakeEmbedder{ModelID: "fake/bge-m3", Dim: 8}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: storageRoot}
	manifest, err := store.LoadManifest(workspace)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Version = CurrentIndexVersion - 1
	dir, err := store.IndexDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	stale, reason := store.IsStale(workspace)
	if !stale || !strings.Contains(reason, "index format changed") {
		t.Fatalf("old index format should require reindex: stale=%v reason=%q", stale, reason)
	}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func hasSection(chunks []Chunk, section string) bool {
	for _, ch := range chunks {
		if ch.Section == section {
			return true
		}
	}
	return false
}

func sections(chunks []Chunk) []string {
	out := make([]string, 0, len(chunks))
	for _, ch := range chunks {
		out = append(out, ch.Section)
	}
	return out
}

type batchRecordingEmbedder struct {
	calls []int
	texts []string
}

func (e *batchRecordingEmbedder) Model() string    { return "test/bge-m3" }
func (e *batchRecordingEmbedder) Provider() string { return "test" }

func (e *batchRecordingEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	e.calls = append(e.calls, len(texts))
	e.texts = append(e.texts, texts...)
	out := make([][]float64, 0, len(texts))
	for i := range texts {
		out = append(out, []float64{float64(i + 1), 1})
	}
	return out, nil
}

type staticEmbedder struct {
	vec []float64
}

func (e staticEmbedder) Model() string    { return "test/model" }
func (e staticEmbedder) Provider() string { return "test" }

func (e staticEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, 0, len(texts))
	for range texts {
		out = append(out, Normalize(e.vec))
	}
	return out, nil
}

type failingReranker struct{}

func (failingReranker) Rerank(ctx context.Context, query string, candidates []SearchResult) (RerankResult, error) {
	return RerankResult{}, context.Canceled
}

func testChunk(id, path, section string, now time.Time) Chunk {
	return Chunk{
		ChunkID:            id,
		Strategy:           StrategyStructural,
		Source:             "workspace",
		Path:               path,
		Title:              path,
		Section:            section,
		StartLine:          1,
		EndLine:            1,
		Text:               section + " text",
		TokenCountEstimate: 2,
		ContentSHA256:      id,
		CreatedAt:          now,
	}
}

func testEmbedding(id string, vec []float64, now time.Time) Embedding {
	return Embedding{
		ChunkID:       id,
		Model:         "test/model",
		Provider:      "test",
		Dimension:     len(vec),
		Vector:        Normalize(vec),
		ContentSHA256: id,
		CreatedAt:     now,
	}
}
