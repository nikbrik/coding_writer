package app

import "time"

type ChatRole string

const (
	RoleSystem    ChatRole = "system"
	RoleUser      ChatRole = "user"
	RoleAssistant ChatRole = "assistant"
)

type ChatMessage struct {
	ID         string         `json:"id,omitempty"`
	Role       ChatRole       `json:"role"`
	Content    string         `json:"content"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []ChatToolCall `json:"tool_calls,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

type ChatToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function ChatToolCallFunction `json:"function"`
}

type ChatToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type MemoryLayer string

const (
	LayerShort MemoryLayer = "short"
	LayerWork  MemoryLayer = "work"
	LayerLong  MemoryLayer = "long"
)

type MemoryRecord struct {
	ID               string      `json:"id"`
	Layer            MemoryLayer `json:"layer"`
	Kind             string      `json:"kind"`
	Content          string      `json:"content"`
	Source           string      `json:"source"`
	Scope            string      `json:"scope,omitempty"`
	ProfileID        string      `json:"profile_id,omitempty"`
	UserID           string      `json:"user_id,omitempty"`
	Tags             []string    `json:"tags,omitempty"`
	TaskID           string      `json:"task_id,omitempty"`
	SessionID        string      `json:"session_id,omitempty"`
	ProposalID       string      `json:"proposal_id,omitempty"`
	ProposalRecordID string      `json:"proposal_record_id,omitempty"`
	CreatedAt        time.Time   `json:"created_at"`
}

type ProposedMemoryLayer string

const (
	ProposedLayerShort  ProposedMemoryLayer = "short"
	ProposedLayerWork   ProposedMemoryLayer = "work"
	ProposedLayerLong   ProposedMemoryLayer = "long"
	ProposedLayerIgnore ProposedMemoryLayer = "ignore"
)

type ProposalRecordStatus string

const (
	ProposalPending  ProposalRecordStatus = "pending"
	ProposalAccepted ProposalRecordStatus = "accepted"
	ProposalEdited   ProposalRecordStatus = "edited"
	ProposalRejected ProposalRecordStatus = "rejected"
	ProposalBlocked  ProposalRecordStatus = "blocked"
)

type MemoryProposal struct {
	ID               string                 `json:"id"`
	SessionID        string                 `json:"session_id,omitempty"`
	SourceMessageIDs []string               `json:"source_message_ids"`
	Records          []ProposedMemoryRecord `json:"records"`
	Provider         string                 `json:"provider,omitempty"`
	Model            string                 `json:"model,omitempty"`
	TemplateHash     string                 `json:"template_hash,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
}

type ProposedMemoryRecord struct {
	ID             string               `json:"id"`
	Layer          ProposedMemoryLayer  `json:"layer"`
	Kind           string               `json:"kind"`
	Content        string               `json:"content"`
	Scope          string               `json:"scope,omitempty"`
	ProfileID      string               `json:"profile_id,omitempty"`
	UserID         string               `json:"user_id,omitempty"`
	Reason         string               `json:"reason"`
	Confidence     float64              `json:"confidence"`
	Status         ProposalRecordStatus `json:"status"`
	BlockReason    string               `json:"block_reason,omitempty"`
	AppliedLayer   ProposedMemoryLayer  `json:"applied_layer,omitempty"`
	AppliedContent string               `json:"applied_content,omitempty"`
	SavedRecordID  string               `json:"saved_record_id,omitempty"`
	AppliedAt      *time.Time           `json:"applied_at,omitempty"`
}

type UserProfile struct {
	ID             string            `json:"id"`
	DisplayName    string            `json:"display_name"`
	Style          map[string]string `json:"style"`
	ResponseFormat map[string]string `json:"response_format"`
	Constraints    []string          `json:"constraints"`
	DefaultModel   string            `json:"default_model,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

type Invariant struct {
	ID             string    `json:"id"`
	Scope          string    `json:"scope"`
	Kind           string    `json:"kind"`
	Content        string    `json:"content"`
	Severity       string    `json:"severity"`
	ForbiddenTerms []string  `json:"forbidden_terms,omitempty"`
	RequiredTerms  []string  `json:"required_terms,omitempty"`
	Source         string    `json:"source"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type InvariantViolation struct {
	InvariantID string `json:"invariant_id"`
	Kind        string `json:"kind,omitempty"`
	Direction   string `json:"direction,omitempty"`
	Severity    string `json:"severity"`
	Message     string `json:"message"`
	Evidence    string `json:"evidence"`
}

type TaskStage string

const (
	StagePlanning   TaskStage = "planning"
	StageExecution  TaskStage = "execution"
	StageValidation TaskStage = "validation"
	StageDone       TaskStage = "done"
)

type TaskStatus string

const (
	TaskStatusActive TaskStatus = "active"
	TaskStatusPaused TaskStatus = "paused"
)

type ExpectedAction string

const (
	ExpectedUserInput        ExpectedAction = "user_input"
	ExpectedLLMResponse      ExpectedAction = "llm_response"
	ExpectedUserConfirmation ExpectedAction = "user_confirmation"
	ExpectedNone             ExpectedAction = "none"
)

type TaskState struct {
	ID                                string                 `json:"id"`
	Title                             string                 `json:"title"`
	Stage                             TaskStage              `json:"stage"`
	CurrentStep                       string                 `json:"current_step"`
	CompletedSteps                    []string               `json:"completed_steps,omitempty"`
	ExpectedAction                    ExpectedAction         `json:"expected_action"`
	Status                            TaskStatus             `json:"status"`
	Objective                         string                 `json:"objective"`
	AcceptanceCriteria                []string               `json:"acceptance_criteria"`
	Plan                              []string               `json:"plan"`
	Microtasks                        []MicrotaskState       `json:"microtasks,omitempty"`
	Decisions                         []string               `json:"decisions"`
	OpenQuestions                     []string               `json:"open_questions"`
	TaskMemory                        *TaskMemoryState       `json:"task_memory,omitempty"`
	PendingPlanning                   *PlanningProposalState `json:"pending_planning,omitempty"`
	PendingPatchSetID                 string                 `json:"pending_patchset_id,omitempty"`
	LastSessionID                     string                 `json:"last_session_id,omitempty"`
	ArchivedAt                        *time.Time             `json:"archived_at,omitempty"`
	ApprovedPlanID                    string                 `json:"approved_plan_id,omitempty"`
	PlanningApprovalID                string                 `json:"planning_approval_id,omitempty"`
	PlanningApprovalStatus            string                 `json:"planning_approval_status,omitempty"`
	PlanningApprovalReason            string                 `json:"planning_approval_reason,omitempty"`
	PlanningApprovalConfidence        float64                `json:"planning_approval_confidence,omitempty"`
	PlanningApprovalOriginalReply     string                 `json:"planning_approval_original_reply,omitempty"`
	PlanningApprovalPlanID            string                 `json:"planning_approval_plan_id,omitempty"`
	PlanningApprovalAllowedTransition string                 `json:"planning_approval_allowed_transition,omitempty"`
	LastAcceptedExecutionID           string                 `json:"last_accepted_execution_id,omitempty"`
	LastValidationID                  string                 `json:"last_validation_id,omitempty"`
	ValidationStatus                  string                 `json:"validation_status,omitempty"`
	ValidationEvidence                []string               `json:"validation_evidence,omitempty"`
	AppliedPatchEvidence              []string               `json:"applied_patch_evidence,omitempty"`
	HistoryLog                        []string               `json:"history_log,omitempty"`
	PausedAt                          *time.Time             `json:"paused_at,omitempty"`
	ResumedAt                         *time.Time             `json:"resumed_at,omitempty"`
	UpdatedAt                         time.Time              `json:"updated_at"`
}

type TaskMemoryState struct {
	Goal           string     `json:"goal,omitempty"`
	Clarifications []string   `json:"clarifications,omitempty"`
	Constraints    []string   `json:"constraints,omitempty"`
	Terms          []string   `json:"terms,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

type PlanningProposalState struct {
	ID                 string    `json:"id"`
	Summary            string    `json:"summary"`
	AcceptanceCriteria []string  `json:"acceptance_criteria"`
	Plan               []string  `json:"plan"`
	OpenQuestions      []string  `json:"open_questions"`
	CreatedAt          time.Time `json:"created_at"`
}

type MicrotaskState struct {
	ID               string    `json:"id"`
	PlanItem         string    `json:"plan_item"`
	Role             string    `json:"role,omitempty"`
	Status           string    `json:"status"`
	ResultSummary    string    `json:"result_summary,omitempty"`
	EvidenceRefs     []string  `json:"evidence_refs,omitempty"`
	LastAuditEventID string    `json:"last_audit_event_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type AppConfig struct {
	ActiveProfileID           string            `json:"active_profile_id,omitempty"`
	ActiveProviderID          string            `json:"active_provider_id,omitempty"`
	ActiveModel               string            `json:"active_model,omitempty"`
	StorageDir                string            `json:"storage_dir"`
	OpenRouterBaseURL         string            `json:"openrouter_base_url"`
	TrustedOpenRouterBaseURLs []string          `json:"trusted_openrouter_base_urls,omitempty"`
	MemoryModel               string            `json:"memory_model,omitempty"`
	FavoriteModels            []string          `json:"favorite_models,omitempty"`
	MCPServers                []MCPServerConfig `json:"mcp_servers,omitempty"`
	RAG                       RAGConfig         `json:"rag,omitempty"`
	OptimizationMode          string            `json:"optimization_mode,omitempty"`
}

type RAGConfig struct {
	Enabled        bool     `json:"enabled,omitempty"`
	Model          string   `json:"model,omitempty"`
	RewriteEnabled *bool    `json:"rewrite_enabled,omitempty"`
	RerankEnabled  *bool    `json:"rerank_enabled,omitempty"`
	RerankModel    string   `json:"rerank_model,omitempty"`
	MinScore       *float64 `json:"min_score,omitempty"`
	TopKBefore     int      `json:"top_k_before,omitempty"`
	TopKAfter      int      `json:"top_k_after,omitempty"`
	MMRLambda      float64  `json:"mmr_lambda,omitempty"`
}

type RAGContext struct {
	Mode              string     `json:"mode"`
	Strategy          string     `json:"strategy,omitempty"`
	Model             string     `json:"model,omitempty"`
	Warning           string     `json:"warning,omitempty"`
	DurationMS        int64      `json:"duration_ms,omitempty"`
	BestScore         float64    `json:"best_score,omitempty"`
	UnknownRequired   bool       `json:"unknown_required,omitempty"`
	UnknownReason     string     `json:"unknown_reason,omitempty"`
	OriginalQuery     string     `json:"original_query,omitempty"`
	SearchQuery       string     `json:"search_query,omitempty"`
	RewriteMode       string     `json:"rewrite_mode,omitempty"`
	RewriteWarning    string     `json:"rewrite_warning,omitempty"`
	MinScore          float64    `json:"min_score,omitempty"`
	TopKBefore        int        `json:"top_k_before,omitempty"`
	TopKAfter         int        `json:"top_k_after,omitempty"`
	CandidatesBefore  int        `json:"candidates_before,omitempty"`
	KeptAfterFilter   int        `json:"kept_after_filter,omitempty"`
	DroppedByFilter   int        `json:"dropped_by_filter,omitempty"`
	Reranker          string     `json:"reranker,omitempty"`
	RerankerModel     string     `json:"reranker_model,omitempty"`
	RerankerFallback  string     `json:"reranker_fallback,omitempty"`
	RerankerWarning   string     `json:"reranker_warning,omitempty"`
	MMRLambda         float64    `json:"mmr_lambda,omitempty"`
	AllowToolEvidence bool       `json:"allow_tool_evidence,omitempty"`
	Chunks            []RAGChunk `json:"chunks,omitempty"`
}

type RAGChunk struct {
	ChunkID   string  `json:"chunk_id"`
	Source    string  `json:"source"`
	Path      string  `json:"path"`
	Title     string  `json:"title"`
	Section   string  `json:"section"`
	StartLine int     `json:"start_line"`
	EndLine   int     `json:"end_line"`
	Score     float64 `json:"score"`
	Text      string  `json:"text,omitempty"`
}

type MCPServerConfig struct {
	Name                    string          `json:"name"`
	Transport               string          `json:"transport,omitempty"`
	Command                 string          `json:"command"`
	Args                    []string        `json:"args,omitempty"`
	URL                     string          `json:"url,omitempty"`
	EnvKeys                 []string        `json:"env_keys,omitempty"`
	HeaderEnvKeys           []string        `json:"header_env_keys,omitempty"`
	ProtocolVersion         string          `json:"protocol_version,omitempty"`
	Enabled                 bool            `json:"enabled"`
	Tools                   []MCPToolConfig `json:"tools,omitempty"`
	TrustedProjectWorkspace bool            `json:"-"`
}

type MCPToolConfig struct {
	Name                  string   `json:"name"`
	AutoApprove           bool     `json:"auto_approve,omitempty"`
	ReadOnly              bool     `json:"read_only,omitempty"`
	Permission            string   `json:"permission,omitempty"`
	Approval              string   `json:"approval,omitempty"`
	PathPrefixes          []string `json:"path_prefixes,omitempty"`
	Description           string   `json:"description,omitempty"`
	TrustedWorkspaceStage bool     `json:"-"`
}

type MemoryBundle struct {
	Short []MemoryRecord `json:"short"`
	Work  []MemoryRecord `json:"work"`
	Long  []MemoryRecord `json:"long"`
}
