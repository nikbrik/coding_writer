package process

import (
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/rag"
)

func TestValidateRAGAnswerCitationsAcceptsExactQuotes(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "RAG must cite source metadata and quote exact retrieved text.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
RAG must cite source metadata.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="RAG must cite source metadata"`

	errs, sections := ValidateRAGAnswerCitations(raw, ctx)
	if len(errs) != 0 {
		t.Fatalf("expected exact citations to pass, got %+v", errs)
	}
	if sections == nil || len(sections.Sources) != 1 || len(sections.Quotes) != 1 {
		t.Fatalf("unexpected parsed sections: %+v", sections)
	}
}

func TestEnsureRAGAnswerCitationsAddsCanonicalSourcesAndQuotes(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "workspace",
			Path:    "docs/rag.md",
			Section: "RAG setup",
			ChunkID: "chunk-setup",
			Text:    "RAG setup installs the embedding model and builds the initial index.",
			Score:   0.87,
		}},
	}
	repaired := EnsureRAGAnswerCitations("## Ответ\nRAG setup builds the initial index.", ctx)
	if !strings.Contains(repaired, `source="workspace"`) || !strings.Contains(repaired, `chunk_id="chunk-setup"`) || !strings.Contains(repaired, `score=0.87`) {
		t.Fatalf("canonical citations missing:\n%s", repaired)
	}
	errs, _ := ValidateRAGAnswerCitations(repaired, ctx)
	if len(errs) != 0 {
		t.Fatalf("canonical citations should validate, got %+v\n%s", errs, repaired)
	}
}

func TestValidateRAGAnswerCitationsRejectsInventedQuote(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Only exact retrieved text may be quoted.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="invented quote"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:quote_not_in_chunk") {
		t.Fatalf("expected quote_not_in_chunk, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsRejectsMissingScore(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Only exact retrieved text may be quoted.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1"

## Цитаты
- chunk_id="chunk-1" quote="Only exact retrieved text"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:source_missing_required_field") {
		t.Fatalf("expected source_missing_required_field, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsRejectsSourceMetadataMismatch(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Only exact retrieved text may be quoted.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="wrong.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="Only exact retrieved text"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:source_metadata_mismatch") {
		t.Fatalf("expected source_metadata_mismatch, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsRejectsSourceScoreMismatch(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Only exact retrieved text may be quoted.",
			Score:   0.914,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.42

## Цитаты
- chunk_id="chunk-1" quote="Only exact retrieved text"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:source_score_mismatch") {
		t.Fatalf("expected source_score_mismatch, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsAcceptsRoundedSourceScore(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Only exact retrieved text may be quoted.",
			Score:   0.914,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="Only exact retrieved text"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if len(errs) != 0 {
		t.Fatalf("expected rounded score to pass, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsRequiresUnknownAnswer(t *testing.T) {
	ctx := app.RAGContext{Mode: rag.ModeSemantic, UnknownRequired: true}
	raw := `## Ответ
Конечно, ответ такой.

## Источники
- нет

## Цитаты
- нет`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:unknown_required_missing_ne_znayu") {
		t.Fatalf("expected unknown_required error, got %+v", errs)
	}
}

func TestValidateRAGAnswerCitationsRejectsFakeSourcesWhenUnknownRequired(t *testing.T) {
	ctx := app.RAGContext{Mode: rag.ModeSemantic, UnknownRequired: true}
	raw := `## Ответ
не знаю по найденному контексту.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="invented"`

	errs, _ := ValidateRAGAnswerCitations(raw, ctx)
	if !containsRAGError(errs, "rag_citation:unknown_required_fake_source") || !containsRAGError(errs, "rag_citation:unknown_required_fake_quote") {
		t.Fatalf("expected fake source and quote errors, got %+v", errs)
	}
}

func TestRepairRAGAnswerCitationsReplacesInexactQuote(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Exact retrieved text should be copied for citations.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="chunk-1" quote="Exact retrieved text should be copied..."`

	repaired := RepairRAGAnswerCitations(raw, ctx)
	if repaired == raw {
		t.Fatal("expected inexact quote to be repaired")
	}
	if !strings.Contains(repaired, `quote="Exact retrieved text should be copied for citations."`) {
		t.Fatalf("expected canonical exact quote, got:\n%s", repaired)
	}
	errs, _ := ValidateRAGAnswerCitations(repaired, ctx)
	if len(errs) != 0 {
		t.Fatalf("expected repaired answer to pass citation validation, got %+v", errs)
	}
}

func TestRepairRAGAnswerCitationsLeavesUnknownChunkID(t *testing.T) {
	ctx := app.RAGContext{
		Mode: rag.ModeSemantic,
		Chunks: []app.RAGChunk{{
			Source:  "lecture",
			Path:    "docs/rag.md",
			Section: "RAG",
			ChunkID: "chunk-1",
			Text:    "Exact retrieved text should be copied for citations.",
			Score:   0.91,
		}},
	}
	raw := `## Ответ
Ответ.

## Источники
- source="lecture" path="docs/rag.md" section="RAG" chunk_id="chunk-1" score=0.91

## Цитаты
- chunk_id="missing-chunk" quote="made up"`

	repaired := RepairRAGAnswerCitations(raw, ctx)
	if repaired != raw {
		t.Fatalf("expected unknown chunk id to stay unrepaired, got:\n%s", repaired)
	}
}

func containsRAGError(errs []string, code string) bool {
	for _, err := range errs {
		if strings.Contains(err, code) {
			return true
		}
	}
	return false
}
