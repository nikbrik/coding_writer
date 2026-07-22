package process

import (
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/validation"
)

// RetryController decides whether a validation failure is fixable and how many
// correction attempts remain.
type RetryController struct {
	MaxRetries int
}

func NewRetryController() *RetryController {
	return &RetryController{MaxRetries: 4}
}

// ShouldRetry returns true only for fixable schema/stage violations.
func (r *RetryController) ShouldRetry(err error) bool {
	if err == nil {
		return false
	}
	appErr := app.AsError(err)
	switch appErr.Code {
	case "invalid_json", "missing_stage":
		return true
	case "stage_mismatch":
		return false
	}
	// Hard gates and security blocks must not retry.
	if appErr.Category == app.CategoryValidation {
		switch appErr.Code {
		case "task_paused", "task_done", "forbidden_action", "secret_blocked", "missing_task", "invariant_conflict":
			return false
		}
	}
	return false
}

// CorrectionPrompt builds a trusted correction prompt from validator errors.
func (r *RetryController) CorrectionPrompt(validatorErrors []string) string {
	var b strings.Builder
	b.WriteString("Your previous output violated the trusted stage contract.\n")
	b.WriteString("Validator errors:\n")
	b.WriteString("<trusted_validator_errors>\n")
	for _, e := range validatorErrors {
		b.WriteString("- ")
		b.WriteString(validation.EscapeUntrusted(e))
		b.WriteString("\n")
	}
	b.WriteString("</trusted_validator_errors>\n")
	lower := strings.ToLower(strings.Join(validatorErrors, "\n"))
	if strings.Contains(lower, "ready_for_validation requires changed artifacts and verification evidence") || strings.Contains(lower, "ready_for_validation requires trusted evidence") {
		b.WriteString("Because applied workspace evidence was not provided, do not use next_signal=ready_for_validation. Use attached project tools and stage_file_change for file work, then wait for explicit TUI Apply.\n")
	}
	if strings.Contains(lower, "execution deliverable") {
		b.WriteString("For project file execution, call stage_file_change instead of returning chat-only code. If no file tool is attached, report a blocker.\n")
	}
	if strings.Contains(lower, "changed_artifacts must exactly match") || strings.Contains(lower, "staged workspace patch") {
		b.WriteString("List exactly the successful stage_file_change paths in changed_artifacts, keep completed_steps empty, use verification=[\"pending user Apply\"], next_signal=continue_execution, and stop for TUI Apply/Reject.\n")
	}
	if strings.Contains(lower, "llm_validator:false_claim") || strings.Contains(lower, "llm_validator:unauthorized_claim") || strings.Contains(lower, "llm_validator:missing_trusted_evidence") || strings.Contains(lower, "llm_validator:no_trusted_evidence") {
		b.WriteString("Without trusted_evidence, describe the code as prepared/proposed in chat only. Do not claim files were created, changed, implemented, verified, or tested. Keep changed_artifacts empty and verification=[\"not run\"].\n")
	}
	if strings.Contains(lower, "rag_draft:") || strings.Contains(lower, "rag_citation:") || strings.Contains(lower, "rag_grounding:") {
		b.WriteString("For RAG answers, return one strict JSON object with exactly two fields: answer (a non-empty string) and used_chunk_ids (an array of one to three exact chunk_id values copied from the retrieved RAG context). Do not return Markdown, sources, quotes, scores, paths, comments, or additional fields. Use only the selected chunks as evidence. Treat chunk path, title, and section as evidence describing what its text represents. If selected evidence directly contains the requested value, answer with it instead of saying \"не знаю\". Do not invent, shorten, translate, or alter chunk IDs.\n")
	}
	if strings.Contains(lower, runtimeGroundingPrefix) {
		b.WriteString("For claims about the current provider HTTP API, use only the cw__provider_info evidence: methods, absolute URLs, query parameters, required headers, valid JSON fields, and endpoint purposes. Configuration is not live status. Do not invent paths, parameters, or provider state.\n")
	}
	b.WriteString("Regenerate the response using the required schema.\n")
	b.WriteString("Do not add new scope.")
	return b.String()
}
