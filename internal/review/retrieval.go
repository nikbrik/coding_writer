package review

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/nikbrik/coding_writer/internal/rag"
)

const (
	defaultReviewRAGDocs       = 4
	defaultReviewRAGCode       = 6
	defaultReviewRAGChunkChars = 3000
	maxReviewRAGSources        = 24
	maxReviewRAGChunkChars     = 8000
	maxReviewRAGSearchResults  = 64
	maxReviewQueryChars        = 12000
	maxReviewBodyChars         = 2000
	maxReviewDiffScanChars     = 32000
	maxReviewDiffIdentifiers   = 96
	reviewRAGSearchTimeout     = 45 * time.Second
)

// RAGSource is a bounded repository source supplied to the review model.
type RAGSource struct {
	Kind      string  `json:"kind"`
	ChunkID   string  `json:"chunk_id"`
	Path      string  `json:"path"`
	Section   string  `json:"section"`
	StartLine int     `json:"start_line"`
	EndLine   int     `json:"end_line"`
	Score     float64 `json:"score"`
	Text      string  `json:"text"`
}

// RAGEvidence records the repository context and retrieval provenance used by a review.
type RAGEvidence struct {
	Mode         string      `json:"mode"`
	Strategy     string      `json:"strategy"`
	IndexUsed    bool        `json:"index_used"`
	IndexStale   bool        `json:"index_stale"`
	IndexWarning string      `json:"index_warning,omitempty"`
	IndexedAt    time.Time   `json:"indexed_at,omitempty"`
	Documents    int         `json:"documents"`
	TotalChunks  int         `json:"total_chunks"`
	Docs         []RAGSource `json:"docs"`
	Code         []RAGSource `json:"code"`
}

// WorkspaceRetriever retrieves documentation and code context from a real workspace.
type WorkspaceRetriever struct {
	WorkspaceRoot string
	StorageRoot   string
	Embedder      rag.Embedder
	MaxDocs       int
	MaxCode       int
	MaxChunkChars int
}

type scoredRAGChunk struct {
	chunk rag.Chunk
	score float64
}

// Retrieve uses a fresh persisted structural index when possible. A missing,
// invalid, or stale index falls back to deterministic lexical retrieval over a
// fresh scan of the real workspace.
func (r WorkspaceRetriever) Retrieve(ctx context.Context, pr PullRequest) (RAGEvidence, error) {
	if err := ctx.Err(); err != nil {
		return RAGEvidence{}, err
	}
	workspaceRoot := strings.TrimSpace(r.WorkspaceRoot)
	if workspaceRoot == "" {
		return RAGEvidence{}, fmt.Errorf("review RAG workspace root is required")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return RAGEvidence{}, fmt.Errorf("resolve review RAG workspace: %w", err)
	}
	storageRoot := strings.TrimSpace(r.StorageRoot)
	if storageRoot == "" {
		storageRoot = filepath.Join(absRoot, ".codingwriter")
	}
	limits := normalizedRetrievalLimits(r)
	query := buildReviewRAGQuery(pr)
	terms := lexicalTerms(query, 160)
	store := rag.Store{Root: storageRoot}

	indexExists := persistedManifestExists(store, absRoot)
	manifest, manifestErr := store.LoadManifest(absRoot)
	if manifestErr == nil {
		stale, staleReason := store.IsStale(absRoot)
		if !stale {
			return limits.retrievePersisted(ctx, store, absRoot, manifest, query, terms)
		}
		warning := "stale persisted RAG index"
		if strings.TrimSpace(staleReason) != "" {
			warning += ": " + strings.TrimSpace(staleReason)
		}
		return limits.retrieveInMemory(ctx, absRoot, terms, true, warning, manifest.IndexedAt)
	}

	warning := "persisted RAG index missing; using in-memory lexical retrieval"
	if indexExists {
		warning = "persisted RAG index unreadable; using in-memory lexical retrieval: " + manifestErr.Error()
	}
	return limits.retrieveInMemory(ctx, absRoot, terms, indexExists, warning, time.Time{})
}

func normalizedRetrievalLimits(in WorkspaceRetriever) WorkspaceRetriever {
	out := in
	if out.MaxDocs <= 0 {
		out.MaxDocs = defaultReviewRAGDocs
	}
	if out.MaxCode <= 0 {
		out.MaxCode = defaultReviewRAGCode
	}
	if out.MaxDocs > maxReviewRAGSources {
		out.MaxDocs = maxReviewRAGSources
	}
	if out.MaxCode > maxReviewRAGSources {
		out.MaxCode = maxReviewRAGSources
	}
	if out.MaxDocs+out.MaxCode > maxReviewRAGSources {
		out.MaxCode = maxReviewRAGSources - out.MaxDocs
		if out.MaxCode < 1 {
			out.MaxDocs = maxReviewRAGSources - 1
			out.MaxCode = 1
		}
	}
	if out.MaxChunkChars <= 0 {
		out.MaxChunkChars = defaultReviewRAGChunkChars
	}
	if out.MaxChunkChars < 256 {
		out.MaxChunkChars = 256
	}
	if out.MaxChunkChars > maxReviewRAGChunkChars {
		out.MaxChunkChars = maxReviewRAGChunkChars
	}
	return out
}

func (r WorkspaceRetriever) retrievePersisted(
	ctx context.Context,
	store rag.Store,
	workspaceRoot string,
	manifest rag.Manifest,
	query string,
	terms []string,
) (RAGEvidence, error) {
	searchLimit := (r.MaxDocs + r.MaxCode) * 4
	if searchLimit < 24 {
		searchLimit = 24
	}
	if searchLimit > maxReviewRAGSearchResults {
		searchLimit = maxReviewRAGSearchResults
	}
	searchCtx, cancel := context.WithTimeout(ctx, reviewRAGSearchTimeout)
	defer cancel()
	result, err := store.SearchWithOptions(searchCtx, rag.SearchOptions{
		WorkspaceRoot: workspaceRoot,
		Strategy:      rag.StrategyStructural,
		Query:         query,
		SearchQuery:   query,
		Embedder:      r.Embedder,
		TopKBefore:    searchLimit,
		TopKAfter:     searchLimit,
		Raw:           true,
	})
	if err != nil {
		return RAGEvidence{}, fmt.Errorf("search persisted review RAG index: %w", err)
	}

	primary := make([]scoredRAGChunk, 0, len(result.Results))
	for _, item := range result.Results {
		primary = append(primary, scoredRAGChunk{chunk: item.Chunk, score: item.Score})
	}
	docs, code := selectRAGSources(primary, nil, nil, r.MaxDocs, r.MaxCode, r.MaxChunkChars)
	warning := strings.TrimSpace(result.Warning)
	mode := result.Mode
	if len(docs) < r.MaxDocs || len(code) < r.MaxCode {
		chunks, loadErr := store.LoadChunks(workspaceRoot, rag.StrategyStructural)
		if loadErr != nil {
			return RAGEvidence{}, fmt.Errorf("load persisted review RAG chunks: %w", loadErr)
		}
		ranked := rankLexicalChunks(chunks, terms)
		beforeDocs, beforeCode := len(docs), len(code)
		docs, code = selectRAGSources(ranked, docs, code, r.MaxDocs, r.MaxCode, r.MaxChunkChars)
		if len(docs) > beforeDocs || len(code) > beforeCode {
			warning = joinRAGWarnings(warning, "deterministic lexical supplement used for documentation/code coverage")
			if mode == "" || mode == rag.ModeSkipped {
				mode = rag.ModeLexicalFallback
			}
		}
	}

	totalChunks := manifest.Strategies[rag.StrategyStructural].Chunks
	if totalChunks == 0 {
		if chunks, loadErr := store.LoadChunks(workspaceRoot, rag.StrategyStructural); loadErr == nil {
			totalChunks = len(chunks)
		}
	}
	evidence := RAGEvidence{
		Mode:         mode,
		Strategy:     rag.StrategyStructural,
		IndexUsed:    true,
		IndexWarning: warning,
		IndexedAt:    manifest.IndexedAt,
		Documents:    manifest.Documents,
		TotalChunks:  totalChunks,
		Docs:         docs,
		Code:         code,
	}
	if err := requireDocumentationAndCode(evidence); err != nil {
		return RAGEvidence{}, err
	}
	return evidence, nil
}

func (r WorkspaceRetriever) retrieveInMemory(
	ctx context.Context,
	workspaceRoot string,
	terms []string,
	indexStale bool,
	warning string,
	indexedAt time.Time,
) (RAGEvidence, error) {
	if err := ctx.Err(); err != nil {
		return RAGEvidence{}, err
	}
	documents, _, err := rag.ScanWorkspace(rag.ScanOptions{WorkspaceRoot: workspaceRoot})
	if err != nil {
		return RAGEvidence{}, fmt.Errorf("scan workspace for review RAG: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return RAGEvidence{}, err
	}
	chunks := rag.StructuralChunks(documents, rag.DefaultFixedTokens, rag.DefaultOverlapTokens, time.Now().UTC())
	ranked := rankLexicalChunks(chunks, terms)
	docs, code := selectRAGSources(ranked, nil, nil, r.MaxDocs, r.MaxCode, r.MaxChunkChars)
	evidence := RAGEvidence{
		Mode:         rag.ModeLexicalFallback,
		Strategy:     rag.StrategyStructural,
		IndexUsed:    false,
		IndexStale:   indexStale,
		IndexWarning: warning,
		IndexedAt:    indexedAt,
		Documents:    len(documents),
		TotalChunks:  len(chunks),
		Docs:         docs,
		Code:         code,
	}
	if err := requireDocumentationAndCode(evidence); err != nil {
		return RAGEvidence{}, err
	}
	return evidence, nil
}

func persistedManifestExists(store rag.Store, workspaceRoot string) bool {
	dir, err := store.IndexDir(workspaceRoot)
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "manifest.json"))
	return err == nil && !info.IsDir()
}

func buildReviewRAGQuery(pr PullRequest) string {
	var b strings.Builder
	b.WriteString("pull request code review")
	writeQueryField(&b, "repository", pr.Repository, 300)
	writeQueryField(&b, "title", pr.Title, 800)
	writeQueryField(&b, "base", shortReviewSHA(pr.BaseSHA), 20)
	writeQueryField(&b, "head", shortReviewSHA(pr.HeadSHA), 20)

	paths := make([]string, 0, len(pr.Files)*2)
	seenPaths := map[string]bool{}
	for _, file := range pr.Files {
		for _, path := range []string{file.Path, file.PreviousFilename} {
			path = strings.TrimSpace(path)
			if path == "" || seenPaths[path] {
				continue
			}
			seenPaths[path] = true
			paths = append(paths, truncateRunes(path, 300))
			if len(paths) >= 80 {
				break
			}
		}
		if len(paths) >= 80 {
			break
		}
	}
	writeQueryField(&b, "changed paths", strings.Join(paths, " "), 5000)

	diffSample := truncateRunes(pr.Diff, maxReviewDiffScanChars)
	diffIdentifiers := lexicalTerms(diffSample, maxReviewDiffIdentifiers)
	writeQueryField(&b, "diff identifiers", strings.Join(diffIdentifiers, " "), 3000)
	writeQueryField(&b, "description", pr.Body, maxReviewBodyChars)
	return truncateRunes(strings.TrimSpace(b.String()), maxReviewQueryChars)
}

func writeQueryField(b *strings.Builder, label, value string, limit int) {
	value = strings.Join(strings.Fields(truncateRunes(value, limit)), " ")
	if value == "" {
		return
	}
	b.WriteString("\n")
	b.WriteString(label)
	b.WriteString(": ")
	b.WriteString(value)
}

func shortReviewSHA(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 12 {
		return value[:12]
	}
	return value
}

func lexicalTerms(value string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	seen := map[string]bool{}
	terms := make([]string, 0, limit)
	var token []rune
	flush := func() {
		if len(token) < 2 {
			token = token[:0]
			return
		}
		term := strings.ToLower(string(token))
		token = token[:0]
		if len([]rune(term)) > 80 || seen[term] {
			return
		}
		seen[term] = true
		terms = append(terms, term)
	}
	for _, char := range value {
		if unicode.IsLetter(char) || unicode.IsDigit(char) || char == '_' || char == '-' {
			token = append(token, unicode.ToLower(char))
			continue
		}
		flush()
		if len(terms) >= limit {
			return terms[:limit]
		}
	}
	flush()
	if len(terms) > limit {
		terms = terms[:limit]
	}
	return terms
}

func rankLexicalChunks(chunks []rag.Chunk, terms []string) []scoredRAGChunk {
	ranked := make([]scoredRAGChunk, 0, len(chunks))
	for _, chunk := range chunks {
		ranked = append(ranked, scoredRAGChunk{chunk: chunk, score: lexicalChunkScore(chunk, terms)})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].chunk.Path != ranked[j].chunk.Path {
			return ranked[i].chunk.Path < ranked[j].chunk.Path
		}
		if ranked[i].chunk.StartLine != ranked[j].chunk.StartLine {
			return ranked[i].chunk.StartLine < ranked[j].chunk.StartLine
		}
		return ranked[i].chunk.ChunkID < ranked[j].chunk.ChunkID
	})
	return ranked
}

func lexicalChunkScore(chunk rag.Chunk, terms []string) float64 {
	if len(terms) == 0 {
		return 0
	}
	path := strings.ToLower(chunk.Path)
	section := strings.ToLower(chunk.Section)
	text := strings.ToLower(chunk.Text)
	score := 0.0
	for _, term := range terms {
		switch {
		case strings.Contains(path, term):
			score += 3
		case strings.Contains(section, term):
			score += 2
		case strings.Contains(text, term):
			score++
		}
	}
	return score / float64(len(terms)*3)
}

func selectRAGSources(
	ranked []scoredRAGChunk,
	docs []RAGSource,
	code []RAGSource,
	maxDocs int,
	maxCode int,
	maxChunkChars int,
) ([]RAGSource, []RAGSource) {
	docs = append([]RAGSource(nil), docs...)
	code = append([]RAGSource(nil), code...)
	seen := map[string]bool{}
	for _, source := range append(append([]RAGSource(nil), docs...), code...) {
		seen[ragSourceKey(source.ChunkID, source.Path, source.StartLine, source.EndLine)] = true
	}
	for _, item := range ranked {
		key := ragSourceKey(item.chunk.ChunkID, item.chunk.Path, item.chunk.StartLine, item.chunk.EndLine)
		if seen[key] {
			continue
		}
		documentation := isDocumentationPath(item.chunk.Path)
		if documentation && len(docs) >= maxDocs || !documentation && len(code) >= maxCode {
			continue
		}
		source := RAGSource{
			Kind:      "code",
			ChunkID:   item.chunk.ChunkID,
			Path:      item.chunk.Path,
			Section:   item.chunk.Section,
			StartLine: item.chunk.StartLine,
			EndLine:   item.chunk.EndLine,
			Score:     item.score,
			Text:      truncateRunes(item.chunk.Text, maxChunkChars),
		}
		if documentation {
			source.Kind = "documentation"
			docs = append(docs, source)
		} else {
			code = append(code, source)
		}
		seen[key] = true
		if len(docs) >= maxDocs && len(code) >= maxCode {
			break
		}
	}
	return docs, code
}

func ragSourceKey(chunkID, path string, start, end int) string {
	if strings.TrimSpace(chunkID) != "" {
		return chunkID
	}
	return fmt.Sprintf("%s:%d:%d", path, start, end)
}

func isDocumentationPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if base == "readme" || strings.HasPrefix(base, "readme.") {
		return true
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".md", ".mdx", ".txt", ".rst", ".adoc", ".json", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf":
		return true
	default:
		return false
	}
}

func requireDocumentationAndCode(evidence RAGEvidence) error {
	if len(evidence.Docs) == 0 || len(evidence.Code) == 0 {
		return fmt.Errorf(
			"review RAG requires documentation and code sources: documentation=%d code=%d documents=%d chunks=%d",
			len(evidence.Docs), len(evidence.Code), evidence.Documents, evidence.TotalChunks,
		)
	}
	return nil
}

func joinRAGWarnings(values ...string) string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return strings.Join(out, "; ")
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}
