package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/storage"
)

type Store struct {
	Root string
}

func WorkspaceID(root string) string {
	abs, _ := filepath.Abs(root)
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:])[:16]
}

func (s Store) IndexDir(workspaceRoot string) (string, error) {
	return storage.SafeJoin(s.Root, "rag", WorkspaceID(workspaceRoot))
}

func (s Store) WriteIndex(ctx context.Context, opts IndexOptions, docs []Document, fixed []Chunk, structural []Chunk, fixedEmb []Embedding, structuralEmb []Embedding, report Report) (Manifest, error) {
	opts = normalizeOptions(opts)
	dir, err := s.IndexDir(opts.WorkspaceRoot)
	if err != nil {
		return Manifest{}, err
	}
	if err := storage.EnsureDir(dir); err != nil {
		return Manifest{}, err
	}
	if err := storage.RewriteJSONL(filepath.Join(dir, "chunks.fixed.jsonl"), fixed); err != nil {
		return Manifest{}, err
	}
	if err := storage.RewriteJSONL(filepath.Join(dir, "chunks.structural.jsonl"), structural); err != nil {
		return Manifest{}, err
	}
	if err := storage.RewriteJSONL(filepath.Join(dir, "embeddings.fixed.jsonl"), fixedEmb); err != nil {
		return Manifest{}, err
	}
	if err := storage.RewriteJSONL(filepath.Join(dir, "embeddings.structural.jsonl"), structuralEmb); err != nil {
		return Manifest{}, err
	}
	dim := 0
	if len(structuralEmb) > 0 {
		dim = structuralEmb[0].Dimension
	} else if len(fixedEmb) > 0 {
		dim = fixedEmb[0].Dimension
	}
	files := make([]FileRecord, 0, len(docs))
	for _, doc := range docs {
		files = append(files, FileRecord{Path: doc.Path, SHA256: doc.SHA256, SizeBytes: doc.Size, ModAt: doc.ModAt})
	}
	manifest := Manifest{
		Version:            CurrentIndexVersion,
		WorkspaceRoot:      opts.WorkspaceRoot,
		WorkspaceID:        WorkspaceID(opts.WorkspaceRoot),
		EmbeddingProvider:  opts.Provider,
		EmbeddingModel:     opts.Model,
		EmbeddingDimension: dim,
		DefaultStrategy:    DefaultStrategy,
		IndexedAt:          opts.Now,
		Documents:          len(docs),
		Strategies: map[string]StrategyRecord{
			StrategyFixed:      {Chunks: len(fixed), Path: "chunks.fixed.jsonl", EmbeddingsPath: "embeddings.fixed.jsonl"},
			StrategyStructural: {Chunks: len(structural), Path: "chunks.structural.jsonl", EmbeddingsPath: "embeddings.structural.jsonl"},
		},
		Files: files,
	}
	if err := storage.AtomicWriteJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		return Manifest{}, err
	}
	if err := storage.AtomicWriteJSON(filepath.Join(dir, "report.json"), report); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func (s Store) LoadManifest(workspaceRoot string) (Manifest, error) {
	dir, err := s.IndexDir(workspaceRoot)
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	err = storage.ReadJSON(filepath.Join(dir, "manifest.json"), &manifest)
	return manifest, err
}

func (s Store) LoadReport(workspaceRoot string) (Report, error) {
	dir, err := s.IndexDir(workspaceRoot)
	if err != nil {
		return Report{}, err
	}
	var report Report
	err = storage.ReadJSON(filepath.Join(dir, "report.json"), &report)
	return report, err
}

func (s Store) LoadChunks(workspaceRoot, strategy string) ([]Chunk, error) {
	dir, err := s.IndexDir(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if strategy == "" {
		strategy = DefaultStrategy
	}
	return storage.ReadJSONL[Chunk](filepath.Join(dir, "chunks."+strategy+".jsonl"))
}

func (s Store) LoadEmbeddings(workspaceRoot, strategy string) ([]Embedding, error) {
	dir, err := s.IndexDir(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if strategy == "" {
		strategy = DefaultStrategy
	}
	return storage.ReadJSONL[Embedding](filepath.Join(dir, "embeddings."+strategy+".jsonl"))
}

func (s Store) DeleteIndex(workspaceRoot string) error {
	dir, err := s.IndexDir(workspaceRoot)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	return os.RemoveAll(dir)
}

func (s Store) IsStale(workspaceRoot string) (bool, string) {
	manifest, err := s.LoadManifest(workspaceRoot)
	if err != nil {
		return false, ""
	}
	if manifest.Version != CurrentIndexVersion {
		return true, "RAG index format changed"
	}
	byPath := map[string]FileRecord{}
	for _, f := range manifest.Files {
		byPath[f.Path] = f
	}
	docs, _, err := ScanWorkspace(ScanOptions{WorkspaceRoot: workspaceRoot})
	if err != nil {
		return false, ""
	}
	changed := 0
	currentPaths := map[string]bool{}
	for _, doc := range docs {
		currentPaths[doc.Path] = true
		if old, ok := byPath[doc.Path]; !ok || old.SHA256 != doc.SHA256 {
			changed++
		}
	}
	for path := range byPath {
		if !currentPaths[path] {
			changed++
		}
	}
	if changed > 0 {
		return true, strings.TrimSpace(strings.Join([]string{itoa(changed), "workspace files changed after indexing"}, " "))
	}
	return false, ""
}

func (s Store) Search(ctx context.Context, workspaceRoot, strategy, query string, embedder Embedder, topK int) (RetrievalContext, error) {
	return s.SearchWithOptions(ctx, SearchOptions{
		WorkspaceRoot: workspaceRoot,
		Strategy:      strategy,
		Query:         query,
		SearchQuery:   query,
		Embedder:      embedder,
		TopKBefore:    topK,
		TopKAfter:     topK,
		MinScore:      -1,
		Raw:           true,
	})
}

func (s Store) SearchWithOptions(ctx context.Context, opts SearchOptions) (RetrievalContext, error) {
	opts = normalizeSearchOptions(opts)
	start := nowMillis()
	chunks, err := s.LoadChunks(opts.WorkspaceRoot, opts.Strategy)
	if err != nil || len(chunks) == 0 {
		return RetrievalContext{Mode: ModeSkipped, Strategy: opts.Strategy, Warning: "index missing"}, err
	}
	if opts.Embedder == nil {
		return lexical(opts.SearchQuery, chunks, opts.Strategy, "semantic unavailable: embedding model missing", opts.TopKAfter, start), nil
	}
	embeddings, err := s.LoadEmbeddings(opts.WorkspaceRoot, opts.Strategy)
	if err != nil || len(embeddings) == 0 {
		return lexical(opts.SearchQuery, chunks, opts.Strategy, "semantic unavailable: embeddings missing", opts.TopKAfter, start), nil
	}
	queryVecs, err := opts.Embedder.Embed(ctx, []string{opts.SearchQuery})
	if err != nil || len(queryVecs) == 0 {
		return lexical(opts.SearchQuery, chunks, opts.Strategy, "semantic unavailable: "+errString(err), opts.TopKAfter, start), nil
	}
	byID := map[string]Chunk{}
	for _, ch := range chunks {
		byID[ch.ChunkID] = ch
	}
	embByID := map[string]Embedding{}
	results := make([]SearchResult, 0, len(embeddings))
	for _, emb := range embeddings {
		ch, ok := byID[emb.ChunkID]
		if !ok {
			continue
		}
		embByID[emb.ChunkID] = emb
		results = append(results, SearchResult{Chunk: ch, Score: Cosine(queryVecs[0], emb.Vector)})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	bestScore := 0.0
	if len(results) > 0 {
		bestScore = results[0].Score
	}
	if opts.Raw {
		if len(results) > opts.TopKAfter {
			results = results[:opts.TopKAfter]
		}
		return RetrievalContext{
			Mode:             ModeSemantic,
			Strategy:         opts.Strategy,
			Model:            opts.Embedder.Model(),
			DurationMS:       nowMillis() - start,
			OriginalQuery:    opts.Query,
			SearchQuery:      opts.SearchQuery,
			Raw:              true,
			TopKAfter:        opts.TopKAfter,
			BestScore:        bestScore,
			CandidatesBefore: len(results),
			Results:          results,
		}, nil
	}
	candidateTotal := len(results)
	if len(results) > opts.TopKBefore {
		results = results[:opts.TopKBefore]
	}
	candidatesBefore := len(results)
	filtered := make([]SearchResult, 0, len(results))
	for _, result := range results {
		if result.Score >= opts.MinScore {
			filtered = append(filtered, result)
		}
	}
	dropped := candidatesBefore - len(filtered)
	out := RetrievalContext{
		Mode:             ModeSemantic,
		Strategy:         opts.Strategy,
		Model:            opts.Embedder.Model(),
		DurationMS:       nowMillis() - start,
		OriginalQuery:    opts.Query,
		SearchQuery:      opts.SearchQuery,
		Rewrite:          opts.Rewrite,
		MinScore:         opts.MinScore,
		BestScore:        bestScore,
		TopKBefore:       opts.TopKBefore,
		TopKAfter:        opts.TopKAfter,
		CandidatesBefore: candidatesBefore,
		KeptAfterFilter:  len(filtered),
		DroppedByFilter:  dropped,
		Reranker:         "none",
		RerankerModel:    opts.RerankerModel,
		MMRLambda:        opts.MMRLambda,
	}
	if candidateTotal == 0 || len(filtered) == 0 {
		out.Mode = ModeSkipped
		out.Warning = "RAG skipped: no chunks above min_score"
		out.UnknownRequired = true
		out.UnknownReason = "no chunks above min_score"
		return out, nil
	}
	reranked := filtered
	if opts.RerankEnabled && opts.Reranker != nil {
		rerank, err := opts.Reranker.Rerank(ctx, opts.SearchQuery, filtered)
		if err == nil && len(rerank.Results) > 0 {
			reranked = completeRerankResults(rerank.Results, filtered)
			out.Reranker = "llm"
			if rerank.Model != "" {
				out.RerankerModel = rerank.Model
			}
			out.RerankerWarning = rerank.Warning
		} else {
			reranked = mmrRerank(filtered, embByID, opts.TopKAfter, opts.MMRLambda)
			out.Reranker = "mmr"
			out.RerankerFallback = "llm_failed"
			out.RerankerWarning = firstText(errString(err), rerank.Warning)
		}
	} else if opts.RerankEnabled {
		reranked = mmrRerank(filtered, embByID, opts.TopKAfter, opts.MMRLambda)
		out.Reranker = "mmr"
		out.RerankerFallback = "llm_unavailable"
	} else {
		out.Reranker = "disabled"
	}
	if len(reranked) > opts.TopKAfter {
		reranked = reranked[:opts.TopKAfter]
	}
	out.Results = reranked
	out.DurationMS = nowMillis() - start
	return out, nil
}

func normalizeSearchOptions(in SearchOptions) SearchOptions {
	if in.Strategy == "" {
		in.Strategy = DefaultStrategy
	}
	if strings.TrimSpace(in.SearchQuery) == "" {
		in.SearchQuery = in.Query
	}
	if in.Raw {
		if in.TopKAfter <= 0 {
			in.TopKAfter = DefaultSearchTopK
		}
		if in.TopKBefore <= 0 {
			in.TopKBefore = in.TopKAfter
		}
		return in
	}
	if in.TopKBefore <= 0 {
		in.TopKBefore = DefaultTopKBefore
	}
	if in.TopKAfter <= 0 {
		in.TopKAfter = DefaultSearchTopK
	}
	if in.TopKBefore < in.TopKAfter {
		in.TopKBefore = in.TopKAfter
	}
	if in.MinScore < 0 {
		in.MinScore = DefaultMinScore
	}
	if in.MinScore > 1 {
		in.MinScore = 1
	}
	if in.MMRLambda <= 0 || in.MMRLambda > 1 {
		in.MMRLambda = DefaultMMRLambda
	}
	if in.RerankerModel == "" {
		in.RerankerModel = DefaultRerankModel
	}
	return in
}

func completeRerankResults(ranked, candidates []SearchResult) []SearchResult {
	byID := map[string]SearchResult{}
	for _, candidate := range candidates {
		byID[candidate.Chunk.ChunkID] = candidate
	}
	seen := map[string]bool{}
	out := make([]SearchResult, 0, len(candidates))
	for _, result := range ranked {
		id := result.Chunk.ChunkID
		candidate, ok := byID[id]
		if !ok || seen[id] {
			continue
		}
		if result.Score != 0 {
			candidate.Score = result.Score
		}
		out = append(out, candidate)
		seen[id] = true
	}
	for _, candidate := range candidates {
		if !seen[candidate.Chunk.ChunkID] {
			out = append(out, candidate)
		}
	}
	return out
}

func mmrRerank(candidates []SearchResult, embeddings map[string]Embedding, limit int, lambda float64) []SearchResult {
	if limit <= 0 || limit > len(candidates) {
		limit = len(candidates)
	}
	if lambda <= 0 || lambda > 1 {
		lambda = DefaultMMRLambda
	}
	remaining := append([]SearchResult(nil), candidates...)
	selected := make([]SearchResult, 0, limit)
	for len(remaining) > 0 && len(selected) < limit {
		bestIdx := 0
		bestScore := -2.0
		for i, candidate := range remaining {
			diversityPenalty := 0.0
			candidateEmb := embeddings[candidate.Chunk.ChunkID]
			for _, chosen := range selected {
				chosenEmb := embeddings[chosen.Chunk.ChunkID]
				sim := Cosine(candidateEmb.Vector, chosenEmb.Vector)
				if sim > diversityPenalty {
					diversityPenalty = sim
				}
			}
			mmr := lambda*candidate.Score - (1-lambda)*diversityPenalty
			if i == 0 || mmr > bestScore {
				bestScore = mmr
				bestIdx = i
			}
		}
		selected = append(selected, remaining[bestIdx])
		remaining = append(remaining[:bestIdx], remaining[bestIdx+1:]...)
	}
	return selected
}

func lexical(query string, chunks []Chunk, strategy, warning string, topK int, start int64) RetrievalContext {
	terms := strings.Fields(strings.ToLower(query))
	var results []SearchResult
	for _, ch := range chunks {
		text := strings.ToLower(ch.Text)
		score := 0.0
		for _, term := range terms {
			if strings.Contains(text, term) {
				score++
			}
		}
		if score > 0 {
			results = append(results, SearchResult{Chunk: ch, Score: score / float64(len(terms)+1)})
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	if len(results) > topK {
		results = results[:topK]
	}
	bestScore := 0.0
	if len(results) > 0 {
		bestScore = results[0].Score
	}
	return RetrievalContext{Mode: ModeLexicalFallback, Strategy: strategy, Warning: warning, DurationMS: nowMillis() - start, BestScore: bestScore, Results: results}
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func nowMillis() int64 { return time.Now().UnixNano() / int64(time.Millisecond) }
