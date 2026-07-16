package process

import (
	"context"
	"fmt"

	"github.com/nikbrik/coding_writer/internal/app"
)

func (c *ProcessController) validateRAGAnswerGrounding(ctx context.Context, sessionID string, task *app.TaskState, input ExchangeInput, parsed ParsedResponse, trustedEvidence []string) []string {
	strictRAG := ragAnswerContractApplies(parsed.ActionKind, input.RAGContext)
	hybrid := parsed.ActionKind == ActionAnswerQuestion && input.RAGContext.AllowToolEvidence
	if !strictRAG && !hybrid {
		return nil
	}
	sections := &RAGAnswerSections{}
	selectedChunks := input.RAGContext.Chunks
	if strictRAG {
		citationErrors, parsedSections := ValidateRAGAnswerCitations(parsed.Raw, input.RAGContext)
		if len(citationErrors) > 0 {
			return citationErrors
		}
		if parsedSections == nil {
			return []string{"rag_citation:internal_parser_missing"}
		}
		sections = parsedSections
		selectedChunks = ragChunksForSources(input.RAGContext.Chunks, sections.Sources)
		_ = c.saveAudit(sessionID, task, parsed.Stage, parsed.ActionKind, "rag_citations_pass", nil, "", "", c.Model, auditReason(fmt.Sprintf("sources=%d quotes=%d", len(sections.Sources), len(sections.Quotes))))
	}
	if c.SemanticValidator == nil {
		return []string{"rag_grounding:validator_unavailable: separate LLM grounding validator is required"}
	}
	result, err := c.SemanticValidator.ValidateRAGGrounding(ctx, RAGGroundingInput{
		SessionID:       sessionID,
		UserInput:       input.Input,
		Answer:          parsed.Raw,
		Sources:         sections.Sources,
		Quotes:          sections.Quotes,
		Chunks:          selectedChunks,
		ToolEvidence:    trustedEvidence,
		UnknownRequired: input.RAGContext.UnknownRequired,
		UnknownReason:   input.RAGContext.UnknownReason,
	})
	if err != nil {
		return []string{"rag_grounding:" + app.AsError(err).Message}
	}
	errs := ragGroundingValidatorErrors(result)
	if len(errs) == 0 {
		_ = c.saveAudit(sessionID, task, parsed.Stage, parsed.ActionKind, "rag_grounding_pass", nil, "", "", c.Model, auditReason("llm pass"))
	}
	return errs
}

func ragChunksForSources(chunks []app.RAGChunk, sources []RAGAnswerSource) []app.RAGChunk {
	byID := make(map[string]app.RAGChunk, len(chunks))
	for _, chunk := range chunks {
		byID[chunk.ChunkID] = chunk
	}
	out := make([]app.RAGChunk, 0, len(sources))
	seen := make(map[string]bool, len(sources))
	for _, source := range sources {
		if seen[source.ChunkID] {
			continue
		}
		if chunk, ok := byID[source.ChunkID]; ok {
			out = append(out, chunk)
			seen[source.ChunkID] = true
		}
	}
	return out
}
