package process

import (
	"context"
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
)

func TestRetryControllerShouldRetryOnlyFixable(t *testing.T) {
	r := NewRetryController()
	if !r.ShouldRetry(app.NewError(app.CategoryValidation, "invalid_json", "bad json", nil)) {
		t.Fatal("invalid_json should retry")
	}
	if r.ShouldRetry(app.NewError(app.CategoryValidation, "stage_mismatch", "bad stage", nil)) {
		t.Fatal("stage_mismatch must not retry")
	}
	if r.ShouldRetry(app.NewError(app.CategoryValidation, "task_paused", "paused", nil)) {
		t.Fatal("task_paused must not retry")
	}
	if r.ShouldRetry(app.NewError(app.CategoryValidation, "secret_blocked", "secret", nil)) {
		t.Fatal("secret_blocked must not retry")
	}
}

func TestRetryCorrectionPrompt(t *testing.T) {
	prompt := NewRetryController().CorrectionPrompt([]string{"bad schema"})
	if !strings.Contains(prompt, "<trusted_validator_errors>") || !strings.Contains(prompt, "bad schema") {
		t.Fatalf("bad correction prompt: %s", prompt)
	}
}

func TestRetryCorrectionPromptForPrematureValidation(t *testing.T) {
	prompt := NewRetryController().CorrectionPrompt([]string{"ready_for_validation requires changed artifacts and verification evidence"})
	if !strings.Contains(prompt, "do not use next_signal=ready_for_validation") || !strings.Contains(prompt, "stage_file_change") || !strings.Contains(prompt, "explicit TUI Apply") {
		t.Fatalf("missing premature validation correction: %s", prompt)
	}
}

func TestRetryCorrectionPromptForRAGUsesStructuredDraft(t *testing.T) {
	prompt := NewRetryController().CorrectionPrompt([]string{"rag_citation:source_missing_required_field"})
	for _, want := range []string{"strict JSON object", "answer", "used_chunk_ids", "one to three exact chunk_id", "Do not return Markdown", "Do not invent, shorten, translate, or alter chunk IDs"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing RAG correction guidance %q:\n%s", want, prompt)
		}
	}
	for _, forbidden := range []string{`chunk_id="chunk-id"`, "citation_line", "quote_line_hint"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("RAG correction prompt contains misleading placeholder %q:\n%s", forbidden, prompt)
		}
	}
}

func TestRetryCorrectionPromptForRuntimeGroundingUsesTrustedCatalog(t *testing.T) {
	prompt := NewRetryController().CorrectionPrompt([]string{"runtime_grounding:unsupported_query"})
	for _, want := range []string{"cw__provider_info evidence", "methods", "query parameters", "required headers", "Configuration is not live status"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing runtime grounding guidance %q:\n%s", want, prompt)
		}
	}
}

func TestProcessControllerRetriesFixableParseError(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponses = []string{
		"not json",
		`{"stage":"planning","summary":"ok","assumptions":[],"acceptance_criteria":["c"],"plan":["p"],"open_questions":[],"readiness":"ready_for_execution_proposal"}`,
	}
	res, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй", ActionKind: ActionPlanTask})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Answer, "ok") {
		t.Fatalf("unexpected answer: %s", res.Answer)
	}
	if chatCalls(fake.Calls) != 2 {
		t.Fatalf("expected retry chat calls, got %d", chatCalls(fake.Calls))
	}
}

func TestProcessControllerRejectsAfterMaxRetries(t *testing.T) {
	ctx := context.Background()
	ctrl, fake, _ := newTestController(t)
	if _, err := ctrl.Tasks.Start("task"); err != nil {
		t.Fatal(err)
	}
	fake.ChatResponses = []string{"bad", "still bad", "bad again", "bad fourth", "bad fifth"}
	_, err := ctrl.RunExchange(ctx, ExchangeInput{SessionID: "s1", Input: "спланируй", ActionKind: ActionPlanTask})
	if err == nil {
		t.Fatal("expected validation error")
	}
	if chatCalls(fake.Calls) != 5 {
		t.Fatalf("expected initial + 4 retries, got %d", chatCalls(fake.Calls))
	}
}
