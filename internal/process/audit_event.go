package process

import (
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

// ProcessAuditEvent matches the epic audit schema.
type ProcessAuditEvent struct {
	ID               string        `json:"id"`
	TaskID           string        `json:"task_id"`
	SessionID        string        `json:"session_id"`
	Stage            app.TaskStage `json:"stage"`
	ActionKind       ActionKind    `json:"action_kind"`
	Decision         string        `json:"decision"`
	ValidatorErrors  []string      `json:"validator_errors,omitempty"`
	ErrorCategory    string        `json:"error_category,omitempty"`
	ErrorCode        string        `json:"error_code,omitempty"`
	Reason           string        `json:"reason,omitempty"`
	RetryCount       int           `json:"retry_count,omitempty"`
	PromptPolicyID   string        `json:"prompt_policy_id,omitempty"`
	TransitionFrom   string        `json:"transition_from,omitempty"`
	TransitionTo     string        `json:"transition_to,omitempty"`
	TransitionReason string        `json:"transition_reason,omitempty"`
	TransitionSource string        `json:"transition_source,omitempty"`
	TransitionSignal string        `json:"transition_signal,omitempty"`
	AgentRole        string        `json:"agent_role,omitempty"`
	MicrotaskID      string        `json:"microtask_id,omitempty"`
	EvidenceRefs     []string      `json:"evidence_refs,omitempty"`
	Model            string        `json:"model,omitempty"`
	LLMOrdinal       int           `json:"llm_ordinal,omitempty"`
	LLMPurpose       string        `json:"llm_purpose,omitempty"`
	LLMAttempt       int           `json:"llm_attempt,omitempty"`
	LLMDurationMS    int64         `json:"llm_duration_ms,omitempty"`
	LLMSuccess       *bool         `json:"llm_success,omitempty"`
	LLMTemperature   *float64      `json:"llm_temperature,omitempty"`
	LLMMaxTokens     *int          `json:"llm_max_tokens,omitempty"`
	LLMEffort        string        `json:"llm_effort,omitempty"`
	LLMNumCtx        int           `json:"llm_num_ctx,omitempty"`
	CreatedAt        time.Time     `json:"created_at"`
}
