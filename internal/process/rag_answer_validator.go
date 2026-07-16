package process

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/rag"
)

type RAGAnswerSections struct {
	Answer  string
	Sources []RAGAnswerSource
	Quotes  []RAGAnswerQuote
}

type RAGAnswerDraft struct {
	Answer       string   `json:"answer"`
	UsedChunkIDs []string `json:"used_chunk_ids"`
}

type RAGAnswerSource struct {
	Source   string  `json:"source"`
	Path     string  `json:"path"`
	Section  string  `json:"section"`
	ChunkID  string  `json:"chunk_id"`
	Score    float64 `json:"score"`
	Raw      string  `json:"raw"`
	scoreRaw string
	scoreOK  bool
}

type RAGAnswerQuote struct {
	ChunkID string `json:"chunk_id"`
	Quote   string `json:"quote"`
	Raw     string `json:"raw"`
}

func RenderRAGAnswerDraft(raw string, ctx app.RAGContext) (string, *RAGAnswerDraft, []string) {
	cleaned := stripMarkdownFences(raw)
	if cleaned == "" {
		return "", nil, []string{"rag_draft:empty_json"}
	}
	var draft RAGAnswerDraft
	if err := decodeStrict(cleaned, &draft); err != nil {
		return "", nil, []string{"rag_draft:invalid_json: " + err.Error()}
	}
	draft.Answer = strings.TrimSpace(draft.Answer)
	if draft.Answer == "" {
		return "", &draft, []string{"rag_draft:missing_answer"}
	}
	if len(draft.UsedChunkIDs) == 0 {
		return "", &draft, []string{"rag_draft:no_used_chunks"}
	}
	if len(draft.UsedChunkIDs) > 3 {
		return "", &draft, []string{"rag_draft:too_many_used_chunks"}
	}
	chunks := make(map[string]app.RAGChunk, len(ctx.Chunks))
	for _, chunk := range ctx.Chunks {
		chunks[chunk.ChunkID] = chunk
	}
	seen := make(map[string]bool, len(draft.UsedChunkIDs))
	selected := make([]app.RAGChunk, 0, len(draft.UsedChunkIDs))
	errs := []string{}
	for i, id := range draft.UsedChunkIDs {
		id = strings.TrimSpace(id)
		draft.UsedChunkIDs[i] = id
		if id == "" {
			errs = append(errs, "rag_draft:empty_chunk_id")
			continue
		}
		if seen[id] {
			errs = append(errs, "rag_draft:duplicate_chunk_id")
			continue
		}
		seen[id] = true
		chunk, ok := chunks[id]
		if !ok {
			errs = append(errs, "rag_draft:unknown_chunk_id")
			continue
		}
		selected = append(selected, chunk)
	}
	if len(errs) > 0 {
		return "", &draft, filterEmpty(errs)
	}
	sourceLines, quoteLines := canonicalRAGCitationLinesForChunks(selected)
	if len(sourceLines) != len(selected) || len(quoteLines) != len(selected) {
		return "", &draft, []string{"rag_draft:unrenderable_chunk"}
	}
	rendered := "## Ответ\n" + draft.Answer + "\n\n## Источники\n" + strings.Join(sourceLines, "\n") + "\n\n## Цитаты\n" + strings.Join(quoteLines, "\n")
	return rendered, &draft, nil
}

func ParseRAGAnswerSections(raw string) (RAGAnswerSections, []string) {
	var out RAGAnswerSections
	sections := map[string][]string{}
	current := ""
	duplicates := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case "## Ответ", "## Источники", "## Цитаты":
			if _, ok := sections[trimmed]; ok {
				duplicates[trimmed] = true
			}
			current = trimmed
			if _, ok := sections[current]; !ok {
				sections[current] = nil
			}
			continue
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}
	errs := []string{}
	for _, heading := range []string{"## Ответ", "## Источники", "## Цитаты"} {
		if _, ok := sections[heading]; !ok {
			errs = append(errs, "rag_citation:missing_"+ragSectionCode(heading)+"_section")
		}
		if duplicates[heading] {
			errs = append(errs, "rag_citation:duplicate_"+ragSectionCode(heading)+"_section")
		}
	}
	out.Answer = strings.TrimSpace(strings.Join(sections["## Ответ"], "\n"))
	for _, line := range sections["## Источники"] {
		if item, ok := parseRAGAnswerSource(line); ok {
			out.Sources = append(out.Sources, item)
		}
	}
	for _, line := range sections["## Цитаты"] {
		if item, ok := parseRAGAnswerQuote(line); ok {
			out.Quotes = append(out.Quotes, item)
		}
	}
	return out, errs
}

func ValidateRAGAnswerCitations(raw string, ctx app.RAGContext) ([]string, *RAGAnswerSections) {
	sections, errs := ParseRAGAnswerSections(raw)
	if ctx.UnknownRequired {
		if !strings.Contains(strings.ToLower(sections.Answer), "не знаю") {
			errs = append(errs, "rag_citation:unknown_required_missing_ne_znayu")
		}
		if len(ctx.Chunks) == 0 {
			for _, source := range sections.Sources {
				if source.Source != "" || source.Path != "" || source.Section != "" || source.ChunkID != "" {
					errs = append(errs, "rag_citation:unknown_required_fake_source")
				}
			}
			for _, quote := range sections.Quotes {
				if quote.ChunkID != "" || quote.Quote != "" {
					errs = append(errs, "rag_citation:unknown_required_fake_quote")
				}
			}
		}
		return filterEmpty(errs), &sections
	}
	if len(sections.Sources) == 0 {
		errs = append(errs, "rag_citation:no_sources")
	}
	if len(sections.Quotes) == 0 {
		errs = append(errs, "rag_citation:no_quotes")
	}
	chunks := map[string]app.RAGChunk{}
	for _, chunk := range ctx.Chunks {
		chunks[chunk.ChunkID] = chunk
	}
	sourced := map[string]bool{}
	for _, source := range sections.Sources {
		if source.Source == "" || source.Path == "" || source.Section == "" || source.ChunkID == "" || source.scoreRaw == "" {
			errs = append(errs, "rag_citation:source_missing_required_field")
			continue
		}
		if !source.scoreOK {
			errs = append(errs, "rag_citation:source_invalid_score")
			continue
		}
		chunk, ok := chunks[source.ChunkID]
		if !ok {
			errs = append(errs, "rag_citation:unknown_chunk_id")
			continue
		}
		if source.Source != chunk.Source || source.Path != chunk.Path || source.Section != chunk.Section {
			errs = append(errs, "rag_citation:source_metadata_mismatch")
			continue
		}
		if !ragScoreMatches(source.Score, chunk.Score) {
			errs = append(errs, "rag_citation:source_score_mismatch")
			continue
		}
		sourced[source.ChunkID] = true
	}
	for _, quote := range sections.Quotes {
		if quote.ChunkID == "" || quote.Quote == "" {
			errs = append(errs, "rag_citation:quote_missing_required_field")
			continue
		}
		chunk, ok := chunks[quote.ChunkID]
		if !ok {
			errs = append(errs, "rag_citation:unknown_chunk_id")
			continue
		}
		if !sourced[quote.ChunkID] {
			errs = append(errs, "rag_citation:quote_chunk_not_sourced")
		}
		if !strings.Contains(normalizeRAGWhitespace(chunk.Text), normalizeRAGWhitespace(quote.Quote)) {
			errs = append(errs, "rag_citation:quote_not_in_chunk")
		}
	}
	return filterEmpty(errs), &sections
}

func RepairRAGAnswerCitations(raw string, ctx app.RAGContext) string {
	sections, errs := ParseRAGAnswerSections(raw)
	if len(errs) > 0 || ctx.UnknownRequired || len(sections.Quotes) == 0 {
		return raw
	}
	chunks := map[string]app.RAGChunk{}
	for _, chunk := range ctx.Chunks {
		chunks[chunk.ChunkID] = chunk
	}
	changed := false
	quoteLines := make([]string, 0, len(sections.Quotes))
	for _, quote := range sections.Quotes {
		chunk, ok := chunks[quote.ChunkID]
		if !ok || quote.Quote == "" || strings.Contains(normalizeRAGWhitespace(chunk.Text), normalizeRAGWhitespace(quote.Quote)) {
			quoteLines = append(quoteLines, quote.Raw)
			continue
		}
		repaired := canonicalRAGQuote(chunk.Text)
		if repaired == "" {
			quoteLines = append(quoteLines, quote.Raw)
			continue
		}
		quoteLines = append(quoteLines, "- chunk_id="+ragQuoteValue(quote.ChunkID)+" quote="+ragQuoteValue(repaired))
		changed = true
	}
	if !changed {
		return raw
	}
	sourceLines := make([]string, 0, len(sections.Sources))
	for _, source := range sections.Sources {
		sourceLines = append(sourceLines, source.Raw)
	}
	return "## Ответ\n" + strings.TrimSpace(sections.Answer) + "\n\n## Источники\n" + strings.Join(sourceLines, "\n") + "\n\n## Цитаты\n" + strings.Join(quoteLines, "\n")
}

func EnsureRAGAnswerCitations(raw string, ctx app.RAGContext) string {
	if ctx.UnknownRequired || len(ctx.Chunks) == 0 {
		return raw
	}
	sections, errs := ParseRAGAnswerSections(raw)
	if len(errs) == 0 {
		citationErrs, _ := ValidateRAGAnswerCitations(raw, ctx)
		if len(citationErrs) == 0 {
			return raw
		}
	}
	answer := strings.TrimSpace(sections.Answer)
	if answer == "" {
		answer = strings.TrimSpace(raw)
	}
	if answer == "" {
		answer = "не знаю. Не могу подтвердить ответ по найденным цитатам."
	}
	sourceLines, quoteLines := canonicalRAGCitationLines(ctx)
	if len(sourceLines) == 0 || len(quoteLines) == 0 {
		return raw
	}
	return "## Ответ\n" + answer + "\n\n## Источники\n" + strings.Join(sourceLines, "\n") + "\n\n## Цитаты\n" + strings.Join(quoteLines, "\n")
}

func canonicalRAGCitationLines(ctx app.RAGContext) ([]string, []string) {
	limit := len(ctx.Chunks)
	if limit > 3 {
		limit = 3
	}
	return canonicalRAGCitationLinesForChunks(ctx.Chunks[:limit])
}

func canonicalRAGCitationLinesForChunks(chunks []app.RAGChunk) ([]string, []string) {
	sourceLines := make([]string, 0, len(chunks))
	quoteLines := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		quote := canonicalRAGQuote(chunk.Text)
		if chunk.Source == "" || chunk.Path == "" || chunk.Section == "" || chunk.ChunkID == "" || quote == "" {
			continue
		}
		sourceLines = append(sourceLines, fmt.Sprintf("- source=%s path=%s section=%s chunk_id=%s score=%.2f", ragQuoteValue(chunk.Source), ragQuoteValue(chunk.Path), ragQuoteValue(chunk.Section), ragQuoteValue(chunk.ChunkID), chunk.Score))
		quoteLines = append(quoteLines, fmt.Sprintf("- chunk_id=%s quote=%s", ragQuoteValue(chunk.ChunkID), ragQuoteValue(quote)))
	}
	return sourceLines, quoteLines
}

func ragAnswerContractApplies(action ActionKind, ctx app.RAGContext) bool {
	if action != ActionAnswerQuestion {
		return false
	}
	if ctx.AllowToolEvidence {
		return false
	}
	if ctx.UnknownRequired {
		return true
	}
	return ctx.Mode == rag.ModeSemantic && len(ctx.Chunks) > 0
}

func ragGroundingValidatorErrors(result RAGGroundingResult) []string {
	if result.Verdict == "pass" {
		return nil
	}
	if len(result.Findings) == 0 {
		return []string{"rag_grounding:semantic_rejection: grounding validator rejected answer"}
	}
	errs := make([]string, 0, len(result.Findings))
	for _, finding := range result.Findings {
		code := strings.TrimSpace(finding.Code)
		if code == "" {
			code = "semantic_rejection"
		}
		problem := strings.TrimSpace(finding.Problem)
		if problem == "" {
			problem = "grounding validator rejected answer"
		}
		errs = append(errs, "rag_grounding:"+code+": "+problem)
	}
	return errs
}

func groundedUnknownAnswer(ctx app.RAGContext) string {
	minScore := ctx.MinScore
	if minScore == 0 {
		minScore = rag.DefaultMinScore
	}
	return fmt.Sprintf("## Ответ\nне знаю по найденному контексту. Уточните вопрос или укажите файл, раздел или термин, который нужно искать.\n\n## Источники\n- нет релевантных источников выше порога min_score=%.2f\n\n## Цитаты\n- нет цитат: релевантные chunks не найдены", minScore)
}

func groundedFailureAnswer(ctx app.RAGContext) string {
	answer := "## Ответ\nне знаю. Не могу подтвердить ответ по найденным цитатам. Уточните вопрос или проверьте результаты через /rag search."
	sourceLines, quoteLines := canonicalRAGCitationLines(ctx)
	if len(sourceLines) == 0 || len(quoteLines) == 0 {
		return answer + "\n\n## Источники\n- проверка источников не пройдена\n\n## Цитаты\n- проверка цитат не пройдена"
	}
	return answer + "\n\n## Источники\n" + strings.Join(sourceLines, "\n") + "\n\n## Цитаты\n" + strings.Join(quoteLines, "\n")
}

func ragSectionCode(heading string) string {
	switch heading {
	case "## Ответ":
		return "answer"
	case "## Источники":
		return "sources"
	case "## Цитаты":
		return "quotes"
	default:
		return "unknown"
	}
}

func parseRAGAnswerSource(line string) (RAGAnswerSource, bool) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
	if raw == "" {
		return RAGAnswerSource{}, false
	}
	fields := parseRAGKeyValues(raw)
	scoreRaw := strings.TrimSpace(fields["score"])
	score, scoreErr := strconv.ParseFloat(scoreRaw, 64)
	scoreOK := scoreErr == nil && !math.IsNaN(score) && !math.IsInf(score, 0)
	return RAGAnswerSource{
		Source:   fields["source"],
		Path:     fields["path"],
		Section:  fields["section"],
		ChunkID:  fields["chunk_id"],
		Score:    score,
		Raw:      line,
		scoreRaw: scoreRaw,
		scoreOK:  scoreOK,
	}, true
}

func ragScoreMatches(sourceScore, chunkScore float64) bool {
	const epsilon = 0.000001
	if math.Abs(sourceScore-chunkScore) <= epsilon {
		return true
	}
	roundedChunkScore := math.Round(chunkScore*100) / 100
	return math.Abs(sourceScore-roundedChunkScore) <= epsilon
}

func parseRAGAnswerQuote(line string) (RAGAnswerQuote, bool) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
	if raw == "" {
		return RAGAnswerQuote{}, false
	}
	fields := parseRAGKeyValues(raw)
	return RAGAnswerQuote{ChunkID: fields["chunk_id"], Quote: fields["quote"], Raw: line}, true
}

func parseRAGKeyValues(raw string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(raw); {
		for i < len(raw) && unicode.IsSpace(rune(raw[i])) {
			i++
		}
		keyStart := i
		for i < len(raw) && raw[i] != '=' && !unicode.IsSpace(rune(raw[i])) {
			i++
		}
		if i >= len(raw) || raw[i] != '=' {
			for i < len(raw) && !unicode.IsSpace(rune(raw[i])) {
				i++
			}
			continue
		}
		key := raw[keyStart:i]
		i++
		value := ""
		if i < len(raw) && raw[i] == '"' {
			start := i
			i++
			escaped := false
			for i < len(raw) {
				ch := raw[i]
				if escaped {
					escaped = false
					i++
					continue
				}
				if ch == '\\' {
					escaped = true
					i++
					continue
				}
				if ch == '"' {
					i++
					break
				}
				i++
			}
			quoted := raw[start:i]
			if unquoted, err := strconv.Unquote(quoted); err == nil {
				value = unquoted
			} else if len(quoted) >= 2 {
				value = quoted[1 : len(quoted)-1]
			}
		} else {
			start := i
			for i < len(raw) && !unicode.IsSpace(rune(raw[i])) {
				i++
			}
			value = raw[start:i]
		}
		out[key] = value
	}
	return out
}

func normalizeRAGWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func canonicalRAGQuote(text string) string {
	normalized := normalizeRAGWhitespace(text)
	if normalized == "" {
		return ""
	}
	runes := []rune(normalized)
	if len(runes) > 180 {
		normalized = string(runes[:180])
	}
	return normalized
}

func ragQuoteValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}
