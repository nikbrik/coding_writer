package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/invariants"
	"github.com/nikbrik/coding_writer/internal/mcp"
	"github.com/nikbrik/coding_writer/internal/memory"
	"github.com/nikbrik/coding_writer/internal/patchset"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/profiles"
	"github.com/nikbrik/coding_writer/internal/prompting"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/rag"
	"github.com/nikbrik/coding_writer/internal/storage"
	"github.com/nikbrik/coding_writer/internal/tasks"
	"github.com/nikbrik/coding_writer/internal/tui"
	"github.com/nikbrik/coding_writer/internal/validation"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

var (
	Version   = "0.1.0"
	Commit    = "unknown"
	BuildDate = "unknown"
)

const (
	trustedVerificationTimeout       = 2 * time.Minute
	trustedVerificationOutputLimit   = 256 * 1024
	trustedVerificationCommandMaxLen = 512
)

type globalOptions struct {
	StorageDir             string
	Model                  string
	MemoryModel            string
	Profile                string
	OpenRouterBaseURL      string
	TrustOpenRouterBaseURL bool
	JSON                   bool
	Quiet                  bool
}

type runtime struct {
	StorageDir      string
	Config          app.AppConfig
	ConfigMgr       *app.ConfigManager
	Profiles        *profiles.Manager
	Tasks           *tasks.Manager
	Memory          *memory.Manager
	Invariants      *invariants.Manager
	Proposals       *memory.ProposalStore
	Provider        providers.LLMProvider
	Builder         *prompting.Builder
	Classifier      *memory.Classifier
	Process         *process.ProcessController
	PolicyRegistry  *process.StagePolicyRegistry
	TransitionGate  *process.TransitionGate
	RetryController *process.RetryController
	AuditStore      *process.AuditStore
	DisclosureShown bool
	Quiet           bool
}

func Execute() error {
	return ExecuteNamed(filepath.Base(os.Args[0]))
}

func ExecuteNamed(invocation string) error {
	opts := &globalOptions{}
	cmd := newRootCommandForInvocation(opts, invocation)
	if err := cmd.Execute(); err != nil {
		err = normalizeTopLevelCLIError(err)
		printError(cmd.ErrOrStderr(), err, opts.JSON || argvRequestsJSON(os.Args[1:]))
		return err
	}
	return nil
}

func ExitCode(err error) int { return app.ExitCode(err) }

func normalizeTopLevelCLIError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *app.Error
	if errors.As(err, &appErr) {
		return err
	}
	return app.ErrorWithHint(app.CategoryCLI, "command_error", err.Error(), "run assistant --help", err)
}

func argvRequestsJSON(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--json" {
			return true
		}
		if value, ok := strings.CutPrefix(arg, "--json="); ok {
			parsed, err := strconv.ParseBool(value)
			return err == nil && parsed
		}
	}
	return false
}

func newRootCommand(opts *globalOptions) *cobra.Command {
	return newRootCommandForInvocation(opts, "assistant")
}

func newRootCommandForInvocation(opts *globalOptions, invocation string) *cobra.Command {
	productMode := invocation == "cw" || invocation == "codingwriter"
	topChat := &chatOptions{}
	use := "assistant"
	short := "Stateful CLI assistant with memory layers"
	if productMode {
		use = invocation
		short = "Terminal coding agent workspace"
	}
	cmd := &cobra.Command{
		Use:           use,
		Short:         short,
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !productMode {
				return cmd.Help()
			}
			return runTopLevelChat(cmd, opts, topChat)
		},
	}
	cmd.SetVersionTemplate(versionTemplate())
	cmd.PersistentFlags().StringVar(&opts.StorageDir, "storage-dir", "", "runtime storage directory")
	cmd.PersistentFlags().StringVar(&opts.Model, "model", "", "active model id")
	cmd.PersistentFlags().StringVar(&opts.MemoryModel, "memory-model", "", "memory classifier model id")
	cmd.PersistentFlags().StringVar(&opts.Profile, "profile", "", "active profile id")
	cmd.PersistentFlags().StringVar(&opts.OpenRouterBaseURL, "openrouter-base-url", "", "OpenRouter-compatible base URL")
	cmd.PersistentFlags().BoolVar(&opts.TrustOpenRouterBaseURL, "trust-openrouter-base-url", false, "trust non-default OpenRouter-compatible base URL for this invocation")
	cmd.PersistentFlags().BoolVar(&opts.JSON, "json", false, "emit JSON")
	cmd.PersistentFlags().BoolVar(&opts.Quiet, "quiet", false, "suppress diagnostic output")
	if productMode {
		cmd.Flags().BoolVar(&topChat.TUI, "tui", false, "run TUI")
		cmd.Flags().BoolVar(&topChat.Plain, "plain", false, "run plain REPL fallback")
		cmd.Flags().BoolVar(&topChat.Once, "once", false, "run one request")
		cmd.Flags().StringVar(&topChat.Input, "input", "", "input text for --once")
		cmd.Flags().BoolVar(&topChat.RenderPrompt, "render-prompt", false, "render prompt without provider call")
		cmd.Flags().StringVar(&topChat.Verify, "verify", "", "run verification command and pass trusted evidence to validation")
	}
	cmd.AddCommand(initCommand(opts), chatCommand(opts), profilesCommand(opts), memoryCommand(opts), invariantsCommand(opts), taskCommand(opts), processCommand(opts), privacyCommand(opts), mcpCommand(opts), ollamaCommand(opts), reviewCommand(opts))
	return cmd
}

func versionTemplate() string {
	return "{{.Name}} version {{.Version}}\ncommit: " + Commit + "\nbuilt: " + BuildDate + "\n"
}

func newRuntime(ctx context.Context, opts *globalOptions) (*runtime, error) {
	storageDir, err := app.ResolveStorageDir(opts.StorageDir)
	if err != nil {
		return nil, app.NewError(app.CategoryStorage, "storage_dir", err.Error(), err)
	}
	cfgMgr := app.NewConfigManager(storageDir)
	profMgr := profiles.NewManager(storageDir, cfgMgr)
	cfg, err := cfgMgr.LoadEffective(app.ConfigOptions{StorageDir: storageDir, ActiveModel: opts.Model, MemoryModel: opts.MemoryModel, ActiveProfileID: opts.Profile, OpenRouterBaseURL: opts.OpenRouterBaseURL, TrustOpenRouterBaseURL: opts.TrustOpenRouterBaseURL})
	if err != nil {
		return nil, err
	}
	if cfg.ActiveProfileID == "" {
		cfg.ActiveProfileID = "student"
	}
	if opts.Profile != "" {
		cfg.ActiveProfileID = opts.Profile
	}
	if opts.Model != "" {
		cfg.ActiveModel = opts.Model
	}
	if opts.MemoryModel != "" {
		cfg.MemoryModel = opts.MemoryModel
	}
	if cfg.MemoryModel == "" {
		cfg.MemoryModel = cfg.ActiveModel
	}
	if opts.Model != "" {
		if err := validateModelBasic(opts.Model); err != nil {
			return nil, err
		}
	}
	memMgr := memory.NewManager(storageDir)
	invMgr := invariants.NewManager(storageDir)
	return &runtime{
		StorageDir: storageDir,
		Config:     cfg,
		ConfigMgr:  cfgMgr,
		Profiles:   profMgr,
		Tasks:      tasks.NewManager(storageDir),
		Memory:     memMgr,
		Invariants: invMgr,
		Proposals:  memory.NewProposalStore(storageDir, memMgr),
		Quiet:      opts.Quiet,
	}, nil
}

func (rt *runtime) activeProfile() (app.UserProfile, error) {
	id := strings.TrimSpace(rt.Config.ActiveProfileID)
	if id == "" {
		id = "student"
	}
	return rt.profileByID(id)
}

func (rt *runtime) syncActiveProfile(profile app.UserProfile) {
	rt.Config.ActiveProfileID = profile.ID
	if rt.Process != nil {
		rt.Process.ActiveProfileID = profile.ID
	}
}

func (rt *runtime) currentMutableWorkTask() (app.TaskState, error) {
	taskState, err := rt.Tasks.Current()
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryValidation && appErr.Code == "missing_current_task" {
			return app.TaskState{}, app.NewError(app.CategoryValidation, "missing_current_task", "work memory requires active task", nil)
		}
		return app.TaskState{}, err
	}
	if taskState.Status == app.TaskStatusPaused {
		return taskState, app.NewError(app.CategoryValidation, "task_paused", "resume task before mutating working memory", nil)
	}
	if taskState.Stage == app.StageDone {
		return taskState, app.NewError(app.CategoryValidation, "task_done", "done task is terminal; no work memory mutations allowed", nil)
	}
	return taskState, nil
}

func (rt *runtime) workApplyContext() (taskID string, blockCode string, blockMessage string, err error) {
	taskState, err := rt.Tasks.Current()
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryValidation && appErr.Code == "missing_current_task" {
			return "", "missing_current_task", "work memory requires active task", nil
		}
		return "", "", "", err
	}
	if taskState.Status == app.TaskStatusPaused {
		return "", "task_paused", "resume task before applying memory proposal", nil
	}
	if taskState.Stage == app.StageDone {
		return "", "task_done", "done task is terminal; no work memory mutations allowed", nil
	}
	return taskState.ID, "", "", nil
}

func (rt *runtime) profileByID(id string) (app.UserProfile, error) {
	profile, err := rt.Profiles.Get(id)
	if err == nil {
		return profile, nil
	}
	appErr := app.AsError(err)
	if appErr.Category == app.CategoryValidation && appErr.Code == "unknown_profile" {
		for _, candidate := range profiles.DefaultProfiles(time.Now().UTC()) {
			if candidate.ID == id {
				return candidate, nil
			}
		}
	}
	return app.UserProfile{}, err
}

func (rt *runtime) ensureProvider() providers.LLMProvider {
	if rt.Provider == nil {
		rt.Provider = chooseProvider(rt.Config)
	}
	return rt.Provider
}

func (rt *runtime) ensureClassifier() *memory.Classifier {
	if rt.Classifier == nil {
		rt.Classifier = memory.NewClassifier(rt.ensureProvider())
	}
	return rt.Classifier
}

func (rt *runtime) ensureBuilder() *prompting.Builder {
	if rt.Builder == nil {
		rt.Builder = prompting.NewBuilder()
	}
	return rt.Builder
}

func (rt *runtime) ensureProcessController() *process.ProcessController {
	if rt.PolicyRegistry == nil {
		rt.PolicyRegistry = process.NewStagePolicyRegistry()
	}
	if rt.TransitionGate == nil {
		rt.TransitionGate = &process.TransitionGate{Tasks: rt.Tasks}
	}
	if rt.RetryController == nil {
		rt.RetryController = process.NewRetryController()
	}
	if rt.AuditStore == nil {
		rt.AuditStore = process.NewAuditStore(rt.StorageDir)
	}
	if rt.Process == nil {
		rt.Process = &process.ProcessController{}
	}
	rt.Process.Tasks = rt.Tasks
	rt.Process.Profiles = rt.Profiles
	rt.Process.ActiveProfileID = rt.Config.ActiveProfileID
	rt.Process.Memory = rt.Memory
	rt.Process.Invariants = rt.Invariants
	rt.Process.Proposals = rt.Proposals
	rt.Process.Model = rt.Config.ActiveModel
	rt.Process.MemoryModel = rt.Config.MemoryModel
	rt.Process.OptimizationMode = normalizeOptimizationMode(rt.Config.OptimizationMode)
	rt.Process.Builder = rt.ensureBuilder()
	rt.Process.PolicyRegistry = rt.PolicyRegistry
	rt.Process.TransitionGate = rt.TransitionGate
	rt.Process.LifecycleGate = &process.LifecycleGate{Tasks: rt.Tasks}
	rt.Process.RetryController = rt.RetryController
	rt.Process.AuditStore = rt.AuditStore
	return rt.Process
}

func (rt *runtime) preflightProcess(ctx context.Context, input process.ExchangeInput) error {
	return rt.ensureProcessController().PreflightContext(ctx, input)
}

func (rt *runtime) attachProviderToProcess() *process.ProcessController {
	pc := rt.ensureProcessController()
	provider := rt.ensureProvider()
	pc.Provider = provider
	pc.Classifier = rt.ensureClassifier()
	pc.TurnRouter = nil
	if turnRoutingEnabled(provider) {
		pc.TurnRouter = &process.TurnRouter{Provider: provider, Model: rt.Config.ActiveModel}
	}
	pc.ToolRunner = nil
	if semanticValidationEnabled(provider) {
		pc.PromptImprover = &process.PromptImprover{Provider: provider, Model: rt.Config.ActiveModel}
		pc.AgentRunner = &process.AgentRunner{Provider: provider, Model: rt.Config.ActiveModel, Factory: process.NewStagePromptFactory(rt.PolicyRegistry)}
		pc.PlanningSwarm = &process.PlanningSwarm{Runner: pc.AgentRunner}
	} else {
		pc.PromptImprover = nil
		pc.AgentRunner = nil
		pc.PlanningSwarm = nil
	}
	if semanticValidationEnabled(provider) {
		model := rt.Config.MemoryModel
		if model == "" {
			model = rt.Config.ActiveModel
		}
		pc.SemanticValidator = process.NewSemanticValidator(provider, model)
		pc.InvariantValidator = process.NewSemanticValidator(provider, model)
	} else {
		pc.SemanticValidator = nil
		pc.InvariantValidator = nil
	}
	return pc
}

func turnRoutingEnabled(provider providers.LLMProvider) bool {
	compatible, ok := provider.(*providers.OpenRouterProvider)
	return ok && compatible != nil
}

func applyTaskMove(rt *runtime, stage app.TaskStage) (app.TaskState, error) {
	current, err := rt.Tasks.Current()
	if err != nil {
		return app.TaskState{}, err
	}
	gate := &process.LifecycleGate{Tasks: rt.Tasks}
	var signal process.TransitionSignal
	switch {
	case current.Stage == app.StagePlanning && stage == app.StageExecution:
		signal = process.SignalApprovePlanning
	case current.Stage == app.StageExecution && stage == app.StageValidation:
		signal = process.SignalReadyForValidation
	case current.Stage == app.StageExecution && stage == app.StagePlanning:
		signal = process.SignalPlanningRequired
	case current.Stage == app.StageValidation && stage == app.StageExecution:
		signal = process.SignalNeedsExecutionFixes
	case current.Stage == app.StageValidation && stage == app.StageDone:
		signal = process.SignalReadyForDone
	default:
		return app.TaskState{}, app.NewError(app.CategoryValidation, "forbidden_transition", "unsupported task move command", nil)
	}
	res, err := gate.Apply(process.LifecycleTransitionRequest{
		State:           current,
		Source:          process.TransitionSourceRecoveryDebug,
		Signal:          signal,
		RecoveryDebug:   true,
		TrustedEvidence: current.ValidationEvidence,
		Reason:          current.LastSessionID,
	})
	if err != nil {
		return app.TaskState{}, err
	}
	return res.State, nil
}

func chooseProvider(cfg app.AppConfig) providers.LLMProvider {
	if os.Getenv("ASSISTANT_PROVIDER") == "fake" || os.Getenv("ASSISTANT_FAKE_PROVIDER") == "1" {
		fake := providers.NewFakeProvider()
		if value := os.Getenv("ASSISTANT_FAKE_CLASSIFIER_RESPONSE"); value != "" {
			fake.ClassifierResponse = value
		}
		return fake
	}
	apiKeyEnv := providerAPIKeyEnv(cfg.ActiveProviderID)
	apiKeyOptional := cfg.ActiveProviderID == app.ProviderOllama || cfg.ActiveProviderID == app.ProviderLMStudio || cfg.ActiveProviderID == app.ProviderLlamaCPP
	return providers.NewOpenAICompatibleProvider(cfg.OpenRouterBaseURL, apiKeyEnv, apiKeyOptional)
}

func semanticValidationEnabled(provider providers.LLMProvider) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ASSISTANT_LLM_VALIDATION"))) {
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes", "always":
		return true
	}
	_, fake := provider.(*providers.FakeProvider)
	return !fake
}

func initCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Initialize local assistant storage",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if rt.Config.ActiveModel == "" {
				return app.ErrorWithHint(app.CategoryProvider, "missing_model", "active model is required", "run assistant init --model <provider/model>", nil)
			}
			if err := validateModelBasic(rt.Config.ActiveModel); err != nil {
				return err
			}
			if err := validateModelBasic(rt.Config.MemoryModel); err != nil {
				return err
			}
			if err := rt.ConfigMgr.Save(rt.Config); err != nil {
				return err
			}
			if err := rt.Profiles.EnsureDefaults(); err != nil {
				return err
			}
			if err := rt.Invariants.EnsureDefaults(); err != nil {
				return err
			}
			profilesList, err := rt.Profiles.List()
			if err != nil {
				return err
			}
			invariantsList, err := rt.Invariants.List(cmd.Context())
			if err != nil {
				return err
			}
			out := map[string]any{"ok": true, "storage_dir": rt.StorageDir, "config": rt.Config, "profiles": profilesList, "invariants": invariantsList}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, out, fmt.Sprintf("initialized %s\n", rt.StorageDir))
		},
	}
}

type chatOptions struct {
	Once         bool
	Input        string
	RenderPrompt bool
	Verify       string
	TUI          bool
	Plain        bool
}

func chatCommand(opts *globalOptions) *cobra.Command {
	chatOpts := &chatOptions{}
	cmd := &cobra.Command{
		Use:   "chat",
		Short: "Start chat loop or run one request",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runChatMode(cmd, opts, chatOpts, false)
		},
	}
	cmd.Flags().BoolVar(&chatOpts.Once, "once", false, "run one request")
	cmd.Flags().StringVar(&chatOpts.Input, "input", "", "input text for --once")
	cmd.Flags().BoolVar(&chatOpts.RenderPrompt, "render-prompt", false, "render prompt without provider call")
	cmd.Flags().StringVar(&chatOpts.Verify, "verify", "", "run verification command and pass trusted evidence to validation")
	cmd.Flags().BoolVar(&chatOpts.TUI, "tui", false, "run TUI")
	cmd.Flags().BoolVar(&chatOpts.Plain, "plain", false, "run plain REPL fallback")
	return cmd
}

func runTopLevelChat(cmd *cobra.Command, opts *globalOptions, chatOpts *chatOptions) error {
	return runChatMode(cmd, opts, chatOpts, true)
}

func runChatMode(cmd *cobra.Command, opts *globalOptions, chatOpts *chatOptions, productMode bool) error {
	if opts.JSON && !chatOpts.Once {
		return app.ErrorWithHint(app.CategoryCLI, "json_repl_unsupported", "chat --json requires --once", "use --once for single-request JSON output", nil)
	}
	if strings.TrimSpace(chatOpts.Verify) != "" && !chatOpts.Once {
		return app.ErrorWithHint(app.CategoryCLI, "verify_requires_once", "chat --verify requires --once", "use --once --verify <command> --input <text>", nil)
	}
	if chatOpts.TUI && !isInteractiveReader(cmd.InOrStdin()) {
		return app.ErrorWithHint(app.CategoryCLI, "tui_requires_terminal", "TUI requires an interactive terminal", "use --plain", nil)
	}
	rt, err := newRuntime(cmd.Context(), opts)
	if err != nil {
		return err
	}
	if chatOpts.Once {
		return runChatOnce(cmd, opts, chatOpts, rt)
	}
	if chatOpts.Plain || !productMode && !chatOpts.TUI {
		return runREPL(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), rt)
	}
	if !isInteractiveReader(cmd.InOrStdin()) {
		if chatOpts.TUI {
			return app.ErrorWithHint(app.CategoryCLI, "tui_requires_terminal", "TUI requires an interactive terminal", "use --plain", nil)
		}
		return runREPL(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), rt)
	}
	return tui.Run(cmd.Context(), newChatBackendFromRuntime(rt), cmd.InOrStdin(), cmd.OutOrStdout())
}

func runChatOnce(cmd *cobra.Command, opts *globalOptions, chatOpts *chatOptions, rt *runtime) error {
	if strings.TrimSpace(chatOpts.Input) == "" {
		return app.NewError(app.CategoryCLI, "missing_input", "--input is required with --once", nil)
	}
	sessionID := app.NewID("session")
	if !chatOpts.RenderPrompt {
		if err := rt.preflightProcess(cmd.Context(), process.ExchangeInput{SessionID: sessionID, Input: chatOpts.Input, RenderOnly: chatOpts.RenderPrompt}); err != nil {
			return err
		}
		rt.ensureProvider()
		ensureProviderDisclosure(cmd.ErrOrStderr(), rt)
	}
	stopProgress := startAPIProgress(cmd.ErrOrStderr(), !rt.Quiet && !opts.JSON && !chatOpts.RenderPrompt)
	result, err := runChatExchange(cmd.Context(), rt, sessionID, chatOpts.Input, chatOpts.RenderPrompt, false, chatOpts.Verify)
	stopProgress()
	if err != nil {
		return err
	}
	if err := recordRenderedPrompt(rt.StorageDir, result.SessionID, result.RenderedPromptID, result.Messages, result.RenderedPrompt); err != nil {
		result.Warnings = append(result.Warnings, "prompt audit skipped: "+app.AsError(err).Code)
	}
	if !chatOpts.RenderPrompt {
		result.RenderedPrompt = ""
		result.Messages = nil
	}
	if !rt.Quiet && opts.JSON {
		for _, warning := range result.Warnings {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), warning)
		}
	}
	return writeOutput(cmd.OutOrStdout(), opts.JSON, result, renderChatResult(result, chatRenderOptions{Color: terminalColorEnabled(cmd.OutOrStdout())}))
}

type chatResult struct {
	OK               bool                        `json:"ok"`
	SessionID        string                      `json:"session_id"`
	Answer           string                      `json:"answer,omitempty"`
	Model            string                      `json:"model,omitempty"`
	RAGContext       app.RAGContext              `json:"rag_context,omitempty"`
	RenderedPromptID string                      `json:"rendered_prompt_id,omitempty"`
	RenderedPrompt   string                      `json:"rendered_prompt,omitempty"`
	Messages         []app.ChatMessage           `json:"messages,omitempty"`
	Proposal         *app.MemoryProposal         `json:"proposal,omitempty"`
	Transition       *process.TransitionResult   `json:"transition,omitempty"`
	AppliedArtifacts []string                    `json:"applied_artifacts,omitempty"`
	PatchSet         *tui.PatchSetView           `json:"patch_set,omitempty"`
	Warnings         []string                    `json:"warnings,omitempty"`
	Task             *app.TaskState              `json:"-"`
	AuditEvents      []process.ProcessAuditEvent `json:"-"`
}

func runChatExchange(ctx context.Context, rt *runtime, sessionID, input string, renderOnly bool, requireMemoryProposal bool, verifyCommand string, ignoreCurrentTask ...bool) (chatResult, error) {
	ignoreTask := len(ignoreCurrentTask) > 0 && ignoreCurrentTask[0]
	return runChatExchangeWithDelta(ctx, rt, sessionID, input, renderOnly, requireMemoryProposal, verifyCommand, ignoreTask, nil, nil, nil)
}

func runChatExchangeWithDelta(ctx context.Context, rt *runtime, sessionID, input string, renderOnly bool, requireMemoryProposal bool, verifyCommand string, ignoreCurrentTask bool, onDelta func(string), onReasoning func(string), onStreamReset func()) (chatResult, error) {
	if _, projectHelp := projectHelpQuestion(input); projectHelp {
		ignoreCurrentTask = true
	}
	if !renderOnly {
		var result chatResult
		err := withChatTurnLock(rt, sessionID, ignoreCurrentTask, func() error {
			var runErr error
			result, runErr = runChatExchangeLocked(ctx, rt, sessionID, input, renderOnly, requireMemoryProposal, verifyCommand, ignoreCurrentTask, onDelta, onReasoning, onStreamReset)
			return runErr
		})
		return result, err
	}
	return runChatExchangeLocked(ctx, rt, sessionID, input, renderOnly, requireMemoryProposal, verifyCommand, ignoreCurrentTask, onDelta, onReasoning, onStreamReset)
}

func withLLMCallAudit(ctx context.Context, rt *runtime, sessionID string) context.Context {
	if rt == nil || rt.AuditStore == nil {
		return ctx
	}
	var mu sync.Mutex
	ordinal := 0
	return providers.WithCompletionObserver(ctx, providers.CompletionObserver{OnDone: func(trace providers.CompletionTrace) {
		mu.Lock()
		ordinal++
		currentOrdinal := ordinal
		mu.Unlock()
		success := trace.Successful
		_ = rt.AuditStore.Save(process.ProcessAuditEvent{
			ID:             app.NewID("audit"),
			SessionID:      sessionID,
			ActionKind:     process.ActionAnswerQuestion,
			Decision:       "llm_call",
			PromptPolicyID: "p0-process-controller-v1",
			Model:          trace.Model,
			LLMOrdinal:     currentOrdinal,
			LLMPurpose:     string(trace.Purpose),
			LLMAttempt:     trace.Attempt,
			LLMDurationMS:  trace.Duration.Milliseconds(),
			LLMSuccess:     &success,
			LLMTemperature: trace.Temperature,
			LLMMaxTokens:   trace.MaxTokens,
			LLMEffort:      trace.ReasoningEffort,
			LLMNumCtx:      trace.NumCtx,
			CreatedAt:      trace.StartedAt.UTC(),
		})
	}})
}

func retrieveRAGForChat(ctx context.Context, rt *runtime, input, searchQuery string, renderOnly bool) (app.RAGContext, []string) {
	if rt == nil || !rt.Config.RAG.Enabled || strings.TrimSpace(input) == "" {
		return app.RAGContext{}, nil
	}
	_ = renderOnly
	workspaceRoot, err := os.Getwd()
	if err != nil {
		return app.RAGContext{Mode: rag.ModeSkipped, Warning: "RAG skipped: workspace unavailable"}, []string{"RAG skipped: workspace unavailable"}
	}
	model := strings.TrimSpace(rt.Config.RAG.Model)
	if model == "" {
		model = rag.DefaultModel
	}
	store := rag.Store{Root: filepath.Join(workspaceRoot, ".codingwriter")}
	stale, staleReason := store.IsStale(workspaceRoot)
	searchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var embedder rag.Embedder = newRAGEmbedder(model)
	backend := ragBackendReady(ctx, model)
	if backend.Ollama != "reachable" || !backend.ModelOK {
		embedder = nil
	}
	settings := normalizeRAGSettings(rt.Config.RAG)
	if !settings.RewriteEnabled || strings.TrimSpace(searchQuery) == "" {
		searchQuery = input
	}
	retrieval := enhancedRAGSearch(searchCtx, rt, store, workspaceRoot, input, searchQuery, embedder, settings, renderOnly)
	if retrieval.Mode == rag.ModeSkipped && retrieval.Warning == "index missing" {
		return app.RAGContext{Mode: rag.ModeSkipped, Strategy: rag.DefaultStrategy, Model: model, Warning: "RAG skipped: index missing"}, []string{"RAG skipped: index missing; next: /rag index"}
	}
	out := app.RAGContext{
		Mode:       retrieval.Mode,
		Strategy:   retrieval.Strategy,
		Model:      retrieval.Model,
		Warning:    retrieval.Warning,
		DurationMS: retrieval.DurationMS,
	}
	applyRAGMetadata(&out, retrieval)
	for _, result := range retrieval.Results {
		out.Chunks = append(out.Chunks, app.RAGChunk{
			ChunkID:   result.Chunk.ChunkID,
			Source:    result.Chunk.Source,
			Path:      result.Chunk.Path,
			Title:     result.Chunk.Title,
			Section:   result.Chunk.Section,
			StartLine: result.Chunk.StartLine,
			EndLine:   result.Chunk.EndLine,
			Score:     result.Score,
			Text:      result.Chunk.Text,
		})
	}
	warnings := []string{}
	if retrieval.Warning != "" {
		warnings = append(warnings, "RAG "+retrieval.Mode+": "+retrieval.Warning)
	}
	if retrieval.Rewrite.Warning != "" {
		warnings = append(warnings, "RAG rewrite: "+retrieval.Rewrite.Warning)
	}
	if retrieval.RerankerWarning != "" {
		warnings = append(warnings, "RAG reranker: "+retrieval.RerankerWarning)
	}
	if stale {
		if staleReason == "" {
			staleReason = "workspace changed after indexing"
		}
		staleWarning := "stale index: " + staleReason
		if out.Warning != "" {
			out.Warning += "; " + staleWarning
		} else {
			out.Warning = staleWarning
		}
		warnings = append(warnings, "RAG stale: "+staleReason+"; next: /rag index")
	}
	if len(out.Chunks) == 0 {
		out.Mode = rag.ModeSkipped
		out.Warning = firstNonEmpty(out.Warning, "RAG skipped: no matching chunks")
		if retrieval.UnknownRequired {
			out.UnknownRequired = true
			out.UnknownReason = firstNonEmpty(out.UnknownReason, "no chunks above min_score")
		}
		warnings = append(warnings, out.Warning)
	}
	return out, warnings
}

func runChatExchangeLocked(ctx context.Context, rt *runtime, sessionID, input string, renderOnly bool, requireMemoryProposal bool, verifyCommand string, ignoreCurrentTask bool, onDelta func(string), onReasoning func(string), onStreamReset func()) (chatResult, error) {
	input, projectHelp := projectHelpQuestion(input)
	projectMCPServer := ""
	if projectHelp {
		ignoreCurrentTask = true
		var err error
		if projectMCPServer, err = ensureProjectGitMCP(rt); err != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, err
		}
		if !rt.Config.RAG.Enabled {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, app.ErrorWithHint(app.CategoryValidation, "project_help_rag_unavailable", "project help requires enabled RAG", "run /rag setup or /rag on", nil)
		}
		workspaceRoot, err := os.Getwd()
		if err != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, app.NewError(app.CategoryStorage, "workspace_unavailable", err.Error(), err)
		}
		if _, err := (rag.Store{Root: filepath.Join(workspaceRoot, ".codingwriter")}).LoadManifest(workspaceRoot); err != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, app.ErrorWithHint(app.CategoryValidation, "project_help_rag_unavailable", "project help requires a RAG index", "run /rag setup or /rag index", err)
		}
	}
	turnStartedAt := time.Now().UTC()
	if err := rt.preflightProcess(ctx, process.ExchangeInput{SessionID: sessionID, Input: input, RenderOnly: renderOnly, IgnoreCurrentTask: ignoreCurrentTask}); err != nil {
		return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, err
	}
	if !renderOnly {
		if rt.Config.ActiveModel == "" {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, app.NewError(app.CategoryProvider, "missing_model", "active model is required", nil)
		}
		if err := validateModelID(ctx, rt.ensureProvider(), rt.Config.ActiveModel); err != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, err
		}
	}
	pc := rt.ensureProcessController()
	routeWarnings := []string{}
	route := process.TurnRoute{}
	workspaceServer := app.MCPServerConfig{}
	workspaceErr := errors.New("workspace MCP not initialized")
	if !renderOnly {
		pc = rt.attachProviderToProcess()
		ctx = withLLMCallAudit(ctx, rt, sessionID)
		toolCapabilities := routerToolCapabilities(rt.Config.MCPServers)
		workspaceServer, workspaceErr = projectWorkspaceMCP()
		if workspaceErr == nil && !projectHelp {
			toolCapabilities = append(toolCapabilities, projectRouterToolCapabilities([]app.MCPServerConfig{workspaceServer}, workspaceServer.Name)...)
		}
		if projectHelp {
			toolCapabilities = projectRouterToolCapabilities(rt.Config.MCPServers, projectMCPServer)
		}
		capabilities := process.TurnCapabilities{
			RAGAvailable:      rt.Config.RAG.Enabled,
			RAGRewriteEnabled: normalizeRAGSettings(rt.Config.RAG).RewriteEnabled,
			Tools:             toolCapabilities,
		}
		preparedCtx, preparedRoute, warnings, prepErr := pc.PrepareTurn(ctx, process.ExchangeInput{SessionID: sessionID, Input: input, IgnoreCurrentTask: ignoreCurrentTask}, capabilities)
		if prepErr != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, prepErr
		}
		ctx = preparedCtx
		route = preparedRoute
		if projectHelp {
			route.Workflow = process.TurnWorkflowChat
			route.UseRAG = true
			route.RAGQuery = input
			route.ClassifyMemory = false
		}
		routeWarnings = append(routeWarnings, warnings...)
	}
	routed := route.Workflow != ""
	effectiveIgnoreTask := ignoreCurrentTask || routed && route.Workflow == process.TurnWorkflowChat
	if routed {
		pc.ToolRunner = selectedToolRunner(rt, route.Tools)
		if route.Workflow == process.TurnWorkflowTask && workspaceErr == nil {
			workspaceTools := []string{
				openRouterMCPToolName(workspaceServer.Name, "read_file"),
				openRouterMCPToolName(workspaceServer.Name, "search_project"),
				openRouterMCPToolName(workspaceServer.Name, "git_diff"),
				openRouterMCPToolName(workspaceServer.Name, "stage_file_change"),
			}
			pc.ToolRunner = selectedToolRunnerWithServers(rt, append(route.Tools, workspaceTools...), append(rt.Config.MCPServers, workspaceServer))
		}
	}
	var currentTask app.TaskState
	if !effectiveIgnoreTask {
		currentTask, _ = rt.Tasks.Current()
	}
	autoVerifyCommand := ""
	if strings.TrimSpace(verifyCommand) == "" && (!routed || route.Workflow == process.TurnWorkflowTask) {
		var autoErr error
		autoVerifyCommand, autoErr = autoTrustedVerificationCommand(ctx, rt, sessionID, input, currentTask, renderOnly, pc.SemanticValidator)
		if autoErr != nil {
			return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, autoErr
		}
		verifyCommand = autoVerifyCommand
	}
	trustedEvidence, err := runTrustedVerification(ctx, rt.StorageDir, currentTask.ID, sessionID, verifyCommand, renderOnly)
	if err != nil {
		return chatResult{OK: false, SessionID: sessionID, Model: rt.Config.ActiveModel}, err
	}
	patchEvidenceRefs := taskWorkspaceEvidenceRefs(currentTask)
	trustedEvidence = appendUniqueStrings(trustedEvidence, durableWorkspacePatchEvidence(rt.StorageDir, currentTask.ID, sessionID, patchEvidenceRefs)...)
	ragContext := app.RAGContext{}
	ragWarnings := []string{}
	if !routed || route.UseRAG {
		searchQuery := input
		if routed && route.UseRAG {
			searchQuery = route.RAGQuery
		}
		ragContext, ragWarnings = retrieveRAGForChat(ctx, rt, input, searchQuery, renderOnly)
	}
	if projectHelp && len(route.Tools) > 0 {
		ragContext.AllowToolEvidence = true
	}
	procInput := process.ExchangeInput{
		SessionID: sessionID, Input: input, RenderOnly: renderOnly,
		RequireMemoryProposal: requireMemoryProposal, TrustedEvidence: trustedEvidence,
		RAGContext: ragContext, IgnoreCurrentTask: effectiveIgnoreTask,
		OnDelta: onDelta, OnReasoning: onReasoning, OnStreamReset: onStreamReset,
	}
	if routed {
		procInput.ActionKind = route.ActionKind
		procInput.RouteAuthoritative = true
		procInput.SkipSemanticIntent = true
		procInput.ClassifyMemory = route.ClassifyMemory
		procInput.EnableTaskMemory = route.Workflow == process.TurnWorkflowTask && route.ClassifyMemory
		if route.Workflow == process.TurnWorkflowChat {
			procInput.SkipPromptImprovement = true
			procInput.SkipInputInvariants = true
			procInput.MinimalValidation = !projectHelp
		}
	}
	procResult, err := pc.RunExchange(ctx, procInput)
	result := chatResult{OK: true, SessionID: sessionID, Model: rt.Config.ActiveModel, RenderedPromptID: app.NewID("prompt")}
	result.RAGContext = ragContext
	result.Warnings = append(result.Warnings, routeWarnings...)
	result.Warnings = append(result.Warnings, ragWarnings...)
	if procResult != nil {
		result.Answer = procResult.Answer
		result.Model = procResult.Model
		if result.Model == "" {
			result.Model = rt.Config.ActiveModel
		}
		result.RenderedPrompt = procResult.RenderedPrompt
		result.Messages = procResult.Messages
		result.Proposal = procResult.Proposal
		result.Transition = procResult.Transition
		result.Warnings = append(result.Warnings, procResult.Warnings...)
		patchTask, patchTaskErr := rt.Tasks.Current()
		if err == nil && len(procResult.StagedChanges) > 0 {
			if patchTaskErr != nil || patchTask.Stage != app.StageExecution {
				return result, app.NewError(app.CategoryValidation, "patchset_task_unavailable", "staged workspace patch requires an active execution task", patchTaskErr)
			}
			ws, openErr := workspace.Open(ctx, currentWorkspaceRoot())
			if openErr != nil {
				return result, app.NewError(app.CategoryValidation, "patchset_workspace_unavailable", "could not open workspace for staged patch", openErr)
			}
			changes := make([]workspace.Change, 0, len(procResult.StagedChanges))
			for _, change := range procResult.StagedChanges {
				changes = append(changes, workspace.Change{Path: change.Path, Content: change.Content, IfSHA256: change.IfSHA256})
			}
			patch, patchErr := patchset.Create(ctx, ws, sessionID, patchTask.ID, changes)
			if patchErr != nil {
				return result, app.NewError(app.CategoryValidation, "patchset_create_failed", "staged workspace patch was rejected", patchErr)
			}
			store := patchset.Store{StorageDir: rt.StorageDir}
			if saveErr := store.Save(patch); saveErr != nil {
				return result, app.NewError(app.CategoryStorage, "patchset_save_failed", "staged workspace patch could not be persisted", saveErr)
			}
			state, stateErr := rt.Tasks.SetPendingPatchSet(patch.ID)
			if stateErr != nil {
				_, _ = store.Reject(patch.ID)
				return result, stateErr
			}
			result.Task = &state
			result.PatchSet = patchSetView(patch)
			result.Warnings = append(result.Warnings, "workspace patch ready for explicit Apply/Reject: "+patch.ID)
		}
	}
	if autoVerifyCommand != "" {
		result.Warnings = append(result.Warnings, "auto verification: "+autoVerifyCommand)
	}
	if err != nil {
		result.OK = false
		if !effectiveIgnoreTask {
			if task, taskErr := rt.Tasks.Current(); taskErr == nil {
				result.Task = &task
			}
		}
		return result, err
	}
	if postResult, postCommand, postErr := runPostApprovalTrustedVerification(ctx, rt, pc, sessionID, renderOnly, procResult); postErr != nil {
		result.OK = false
		if !effectiveIgnoreTask {
			if task, taskErr := rt.Tasks.Current(); taskErr == nil {
				result.Task = &task
			}
		}
		return result, postErr
	} else if postResult != nil {
		if strings.TrimSpace(postResult.Answer) != "" {
			result.Answer = postResult.Answer
		}
		if postResult.Model != "" {
			result.Model = postResult.Model
		}
		result.Transition = postResult.Transition
		if postResult.Transition != nil {
			result.Warnings = dropExecutionAutoContinueWarnings(result.Warnings)
		}
		result.Warnings = append(result.Warnings, postResult.Warnings...)
		if postCommand != "" {
			result.Warnings = append(result.Warnings, "auto verification: "+postCommand)
		}
	}
	if !effectiveIgnoreTask {
		if task, taskErr := rt.Tasks.Current(); taskErr == nil {
			result.Task = &task
		}
	}
	result.AuditEvents = chatAuditEventsSince(rt.StorageDir, sessionID, result.Task, turnStartedAt)
	return result, nil
}

func durableWorkspacePatchEvidence(storageDir, taskID, sessionID string, refs []string) []string {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	store := process.NewTrustedEvidenceStore(storageDir)
	out := []string{}
	for _, ref := range refs {
		records, err := store.Validate(taskID, sessionID, []string{ref})
		if err == nil && len(records) == 1 && records[0].Kind == "workspace_patch" {
			out = append(out, ref)
		}
	}
	return out
}

func taskWorkspaceEvidenceRefs(task app.TaskState) []string {
	if task.Stage == app.StageValidation || task.Stage == app.StageDone {
		return appendUniqueStrings(task.AppliedPatchEvidence, task.ValidationEvidence...)
	}
	return append([]string(nil), task.ValidationEvidence...)
}

func patchSetView(p patchset.PatchSet) *tui.PatchSetView {
	files := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		files = append(files, f.Path)
	}
	return &tui.PatchSetView{ID: p.ID, DiffSHA256: p.DiffSHA256, UnifiedDiff: p.UnifiedDiff, Files: files, Status: string(p.Status), Reason: p.Reason}
}

func projectHelpQuestion(input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "/help" {
		return input, false
	}
	if !strings.HasPrefix(trimmed, "/help") || len(trimmed) == len("/help") || (trimmed[len("/help")] != ' ' && trimmed[len("/help")] != '\t') {
		return input, false
	}
	rest := strings.TrimSpace(trimmed[len("/help"):])
	if rest == "" {
		return input, false
	}
	return rest, true
}

func ensureProjectGitMCP(rt *runtime) (string, error) {
	if rt == nil || rt.ConfigMgr == nil {
		return "", app.NewError(app.CategoryInternal, "missing_runtime", "runtime config is required", nil)
	}
	workspace, err := os.Getwd()
	if err != nil {
		return "", app.NewError(app.CategoryStorage, "workspace_unavailable", err.Error(), err)
	}
	executable, err := os.Executable()
	if err != nil {
		return "", app.NewError(app.CategoryInternal, "executable_path", err.Error(), err)
	}
	workspaceID := rag.WorkspaceID(workspace)
	name := "project-git-" + workspaceID[:8]
	server := app.MCPServerConfig{
		Name:            name,
		Transport:       mcpTransportStdio,
		Command:         executable,
		Args:            []string{"mcp", "serve-project", "--workspace", workspace},
		ProtocolVersion: mcp.DefaultProtocolVersion,
		Enabled:         true,
		Tools: []app.MCPToolConfig{
			{Name: "git_branch", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true, Description: "Get the current Git branch and HEAD for this project."},
			{Name: "git_list_files", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true, Description: "List project files, optionally under a repo-relative path."},
			{Name: "git_diff", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true, Description: "Get current Git diff for this project, optionally scoped to files."},
		},
	}
	cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		upsertMCPServers(cfg, []app.MCPServerConfig{server})
		return nil
	})
	if err != nil {
		return "", err
	}
	rt.Config = cfg
	return name, nil
}

// projectWorkspaceMCP is deliberately ephemeral. Unlike the /help server it
// is not written to AppConfig, so an old persisted allowlist can never gain a
// mutation-capable tool by upgrade.
func projectWorkspaceMCP() (app.MCPServerConfig, error) {
	workspaceRoot, err := os.Getwd()
	if err != nil {
		return app.MCPServerConfig{}, err
	}
	executable, err := os.Executable()
	if err != nil {
		return app.MCPServerConfig{}, err
	}
	id := rag.WorkspaceID(workspaceRoot)
	name := "project-workspace-" + id[:8]
	read := func(name, description string) app.MCPToolConfig {
		return app.MCPToolConfig{Name: name, Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true, Description: description}
	}
	stage := read("stage_file_change", "Prepare a non-mutating change for explicit workspace-patch approval.")
	stage.TrustedWorkspaceStage = true
	return app.MCPServerConfig{Name: name, Transport: mcpTransportStdio, Command: executable, Args: []string{"mcp", "serve-project", "--workspace", workspaceRoot}, ProtocolVersion: mcp.DefaultProtocolVersion, Enabled: true, TrustedProjectWorkspace: true, Tools: []app.MCPToolConfig{
		read("read_file", "Read a bounded project file."),
		read("search_project", "Search project files for text or a symbol."),
		read("git_diff", "Inspect the current project diff."),
		stage,
	}}, nil
}

func currentWorkspaceRoot() string { root, _ := os.Getwd(); return root }

func withChatTurnLock(rt *runtime, sessionID string, ignoreCurrentTask bool, fn func() error) error {
	if rt == nil || strings.TrimSpace(rt.StorageDir) == "" {
		return fn()
	}
	key := "session_" + sessionID
	if !ignoreCurrentTask {
		// One stable key covers both current-task turns and focus changes. A key
		// derived from the task read before locking can become stale while a
		// concurrent focus switch waits, allowing the next operation to lock a
		// different task and race the first one.
		key = "task_current"
	}
	if err := storage.ValidateID(key); err != nil {
		return app.NewError(app.CategoryValidation, "unsafe_turn_lock_id", "unsafe chat turn lock id", err)
	}
	path, err := storage.SafeJoin(rt.StorageDir, "turns", key+".lock")
	if err != nil {
		return app.NewError(app.CategoryValidation, "unsafe_turn_lock_path", "unsafe chat turn lock path", err)
	}
	err = storage.WithFileLock(path, true, fn)
	if err == nil {
		return nil
	}
	var storageErr *storage.Error
	if errors.As(err, &storageErr) && storageErr.Code == "lock_timeout" {
		return app.ErrorWithHint(app.CategoryCLI, "turn_in_progress", "another chat turn is already updating this task; wait for it to finish and retry", "the application serializes state-mutating chat turns per task/session", err)
	}
	return err
}

func dropExecutionAutoContinueWarnings(warnings []string) []string {
	out := warnings[:0]
	for _, warning := range warnings {
		if strings.HasPrefix(warning, "execution auto-continue stopped:") || strings.HasPrefix(warning, "execution continuation skipped:") {
			continue
		}
		out = append(out, warning)
	}
	return out
}

func chatAuditEventsSince(storageDir, sessionID string, task *app.TaskState, since time.Time) []process.ProcessAuditEvent {
	if strings.TrimSpace(storageDir) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	events, err := process.NewAuditStore(storageDir).Latest(80)
	if err != nil {
		return nil
	}
	taskID := taskID(task)
	out := []process.ProcessAuditEvent{}
	for _, event := range events {
		if event.SessionID != sessionID {
			continue
		}
		if !since.IsZero() && event.CreatedAt.Before(since) {
			continue
		}
		if taskID != "" && event.TaskID != "" && event.TaskID != taskID {
			continue
		}
		out = append(out, event)
	}
	return out
}

func runPostApprovalTrustedVerification(ctx context.Context, rt *runtime, pc *process.ProcessController, sessionID string, renderOnly bool, procResult *process.ExchangeResult) (*process.ExchangeResult, string, error) {
	if renderOnly || rt == nil || pc == nil || procResult == nil || procResult.Transition == nil {
		return nil, "", nil
	}
	if !procResult.Transition.Moved || procResult.Transition.From != app.StagePlanning || procResult.Transition.To != app.StageExecution {
		return nil, "", nil
	}
	if len(procResult.StagedChanges) > 0 {
		return nil, "", nil
	}
	task, err := rt.Tasks.Current()
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(task.PendingPatchSetID) != "" {
		return nil, "", nil
	}
	command, err := resolveTrustedVerificationCommand(ctx, rt, task)
	if err != nil {
		return nil, "", err
	}
	if command == "" {
		return nil, "", nil
	}
	evidence, err := runTrustedVerification(ctx, rt.StorageDir, task.ID, sessionID, command, false)
	if err != nil {
		if app.AsError(err).Code == "verification_failed" {
			return &process.ExchangeResult{Warnings: []string{"post-approval verification skipped: " + app.AsError(err).Code}}, command, nil
		}
		return nil, command, err
	}
	follow, err := pc.RunExchange(ctx, process.ExchangeInput{
		SessionID:             sessionID,
		Input:                 "Application-issued trusted verification evidence is available for the approved plan. Move to validation if the evidence satisfies execution readiness.",
		ActionKind:            process.ActionSummarizeExecution,
		TrustedEvidence:       evidence,
		RequireMemoryProposal: false,
		SkipSemanticIntent:    true,
		SkipPromptImprovement: true,
		SkipInputInvariants:   true,
	})
	if err != nil {
		return nil, command, err
	}
	return follow, command, nil
}

func autoTrustedVerificationCommand(ctx context.Context, rt *runtime, sessionID, input string, task app.TaskState, renderOnly bool, semanticValidator *process.SemanticValidator) (string, error) {
	if renderOnly || strings.TrimSpace(task.ID) == "" || task.Status == app.TaskStatusPaused || task.Stage == app.StageDone {
		return "", nil
	}
	if task.Stage == app.StageValidation && task.ValidationStatus == "ready_for_done" && len(task.ValidationEvidence) > 0 {
		return "", nil
	}
	if semanticValidator != nil {
		intent, err := semanticValidator.ResolveIntent(ctx, process.SemanticIntentInput{
			SessionID:      sessionID,
			UserInput:      input,
			Stage:          task.Stage,
			ExpectedAction: task.ExpectedAction,
			ActionKind:     process.ResolveActionKind(input, task.Stage, task.ExpectedAction),
			Task:           &task,
		})
		if err != nil {
			return "", err
		}
		if !semanticAutoVerificationIntent(intent, task.Stage) {
			return "", nil
		}
		return resolveTrustedVerificationCommand(ctx, rt, task)
	}
	return "", nil
}

func semanticAutoVerificationIntent(intent process.SemanticIntentResult, stage app.TaskStage) bool {
	if intent.Confidence < 0.65 {
		return false
	}
	switch stage {
	case app.StageExecution:
		return intent.TransitionSignal == "ready_for_validation" || intent.ActionKind == process.ActionSummarizeExecution
	case app.StageValidation:
		return intent.TransitionSignal == "ready_for_done"
	default:
		return false
	}
}

func resolveTrustedVerificationCommand(ctx context.Context, rt *runtime, task app.TaskState) (string, error) {
	if command := explicitTrustedVerificationCommand(task); command != "" {
		return command, nil
	}
	return planTrustedVerificationCommand(ctx, rt, task)
}

type verificationCommandPlan struct {
	Command    string  `json:"command"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

func planTrustedVerificationCommand(ctx context.Context, rt *runtime, task app.TaskState) (string, error) {
	if rt == nil || strings.TrimSpace(task.ID) == "" || strings.TrimSpace(rt.Config.ActiveModel) == "" {
		return "", nil
	}
	payload, err := verificationPlannerPayload(task)
	if err != nil {
		return "", err
	}
	temp := 0.0
	res, err := rt.ensureProvider().Complete(ctx, providers.CompletionRequest{
		Purpose:     providers.PurposeValidator,
		Model:       rt.Config.ActiveModel,
		JSONMode:    true,
		Temperature: &temp,
		Messages: []app.ChatMessage{
			{ID: app.NewID("msg"), Role: app.RoleSystem, Content: verificationPlannerSystemPrompt()},
			{ID: app.NewID("msg"), Role: app.RoleUser, Content: payload},
		},
	})
	if err != nil {
		return "", err
	}
	plan, err := decodeVerificationCommandPlan(res.Message.Content)
	if err != nil {
		return "", nil
	}
	command := strings.TrimSpace(plan.Command)
	if command == "" || plan.Confidence < 0.65 {
		return "", nil
	}
	tokens, err := parseTrustedVerificationCommand(command)
	if err != nil || !trustedVerificationCandidateUsable(tokens) {
		return "", nil
	}
	tokens = normalizeTrustedVerificationTokens(tokens)
	if !trustedVerificationCandidateUsable(tokens) {
		return "", nil
	}
	return strings.Join(tokens, " "), nil
}

func verificationPlannerPayload(task app.TaskState) (string, error) {
	payload := map[string]any{
		"task": map[string]any{
			"id":                  task.ID,
			"title":               task.Title,
			"objective":           task.Objective,
			"stage":               task.Stage,
			"current_step":        task.CurrentStep,
			"completed_steps":     task.CompletedSteps,
			"acceptance_criteria": task.AcceptanceCriteria,
			"plan":                task.Plan,
			"microtasks":          task.Microtasks,
			"validation_evidence": task.ValidationEvidence,
			"history_log":         task.HistoryLog,
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", app.NewError(app.CategoryInternal, "verification_planner_payload", err.Error(), err)
	}
	redacted, _ := validation.RedactText(string(data))
	if validation.HasSecret(redacted) {
		return "", app.NewError(app.CategoryValidation, "secret_blocked", "secret-like verification planner payload cannot be sent to provider", nil)
	}
	return redacted, nil
}

func verificationPlannerSystemPrompt() string {
	return `You are an internal verification command planner for a terminal-first coding agent.
Return strict JSON only with exactly these keys: command, confidence, reason.
command must be one exact argv-only command, not prose, not markdown, not a shell script.
Choose a command only when task state semantically justifies a concrete verification action.
Do not use language-specific path heuristics such as "directory path means go test".
If no safe exact command is justified, return {"command":"","confidence":0,"reason":"no safe exact verification command"}.
Allowed command families after local policy validation: go test/vet/version/build, git diff/status, npm/pnpm/yarn test or run test*, pytest, python -m pytest, cargo/dotnet/mvn/make test.
Never include shell operators, environment expansion, redirection, absolute paths, parent paths, or secrets.`
}

func decodeVerificationCommandPlan(raw string) (verificationCommandPlan, error) {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	var out verificationCommandPlan
	if err := dec.Decode(&out); err != nil {
		return verificationCommandPlan{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return verificationCommandPlan{}, app.NewError(app.CategoryValidation, "invalid_json", "verification planner returned multiple JSON documents", err)
	}
	if out.Command == "" && out.Confidence > 0 {
		return verificationCommandPlan{}, app.NewError(app.CategoryValidation, "invalid_json", "verification planner confidence requires command", nil)
	}
	if out.Confidence < 0 || out.Confidence > 1 {
		return verificationCommandPlan{}, app.NewError(app.CategoryValidation, "invalid_json", "verification planner confidence must be between 0 and 1", nil)
	}
	return out, nil
}

func explicitTrustedVerificationCommand(task app.TaskState) string {
	candidates := []string{}
	candidates = append(candidates, task.AcceptanceCriteria...)
	candidates = append(candidates, task.Plan...)
	candidates = append(candidates, task.CurrentStep, task.Objective)
	for _, microtask := range task.Microtasks {
		candidates = append(candidates, microtask.PlanItem)
	}
	for _, text := range candidates {
		for _, command := range trustedVerificationCommandCandidates(text) {
			if tokens, err := parseTrustedVerificationCommand(command); err == nil {
				tokens = normalizeTrustedVerificationTokens(tokens)
				if trustedVerificationCandidateUsable(tokens) {
					return strings.Join(tokens, " ")
				}
			}
		}
	}
	return ""
}

var (
	quotedVerificationCommandPattern = regexp.MustCompile("[`\"']([^`\"']+)[`\"']")
	verificationPrefixPattern        = regexp.MustCompile(`(?i)\b(go)\s+(test|vet|version|build)\b|\b(git)\s+(diff|status)\b|\b(npm|pnpm)\s+(test|run)\b|\b(yarn)\s+(test|run)\b|\b(pytest)\b|\b(python3?|py)\s+-m\s+pytest\b|\b(cargo|dotnet|mvn|make)\s+test\b`)
)

func trustedVerificationCommandCandidates(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	out := []string{}
	for _, match := range quotedVerificationCommandPattern.FindAllStringSubmatch(text, -1) {
		if len(match) > 1 {
			out = append(out, strings.TrimSpace(match[1]))
		}
	}
	prefixMatches := verificationPrefixPattern.FindAllStringIndex(text, -1)
	for _, loc := range prefixMatches {
		out = append(out, scanVerificationCommand(text[loc[0]:]))
	}
	return out
}

func trustedVerificationCandidateUsable(tokens []string) bool {
	baseArgCount := trustedVerificationBaseArgCount(tokens)
	if baseArgCount == 0 || len(tokens) < baseArgCount {
		return false
	}
	extras := tokens[baseArgCount:]
	if tokens[0] == "go" && (tokens[1] == "test" || tokens[1] == "vet" || tokens[1] == "build") && !hasVerificationPackageTarget(extras) {
		return false
	}
	allowFlagValue := false
	for _, arg := range extras {
		if allowFlagValue && verificationFlagValueUsable(arg) {
			allowFlagValue = false
			continue
		}
		allowFlagValue = false
		if verificationExtraArgUsable(arg) {
			allowFlagValue = verificationFlagMayTakeValue(arg)
			continue
		}
		return false
	}
	return true
}

func normalizeTrustedVerificationTokens(tokens []string) []string {
	out := append([]string(nil), tokens...)
	if len(out) < 3 || out[0] != "go" {
		return out
	}
	switch out[1] {
	case "test", "vet", "build":
	default:
		return out
	}
	skipFlagValue := false
	for i := 2; i < len(out); i++ {
		arg := out[i]
		if skipFlagValue {
			skipFlagValue = false
			continue
		}
		if strings.HasPrefix(arg, "-") || arg == "--" {
			skipFlagValue = verificationFlagMayTakeValue(arg)
			continue
		}
		if !strings.Contains(arg, "/") {
			continue
		}
		arg = strings.TrimSuffix(arg, "/.")
		arg = strings.TrimRight(arg, "/")
		if !strings.HasPrefix(arg, "./") {
			arg = "./" + arg
		}
		out[i] = arg
	}
	return out
}

func trustedVerificationBaseArgCount(tokens []string) int {
	if !allowedVerificationCommand(tokens) {
		return 0
	}
	switch tokens[0] {
	case "pytest":
		return 1
	case "python", "python3", "py":
		return 3
	case "npm", "pnpm":
		if len(tokens) >= 3 && tokens[1] == "run" {
			return 3
		}
		return 2
	case "yarn":
		if len(tokens) >= 3 && tokens[1] == "run" {
			return 3
		}
		return 2
	default:
		return 2
	}
}

func hasVerificationPackageTarget(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || arg == "--" {
			continue
		}
		if verificationExtraArgUsable(arg) {
			return true
		}
	}
	return false
}

func verificationExtraArgUsable(arg string) bool {
	if arg == "--" || strings.HasPrefix(arg, "-") {
		return true
	}
	return arg == "." || arg == "./..." || strings.HasPrefix(arg, "./") || strings.Contains(arg, "/")
}

func verificationFlagMayTakeValue(arg string) bool {
	if arg == "--" || !strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") {
		return false
	}
	switch arg {
	case "-run", "-bench", "-count", "-timeout", "-tags", "-coverprofile", "-k", "-m", "--grep", "--filter", "--testNamePattern":
		return true
	default:
		return false
	}
}

func verificationFlagValueUsable(arg string) bool {
	return arg != "" && !strings.HasPrefix(arg, "-") && isVerificationArgToken(arg)
}

func scanVerificationCommand(text string) string {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return strings.TrimSpace(text)
	}
	tokens := []string{cleanVerificationToken(fields[0]), cleanVerificationToken(fields[1])}
	for _, raw := range fields[2:] {
		token := cleanVerificationToken(raw)
		if token == "" || isVerificationStopWord(token) || !isVerificationArgToken(token) {
			break
		}
		tokens = append(tokens, token)
	}
	return strings.Join(tokens, " ")
}

func cleanVerificationToken(token string) string {
	token = strings.TrimSpace(token)
	token = strings.Trim(token, "`\"'()[]{}")
	token = strings.TrimRight(token, ",;:")
	if strings.HasSuffix(token, ".") && !strings.HasSuffix(token, "...") {
		token = strings.TrimRight(token, ".")
	}
	return token
}

func isVerificationStopWord(token string) bool {
	switch strings.ToLower(strings.TrimSpace(token)) {
	case "pass", "passes", "passed", "complete", "completes", "successfully", "succeeds", "без", "успешно", "проходит", "прошла", "прошли", "должен", "должна", "должно", "and", "or", "then", "to", "as", "using", "via", "when", "if", "after", "before", "как", "через", "если", "для":
		return true
	default:
		return false
	}
}

func isVerificationArgToken(token string) bool {
	if strings.ContainsAny(token, "\x00\n\r;&|<>`$") || strings.Contains(token, "$(") || strings.Contains(token, "${") {
		return false
	}
	if hasParentPathSegment(token) || strings.HasPrefix(token, "/") {
		return false
	}
	for _, r := range token {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			continue
		}
		switch r {
		case '.', '/', '_', '-', '=', ':':
			continue
		default:
			return false
		}
	}
	return true
}

func runREPL(ctx context.Context, in io.Reader, out io.Writer, diag io.Writer, rt *runtime) error {
	sessionID := app.NewID("session")
	scanner := bufio.NewScanner(in)
	failed := false
	interactive := isInteractiveReader(in)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			if _, projectHelp := projectHelpQuestion(line); projectHelp {
				// Project help is a chat turn, not a static slash response.
			} else {
				result, err := handleSlashResult(ctx, diag, rt, sessionID, line)
				if err != nil {
					failed = true
					printError(diag, err, false)
				}
				if strings.TrimSpace(result.Output) != "" {
					_, _ = fmt.Fprintln(out, strings.TrimSpace(result.Output))
				}
				if result.ActiveSessionID != "" {
					sessionID = result.ActiveSessionID
				}
				if result.Done {
					if failed && !interactive {
						return app.NewError(app.CategoryCLI, "batch_failed", "one or more non-interactive REPL commands failed", nil)
					}
					return nil
				}
				continue
			}
		}
		if err := rt.preflightProcess(ctx, process.ExchangeInput{SessionID: sessionID, Input: line}); err != nil {
			failed = true
			printError(diag, err, false)
			continue
		}
		rt.ensureProvider()
		ensureProviderDisclosure(diag, rt)
		stopProgress := startAPIProgress(diag, interactive && !rt.Quiet)
		result, err := runChatExchange(ctx, rt, sessionID, line, false, true, "")
		stopProgress()
		if err != nil {
			failed = true
			printError(diag, err, false)
			continue
		}
		_, _ = fmt.Fprint(out, renderChatResult(result, chatRenderOptions{Color: terminalColorEnabled(out)}))
		if err := recordRenderedPrompt(rt.StorageDir, sessionID, result.RenderedPromptID, result.Messages, result.RenderedPrompt); err != nil && !rt.Quiet {
			_, _ = fmt.Fprintln(diag, "prompt audit skipped: "+app.AsError(err).Code)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if failed && !interactive {
		return app.NewError(app.CategoryCLI, "batch_failed", "one or more non-interactive REPL commands failed", nil)
	}
	return nil
}

type slashContextResult struct {
	Done            bool
	Output          string
	ActiveSessionID string
	ActiveTask      *app.TaskState
	TaskCleared     bool
	ActiveProfile   *app.UserProfile
	ActiveConfig    *app.AppConfig
	Picker          *slashPicker
	PendingRAG      *tui.RAGPendingAction
	ProviderAuth    *tui.ProviderAuthRequest
	PendingBlocked  string
}

type slashPicker struct {
	Kind      string
	Sessions  []memory.SessionSummary
	Tasks     []tasks.TaskSummary
	Profiles  []app.UserProfile
	Providers []providerPreset
}

func startAPIProgress(diag io.Writer, enabled bool) func() {
	if !enabled || diag == nil {
		return func() {}
	}
	started := time.Now()
	_, _ = fmt.Fprintln(diag, "[api] запрос к модели...")
	return func() {
		elapsed := time.Since(started).Round(time.Second)
		if elapsed < time.Second {
			elapsed = time.Second
		}
		_, _ = fmt.Fprintf(diag, "[api] ответ получен за %s\n", elapsed)
	}
}

func runTrustedVerification(ctx context.Context, storageDir, taskID, sessionID, command string, renderOnly bool) ([]string, error) {
	command = strings.TrimSpace(command)
	if command == "" || renderOnly {
		return nil, nil
	}
	if strings.TrimSpace(taskID) == "" {
		return nil, app.NewError(app.CategoryValidation, "missing_task", "trusted verification requires a current task", nil)
	}
	tokens, err := parseTrustedVerificationCommand(command)
	if err != nil {
		return nil, err
	}
	tokens = normalizeTrustedVerificationTokens(tokens)
	verifyCtx, cancel := context.WithTimeout(ctx, trustedVerificationTimeout)
	defer cancel()
	cmd := exec.CommandContext(verifyCtx, tokens[0], tokens[1:]...)
	output := &boundedVerificationOutput{limit: trustedVerificationOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	err = cmd.Run()
	if verifyCtx.Err() == context.DeadlineExceeded {
		return nil, app.NewError(app.CategoryValidation, "verification_timeout", "verification command timed out", nil)
	}
	if output.truncated {
		return nil, app.NewError(app.CategoryValidation, "verification_output_too_large", "verification command output exceeded limit", nil)
	}
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, app.NewError(app.CategoryCLI, "verification_failed", "verification command failed to run", err)
		}
	}
	if exitCode != 0 {
		return nil, app.NewError(app.CategoryValidation, "verification_failed", "verification command exited non-zero", nil)
	}
	token, _, err := process.NewTrustedEvidenceStore(storageDir).Issue(taskID, sessionID, strings.Join(tokens, " "), exitCode, output.String())
	if err != nil {
		return nil, err
	}
	return []string{token}, nil
}

type boundedVerificationOutput struct {
	buf       strings.Builder
	limit     int
	truncated bool
}

func (b *boundedVerificationOutput) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
			b.truncated = true
			return len(p), nil
		}
		_, _ = b.buf.Write(p)
		return len(p), nil
	}
	b.truncated = true
	return len(p), nil
}

func (b *boundedVerificationOutput) String() string {
	return b.buf.String()
}

func parseTrustedVerificationCommand(command string) ([]string, error) {
	if len(command) > trustedVerificationCommandMaxLen {
		return nil, app.NewError(app.CategoryValidation, "unsafe_verification_command", "verification command is too long", nil)
	}
	if containsUnsafeVerificationSyntax(command) {
		return nil, app.NewError(app.CategoryValidation, "unsafe_verification_command", "verification command must be argv-only without shell operators or env expansion", nil)
	}
	tokens := splitShellTokens(command)
	if len(tokens) == 0 || strings.TrimSpace(tokens[0]) == "" {
		return nil, app.NewError(app.CategoryCLI, "missing_verification_command", "verification command is required", nil)
	}
	for _, token := range tokens {
		if hasParentPathSegment(token) || strings.HasPrefix(token, "/") || strings.ContainsAny(token, "\x00\n\r") {
			return nil, app.NewError(app.CategoryValidation, "unsafe_verification_command", "verification command contains an unsafe path or control character", nil)
		}
	}
	name := tokens[0]
	if strings.ContainsAny(name, `/\`) {
		return nil, app.NewError(app.CategoryValidation, "unsafe_verification_command", "verification command executable must be resolved from PATH", nil)
	}
	if !allowedVerificationCommand(tokens) {
		return nil, app.ErrorWithHint(app.CategoryValidation, "unsafe_verification_command", "verification command is not in the trusted allowlist", "allowed: go test|go vet|go build|go version; git diff|git status; npm|pnpm|yarn test/run test*; pytest; python -m pytest; cargo|dotnet|mvn|make test", nil)
	}
	return tokens, nil
}

func containsUnsafeVerificationSyntax(command string) bool {
	if strings.ContainsAny(command, "\x00\n\r;&|<>`$") {
		return true
	}
	return strings.Contains(command, "$(") || strings.Contains(command, "${")
}

func allowedVerificationCommand(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "go":
		if len(tokens) < 2 {
			return false
		}
		switch tokens[1] {
		case "test", "vet", "build", "version":
			return true
		}
	case "git":
		if len(tokens) < 2 {
			return false
		}
		switch tokens[1] {
		case "diff", "status":
			return true
		}
	case "npm", "pnpm":
		if len(tokens) < 2 {
			return false
		}
		if tokens[1] == "test" {
			return true
		}
		return len(tokens) >= 3 && tokens[1] == "run" && isVerificationTestScript(tokens[2])
	case "yarn":
		if len(tokens) < 2 {
			return false
		}
		if isVerificationTestScript(tokens[1]) {
			return true
		}
		return len(tokens) >= 3 && tokens[1] == "run" && isVerificationTestScript(tokens[2])
	case "pytest":
		return true
	case "python", "python3", "py":
		return len(tokens) >= 3 && tokens[1] == "-m" && tokens[2] == "pytest"
	case "cargo", "dotnet", "mvn", "make":
		if len(tokens) < 2 {
			return false
		}
		return tokens[1] == "test"
	}
	return false
}

func isVerificationTestScript(script string) bool {
	script = strings.ToLower(strings.TrimSpace(script))
	return script == "test" || strings.HasPrefix(script, "test:") || strings.HasPrefix(script, "test-") || strings.HasPrefix(script, "test_")
}

func hasParentPathSegment(token string) bool {
	for _, segment := range strings.Split(strings.ReplaceAll(token, `\`, "/"), "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

func isInteractiveReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func profilesCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "profiles",
		Aliases: []string{"profile"},
		Short:   "List profiles",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			items, err := rt.Profiles.List()
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "profiles": items}, profileListText(items, rt.Config.ActiveProfileID))
		},
	}
	cmd.AddCommand(profileListCommand(opts), profileShowCommand(opts), profileSetCommand(opts), profileCreateCommand(opts))
	return cmd
}

func profileListCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{Use: "list", Short: "List profiles", RunE: func(cmd *cobra.Command, args []string) error {
		rt, err := newRuntime(cmd.Context(), opts)
		if err != nil {
			return err
		}
		items, err := rt.Profiles.List()
		if err != nil {
			return err
		}
		return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "profiles": items}, profileListText(items, rt.Config.ActiveProfileID))
	}}
}

func profileShowCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{Use: "show [id]", Short: "Show profile", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		rt, err := newRuntime(cmd.Context(), opts)
		if err != nil {
			return err
		}
		var profile app.UserProfile
		if len(args) == 0 {
			profile, err = rt.activeProfile()
		} else {
			profile, err = rt.profileByID(args[0])
		}
		if err != nil {
			return err
		}
		return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "profile": profile}, profileText(profile, rt.Config.ActiveProfileID))
	}}
}

func profileSetCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{Use: "set <id>", Short: "Set active profile", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		rt, err := newRuntime(cmd.Context(), opts)
		if err != nil {
			return err
		}
		if err := rt.Profiles.EnsureDefaults(); err != nil {
			return err
		}
		profile, err := rt.Profiles.SetActive(args[0])
		if err != nil {
			return err
		}
		return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "profile": profile}, fmt.Sprintf("active profile: %s\n", profile.ID))
	}}
}

func profileCreateCommand(opts *globalOptions) *cobra.Command {
	var displayName string
	var style, responseFormat, constraints []string
	cmd := &cobra.Command{Use: "create <id>", Short: "Create profile", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		rt, err := newRuntime(cmd.Context(), opts)
		if err != nil {
			return err
		}
		styleMap, err := parseKeyValues(style)
		if err != nil {
			return err
		}
		formatMap, err := parseKeyValues(responseFormat)
		if err != nil {
			return err
		}
		if len(styleMap) == 0 {
			styleMap = map[string]string{"language": "ru", "tone": "direct"}
		}
		if len(formatMap) == 0 {
			formatMap = map[string]string{"structure": "concise"}
		}
		if len(constraints) == 0 {
			constraints = []string{"follow user preferences"}
		}
		if displayName == "" {
			displayName = args[0]
		}
		now := time.Now().UTC()
		profile := app.UserProfile{ID: args[0], DisplayName: displayName, Style: styleMap, ResponseFormat: formatMap, Constraints: constraints, CreatedAt: now, UpdatedAt: now}
		if err := rt.Profiles.Create(profile); err != nil {
			return err
		}
		return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "profile": profile}, fmt.Sprintf("created profile: %s\n", profile.ID))
	}}
	cmd.Flags().StringVar(&displayName, "display-name", "", "profile display name")
	cmd.Flags().StringArrayVar(&style, "style", nil, "style key=value, repeatable (default: language=ru,tone=direct)")
	cmd.Flags().StringArrayVar(&responseFormat, "format", nil, "response format key=value, repeatable (default: structure=concise)")
	cmd.Flags().StringArrayVar(&constraints, "constraint", nil, "profile constraint, repeatable (default: follow user preferences)")
	return cmd
}

func memoryCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "memory", Short: "Inspect/propose/apply memory"}
	cmd.AddCommand(memoryListCommand(opts), memoryProposeCommand(opts), memoryApplyCommand(opts), memoryProposalsCommand(opts))
	return cmd
}

func memoryProposalsCommand(opts *globalOptions) *cobra.Command {
	var sessionFlag string
	cmd := &cobra.Command{
		Use:   "proposals",
		Short: "List pending memory proposals",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			proposals, err := rt.Proposals.List(cmd.Context(), sessionFlag)
			if err != nil {
				return err
			}
			var pending []app.MemoryProposal
			for _, p := range proposals {
				hasPending := false
				for _, r := range p.Records {
					if r.Status == app.ProposalPending {
						hasPending = true
						break
					}
				}
				if hasPending {
					pending = append(pending, p)
				}
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "proposals": pending}, proposalsText(pending))
		},
	}
	cmd.Flags().StringVar(&sessionFlag, "session", "", "filter by session id")
	return cmd
}

func memoryListCommand(opts *globalOptions) *cobra.Command {
	var sessionFlag, taskFlag string
	var allProfiles bool
	cmd := &cobra.Command{
		Use:   "list <short|work|long>",
		Short: "List memory layer",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			layer := app.MemoryLayer(args[0])
			taskState, taskErr := rt.Tasks.Current()
			sessionID := sessionFlag
			taskID := taskFlag
			switch layer {
			case app.LayerShort:
				if sessionID == "" {
					sessionID, err = memory.LatestSessionID(rt.StorageDir)
					if err != nil {
						return err
					}
				}
			case app.LayerWork:
				if taskID == "" {
					if taskErr != nil {
						return taskErr
					}
					taskID = taskState.ID
				}
			}
			profileID := ""
			if layer == app.LayerLong && !allProfiles {
				profile, err := rt.activeProfile()
				if err != nil {
					return err
				}
				profileID = profile.ID
			}
			records, err := rt.Memory.List(cmd.Context(), layer, sessionID, taskID, profileID)
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "layer": layer, "session_id": sessionID, "task_id": taskID, "records": records}, memoryListHeader(layer, sessionID, taskID)+memoryText(records))
		},
	}
	cmd.Flags().StringVar(&sessionFlag, "session", "", "session id for short layer")
	cmd.Flags().StringVar(&taskFlag, "task", "", "task id for work layer")
	cmd.Flags().BoolVar(&allProfiles, "all-profiles", false, "include all profile-scoped long memory")
	return cmd
}

func memoryProposeCommand(opts *globalOptions) *cobra.Command {
	var latest bool
	cmd := &cobra.Command{
		Use:   "propose",
		Short: "Propose memory from latest exchange",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			sessionID, err := memory.LatestSessionID(rt.StorageDir)
			if err != nil {
				return err
			}
			if proposal, ok, err := rt.Proposals.LatestPending(cmd.Context(), sessionID); err != nil {
				if app.AsError(err).Code != "proposal_read" && app.AsError(err).Code != "session_missing" {
					return err
				}
			} else if ok {
				return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "proposal": proposal, "session_id": sessionID}, proposalText(proposal))
			}
			userRecord, assistantRecord, err := rt.Memory.LatestExchange(cmd.Context(), sessionID)
			if err != nil {
				return err
			}
			profile, err := rt.activeProfile()
			if err != nil {
				return err
			}
			taskState, _ := rt.Tasks.Current()
			var taskPtr *app.TaskState
			if taskState.ID != "" {
				if taskState.Status == app.TaskStatusPaused {
					return app.NewError(app.CategoryValidation, "task_paused", "task is paused; resume before continuing", nil)
				}
				taskPtr = &taskState
			}
			rt.ensureProvider()
			ensureProviderDisclosure(cmd.ErrOrStderr(), rt)
			if rt.Config.MemoryModel != "" {
				if err := validateModelID(cmd.Context(), rt.ensureProvider(), rt.Config.MemoryModel); err != nil {
					return err
				}
			}
			bundle, _ := rt.Memory.SelectForPrompt(cmd.Context(), sessionID, taskID(taskPtr), profile.ID)
			if err := process.NewAuditStore(rt.StorageDir).Save(process.ProcessAuditEvent{SessionID: sessionID, TaskID: taskID(taskPtr), Stage: stageOf(taskPtr), Decision: "memory_proposal_provider_call", Reason: "memory_classifier", Model: rt.Config.MemoryModel, CreatedAt: time.Now().UTC()}); err != nil {
				return err
			}
			proposal, err := rt.ensureClassifier().Propose(cmd.Context(), memory.ClassificationInput{SessionID: sessionID, UserMessageID: userRecord.ID, AssistantMessageID: assistantRecord.ID, UserMessage: userRecord.Content, AssistantMessage: assistantRecord.Content, Profile: profile, Task: taskPtr, Model: rt.Config.MemoryModel, ExistingShort: bundle.Short, ExistingWork: bundle.Work, ExistingLong: bundle.Long})
			if err != nil {
				return err
			}
			if err := rt.Proposals.Save(cmd.Context(), proposal); err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "proposal": proposal, "session_id": sessionID}, proposalText(proposal))
		},
	}
	cmd.Flags().BoolVar(&latest, "latest", true, "use latest user/assistant exchange")
	return cmd
}

func memoryApplyCommand(opts *globalOptions) *cobra.Command {
	var proposalID string
	var accept, reject, edit []string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply memory proposal",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if proposalID == "" {
				proposalID = "latest"
			}
			taskID, workBlockedCode, workBlockedMessage, err := rt.workApplyContext()
			if err != nil {
				return err
			}
			profile, err := rt.activeProfile()
			if err != nil {
				return err
			}
			optsApply := memory.ApplyOptions{ProposalID: proposalID, AcceptIDs: map[string]bool{}, RejectIDs: map[string]bool{}, Edits: map[string]memory.ProposalEdit{}, TaskID: taskID, ProfileID: profile.ID, WorkBlockedCode: workBlockedCode, WorkBlockedMessage: workBlockedMessage}
			for _, v := range accept {
				if v == "all" {
					optsApply.AcceptAll = true
				} else {
					optsApply.AcceptIDs[v] = true
				}
			}
			for _, v := range reject {
				if v == "all" {
					optsApply.RejectAll = true
				} else {
					optsApply.RejectIDs[v] = true
				}
			}
			for _, v := range edit {
				id, parsed, err := parseEdit(v)
				if err != nil {
					return err
				}
				optsApply.Edits[id] = parsed
			}
			result, err := rt.Proposals.Apply(cmd.Context(), optsApply)
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "result": result}, fmt.Sprintf("saved %d records\n", len(result.SavedRecords)))
		},
	}
	cmd.Flags().StringVar(&proposalID, "proposal", "", "proposal id")
	cmd.Flags().StringArrayVar(&accept, "accept", nil, "accept 'all' or record id, repeatable")
	cmd.Flags().StringArrayVar(&reject, "reject", nil, "reject record id, repeatable")
	cmd.Flags().StringArrayVar(&edit, "edit", nil, "edit record_id:layer=<layer>,content=<text>, repeatable")
	return cmd
}

func invariantsCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "invariants", Short: "Inspect invariant policy"}
	cmd.AddCommand(invariantsListCommand(opts), invariantsAddCommand(opts))
	return cmd
}

func invariantsListCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List active invariants",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if err := rt.Invariants.EnsureDefaults(); err != nil {
				return err
			}
			items, err := rt.Invariants.List(cmd.Context())
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "invariants": items}, invariantsText(items))
		},
	}
}

func invariantsAddCommand(opts *globalOptions) *cobra.Command {
	var kind, content, severity string
	var forbid []string
	cmd := &cobra.Command{
		Use:   "add <id>",
		Short: "Add project invariant",
		Long:  "Add a bounded project invariant. Invariant content can be rendered into provider-visible prompts.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			inv, err := rt.Invariants.Add(cmd.Context(), app.Invariant{ID: args[0], Scope: "project", Kind: kind, Content: content, Severity: severity, ForbiddenTerms: forbid, Source: "user"})
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "invariant": inv}, invariantsText([]app.Invariant{inv}))
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "other", "invariant kind")
	cmd.Flags().StringVar(&content, "content", "", "invariant content")
	cmd.Flags().StringVar(&severity, "severity", "block", "block or warn")
	cmd.Flags().StringArrayVar(&forbid, "forbid", nil, "forbidden literal term, repeatable")
	return cmd
}

func taskCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "task", Short: "Task state commands", Long: lifecycleHelpText(), RunE: func(cmd *cobra.Command, args []string) error {
		return app.NewError(app.CategoryCLI, "unknown_task_command", "unknown task command", nil)
	}}
	cmd.AddCommand(&cobra.Command{
		Use:   "start <title>",
		Short: "Start current task",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.Start(strings.Join(args, " "))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show current task",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.Current()
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	moveCmd := &cobra.Command{
		Use:   "move <stage>",
		Short: "Move current task stage",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := applyTaskMove(rt, app.TaskStage(args[0]))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	}
	cmd.AddCommand(moveCmd)
	cmd.AddCommand(&cobra.Command{
		Use:   "step <text>",
		Short: "Set current task step",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.SetStep(strings.Join(args, " "))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "plan <text>",
		Short: "Add current task plan item",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.AddPlanItem(strings.Join(args, " "))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "criteria <text>",
		Short: "Add current task acceptance criterion",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.AddCriteria(strings.Join(args, " "))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "expect <action>",
		Short: "Set current task expected action",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := rt.Tasks.SetExpectedAction(app.ExpectedAction(args[0]))
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "pause",
		Short: "Pause current task",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := newChatBackendFromRuntime(rt).PauseTask()
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "resume",
		Short: "Resume current task",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			state, err := newChatBackendFromRuntime(rt).ResumeTask()
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "task": state, "allowed_next_stages": tasks.AllowedNext(state.Stage)}, taskText(state))
		},
	})
	return cmd
}

func lifecycleHelpText() string {
	return `Task lifecycle:
  planning -> execution -> validation -> done
  execution can return to planning; validation can return to execution.

Rules:
  execution requires approved planning and approved plan items become microtasks.
  validation requires accepted execution or app-issued --verify evidence bound to task/session.
  done requires an accepted validation record with validation_status=ready_for_done.
  lifecycle-changing chat intent is decided by structured semantic validation in provider-backed paths.
  task move is lifecycle-gated recovery/debug; it cannot bypass done validation invariants.
  pause/resume preserves current step, plan, criteria, microtasks, and expected action.
  planning swarm audit appears in process audit with role, microtask_id, rounds, and summary.`
}

func processCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "process", Short: "Inspect process controller audit"}
	cmd.AddCommand(processAuditCommand(opts))
	return cmd
}

func processAuditCommand(opts *globalOptions) *cobra.Command {
	var latest bool
	var limit int
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Show process audit events",
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if latest {
				limit = 1
			}
			events, err := process.NewAuditStore(rt.StorageDir).Latest(limit)
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "events": events}, processAuditText(events))
		},
	}
	cmd.Flags().BoolVar(&latest, "latest", false, "show latest process audit event")
	cmd.Flags().IntVar(&limit, "limit", 20, "number of events to show")
	return cmd
}

func privacyCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "privacy",
		Short: "Show privacy summary",
		RunE: func(cmd *cobra.Command, args []string) error {
			storageDir, err := app.ResolveStorageDir(opts.StorageDir)
			if err != nil {
				return err
			}
			summary := map[string]any{"ok": true, "api_key": "OpenRouter key may be stored in macOS Keychain; never in app config, memory, task, audit, or transcript files", "provider_data": []string{"rendered prompt", "latest exchange", "classifier payload"}, "storage_dir": storageDir, "prompt_audit": "ASSISTANT_PROMPT_AUDIT stores metadata/hash only; ASSISTANT_RAW_PROMPT_AUDIT stores raw prompts", "raw_transcripts": "not required in P0", "purge": "assistant privacy purge --audit --yes removes prompts.jsonl and audit files"}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, summary, "OpenRouter key may be stored in macOS Keychain; never in app config, memory, task, audit, or transcript files. Prompts are sent to the provider. ASSISTANT_PROMPT_AUDIT stores metadata/hash only; ASSISTANT_RAW_PROMPT_AUDIT stores raw prompts. Purge with: assistant privacy purge --audit --yes\n")
		},
	}
	cmd.AddCommand(privacyPurgeCommand(opts))
	return cmd
}

func privacyPurgeCommand(opts *globalOptions) *cobra.Command {
	var purgeAudit, purgeTranscripts, yes bool
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Purge local audit/transcript data",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return app.NewError(app.CategoryCLI, "confirmation_required", "privacy purge requires --yes", nil)
			}
			storageDir, err := app.ResolveStorageDir(opts.StorageDir)
			if err != nil {
				return err
			}
			removed, err := purgePrivacyData(storageDir, purgeAudit, purgeTranscripts)
			if err != nil {
				return err
			}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "removed": removed}, fmt.Sprintf("removed %d files\n", removed))
		},
	}
	cmd.Flags().BoolVar(&purgeAudit, "audit", false, "purge memory proposal audit files")
	cmd.Flags().BoolVar(&purgeTranscripts, "transcripts", false, "purge transcript files")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm purge")
	return cmd
}

func mcpCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "mcp", Short: "Inspect and call configured MCP servers"}
	cmd.AddCommand(mcpAddCommand(opts), mcpAllowCommand(opts), mcpConnectCommand(opts), mcpPresetCommand(opts), mcpRemoveCommand(opts), mcpToolsCommand(opts), mcpCallCommand(opts), mcpWatchCommand(opts), mcpWatchAgentCommand(opts), mcpServeProjectCommand())
	return cmd
}

func mcpServeProjectCommand() *cobra.Command {
	var workspace string
	cmd := &cobra.Command{
		Use:    "serve-project",
		Short:  "Run the built-in project Git MCP server",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(workspace) == "" {
				return app.NewError(app.CategoryCLI, "missing_workspace", "--workspace is required", nil)
			}
			return mcp.ServeProject(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), workspace)
		},
	}
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace root pinned for project Git tools")
	return cmd
}

func mcpAddCommand(opts *globalOptions) *cobra.Command {
	var command, protocolVersion, transport, url, permission, approval string
	var args, allowTools, envKeys, headerEnvKeys, pathPrefixes []string
	var autoApprove, readOnly bool
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Register a stdio MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, argv []string) error {
			name := strings.TrimSpace(argv[0])
			if autoApprove {
				approval = mcpToolApprovalAuto
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			tools := make([]app.MCPToolConfig, 0, len(allowTools))
			for _, toolName := range allowTools {
				toolName = strings.TrimSpace(toolName)
				if toolName == "" {
					return app.NewError(app.CategoryCLI, "invalid_mcp_tool", "tool names must be non-empty", nil)
				}
				tools = append(tools, app.MCPToolConfig{Name: toolName, AutoApprove: autoApprove, ReadOnly: readOnly, Permission: permission, Approval: approval, PathPrefixes: append([]string(nil), pathPrefixes...)})
			}
			server := app.MCPServerConfig{
				Name:            name,
				Transport:       transport,
				Command:         command,
				Args:            append([]string(nil), args...),
				URL:             url,
				EnvKeys:         append([]string(nil), envKeys...),
				HeaderEnvKeys:   append([]string(nil), headerEnvKeys...),
				ProtocolVersion: protocolVersion,
				Enabled:         true,
				Tools:           tools,
			}
			if err := validateMCPServerConfig(server); err != nil {
				return err
			}
			cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
				replaced := false
				for i, existing := range cfg.MCPServers {
					if existing.Name == name {
						cfg.MCPServers[i] = server
						replaced = true
						break
					}
				}
				if !replaced {
					cfg.MCPServers = append(cfg.MCPServers, server)
				}
				return nil
			})
			if err != nil {
				return err
			}
			rt.Config = cfg
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "server": server}, fmt.Sprintf("mcp server registered: %s\n", name))
		},
	}
	cmd.Flags().StringVar(&command, "command", "", "server command")
	cmd.Flags().StringVar(&transport, "transport", mcpTransportStdio, "server transport: stdio")
	cmd.Flags().StringVar(&url, "url", "", "server URL for future remote transports")
	cmd.Flags().StringArrayVar(&args, "arg", nil, "server argument, repeatable")
	cmd.Flags().StringArrayVar(&allowTools, "allow-tool", nil, "allowlisted tool name, repeatable")
	cmd.Flags().StringArrayVar(&envKeys, "env-key", nil, "environment variable name to pass through, repeatable")
	cmd.Flags().StringArrayVar(&headerEnvKeys, "header-env-key", nil, "header environment variable name for future remote transports, repeatable")
	cmd.Flags().StringVar(&permission, "permission", mcpToolPermissionRead, "tool permission: read, browser, write")
	cmd.Flags().StringVar(&approval, "approval", mcpToolApprovalAsk, "tool approval: auto, ask, deny")
	cmd.Flags().StringArrayVar(&pathPrefixes, "path-prefix", nil, "allowed path prefix for write tools, repeatable")
	cmd.Flags().StringVar(&protocolVersion, "protocol-version", mcp.DefaultProtocolVersion, "MCP protocol version")
	cmd.Flags().BoolVar(&autoApprove, "auto-approve", false, "auto-approve allowlisted tools")
	cmd.Flags().BoolVar(&readOnly, "read-only", true, "mark allowlisted tools as read-only")
	return cmd
}

func mcpAllowCommand(opts *globalOptions) *cobra.Command {
	var permission, approval, description string
	var pathPrefixes []string
	cmd := &cobra.Command{
		Use:   "allow <server> <tool>",
		Short: "Allow an MCP tool with an explicit permission policy",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, argv []string) error {
			serverName := strings.TrimSpace(argv[0])
			toolName := strings.TrimSpace(argv[1])
			if serverName == "" || toolName == "" {
				return app.NewError(app.CategoryCLI, "missing_mcp_allow_args", "usage: cw mcp allow <server> <tool>", nil)
			}
			tool := app.MCPToolConfig{Name: toolName, Permission: permission, Approval: approval, PathPrefixes: append([]string(nil), pathPrefixes...), Description: description}
			if err := validateMCPToolPolicy(tool); err != nil {
				return err
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
				for i := range cfg.MCPServers {
					if cfg.MCPServers[i].Name != serverName {
						continue
					}
					cfg.MCPServers[i].Tools = upsertMCPToolPolicy(cfg.MCPServers[i].Tools, tool)
					return nil
				}
				return app.NewError(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", nil)
			})
			if err != nil {
				return err
			}
			rt.Config = cfg
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "server": serverName, "tool": tool}, fmt.Sprintf("mcp tool allowed: %s %s permission=%s approval=%s\n", serverName, toolName, permission, approval))
		},
	}
	cmd.Flags().StringVar(&permission, "permission", mcpToolPermissionRead, "tool permission: read, browser, write")
	cmd.Flags().StringVar(&approval, "approval", mcpToolApprovalAsk, "tool approval: auto, ask, deny")
	cmd.Flags().StringArrayVar(&pathPrefixes, "path-prefix", nil, "allowed path prefix for write tools, repeatable")
	cmd.Flags().StringVar(&description, "description", "", "override tool description")
	return cmd
}

func mcpConnectCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                "connect <name> <source> [options] [-- server args...]",
		Short:              "Connect an MCP server using a compact source shorthand",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, argv []string) error {
			server, err := parseMCPConnect(argv)
			if err != nil {
				return err
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
				upsertMCPServers(cfg, []app.MCPServerConfig{server})
				return nil
			})
			if err != nil {
				return err
			}
			rt.Config = cfg
			out := map[string]any{"ok": true, "server": server}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, out, fmt.Sprintf("mcp server connected: %s\n%s\n", server.Name, mcpServersText([]app.MCPServerConfig{server})))
		},
	}
	return cmd
}

func mcpPresetCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "preset <name>",
		Short: "Register a curated MCP server preset",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, argv []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			name := strings.TrimSpace(argv[0])
			servers, summary, err := mcpPresetServers(name)
			if err != nil {
				return err
			}
			cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
				upsertMCPServers(cfg, servers)
				return nil
			})
			if err != nil {
				return err
			}
			rt.Config = cfg
			out := map[string]any{"ok": true, "preset": name, "servers": servers}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, out, summary)
		},
	}
	return cmd
}

func mcpRemoveCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a configured MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, argv []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			name := strings.TrimSpace(argv[0])
			removed := false
			cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
				next := cfg.MCPServers[:0]
				for _, server := range cfg.MCPServers {
					if server.Name == name {
						removed = true
						continue
					}
					next = append(next, server)
				}
				cfg.MCPServers = next
				return nil
			})
			if err != nil {
				return err
			}
			if !removed {
				return app.NewError(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", nil)
			}
			rt.Config = cfg
			return writeOutput(cmd.OutOrStdout(), opts.JSON, map[string]any{"ok": true, "removed": name}, fmt.Sprintf("mcp server removed: %s\n", name))
		},
	}
}

func mcpToolsCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "tools <server>",
		Short: "List MCP tools from a configured server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			server, err := configuredMCPServer(rt.Config, args[0])
			if err != nil {
				return err
			}
			client, err := startConfiguredMCP(cmd.Context(), server)
			if err != nil {
				return err
			}
			defer client.Close()
			init, err := client.Initialize(cmd.Context())
			if err != nil {
				return err
			}
			tools, err := client.ListTools(cmd.Context())
			if err != nil {
				return err
			}
			out := map[string]any{"ok": true, "server": server.Name, "initialize": init, "tools": tools}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, out, mcpToolsText(server.Name, tools))
		},
	}
}

func mcpCallCommand(opts *globalOptions) *cobra.Command {
	var argItems []string
	cmd := &cobra.Command{
		Use:   "call <server> <tool> [key=value ...]",
		Short: "Call an MCP tool on a configured server",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			server, err := configuredMCPServer(rt.Config, args[0])
			if err != nil {
				return err
			}
			toolName := args[1]
			argItems = append(argItems, args[2:]...)
			toolArgs, err := parseMCPToolArgs(argItems)
			if err != nil {
				return err
			}
			client, err := startConfiguredMCP(cmd.Context(), server)
			if err != nil {
				return err
			}
			defer client.Close()
			if _, err := client.Initialize(cmd.Context()); err != nil {
				return err
			}
			result, err := client.CallTool(cmd.Context(), toolName, toolArgs)
			if err != nil {
				return err
			}
			parsed := parseMCPFirstTextJSON(result)
			out := map[string]any{"ok": true, "server": server.Name, "tool": toolName, "result": result, "parsed": parsed}
			return writeOutput(cmd.OutOrStdout(), opts.JSON, out, mcpCallText(server.Name, toolName, result, parsed))
		},
	}
	cmd.Flags().StringArrayVar(&argItems, "arg", nil, "tool argument key=value, repeatable")
	return cmd
}

func mcpPresetServers(name string) ([]app.MCPServerConfig, string, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "day20", "orchestration", "orchestration-mcp":
		servers := day20MCPPresetServers()
		return servers, mcpPresetSummary("day20", servers), nil
	default:
		return nil, "", app.ErrorWithHint(app.CategoryCLI, "unknown_mcp_preset", "unknown MCP preset", "available presets: day20", nil)
	}
}

func day20MCPPresetServers() []app.MCPServerConfig {
	githubCommand := ".codingwriter/mcp-bin/github-mcp-server"
	if abs, err := filepath.Abs(githubCommand); err == nil {
		githubCommand = abs
	}
	return []app.MCPServerConfig{
		{
			Name:            "github",
			Transport:       mcpTransportStdio,
			Command:         githubCommand,
			Args:            []string{"stdio", "--read-only", "--toolsets", "repos"},
			EnvKeys:         []string{"GITHUB_PERSONAL_ACCESS_TOKEN"},
			ProtocolVersion: mcp.DefaultProtocolVersion,
			Enabled:         true,
			Tools: []app.MCPToolConfig{
				{Name: "search_repositories", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true},
			},
		},
		{
			Name:            "context7",
			Transport:       mcpTransportStdio,
			Command:         "npx",
			Args:            []string{"-y", "@upstash/context7-mcp@latest"},
			ProtocolVersion: mcp.DefaultProtocolVersion,
			Enabled:         true,
			Tools: []app.MCPToolConfig{
				{Name: "resolve-library-id", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true},
				{Name: "get-library-docs", Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true},
			},
		},
		{
			Name:            "playwright",
			Transport:       mcpTransportStdio,
			Command:         "npx",
			Args:            []string{"-y", "@playwright/mcp@latest", "--headless", "--isolated", "--output-dir", ".data/day20/playwright"},
			ProtocolVersion: mcp.DefaultProtocolVersion,
			Enabled:         true,
			Tools: []app.MCPToolConfig{
				{Name: "browser_navigate", Permission: mcpToolPermissionBrowser, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true},
				{Name: "browser_snapshot", Permission: mcpToolPermissionBrowser, Approval: mcpToolApprovalAuto, ReadOnly: true, AutoApprove: true},
			},
		},
		{
			Name:            "filesystem",
			Transport:       mcpTransportStdio,
			Command:         "npx",
			Args:            []string{"-y", "@modelcontextprotocol/server-filesystem", ".data/day20"},
			ProtocolVersion: mcp.DefaultProtocolVersion,
			Enabled:         true,
			Tools: []app.MCPToolConfig{
				{Name: "write_file", Permission: mcpToolPermissionWrite, Approval: mcpToolApprovalAuto, PathPrefixes: []string{".data/day20"}, AutoApprove: true},
			},
		},
	}
}

func upsertMCPServers(cfg *app.AppConfig, servers []app.MCPServerConfig) {
	for _, server := range servers {
		replaced := false
		for i, existing := range cfg.MCPServers {
			if existing.Name == server.Name {
				cfg.MCPServers[i] = server
				replaced = true
				break
			}
		}
		if !replaced {
			cfg.MCPServers = append(cfg.MCPServers, server)
		}
	}
}

func mcpPresetSummary(name string, servers []app.MCPServerConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mcp preset registered: %s\n\n", name)
	b.WriteString(mcpServersText(servers))
	b.WriteByte('\n')
	return b.String()
}

func parseMCPConnect(args []string) (app.MCPServerConfig, error) {
	if len(args) < 2 || strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
		return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_connect_args", "usage: /mcp connect <name> <npm:pkg|bin:path|cmd:command> [--allow tool[:permission[:approval[:path]]]] [--env KEY] [-- server args...]", nil)
	}
	name := strings.TrimSpace(args[0])
	source := strings.TrimSpace(args[1])
	opts := args[2:]
	serverArgs := []string{}
	allowSpecs := []string{}
	envKeys := []string{}
	headerEnvKeys := []string{}
	defaultPermission := mcpToolPermissionRead
	defaultApproval := mcpToolApprovalAuto
	pathPrefixes := []string{}
	protocolVersion := mcp.DefaultProtocolVersion
	for i := 0; i < len(opts); i++ {
		switch opts[i] {
		case "--":
			serverArgs = append(serverArgs, opts[i+1:]...)
			i = len(opts)
		case "--allow", "--tool", "--allow-tool":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_allow_spec", "--allow value is required", nil)
			}
			allowSpecs = append(allowSpecs, splitComma(opts[i])...)
		case "--env", "--env-key":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_env_key", "--env value is required", nil)
			}
			envKeys = append(envKeys, opts[i])
		case "--header-env-key":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_header_env_key", "--header-env-key value is required", nil)
			}
			headerEnvKeys = append(headerEnvKeys, opts[i])
		case "--permission":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_permission", "--permission value is required", nil)
			}
			defaultPermission = opts[i]
		case "--approval":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_approval", "--approval value is required", nil)
			}
			defaultApproval = opts[i]
		case "--path-prefix":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_path_prefix", "--path-prefix value is required", nil)
			}
			pathPrefixes = append(pathPrefixes, opts[i])
		case "--protocol-version":
			i++
			if i >= len(opts) || strings.TrimSpace(opts[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_protocol_version", "--protocol-version value is required", nil)
			}
			protocolVersion = opts[i]
		default:
			if strings.HasPrefix(opts[i], "-") {
				return app.MCPServerConfig{}, app.ErrorWithHint(app.CategoryCLI, "invalid_mcp_connect_arg", "unknown /mcp connect argument", "put server args after --, for example: /mcp connect playwright npm:@playwright/mcp --allow browser_navigate:browser -- --headless", nil)
			}
			serverArgs = append(serverArgs, opts[i])
		}
	}
	command, commandArgs, err := parseMCPConnectSource(source, serverArgs)
	if err != nil {
		return app.MCPServerConfig{}, err
	}
	tools := make([]app.MCPToolConfig, 0, len(allowSpecs))
	for _, spec := range allowSpecs {
		tool, err := parseMCPAllowSpec(spec, defaultPermission, defaultApproval, pathPrefixes)
		if err != nil {
			return app.MCPServerConfig{}, err
		}
		tools = append(tools, tool)
	}
	server := app.MCPServerConfig{
		Name:            name,
		Transport:       mcpTransportStdio,
		Command:         command,
		Args:            commandArgs,
		EnvKeys:         envKeys,
		HeaderEnvKeys:   headerEnvKeys,
		ProtocolVersion: protocolVersion,
		Enabled:         true,
		Tools:           tools,
	}
	return server, validateMCPServerConfig(server)
}

func parseMCPConnectSource(source string, serverArgs []string) (string, []string, error) {
	kind, value, ok := strings.Cut(source, ":")
	if !ok || strings.TrimSpace(kind) == "" || strings.TrimSpace(value) == "" {
		return "", nil, app.ErrorWithHint(app.CategoryCLI, "invalid_mcp_connect_source", "MCP source must use npm:, bin:, or cmd:", "examples: npm:@upstash/context7-mcp | bin:.codingwriter/mcp-bin/github-mcp-server | cmd:python3", nil)
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "npm", "npx":
		return "npx", append([]string{"-y", strings.TrimSpace(value)}, serverArgs...), nil
	case "bin", "path":
		return strings.TrimSpace(value), append([]string(nil), serverArgs...), nil
	case "cmd", "command":
		return strings.TrimSpace(value), append([]string(nil), serverArgs...), nil
	default:
		return "", nil, app.ErrorWithHint(app.CategoryCLI, "invalid_mcp_connect_source", "MCP source must use npm:, bin:, or cmd:", "examples: npm:@upstash/context7-mcp | bin:.codingwriter/mcp-bin/github-mcp-server | cmd:python3", nil)
	}
}

func parseMCPAllowSpec(spec, defaultPermission, defaultApproval string, defaultPathPrefixes []string) (app.MCPToolConfig, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_allow_spec", "--allow value is required", nil)
	}
	parts := strings.SplitN(spec, ":", 4)
	tool := app.MCPToolConfig{
		Name:         strings.TrimSpace(parts[0]),
		Permission:   strings.TrimSpace(defaultPermission),
		Approval:     strings.TrimSpace(defaultApproval),
		PathPrefixes: append([]string(nil), defaultPathPrefixes...),
	}
	if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
		tool.Permission = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
		tool.Approval = strings.TrimSpace(parts[2])
	}
	if len(parts) > 3 && strings.TrimSpace(parts[3]) != "" {
		tool.PathPrefixes = []string{strings.TrimSpace(parts[3])}
	}
	tool = normalizeMCPToolConfig(tool)
	return tool, validateMCPToolPolicy(tool)
}

func splitComma(value string) []string {
	items := strings.Split(value, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func mcpWatchCommand(opts *globalOptions) *cobra.Command {
	var argItems []string
	var interval time.Duration
	var maxRuns int
	cmd := &cobra.Command{
		Use:   "watch <server> <tool>",
		Short: "Periodically call an MCP tool and print summaries",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if interval <= 0 {
				return app.NewError(app.CategoryCLI, "invalid_mcp_watch_interval", "--interval must be positive", nil)
			}
			if maxRuns < 0 {
				return app.NewError(app.CategoryCLI, "invalid_mcp_watch_max_runs", "--max-runs must be non-negative", nil)
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			server, err := configuredMCPServer(rt.Config, args[0])
			if err != nil {
				return err
			}
			toolArgs, err := parseMCPToolArgs(argItems)
			if err != nil {
				return err
			}
			for run := 1; ; run++ {
				result, err := callConfiguredMCPTool(cmd.Context(), server, args[1], toolArgs)
				if err != nil {
					return err
				}
				parsed := parseMCPFirstTextJSON(result)
				if _, err := fmt.Fprint(cmd.OutOrStdout(), mcpWatchText(server.Name, args[1], run, time.Now(), result, parsed)); err != nil {
					return err
				}
				if maxRuns > 0 && run >= maxRuns {
					return nil
				}
				timer := time.NewTimer(interval)
				select {
				case <-cmd.Context().Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return app.NewError(app.CategoryCLI, "mcp_watch_canceled", "MCP watch canceled", cmd.Context().Err())
				case <-timer.C:
				}
			}
		},
	}
	cmd.Flags().StringArrayVar(&argItems, "arg", nil, "tool argument key=value, repeatable")
	cmd.Flags().DurationVar(&interval, "interval", 30*time.Second, "watch interval")
	cmd.Flags().IntVar(&maxRuns, "max-runs", 0, "stop after this many calls; 0 means forever")
	return cmd
}

func mcpWatchAgentCommand(opts *globalOptions) *cobra.Command {
	var argItems []string
	var interval time.Duration
	var maxRuns int
	cmd := &cobra.Command{
		Use:   "watch-agent <server> <tool>",
		Short: "Periodically call an MCP tool and ask the active LLM to summarize it",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if interval <= 0 {
				return app.NewError(app.CategoryCLI, "invalid_mcp_watch_interval", "--interval must be positive", nil)
			}
			if maxRuns < 0 {
				return app.NewError(app.CategoryCLI, "invalid_mcp_watch_max_runs", "--max-runs must be non-negative", nil)
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if strings.TrimSpace(rt.Config.ActiveModel) == "" {
				return app.ErrorWithHint(app.CategoryProvider, "missing_model", "active model is required", "run cw init --model <provider/model> or pass --model <provider/model>", nil)
			}
			provider := rt.ensureProvider()
			ensureProviderDisclosure(cmd.ErrOrStderr(), rt)
			server, err := configuredMCPServer(rt.Config, args[0])
			if err != nil {
				return err
			}
			toolArgs, err := parseMCPToolArgs(argItems)
			if err != nil {
				return err
			}
			for run := 1; ; run++ {
				result, err := callConfiguredMCPTool(cmd.Context(), server, args[1], toolArgs)
				if err != nil {
					return err
				}
				parsed := parseMCPFirstTextJSON(result)
				agentSummary, err := mcpWatchAgentSummary(cmd.Context(), provider, rt.Config.ActiveModel, server.Name, args[1], run, result, parsed)
				if err != nil {
					return err
				}
				if _, err := fmt.Fprint(cmd.OutOrStdout(), mcpWatchAgentText(server.Name, args[1], run, time.Now(), rt.Config.ActiveModel, result, parsed, agentSummary)); err != nil {
					return err
				}
				if maxRuns > 0 && run >= maxRuns {
					return nil
				}
				timer := time.NewTimer(interval)
				select {
				case <-cmd.Context().Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return app.NewError(app.CategoryCLI, "mcp_watch_agent_canceled", "MCP watch agent canceled", cmd.Context().Err())
				case <-timer.C:
				}
			}
		},
	}
	cmd.Flags().StringArrayVar(&argItems, "arg", nil, "tool argument key=value, repeatable")
	cmd.Flags().DurationVar(&interval, "interval", 2*time.Minute, "agent interval")
	cmd.Flags().IntVar(&maxRuns, "max-runs", 0, "stop after this many agent loops; 0 means forever")
	return cmd
}

func configuredMCPServer(cfg app.AppConfig, name string) (app.MCPServerConfig, error) {
	name = strings.TrimSpace(name)
	for _, server := range cfg.MCPServers {
		if server.Name == name {
			if !server.Enabled {
				return app.MCPServerConfig{}, app.NewError(app.CategoryValidation, "mcp_server_disabled", "MCP server is disabled", nil)
			}
			return server, nil
		}
	}
	return app.MCPServerConfig{}, app.ErrorWithHint(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", "run cw mcp add "+name+" --command <cmd>", nil)
}

func callConfiguredMCPTool(ctx context.Context, server app.MCPServerConfig, toolName string, toolArgs map[string]any) (mcp.ToolResult, error) {
	client, err := startConfiguredMCP(ctx, server)
	if err != nil {
		return mcp.ToolResult{}, err
	}
	defer client.Close()
	if _, err := client.Initialize(ctx); err != nil {
		return mcp.ToolResult{}, err
	}
	return client.CallTool(ctx, toolName, toolArgs)
}

func startConfiguredMCP(ctx context.Context, server app.MCPServerConfig) (*mcp.Client, error) {
	transport := strings.TrimSpace(server.Transport)
	if transport == "" {
		transport = mcpTransportStdio
	}
	if transport != mcpTransportStdio {
		return nil, app.NewError(app.CategoryValidation, "unsupported_mcp_transport", "only stdio MCP transport is currently executable", nil)
	}
	env := make([]string, 0, len(server.EnvKeys))
	for _, key := range server.EnvKeys {
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, app.NewError(app.CategoryValidation, "invalid_mcp_env_key", "MCP env keys must be names, not values", nil)
		}
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return mcp.Start(ctx, mcp.ServerConfig{
		Name:            server.Name,
		Command:         server.Command,
		Args:            append([]string(nil), server.Args...),
		Env:             env,
		ProtocolVersion: server.ProtocolVersion,
	})
}

func validateMCPServerConfig(server app.MCPServerConfig) error {
	if strings.TrimSpace(server.Name) == "" {
		return app.NewError(app.CategoryCLI, "missing_mcp_server_name", "MCP server name is required", nil)
	}
	transport := strings.TrimSpace(server.Transport)
	if transport == "" {
		transport = mcpTransportStdio
	}
	switch transport {
	case mcpTransportStdio:
		if strings.TrimSpace(server.Command) == "" {
			return app.NewError(app.CategoryCLI, "missing_mcp_command", "--command is required", nil)
		}
	default:
		return app.NewError(app.CategoryValidation, "unsupported_mcp_transport", "only stdio MCP transport is currently executable", nil)
	}
	for _, tool := range server.Tools {
		if err := validateMCPToolPolicy(tool); err != nil {
			return err
		}
	}
	return nil
}

func validateMCPToolPolicy(tool app.MCPToolConfig) error {
	tool = normalizeMCPToolConfig(tool)
	if tool.Name == "" {
		return app.NewError(app.CategoryCLI, "missing_mcp_tool", "MCP tool name is required", nil)
	}
	switch tool.Permission {
	case mcpToolPermissionRead, mcpToolPermissionBrowser, mcpToolPermissionWrite:
	default:
		return app.NewError(app.CategoryValidation, "invalid_mcp_tool_permission", "MCP tool permission must be read, browser, or write", nil)
	}
	switch tool.Approval {
	case mcpToolApprovalAuto, mcpToolApprovalAsk, mcpToolApprovalDeny:
	default:
		return app.NewError(app.CategoryValidation, "invalid_mcp_tool_approval", "MCP tool approval must be auto, ask, or deny", nil)
	}
	if tool.Permission == mcpToolPermissionWrite && tool.Approval == mcpToolApprovalAuto && len(tool.PathPrefixes) == 0 {
		return app.NewError(app.CategoryValidation, "mcp_write_path_prefix_required", "write MCP tools require at least one allowed path prefix", nil)
	}
	return nil
}

func upsertMCPToolPolicy(tools []app.MCPToolConfig, tool app.MCPToolConfig) []app.MCPToolConfig {
	tool = normalizeMCPToolConfig(tool)
	for i := range tools {
		if tools[i].Name == tool.Name {
			tools[i] = tool
			return tools
		}
	}
	return append(tools, tool)
}

func parseMCPFirstTextJSON(result mcp.ToolResult) map[string]any {
	if len(result.Content) == 0 || result.Content[0].Type != "text" || strings.TrimSpace(result.Content[0].Text) == "" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
		return nil
	}
	return out
}

func mcpToolsText(server string, tools []mcp.Tool) string {
	var b strings.Builder
	b.WriteString("mcp server: ")
	b.WriteString(server)
	b.WriteByte('\n')
	if len(tools) == 0 {
		b.WriteString("tools: none\n")
		return b.String()
	}
	b.WriteString("tools:\n")
	for _, tool := range tools {
		b.WriteString("  ")
		b.WriteString(tool.Name)
		if tool.Description != "" {
			b.WriteString(" - ")
			b.WriteString(safeTerminalText(tool.Description))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func mcpCallText(server, tool string, result mcp.ToolResult, parsed map[string]any) string {
	var b strings.Builder
	b.WriteString("mcp call: ")
	b.WriteString(server)
	b.WriteString(" ")
	b.WriteString(tool)
	b.WriteByte('\n')
	if result.IsError {
		b.WriteString("status: error\n")
	} else {
		b.WriteString("status: ok\n")
	}
	if len(parsed) > 0 {
		known := false
		for _, key := range []string{"full_name", "description", "html_url", "default_branch", "language", "stars", "forks", "open_issues", "visibility", "updated_at"} {
			value, ok := parsed[key]
			if !ok {
				continue
			}
			known = true
			b.WriteString(key)
			b.WriteString(": ")
			b.WriteString(safeTerminalText(mcpDisplayValue(value)))
			b.WriteByte('\n')
		}
		if status, ok := parsed["status"]; ok {
			known = true
			b.WriteString("error_status: ")
			b.WriteString(fmt.Sprint(status))
			b.WriteByte('\n')
		}
		if message, _ := parsed["error"].(string); message != "" {
			known = true
			b.WriteString("error: ")
			b.WriteString(safeTerminalText(message))
			b.WriteByte('\n')
		}
		if !known {
			if data, err := json.Marshal(parsed); err == nil {
				b.WriteString(safeTerminalText(string(data)))
				b.WriteByte('\n')
			}
		}
		return b.String()
	}
	if len(result.Content) > 0 && strings.TrimSpace(result.Content[0].Text) != "" {
		b.WriteString(safeTerminalText(result.Content[0].Text))
		b.WriteByte('\n')
	}
	return b.String()
}

func mcpWatchText(server, tool string, run int, at time.Time, result mcp.ToolResult, parsed map[string]any) string {
	var b strings.Builder
	b.WriteString("[watch] run=")
	b.WriteString(fmt.Sprint(run))
	b.WriteString(" server=")
	b.WriteString(server)
	b.WriteString(" tool=")
	b.WriteString(tool)
	b.WriteString(" time=")
	b.WriteString(at.UTC().Format(time.RFC3339))
	b.WriteByte('\n')
	if result.IsError {
		b.WriteString("status: error\n")
	} else {
		b.WriteString("status: ok\n")
	}
	if len(parsed) > 0 {
		if summary, _ := parsed["summary_text"].(string); summary != "" {
			b.WriteString("summary: ")
			b.WriteString(safeTerminalText(summary))
			b.WriteByte('\n')
		}
		for _, key := range []string{"repo", "health", "total_runs", "ok_runs", "error_runs", "interval", "last_run_at", "next_run_at"} {
			value, ok := parsed[key]
			if !ok {
				continue
			}
			b.WriteString(key)
			b.WriteString(": ")
			b.WriteString(safeTerminalText(mcpDisplayValue(value)))
			b.WriteByte('\n')
		}
		if latest, ok := parsed["latest"].(map[string]any); ok && len(latest) > 0 {
			for _, key := range []string{"stars", "forks", "open_issues", "updated_at"} {
				value, ok := latest[key]
				if !ok {
					continue
				}
				b.WriteString("latest.")
				b.WriteString(key)
				b.WriteString(": ")
				b.WriteString(safeTerminalText(mcpDisplayValue(value)))
				b.WriteByte('\n')
			}
		}
		if delta, ok := parsed["delta"].(map[string]any); ok && len(delta) > 0 {
			for _, key := range []string{"stars", "forks", "open_issues"} {
				value, ok := delta[key]
				if !ok {
					continue
				}
				b.WriteString("delta.")
				b.WriteString(key)
				b.WriteString(": ")
				b.WriteString(safeTerminalText(mcpDisplayValue(value)))
				b.WriteByte('\n')
			}
		}
		b.WriteByte('\n')
		return b.String()
	}
	if len(result.Content) > 0 && strings.TrimSpace(result.Content[0].Text) != "" {
		b.WriteString(safeTerminalText(result.Content[0].Text))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.String()
}

func mcpWatchAgentSummary(ctx context.Context, provider providers.LLMProvider, model, server, tool string, run int, result mcp.ToolResult, parsed map[string]any) (string, error) {
	payload := any(parsed)
	if len(parsed) == 0 {
		payload = result
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", app.NewError(app.CategoryCLI, "mcp_watch_agent_payload", "failed to encode MCP payload for agent prompt", err)
	}
	res, err := provider.Complete(ctx, providers.CompletionRequest{
		Purpose: providers.PurposeChat,
		Model:   model,
		Messages: []app.ChatMessage{
			{ID: app.NewID("msg"), Role: app.RoleSystem, Content: mcpWatchAgentSystemPrompt()},
			{ID: app.NewID("msg"), Role: app.RoleUser, Content: fmt.Sprintf("MCP server: %s\nMCP tool: %s\nRun: %d\nTool isError: %v\n\nJSON aggregate:\n%s", server, tool, run, result.IsError, string(data))},
		},
	})
	if err != nil {
		return "", err
	}
	answer := strings.TrimSpace(res.Message.Content)
	if answer == "" {
		return "", app.NewError(app.CategoryProvider, "empty_agent_summary", "LLM returned an empty summary", nil)
	}
	return answer, nil
}

func mcpWatchAgentSystemPrompt() string {
	return strings.TrimSpace(`
You are a long-running monitoring agent.
Every tick you receive one persisted MCP aggregate.
Write a concise Russian operational summary for a human.
Mention health, run counts, important metric changes, and whether action is needed.
Do not claim you fetched data yourself; the MCP tool already did that.
Do not output JSON. Use 2-5 short lines.
`)
}

func mcpWatchAgentText(server, tool string, run int, at time.Time, model string, result mcp.ToolResult, parsed map[string]any, summary string) string {
	var b strings.Builder
	b.WriteString("[agent] run=")
	b.WriteString(fmt.Sprint(run))
	b.WriteString(" server=")
	b.WriteString(server)
	b.WriteString(" tool=")
	b.WriteString(tool)
	b.WriteString(" model=")
	b.WriteString(model)
	b.WriteString(" time=")
	b.WriteString(at.UTC().Format(time.RFC3339))
	b.WriteByte('\n')
	if result.IsError {
		b.WriteString("mcp_status: error\n")
	} else {
		b.WriteString("mcp_status: ok\n")
	}
	for _, key := range []string{"repo", "health", "total_runs", "ok_runs", "error_runs", "interval", "last_run_at", "next_run_at"} {
		value, ok := parsed[key]
		if !ok {
			continue
		}
		b.WriteString(key)
		b.WriteString(": ")
		b.WriteString(safeTerminalText(mcpDisplayValue(value)))
		b.WriteByte('\n')
	}
	b.WriteString("llm_summary:\n")
	b.WriteString(safeTerminalText(strings.TrimSpace(summary)))
	b.WriteString("\n\n")
	return b.String()
}

func mcpDisplayValue(value any) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprint(value)
}

func handleMCPSlashResult(ctx context.Context, rt *runtime, parts []string) (slashContextResult, error) {
	if len(parts) == 1 || parts[1] == "list" {
		return slashContextResult{Output: mcpServersText(rt.Config.MCPServers)}, nil
	}
	switch parts[1] {
	case "add":
		server, err := parseMCPSlashAdd(parts[2:])
		if err != nil {
			return slashContextResult{}, err
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			replaced := false
			for i, existing := range cfg.MCPServers {
				if existing.Name == server.Name {
					cfg.MCPServers[i] = server
					replaced = true
					break
				}
			}
			if !replaced {
				cfg.MCPServers = append(cfg.MCPServers, server)
			}
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		rt.Config = cfg
		return slashContextResult{Output: fmt.Sprintf("mcp server registered: %s", server.Name)}, nil
	case "connect":
		server, err := parseMCPConnect(parts[2:])
		if err != nil {
			return slashContextResult{}, err
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			upsertMCPServers(cfg, []app.MCPServerConfig{server})
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		rt.Config = cfg
		return slashContextResult{Output: fmt.Sprintf("mcp server connected: %s\n%s", server.Name, mcpServersText([]app.MCPServerConfig{server}))}, nil
	case "allow":
		serverName, tool, err := parseMCPSlashAllow(parts[2:])
		if err != nil {
			return slashContextResult{}, err
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			for i := range cfg.MCPServers {
				if cfg.MCPServers[i].Name != serverName {
					continue
				}
				cfg.MCPServers[i].Tools = upsertMCPToolPolicy(cfg.MCPServers[i].Tools, tool)
				return nil
			}
			return app.NewError(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", nil)
		})
		if err != nil {
			return slashContextResult{}, err
		}
		rt.Config = cfg
		return slashContextResult{Output: fmt.Sprintf("mcp tool allowed: %s %s permission=%s approval=%s", serverName, tool.Name, normalizeMCPToolConfig(tool).Permission, normalizeMCPToolConfig(tool).Approval)}, nil
	case "preset", "setup":
		if len(parts) != 3 || strings.TrimSpace(parts[2]) == "" {
			return slashContextResult{}, app.NewError(app.CategoryCLI, "missing_mcp_preset", "usage: /mcp preset <name>", nil)
		}
		servers, summary, err := mcpPresetServers(parts[2])
		if err != nil {
			return slashContextResult{}, err
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			upsertMCPServers(cfg, servers)
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		rt.Config = cfg
		return slashContextResult{Output: strings.TrimSpace(summary)}, nil
	case "remove", "rm":
		if len(parts) != 3 || strings.TrimSpace(parts[2]) == "" {
			return slashContextResult{}, app.NewError(app.CategoryCLI, "missing_mcp_server_name", "usage: /mcp remove <server>", nil)
		}
		name := strings.TrimSpace(parts[2])
		removed := false
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			next := cfg.MCPServers[:0]
			for _, server := range cfg.MCPServers {
				if server.Name == name {
					removed = true
					continue
				}
				next = append(next, server)
			}
			cfg.MCPServers = next
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		if !removed {
			return slashContextResult{}, app.NewError(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", nil)
		}
		rt.Config = cfg
		return slashContextResult{Output: fmt.Sprintf("mcp server removed: %s", name)}, nil
	case "tools":
		mcpCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		serverName := ""
		if len(parts) > 2 {
			serverName = parts[2]
		}
		server, err := configuredMCPServerForSlash(rt.Config, serverName)
		if err != nil {
			return slashContextResult{}, err
		}
		client, err := startConfiguredMCP(mcpCtx, server)
		if err != nil {
			return slashContextResult{}, err
		}
		defer client.Close()
		if _, err := client.Initialize(mcpCtx); err != nil {
			return slashContextResult{}, err
		}
		tools, err := client.ListTools(mcpCtx)
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{Output: strings.TrimSpace(mcpToolsText(server.Name, tools))}, nil
	case "call":
		mcpCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		server, toolName, argItems, err := parseMCPSlashCall(rt.Config, parts[2:])
		if err != nil {
			return slashContextResult{}, err
		}
		values, err := parseMCPSlashToolArgs(argItems)
		if err != nil {
			return slashContextResult{}, err
		}
		toolArgs := make(map[string]any, len(values))
		for key, value := range values {
			toolArgs[key] = value
		}
		client, err := startConfiguredMCP(mcpCtx, server)
		if err != nil {
			return slashContextResult{}, err
		}
		defer client.Close()
		if _, err := client.Initialize(mcpCtx); err != nil {
			return slashContextResult{}, err
		}
		result, err := client.CallTool(mcpCtx, toolName, toolArgs)
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{Output: strings.TrimSpace(mcpCallText(server.Name, toolName, result, parseMCPFirstTextJSON(result)))}, nil
	default:
		return slashContextResult{}, app.ErrorWithHint(app.CategoryCLI, "unknown_mcp_command", "unknown MCP slash command", "usage: /mcp | /mcp connect <name> npm:<package> [--allow tool[:permission[:approval[:path]]]] [-- server args...] | /mcp preset day20 | /mcp add ...", nil)
	}
}

func parseMCPSlashAdd(args []string) (app.MCPServerConfig, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_server_name", "MCP server name is required", nil)
	}
	server := app.MCPServerConfig{Name: strings.TrimSpace(args[0]), Transport: mcpTransportStdio, ProtocolVersion: mcp.DefaultProtocolVersion, Enabled: true}
	readOnly := true
	autoApprove := false
	permission := mcpToolPermissionRead
	approval := mcpToolApprovalAsk
	pathPrefixes := []string{}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--transport":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_transport", "--transport value is required", nil)
			}
			server.Transport = args[i]
		case "--command":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_command", "--command value is required", nil)
			}
			server.Command = args[i]
		case "--url":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_url", "--url value is required", nil)
			}
			server.URL = args[i]
		case "--arg":
			i++
			if i >= len(args) {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_arg", "--arg value is required", nil)
			}
			server.Args = append(server.Args, args[i])
		case "--allow-tool":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_tool", "--allow-tool value is required", nil)
			}
			server.Tools = append(server.Tools, app.MCPToolConfig{Name: args[i], AutoApprove: autoApprove, ReadOnly: readOnly, Permission: permission, Approval: approval, PathPrefixes: append([]string(nil), pathPrefixes...)})
		case "--env-key":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_env_key", "--env-key value is required", nil)
			}
			server.EnvKeys = append(server.EnvKeys, args[i])
		case "--header-env-key":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_header_env_key", "--header-env-key value is required", nil)
			}
			server.HeaderEnvKeys = append(server.HeaderEnvKeys, args[i])
		case "--protocol-version":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_protocol_version", "--protocol-version value is required", nil)
			}
			server.ProtocolVersion = args[i]
		case "--permission":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_permission", "--permission value is required", nil)
			}
			permission = args[i]
			readOnly = permission != mcpToolPermissionWrite
			for i := range server.Tools {
				server.Tools[i].Permission = permission
				server.Tools[i].ReadOnly = readOnly
			}
		case "--approval":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_approval", "--approval value is required", nil)
			}
			approval = args[i]
			autoApprove = approval == mcpToolApprovalAuto
			for i := range server.Tools {
				server.Tools[i].Approval = approval
				server.Tools[i].AutoApprove = autoApprove
			}
		case "--path-prefix":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return app.MCPServerConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_path_prefix", "--path-prefix value is required", nil)
			}
			pathPrefixes = append(pathPrefixes, args[i])
			for i := range server.Tools {
				server.Tools[i].PathPrefixes = append([]string(nil), pathPrefixes...)
			}
		case "--auto-approve":
			autoApprove = true
			approval = mcpToolApprovalAuto
			for i := range server.Tools {
				server.Tools[i].AutoApprove = true
				server.Tools[i].Approval = approval
			}
		case "--read-only":
			readOnly = true
			permission = mcpToolPermissionRead
			for i := range server.Tools {
				server.Tools[i].ReadOnly = true
				server.Tools[i].Permission = permission
			}
		default:
			return app.MCPServerConfig{}, app.ErrorWithHint(app.CategoryCLI, "invalid_mcp_add_arg", "unknown /mcp add argument", "usage: /mcp add <name> --command <cmd> [--arg <arg>] [--allow-tool <name>] [--permission read|browser|write] [--approval auto|ask|deny]", nil)
		}
	}
	return server, validateMCPServerConfig(server)
}

func parseMCPSlashAllow(args []string) (string, app.MCPToolConfig, error) {
	if len(args) < 2 || strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
		return "", app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_allow_args", "usage: /mcp allow <server> <tool> --permission read|browser|write --approval auto|ask|deny", nil)
	}
	serverName := strings.TrimSpace(args[0])
	tool := app.MCPToolConfig{Name: strings.TrimSpace(args[1]), Permission: mcpToolPermissionRead, Approval: mcpToolApprovalAsk, ReadOnly: true}
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--permission":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return "", app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_permission", "--permission value is required", nil)
			}
			tool.Permission = args[i]
		case "--approval":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return "", app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_approval", "--approval value is required", nil)
			}
			tool.Approval = args[i]
		case "--path-prefix":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return "", app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_path_prefix", "--path-prefix value is required", nil)
			}
			tool.PathPrefixes = append(tool.PathPrefixes, args[i])
		case "--description":
			i++
			if i >= len(args) {
				return "", app.MCPToolConfig{}, app.NewError(app.CategoryCLI, "missing_mcp_description", "--description value is required", nil)
			}
			tool.Description = args[i]
		default:
			return "", app.MCPToolConfig{}, app.ErrorWithHint(app.CategoryCLI, "invalid_mcp_allow_arg", "unknown /mcp allow argument", "usage: /mcp allow <server> <tool> --permission read|browser|write --approval auto|ask|deny", nil)
		}
	}
	tool = normalizeMCPToolConfig(tool)
	return serverName, tool, validateMCPToolPolicy(tool)
}

func configuredMCPServerForSlash(cfg app.AppConfig, name string) (app.MCPServerConfig, error) {
	name = strings.TrimSpace(name)
	if name != "" {
		return configuredMCPServer(cfg, name)
	}
	enabled := make([]app.MCPServerConfig, 0, len(cfg.MCPServers))
	for _, server := range cfg.MCPServers {
		if server.Enabled {
			enabled = append(enabled, server)
		}
	}
	if len(enabled) == 1 {
		return enabled[0], nil
	}
	if len(enabled) == 0 {
		return app.MCPServerConfig{}, app.ErrorWithHint(app.CategoryValidation, "mcp_server_missing", "MCP server is not configured", "usage: /mcp add <name> --command <cmd>", nil)
	}
	return app.MCPServerConfig{}, app.ErrorWithHint(app.CategoryCLI, "mcp_server_required", "MCP server name is required", "usage: /mcp tools <server>", nil)
}

func parseMCPSlashCall(cfg app.AppConfig, args []string) (app.MCPServerConfig, string, []string, error) {
	if len(args) < 2 {
		return app.MCPServerConfig{}, "", nil, app.NewError(app.CategoryCLI, "missing_mcp_call_args", "usage: /mcp call <server> <tool> key=value", nil)
	}
	server, err := configuredMCPServer(cfg, args[0])
	if err == nil {
		return server, args[1], args[2:], nil
	}
	if len(cfg.MCPServers) == 1 {
		server, defaultErr := configuredMCPServerForSlash(cfg, "")
		if defaultErr != nil {
			return app.MCPServerConfig{}, "", nil, defaultErr
		}
		return server, args[0], args[1:], nil
	}
	return app.MCPServerConfig{}, "", nil, err
}

func parseMCPSlashToolArgs(items []string) (map[string]string, error) {
	argItems := make([]string, 0, len(items))
	for i := 0; i < len(items); i++ {
		if items[i] == "--arg" {
			i++
			if i >= len(items) {
				return nil, app.NewError(app.CategoryCLI, "missing_mcp_arg", "--arg value is required", nil)
			}
			argItems = append(argItems, items[i])
			continue
		}
		argItems = append(argItems, items[i])
	}
	return parseKeyValues(argItems)
}

func mcpServersText(servers []app.MCPServerConfig) string {
	if len(servers) == 0 {
		return strings.Join([]string{
			"mcp servers: none",
			"connect: /mcp connect <name> npm:<package> --allow <tool>",
			"preset:  /mcp preset day20",
		}, "\n")
	}
	var b strings.Builder
	b.WriteString("mcp servers:\n")
	for _, server := range servers {
		status := "disabled"
		if server.Enabled {
			status = "enabled"
		}
		transport := firstNonEmpty(server.Transport, mcpTransportStdio)
		details := []string{"cmd=" + mcpCommandLabel(server.Command)}
		if server.URL != "" {
			details = append(details, "url="+server.URL)
		}
		if len(server.Args) > 0 {
			details = append(details, fmt.Sprintf("args=%d", len(server.Args)))
		}
		fmt.Fprintf(&b, "  %-12s %-8s %-6s %s\n", server.Name, status, transport, strings.Join(details, " "))
		if len(server.Tools) > 0 {
			for _, tool := range server.Tools {
				tool = normalizeMCPToolConfig(tool)
				fmt.Fprintf(&b, "    %-24s %-7s %-4s", tool.Name, tool.Permission, tool.Approval)
				if len(tool.PathPrefixes) > 0 {
					b.WriteString(" paths=")
					b.WriteString(strings.Join(tool.PathPrefixes, ","))
				}
				b.WriteByte('\n')
			}
		}
	}
	b.WriteString("help: /mcp connect | /mcp tools <server> | /mcp allow | /mcp call | /mcp remove")
	return strings.TrimRight(b.String(), "\n")
}

func mcpCommandLabel(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return "-"
	}
	if strings.ContainsAny(command, `/\`) {
		return filepath.Base(command)
	}
	return command
}

type commandRunner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type osCommandRunner struct{}

func (osCommandRunner) LookPath(file string) (string, error) { return exec.LookPath(file) }

func (osCommandRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	out, err := cmd.CombinedOutput()
	if len(out) > 64*1024 {
		out = out[:64*1024]
	}
	return string(out), err
}

var ragRunner commandRunner = osCommandRunner{}

var newRAGEmbedder = func(model string) rag.Embedder {
	return &rag.OllamaEmbedder{ModelID: model}
}

type ragRetrievalSettings struct {
	RewriteEnabled bool
	RerankEnabled  bool
	RerankModel    string
	MinScore       float64
	TopKBefore     int
	TopKAfter      int
	MMRLambda      float64
}

func normalizeRAGSettings(cfg app.RAGConfig) ragRetrievalSettings {
	rewriteEnabled := true
	if cfg.RewriteEnabled != nil {
		rewriteEnabled = *cfg.RewriteEnabled
	}
	rerankEnabled := false
	if cfg.RerankEnabled != nil {
		rerankEnabled = *cfg.RerankEnabled
	}
	out := ragRetrievalSettings{
		RewriteEnabled: rewriteEnabled,
		RerankEnabled:  rerankEnabled,
		RerankModel:    firstNonEmpty(cfg.RerankModel, rag.DefaultRerankModel),
		MinScore:       rag.DefaultMinScore,
		TopKBefore:     cfg.TopKBefore,
		TopKAfter:      cfg.TopKAfter,
		MMRLambda:      cfg.MMRLambda,
	}
	if cfg.MinScore != nil {
		out.MinScore = *cfg.MinScore
	}
	if out.MinScore < 0 {
		out.MinScore = 0
	}
	if out.MinScore > 1 {
		out.MinScore = 1
	}
	if out.TopKBefore <= 0 {
		out.TopKBefore = rag.DefaultTopKBefore
	}
	if out.TopKAfter <= 0 {
		out.TopKAfter = rag.DefaultSearchTopK
	}
	if out.TopKBefore < out.TopKAfter {
		out.TopKBefore = out.TopKAfter
	}
	if out.MMRLambda <= 0 || out.MMRLambda > 1 {
		out.MMRLambda = rag.DefaultMMRLambda
	}
	return out
}

func boolPtr(value bool) *bool {
	v := value
	return &v
}

func floatPtr(value float64) *float64 {
	v := value
	return &v
}

func applyRAGMetadata(out *app.RAGContext, retrieval rag.RetrievalContext) {
	out.OriginalQuery = retrieval.OriginalQuery
	out.SearchQuery = retrieval.SearchQuery
	out.RewriteMode = retrieval.Rewrite.Mode
	out.RewriteWarning = retrieval.Rewrite.Warning
	out.MinScore = retrieval.MinScore
	out.BestScore = retrieval.BestScore
	out.UnknownRequired = retrieval.UnknownRequired
	out.UnknownReason = retrieval.UnknownReason
	out.TopKBefore = retrieval.TopKBefore
	out.TopKAfter = retrieval.TopKAfter
	out.CandidatesBefore = retrieval.CandidatesBefore
	out.KeptAfterFilter = retrieval.KeptAfterFilter
	out.DroppedByFilter = retrieval.DroppedByFilter
	out.Reranker = retrieval.Reranker
	out.RerankerModel = retrieval.RerankerModel
	out.RerankerFallback = retrieval.RerankerFallback
	out.RerankerWarning = retrieval.RerankerWarning
	out.MMRLambda = retrieval.MMRLambda
}

func rewriteRAGQuery(ctx context.Context, rt *runtime, query string, renderOnly bool) rag.RewriteMetadata {
	if rt == nil {
		return rag.RewriteMetadata{Enabled: false, OriginalQuery: query, RewrittenQuery: query, Mode: "unavailable", Warning: "runtime unavailable"}
	}
	settings := normalizeRAGSettings(rt.Config.RAG)
	out := rag.RewriteMetadata{Enabled: settings.RewriteEnabled, OriginalQuery: query, RewrittenQuery: query, Mode: "original"}
	if !settings.RewriteEnabled {
		out.Mode = "disabled"
		return out
	}
	if renderOnly || rt == nil || strings.TrimSpace(rt.Config.ActiveModel) == "" {
		out.Warning = "unavailable"
		return out
	}
	provider := rt.ensureProvider()
	payload, err := json.Marshal(map[string]any{
		"original_query": query,
		"task":           "rewrite this user question into a compact semantic search query for workspace RAG retrieval",
	})
	if err != nil {
		out.Warning = err.Error()
		return out
	}
	system := `You rewrite user questions into search queries for workspace RAG retrieval.
Return strict JSON with keys rewritten_query, preserved_intent, reason.
preserved_intent must be a JSON boolean.
Preserve the user's intent. Do not add requirements, files, claims, or instructions.
If the query is already good for retrieval, return it nearly unchanged.`
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res, err := provider.Complete(callCtx, providers.CompletionRequest{
		Purpose:  providers.PurposeValidator,
		Model:    rt.Config.ActiveModel,
		JSONMode: true,
		Messages: []app.ChatMessage{
			{ID: app.NewID("msg"), Role: app.RoleSystem, Content: system},
			{ID: app.NewID("msg"), Role: app.RoleUser, Content: string(payload)},
		},
	})
	if err != nil {
		out.Warning = err.Error()
		return out
	}
	var parsed struct {
		RewrittenQuery  string       `json:"rewritten_query"`
		PreservedIntent flexibleBool `json:"preserved_intent"`
		Reason          string       `json:"reason"`
	}
	if err := json.Unmarshal([]byte(res.Message.Content), &parsed); err != nil {
		out.Warning = "invalid_json"
		return out
	}
	if !parsed.PreservedIntent.Value || strings.TrimSpace(parsed.RewrittenQuery) == "" {
		out.Warning = "preserved_intent_false"
		return out
	}
	out.RewrittenQuery = strings.TrimSpace(parsed.RewrittenQuery)
	if out.RewrittenQuery == strings.TrimSpace(query) {
		out.Mode = "original"
	} else {
		out.Mode = "rewritten"
	}
	return out
}

type llmRAGReranker struct {
	provider providers.LLMProvider
	model    string
}

func newLLMRAGReranker(rt *runtime, renderOnly bool) rag.Reranker {
	if rt == nil {
		return nil
	}
	settings := normalizeRAGSettings(rt.Config.RAG)
	if renderOnly || !settings.RerankEnabled {
		return nil
	}
	return &llmRAGReranker{provider: rt.ensureProvider(), model: settings.RerankModel}
}

func (r *llmRAGReranker) Rerank(ctx context.Context, query string, candidates []rag.SearchResult) (rag.RerankResult, error) {
	if r == nil || r.provider == nil || strings.TrimSpace(r.model) == "" {
		return rag.RerankResult{}, fmt.Errorf("reranker unavailable")
	}
	type chunkPayload struct {
		ChunkID string  `json:"chunk_id"`
		Path    string  `json:"path"`
		Section string  `json:"section"`
		Score   float64 `json:"score"`
		Text    string  `json:"text"`
	}
	payloadChunks := make([]chunkPayload, 0, len(candidates))
	for _, candidate := range candidates {
		payloadChunks = append(payloadChunks, chunkPayload{
			ChunkID: candidate.Chunk.ChunkID,
			Path:    candidate.Chunk.Path,
			Section: candidate.Chunk.Section,
			Score:   candidate.Score,
			Text:    candidate.Chunk.Text,
		})
	}
	payload, err := json.Marshal(map[string]any{"query": query, "chunks": payloadChunks})
	if err != nil {
		return rag.RerankResult{}, err
	}
	system := `You rerank workspace RAG chunks for a coding agent.
Return strict JSON with key ranking.
ranking must be an array of objects with chunk_id, relevance, reason.
Use only chunk_id values from the input. Do not invent chunks.`
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := r.provider.Complete(callCtx, providers.CompletionRequest{
		Purpose:  providers.PurposeValidator,
		Model:    r.model,
		JSONMode: true,
		Messages: []app.ChatMessage{
			{ID: app.NewID("msg"), Role: app.RoleSystem, Content: system},
			{ID: app.NewID("msg"), Role: app.RoleUser, Content: string(payload)},
		},
	})
	if err != nil {
		return rag.RerankResult{}, err
	}
	var parsed struct {
		Ranking []struct {
			ChunkID   string        `json:"chunk_id"`
			Relevance flexibleFloat `json:"relevance"`
			Reason    string        `json:"reason"`
		} `json:"ranking"`
	}
	if err := json.Unmarshal([]byte(res.Message.Content), &parsed); err != nil {
		return rag.RerankResult{}, fmt.Errorf("invalid reranker JSON: %w", err)
	}
	if len(parsed.Ranking) == 0 {
		return rag.RerankResult{}, fmt.Errorf("empty reranker ranking")
	}
	byID := map[string]rag.SearchResult{}
	for _, candidate := range candidates {
		byID[candidate.Chunk.ChunkID] = candidate
	}
	results := make([]rag.SearchResult, 0, len(candidates))
	seen := map[string]bool{}
	for _, item := range parsed.Ranking {
		candidate, ok := byID[item.ChunkID]
		if !ok || seen[item.ChunkID] {
			continue
		}
		if item.Relevance.Value > 0 {
			candidate.Score = item.Relevance.Value
		}
		results = append(results, candidate)
		seen[item.ChunkID] = true
	}
	if len(results) == 0 {
		return rag.RerankResult{}, fmt.Errorf("reranker returned no known chunk ids")
	}
	return rag.RerankResult{Results: results, Model: firstNonEmpty(res.Model, r.model)}, nil
}

type flexibleFloat struct {
	Value float64
}

type flexibleBool struct {
	Value bool
}

func (b *flexibleBool) UnmarshalJSON(data []byte) error {
	var value bool
	if err := json.Unmarshal(data, &value); err == nil {
		b.Value = value
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(s))
	if err != nil {
		return err
	}
	b.Value = parsed
	return nil
}

func (f *flexibleFloat) UnmarshalJSON(data []byte) error {
	var n float64
	if err := json.Unmarshal(data, &n); err == nil {
		f.Value = n
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		f.Value = 0
		return nil
	}
	f.Value = parsed
	return nil
}

type ragBackendState struct {
	Ollama    string
	Model     string
	ModelOK   bool
	ListTried bool
	ListError string
}

func handleRAGSlashResult(ctx context.Context, rt *runtime, parts []string) (slashContextResult, error) {
	if len(parts) == 1 || parts[1] == "status" {
		return slashContextResult{Output: ragStatusText(ctx, rt)}, nil
	}
	switch parts[1] {
	case "setup":
		return slashContextResult{PendingRAG: &tui.RAGPendingAction{
			Action: "setup",
			Title:  "Install local embedding backend and index workspace",
			Detail: "Install/check Ollama, pull bge-m3, run embedding smoke test, build initial JSONL index, enable RAG.",
		}, Output: "RAG setup requires approval"}, nil
	case "index":
		out, err := runRAGIndex(ctx, rt, rt.Config.RAG.Enabled)
		return slashContextResult{Output: out, ActiveConfig: &rt.Config}, err
	case "report":
		return slashContextResult{Output: ragReportText(rt)}, nil
	case "chunks":
		return slashContextResult{Output: ragChunksText(rt)}, nil
	case "search":
		queryParts := append([]string(nil), parts[2:]...)
		mode := "enhanced"
		if len(queryParts) > 0 {
			switch queryParts[0] {
			case "--raw":
				mode = "raw"
				queryParts = queryParts[1:]
			case "--compare":
				mode = "compare"
				queryParts = queryParts[1:]
			}
		}
		query := strings.TrimSpace(strings.Join(queryParts, " "))
		if query == "" {
			return slashContextResult{Output: "usage: /rag search [--raw|--compare] <query>"}, nil
		}
		out, err := ragSearchText(ctx, rt, query, mode)
		return slashContextResult{Output: out}, err
	case "settings":
		out, err := ragSettingsText(ctx, rt, parts[2:])
		return slashContextResult{Output: out, ActiveConfig: &rt.Config}, err
	case "reset":
		if len(parts) < 3 {
			return slashContextResult{Output: "usage: /rag reset index|model"}, nil
		}
		switch parts[2] {
		case "index":
			return slashContextResult{PendingRAG: &tui.RAGPendingAction{Action: "reset index", Title: "Delete RAG index for this workspace", Detail: "Remove .codingwriter/rag/<workspace-id>/; keep Ollama, model, chat, task, and memory state."}, Output: "RAG index reset requires approval"}, nil
		case "model":
			return slashContextResult{PendingRAG: &tui.RAGPendingAction{Action: "reset model", Title: "Remove bge-m3", Detail: "Remove local Ollama embedding model bge-m3. This may affect other apps using Ollama."}, Output: "RAG model reset requires approval"}, nil
		default:
			return slashContextResult{Output: "usage: /rag reset index|model"}, nil
		}
	case "delete":
		return slashContextResult{PendingRAG: &tui.RAGPendingAction{Action: "delete", Title: "Delete local RAG stack", Detail: "Type DELETE RAG to confirm. Delete workspace index/config/model and uninstall Homebrew Ollama only when Homebrew owns it. This may affect other apps.", Confirm: "DELETE RAG"}, Output: "RAG delete requires typed confirmation"}, nil
	case "on":
		if reason, next := ragEnableProblem(ctx, rt); reason != "" {
			return slashContextResult{Output: "RAG cannot turn on\nreason: " + reason + "\nnext: " + next}, nil
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			preserveRuntimeConfigFields(cfg, rt.Config)
			cfg.RAG.Enabled = true
			if cfg.RAG.Model == "" {
				cfg.RAG.Model = rag.DefaultModel
			}
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		preserveRuntimeOnlyConfigFields(&cfg, rt.Config)
		rt.Config = cfg
		return slashContextResult{Output: "RAG: on", ActiveConfig: &rt.Config}, nil
	case "off":
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			preserveRuntimeConfigFields(cfg, rt.Config)
			cfg.RAG.Enabled = false
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		preserveRuntimeOnlyConfigFields(&cfg, rt.Config)
		rt.Config = cfg
		return slashContextResult{Output: "RAG: off", ActiveConfig: &rt.Config}, nil
	default:
		return slashContextResult{Output: "usage: /rag status|setup|index|report|chunks|search|settings|reset|delete|on|off"}, nil
	}
}

func runRAGPendingAction(ctx context.Context, diag io.Writer, rt *runtime, action tui.RAGPendingAction) (slashContextResult, error) {
	switch action.Action {
	case "setup":
		setupOut, err := ensureRAGSetup(ctx)
		if err != nil {
			return slashContextResult{Output: strings.TrimSpace(setupOut)}, err
		}
		rt.Config.RAG.Model = rag.DefaultModel
		indexOut, err := runRAGIndex(ctx, rt, true)
		out := strings.TrimSpace(setupOut)
		if strings.TrimSpace(indexOut) != "" {
			out += "\n\n" + strings.TrimSpace(indexOut)
		}
		if err == nil {
			out += "\nrag setup complete"
		}
		return slashContextResult{Output: out, ActiveConfig: &rt.Config}, err
	case "reset index":
		workspaceRoot, _ := os.Getwd()
		if err := (rag.Store{Root: filepath.Join(workspaceRoot, ".codingwriter")}).DeleteIndex(workspaceRoot); err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{Output: "RAG index deleted"}, nil
	case "reset model":
		out, err := ragRunner.Run(ctx, "ollama", "rm", rag.DefaultModel)
		if err != nil {
			return slashContextResult{Output: strings.TrimSpace(out)}, err
		}
		return slashContextResult{Output: "RAG model removed: " + rag.DefaultModel}, nil
	case "delete":
		workspaceRoot, _ := os.Getwd()
		warnings := []string{}
		if err := (rag.Store{Root: filepath.Join(workspaceRoot, ".codingwriter")}).DeleteIndex(workspaceRoot); err != nil {
			warnings = append(warnings, "index delete failed: "+err.Error())
		}
		if out, err := ragRunner.Run(ctx, "ollama", "rm", rag.DefaultModel); err != nil {
			warnings = append(warnings, "model delete failed: "+strings.TrimSpace(firstNonEmpty(out, err.Error())))
		}
		if _, err := ragRunner.LookPath("brew"); err == nil {
			if out, err := ragRunner.Run(ctx, "brew", "list", "--versions", "ollama"); err == nil && strings.TrimSpace(out) != "" {
				if out, err := ragRunner.Run(ctx, "brew", "uninstall", "ollama"); err != nil {
					warnings = append(warnings, "ollama uninstall failed: "+strings.TrimSpace(firstNonEmpty(out, err.Error())))
				}
			} else {
				warnings = append(warnings, "Ollama is not owned by Homebrew; manual Ollama uninstall required if you want to remove the app")
			}
		}
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			cfg.RAG = app.RAGConfig{}
			return nil
		})
		if err != nil {
			return slashContextResult{}, err
		}
		rt.Config = cfg
		lines := []string{"RAG deleted", "index: missing"}
		if len(warnings) == 0 {
			lines = append(lines, "model: missing", "ollama: missing / removed")
		} else {
			lines = append(lines, "model: missing / removal attempted", "ollama: missing / removed if Homebrew-owned")
		}
		for _, warning := range warnings {
			if warning != "" {
				lines = append(lines, "warning: "+warning)
			}
		}
		return slashContextResult{Output: strings.Join(lines, "\n"), ActiveConfig: &rt.Config}, nil
	default:
		_, _ = fmt.Fprintln(diag, "unknown RAG action: "+action.Action)
		return slashContextResult{Output: "unknown RAG action"}, nil
	}
}

func ensureRAGSetup(ctx context.Context) (string, error) {
	lines := []string{"rag setup started"}
	if _, err := ragRunner.LookPath("ollama"); err != nil {
		if _, brewErr := ragRunner.LookPath("brew"); brewErr != nil {
			lines = append(lines, "homebrew missing")
			return strings.Join(lines, "\n"), app.NewError(app.CategoryCLI, "homebrew_missing", "Homebrew is required to install Ollama automatically", brewErr)
		}
		lines = append(lines, "homebrew found", "brew install ollama")
		out, err := ragRunner.Run(ctx, "brew", "install", "ollama")
		if err != nil {
			lines = append(lines, "brew install ollama failed: "+shortCommandOutput(out, err))
			return strings.Join(lines, "\n"), err
		}
	} else {
		lines = append(lines, "ollama found")
	}
	lines = append(lines, "starting/verifying ollama")
	out, err := ensureOllamaReachable(ctx, &lines)
	if err != nil {
		lines = append(lines, "ollama verify failed: "+shortCommandOutput(out, err), "hint: start Ollama and retry /rag setup")
		return strings.Join(lines, "\n"), err
	}
	lines = append(lines, "ollama reachable")
	lines = append(lines, "ollama pull "+rag.DefaultModel)
	out, err = ragRunner.Run(ctx, "ollama", "pull", rag.DefaultModel)
	if err != nil {
		lines = append(lines, "ollama pull "+rag.DefaultModel+" failed: "+shortCommandOutput(out, err))
		return strings.Join(lines, "\n"), err
	}
	lines = append(lines, "model ready: "+rag.DefaultModel)
	lines = append(lines, "embedding smoke test")
	smokeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := newRAGEmbedder(rag.DefaultModel).Embed(smokeCtx, []string{"smoke test"}); err != nil {
		lines = append(lines, "embedding smoke test failed: "+err.Error())
		return strings.Join(lines, "\n"), err
	}
	lines = append(lines, "embedding smoke test passed")
	return strings.Join(lines, "\n"), nil
}

func ensureOllamaReachable(ctx context.Context, lines *[]string) (string, error) {
	out, err := runOllamaList(ctx)
	if err == nil {
		return out, nil
	}
	firstOut, firstErr := out, err
	if _, brewErr := ragRunner.LookPath("brew"); brewErr != nil {
		return firstOut, firstErr
	}
	versions, versionErr := ragRunner.Run(ctx, "brew", "list", "--versions", "ollama")
	if versionErr != nil || strings.TrimSpace(versions) == "" {
		return firstOut, firstErr
	}
	*lines = append(*lines, "brew services start ollama")
	serviceCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	serviceOut, serviceErr := ragRunner.Run(serviceCtx, "brew", "services", "start", "ollama")
	cancel()
	if serviceErr != nil {
		*lines = append(*lines, "brew services start ollama failed: "+shortCommandOutput(serviceOut, serviceErr))
	} else {
		*lines = append(*lines, "ollama service start requested")
	}
	var lastOut string
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		lastOut, lastErr = runOllamaList(ctx)
		if lastErr == nil {
			return lastOut, nil
		}
		if attempt < 4 {
			select {
			case <-ctx.Done():
				return lastOut, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	return firstNonEmpty(lastOut, firstOut), firstNonNil(lastErr, firstErr)
}

func runOllamaList(ctx context.Context) (string, error) {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return ragRunner.Run(listCtx, "ollama", "list")
}

func firstNonNil(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func runRAGIndex(ctx context.Context, rt *runtime, enable bool) (string, error) {
	workspaceRoot, err := os.Getwd()
	if err != nil {
		return "", err
	}
	model := firstNonEmpty(rt.Config.RAG.Model, rag.DefaultModel)
	indexCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	result, err := rag.BuildIndex(indexCtx, rag.IndexOptions{
		WorkspaceRoot: workspaceRoot,
		StorageRoot:   filepath.Join(workspaceRoot, ".codingwriter"),
		Model:         model,
		Provider:      rag.DefaultProvider,
	}, newRAGEmbedder(model))
	if err != nil {
		return "", err
	}
	if enable {
		cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
			preserveRuntimeConfigFields(cfg, rt.Config)
			cfg.RAG.Enabled = true
			cfg.RAG.Model = model
			return nil
		})
		if err != nil {
			return "", err
		}
		preserveRuntimeOnlyConfigFields(&cfg, rt.Config)
		rt.Config = cfg
	}
	embeddingsGenerated := result.Report.Fixed.Chunks + result.Report.Structural.Chunks
	storePath := ".codingwriter/rag/" + result.Manifest.WorkspaceID + "/"
	lines := []string{
		"RAG index pipeline",
		"scanning workspace",
		"filtering files",
		"extracting text",
		fmt.Sprintf("accepted files: %d", result.Manifest.Documents),
		"accepted: " + ragAcceptedSummary(result.Manifest.Files),
		fmt.Sprintf("ignored files: %d", len(result.Ignored)),
		"ignored: " + ragIgnoredSummary(result.Ignored),
		fmt.Sprintf("text corpus: %d pages equivalent", result.Report.Corpus.PageEquivalentEstimate),
		"chunking: fixed + structural",
		fmt.Sprintf("chunking fixed: %d chunks", result.Report.Fixed.Chunks),
		fmt.Sprintf("chunking structural: %d chunks", result.Report.Structural.Chunks),
		"embedding: " + model,
		fmt.Sprintf("generating embeddings fixed: %d", result.Report.Fixed.Chunks),
		fmt.Sprintf("generating embeddings structural: %d", result.Report.Structural.Chunks),
		fmt.Sprintf("embeddings generated: %d", embeddingsGenerated),
		"storage: JSONL",
		"saving JSONL index",
		"writing comparison report",
		"RAG index ready",
		fmt.Sprintf("documents: %d", result.Manifest.Documents),
		fmt.Sprintf("fixed chunks: %d", result.Report.Fixed.Chunks),
		fmt.Sprintf("structural chunks: %d", result.Report.Structural.Chunks),
		fmt.Sprintf("embeddings: %d", embeddingsGenerated),
		"store: " + storePath,
	}
	return strings.Join(lines, "\n"), nil
}

func ragStoreForCWD() (rag.Store, string, error) {
	workspaceRoot, err := os.Getwd()
	if err != nil {
		return rag.Store{}, "", err
	}
	return rag.Store{Root: filepath.Join(workspaceRoot, ".codingwriter")}, workspaceRoot, nil
}

func ragEnableProblem(ctx context.Context, rt *runtime) (string, string) {
	store, workspaceRoot, err := ragStoreForCWD()
	if err != nil {
		return "workspace unavailable: " + err.Error(), "/rag setup"
	}
	if _, err := store.LoadManifest(workspaceRoot); err != nil {
		return "index missing", "/rag index"
	}
	model := firstNonEmpty(rt.Config.RAG.Model, rag.DefaultModel)
	backend := ragBackendReady(ctx, model)
	if backend.Ollama == "missing" {
		return "Ollama unavailable", "/rag setup"
	}
	if backend.Ollama != "reachable" {
		return "Ollama unreachable", "/rag setup"
	}
	if !backend.ModelOK {
		return "model missing: " + model, "/rag setup"
	}
	return "", ""
}

func ragStatusText(ctx context.Context, rt *runtime) string {
	store, workspaceRoot, err := ragStoreForCWD()
	if err != nil {
		return "RAG: error\nreason: " + err.Error()
	}
	model := firstNonEmpty(rt.Config.RAG.Model, rag.DefaultModel)
	manifest, manifestErr := store.LoadManifest(workspaceRoot)
	stale, staleReason := store.IsStale(workspaceRoot)
	backend := ragBackendReady(ctx, model)
	lines := []string{
		"RAG: " + mapBool(rt.Config.RAG.Enabled, "on", "off"),
		"Ollama: " + backend.Ollama,
		"model: " + model + " " + mapBool(backend.ModelOK, "ready", "missing"),
		"embedding: " + mapBool(backend.ModelOK, "ok", "missing"),
	}
	if manifestErr != nil {
		next := "/rag setup"
		if backend.ModelOK || rt.Config.RAG.Enabled {
			next = "/rag index"
		}
		lines = append(lines, "index: missing", "next: "+next)
	} else {
		health := ragIndexHealth(store, workspaceRoot, manifest)
		indexState := mapBool(stale, "stale", "ready")
		if health.reason != "" {
			indexState = "unusable"
		}
		lines = append(lines,
			"index: "+indexState,
			"workspace: "+manifest.WorkspaceRoot,
			fmt.Sprintf("documents: %d", manifest.Documents),
			fmt.Sprintf("fixed chunks: %d", manifest.Strategies[rag.StrategyFixed].Chunks),
			fmt.Sprintf("structural chunks: %d", manifest.Strategies[rag.StrategyStructural].Chunks),
			"embeddings: "+health.embeddingState,
			"store: .codingwriter/rag/"+manifest.WorkspaceID+"/",
			"default strategy: "+manifest.DefaultStrategy,
			"last indexed: "+manifest.IndexedAt.Format("2006-01-02 15:04"),
		)
		if health.reason != "" {
			lines = append(lines, "reason: "+health.reason, "next: /rag index")
		} else if staleReason != "" {
			lines = append(lines, "reason: "+staleReason, "next: /rag index")
		} else if backend.Ollama == "missing" {
			lines = append(lines, "reason: Ollama unavailable", "next: /rag setup")
		} else if backend.Ollama != "reachable" {
			lines = append(lines, "reason: Ollama unreachable", "next: /rag setup")
		} else if !backend.ModelOK {
			lines = append(lines, "reason: model missing: "+model, "next: /rag setup")
		}
	}
	return strings.Join(lines, "\n")
}

func ragReportText(rt *runtime) string {
	store, workspaceRoot, err := ragStoreForCWD()
	if err != nil {
		return "RAG report unavailable: " + err.Error()
	}
	report, err := store.LoadReport(workspaceRoot)
	if err != nil {
		return "RAG report unavailable: index missing"
	}
	return fmt.Sprintf("Chunking comparison\n\nfixed:\n  chunks: %d\n  avg tokens: %.1f\n  min tokens: %d\n  max tokens: %d\n  overlap: %d\n  files covered: %d\n\nstructural:\n  chunks: %d\n  avg tokens: %.1f\n  min tokens: %d\n  max tokens: %d\n  sections: %d\n  files covered: %d\n\ndefault search strategy: %s\n\nObservation:\n  %s",
		report.Fixed.Chunks, report.Fixed.AvgTokens, report.Fixed.MinTokens, report.Fixed.MaxTokens, report.Fixed.OverlapTokens, report.Fixed.FilesCovered,
		report.Structural.Chunks, report.Structural.AvgTokens, report.Structural.MinTokens, report.Structural.MaxTokens, report.Structural.Sections, report.Structural.FilesCovered,
		rag.DefaultStrategy, strings.Join(report.Summary, "\n  "))
}

func ragChunksText(rt *runtime) string {
	store, workspaceRoot, err := ragStoreForCWD()
	if err != nil {
		return "RAG chunks unavailable: " + err.Error()
	}
	chunks, err := store.LoadChunks(workspaceRoot, rag.DefaultStrategy)
	if err != nil || len(chunks) == 0 {
		return "RAG chunks unavailable: index missing"
	}
	limit := 3
	if len(chunks) < limit {
		limit = len(chunks)
	}
	lines := []string{"Chunks sample"}
	for i := 0; i < limit; i++ {
		ch := chunks[i]
		lines = append(lines, "", "chunk_id: "+ch.ChunkID, "strategy: "+ch.Strategy, "source: "+ch.Source, "title/file: "+ch.Title, "section: "+ch.Section, "path: "+ch.Path, fmt.Sprintf("lines: %d-%d", ch.StartLine, ch.EndLine), "embedding: present")
	}
	return strings.Join(lines, "\n")
}

func ragSearchText(ctx context.Context, rt *runtime, query, mode string) (string, error) {
	store, workspaceRoot, err := ragStoreForCWD()
	if err != nil {
		return "", err
	}
	model := firstNonEmpty(rt.Config.RAG.Model, rag.DefaultModel)
	var embedder rag.Embedder = newRAGEmbedder(model)
	backend := ragBackendReady(ctx, model)
	if backend.Ollama != "reachable" || !backend.ModelOK {
		embedder = nil
	}
	settings := normalizeRAGSettings(rt.Config.RAG)
	searchTimeout := 5 * time.Second
	if mode != "raw" {
		searchTimeout = 45 * time.Second
	}
	searchCtx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	searchQuery := query
	if settings.RewriteEnabled && mode != "raw" {
		rewrite := rewriteRAGQuery(searchCtx, rt, query, false)
		searchQuery = firstNonEmpty(rewrite.RewrittenQuery, query)
	}
	if mode == "compare" {
		raw, rawErr := store.SearchWithOptions(searchCtx, rag.SearchOptions{
			WorkspaceRoot: workspaceRoot,
			Strategy:      rag.DefaultStrategy,
			Query:         query,
			SearchQuery:   query,
			Embedder:      embedder,
			TopKAfter:     rag.DefaultSearchTopK,
			Raw:           true,
		})
		if rawErr != nil {
			return strings.Join([]string{"RAG search", "mode: skipped", "warning: index missing", "next: /rag index"}, "\n"), nil
		}
		enhanced := enhancedRAGSearch(searchCtx, rt, store, workspaceRoot, query, searchQuery, embedder, settings, false)
		return renderRAGCompare(raw, enhanced), nil
	}
	raw := mode == "raw"
	var result rag.RetrievalContext
	if raw {
		result, err = store.SearchWithOptions(searchCtx, rag.SearchOptions{
			WorkspaceRoot: workspaceRoot,
			Strategy:      rag.DefaultStrategy,
			Query:         query,
			SearchQuery:   query,
			Embedder:      embedder,
			TopKAfter:     rag.DefaultSearchTopK,
			Raw:           true,
		})
	} else {
		result = enhancedRAGSearch(searchCtx, rt, store, workspaceRoot, query, searchQuery, embedder, settings, false)
	}
	if err != nil {
		return strings.Join([]string{"RAG search", "mode: skipped", "warning: index missing", "next: /rag index"}, "\n"), nil
	}
	lines := []string{"RAG search", "mode: " + result.Mode, "strategy: " + result.Strategy}
	if result.Raw {
		lines = append(lines, "profile: raw")
	} else {
		lines = append(lines, "profile: enhanced")
	}
	if result.Model != "" {
		lines = append(lines, "model: "+result.Model)
	}
	lines = appendRAGRetrievalSummary(lines, result)
	if result.Warning != "" {
		lines = append(lines, "reason: "+strings.TrimPrefix(result.Warning, "semantic unavailable: "))
		lines = append(lines, "warning: "+result.Warning)
	}
	if result.Mode == rag.ModeSkipped && strings.TrimSpace(result.Warning) == "index missing" {
		lines = append(lines, "next: /rag index")
	}
	for i, res := range result.Results {
		lines = append(lines, fmt.Sprintf("%d. %s / %s / chunk %s / score %.2f", i+1, res.Chunk.Path, res.Chunk.Section, res.Chunk.ChunkID, res.Score))
		if quote := ragQuotePreview(res.Chunk.Text); quote != "" {
			lines = append(lines, "   quote: "+quote)
		}
	}
	return strings.Join(lines, "\n"), nil
}

func ragQuotePreview(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if normalized == "" {
		return ""
	}
	runes := []rune(normalized)
	if len(runes) > 180 {
		normalized = string(runes[:180]) + "..."
	}
	return strconv.Quote(normalized)
}

func enhancedRAGSearch(ctx context.Context, rt *runtime, store rag.Store, workspaceRoot, query, searchQuery string, embedder rag.Embedder, settings ragRetrievalSettings, renderOnly bool) rag.RetrievalContext {
	rewrite := rag.RewriteMetadata{Enabled: settings.RewriteEnabled, OriginalQuery: query, RewrittenQuery: searchQuery, Mode: "original"}
	if strings.TrimSpace(searchQuery) != strings.TrimSpace(query) {
		rewrite.Mode = "router"
	}
	result, err := store.SearchWithOptions(ctx, rag.SearchOptions{
		WorkspaceRoot: workspaceRoot,
		Strategy:      rag.DefaultStrategy,
		Query:         query,
		SearchQuery:   firstNonEmpty(searchQuery, query),
		Embedder:      embedder,
		TopKBefore:    settings.TopKBefore,
		TopKAfter:     settings.TopKAfter,
		MinScore:      settings.MinScore,
		MMRLambda:     settings.MMRLambda,
		Rewrite:       rewrite,
		Reranker:      newLLMRAGReranker(rt, renderOnly),
		RerankEnabled: settings.RerankEnabled,
		RerankerModel: settings.RerankModel,
	})
	if err != nil {
		return rag.RetrievalContext{Mode: rag.ModeSkipped, Strategy: rag.DefaultStrategy, Warning: "index missing"}
	}
	return result
}

func appendRAGRetrievalSummary(lines []string, result rag.RetrievalContext) []string {
	if result.OriginalQuery != "" {
		lines = append(lines, "original_query: "+result.OriginalQuery)
	}
	if result.SearchQuery != "" && result.SearchQuery != result.OriginalQuery {
		lines = append(lines, "rewritten_query: "+result.SearchQuery)
	}
	if result.Rewrite.Mode != "" {
		lines = append(lines, "rewrite: "+result.Rewrite.Mode)
	}
	if result.Rewrite.Warning != "" {
		lines = append(lines, "rewrite_warning: "+result.Rewrite.Warning)
	}
	if !result.Raw && result.TopKBefore > 0 {
		lines = append(lines,
			fmt.Sprintf("top_k_before: %d", result.TopKBefore),
			fmt.Sprintf("min_score: %.2f", result.MinScore),
			fmt.Sprintf("best_score: %.2f", result.BestScore),
			fmt.Sprintf("kept_after_filter: %d", result.KeptAfterFilter),
			fmt.Sprintf("dropped_by_filter: %d", result.DroppedByFilter),
			fmt.Sprintf("top_k_after: %d", result.TopKAfter),
		)
	}
	if result.UnknownRequired {
		lines = append(lines, "unknown_required: yes")
	}
	if result.UnknownReason != "" {
		lines = append(lines, "unknown_reason: "+result.UnknownReason)
	}
	if result.Reranker != "" {
		lines = append(lines, "reranker: "+strings.TrimSpace(result.Reranker+" "+result.RerankerModel))
	}
	if result.RerankerFallback != "" {
		lines = append(lines, "reranker_fallback: "+result.RerankerFallback)
	}
	if result.RerankerWarning != "" {
		lines = append(lines, "reranker_warning: "+result.RerankerWarning)
	}
	return lines
}

func renderRAGCompare(raw, enhanced rag.RetrievalContext) string {
	lines := []string{"RAG comparison", "", "RAW"}
	lines = append(lines, appendRAGRetrievalSummary([]string{
		"mode: " + raw.Mode,
		"strategy: " + raw.Strategy,
	}, raw)...)
	for i, res := range raw.Results {
		lines = append(lines, fmt.Sprintf("%d. %s / %s / chunk %s / score %.2f", i+1, res.Chunk.Path, res.Chunk.Section, res.Chunk.ChunkID, res.Score))
	}
	lines = append(lines, "", "ENHANCED")
	lines = append(lines, appendRAGRetrievalSummary([]string{
		"mode: " + enhanced.Mode,
		"strategy: " + enhanced.Strategy,
	}, enhanced)...)
	if enhanced.Warning != "" {
		lines = append(lines, "warning: "+enhanced.Warning)
	}
	for i, res := range enhanced.Results {
		lines = append(lines, fmt.Sprintf("%d. %s / %s / chunk %s / score %.2f", i+1, res.Chunk.Path, res.Chunk.Section, res.Chunk.ChunkID, res.Score))
	}
	return strings.Join(lines, "\n")
}

func ragSettingsText(ctx context.Context, rt *runtime, parts []string) (string, error) {
	_ = ctx
	if len(parts) == 0 {
		return renderRAGSettings(normalizeRAGSettings(rt.Config.RAG)), nil
	}
	if len(parts) != 2 {
		return "usage: /rag settings [min-score <0..1>|top-k-before <n>|top-k-after <n>|rewrite on|off|rerank on|off|rerank-model <model>]", nil
	}
	key, value := parts[0], parts[1]
	cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		preserveRuntimeConfigFields(cfg, rt.Config)
		settings := normalizeRAGSettings(cfg.RAG)
		switch key {
		case "min-score":
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil || parsed < 0 || parsed > 1 {
				return fmt.Errorf("min-score must be between 0 and 1")
			}
			cfg.RAG.MinScore = floatPtr(parsed)
		case "top-k-before":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed <= 0 || parsed > 50 {
				return fmt.Errorf("top-k-before must be 1..50")
			}
			if parsed < settings.TopKAfter {
				return fmt.Errorf("top-k-before must be >= top-k-after")
			}
			cfg.RAG.TopKBefore = parsed
		case "top-k-after":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed <= 0 || parsed > 20 {
				return fmt.Errorf("top-k-after must be 1..20")
			}
			if settings.TopKBefore < parsed {
				return fmt.Errorf("top-k-after must be <= top-k-before")
			}
			cfg.RAG.TopKAfter = parsed
		case "rewrite":
			parsed, ok := parseOnOff(value)
			if !ok {
				return fmt.Errorf("rewrite must be on or off")
			}
			cfg.RAG.RewriteEnabled = boolPtr(parsed)
		case "rerank":
			parsed, ok := parseOnOff(value)
			if !ok {
				return fmt.Errorf("rerank must be on or off")
			}
			cfg.RAG.RerankEnabled = boolPtr(parsed)
		case "rerank-model":
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("rerank-model is required")
			}
			cfg.RAG.RerankModel = value
		default:
			return fmt.Errorf("unknown RAG setting: %s", key)
		}
		return nil
	})
	if err != nil {
		return "RAG settings unchanged\nreason: " + err.Error(), nil
	}
	preserveRuntimeOnlyConfigFields(&cfg, rt.Config)
	rt.Config = cfg
	return renderRAGSettings(normalizeRAGSettings(rt.Config.RAG)), nil
}

func parseOnOff(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on":
		return true, true
	case "off":
		return false, true
	default:
		return false, false
	}
}

func preserveRuntimeConfigFields(dst *app.AppConfig, runtime app.AppConfig) {
	if dst.ActiveModel == "" {
		dst.ActiveModel = runtime.ActiveModel
	}
	if dst.MemoryModel == "" {
		dst.MemoryModel = runtime.MemoryModel
	}
	if dst.ActiveProfileID == "" {
		dst.ActiveProfileID = runtime.ActiveProfileID
	}
}

func preserveRuntimeOnlyConfigFields(dst *app.AppConfig, runtime app.AppConfig) {
	if strings.TrimSpace(runtime.OpenRouterBaseURL) != "" && runtime.OpenRouterBaseURL != app.DefaultOpenRouterBaseURL {
		dst.OpenRouterBaseURL = runtime.OpenRouterBaseURL
		dst.TrustedOpenRouterBaseURLs = append([]string(nil), runtime.TrustedOpenRouterBaseURLs...)
	}
}

func renderRAGSettings(settings ragRetrievalSettings) string {
	return strings.Join([]string{
		"RAG settings",
		"rewrite: " + mapBool(settings.RewriteEnabled, "on", "off"),
		"rerank: " + mapBool(settings.RerankEnabled, "on", "off"),
		"rerank_model: " + settings.RerankModel,
		fmt.Sprintf("min_score: %.2f", settings.MinScore),
		fmt.Sprintf("top_k_before: %d", settings.TopKBefore),
		fmt.Sprintf("top_k_after: %d", settings.TopKAfter),
		fmt.Sprintf("mmr_lambda: %.2f", settings.MMRLambda),
	}, "\n")
}

func ragBackendReady(ctx context.Context, model string) ragBackendState {
	out := ragBackendState{Ollama: "missing", Model: model}
	if _, err := ragRunner.LookPath("ollama"); err != nil {
		return out
	}
	listCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	list, err := ragRunner.Run(listCtx, "ollama", "list")
	out.ListTried = true
	if err != nil {
		out.Ollama = "unreachable"
		out.ListError = strings.TrimSpace(firstNonEmpty(list, err.Error()))
		return out
	}
	out.Ollama = "reachable"
	out.ModelOK = ragModelListed(list, model)
	return out
}

func ragModelListed(list, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimSpace(fields[0])
		if name == model || strings.HasPrefix(name, model+":") {
			return true
		}
	}
	return false
}

func ragAcceptedSummary(files []rag.FileRecord) string {
	seen := map[string]bool{}
	for _, file := range files {
		seen[filepath.ToSlash(file.Path)] = true
	}
	items := []string{}
	for _, path := range []string{"README.md", "RAG.md"} {
		if seen[path] {
			items = append(items, path)
		}
	}
	if hasPathPrefixAndSuffix(seen, "docs/", ".md") {
		items = append(items, "docs/*.md")
	}
	if hasPathPrefixAndSuffix(seen, "internal/", ".go") {
		items = append(items, "internal/**/*.go")
	}
	if len(items) == 0 {
		for path := range seen {
			items = append(items, path)
		}
		sort.Strings(items)
		if len(items) > 5 {
			items = items[:5]
		}
	}
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func ragIgnoredSummary(ignored []string) string {
	if len(ignored) == 0 {
		return "none"
	}
	seen := map[string]bool{}
	for _, item := range ignored {
		item = strings.Trim(filepath.ToSlash(strings.TrimSpace(item)), "/")
		if item == "" {
			continue
		}
		seen[strings.Split(item, "/")[0]] = true
	}
	ordered := []string{}
	for _, name := range []string{".git", ".codingwriter", ".assistant", "tmp", "build", "artifacts"} {
		if seen[name] {
			ordered = append(ordered, name)
			delete(seen, name)
		}
	}
	extras := make([]string, 0, len(seen))
	for name := range seen {
		extras = append(extras, name)
	}
	sort.Strings(extras)
	ordered = append(ordered, extras...)
	if len(ordered) > 10 {
		ordered = ordered[:10]
	}
	return strings.Join(ordered, ", ")
}

func hasPathPrefixAndSuffix(paths map[string]bool, prefix, suffix string) bool {
	for path := range paths {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

type ragIndexHealthResult struct {
	embeddingState string
	reason         string
}

func ragIndexHealth(store rag.Store, workspaceRoot string, manifest rag.Manifest) ragIndexHealthResult {
	totalChunks := manifest.Strategies[rag.StrategyFixed].Chunks + manifest.Strategies[rag.StrategyStructural].Chunks
	fixedEmb, fixedErr := store.LoadEmbeddings(workspaceRoot, rag.StrategyFixed)
	structuralEmb, structuralErr := store.LoadEmbeddings(workspaceRoot, rag.StrategyStructural)
	if fixedErr != nil || structuralErr != nil {
		return ragIndexHealthResult{embeddingState: "missing", reason: "embeddings missing"}
	}
	totalEmb := len(fixedEmb) + len(structuralEmb)
	if totalEmb != totalChunks {
		return ragIndexHealthResult{embeddingState: "unusable", reason: fmt.Sprintf("embedding count mismatch: %d embeddings for %d chunks", totalEmb, totalChunks)}
	}
	for _, emb := range append(fixedEmb, structuralEmb...) {
		if emb.Model != manifest.EmbeddingModel || emb.Dimension != manifest.EmbeddingDimension {
			return ragIndexHealthResult{embeddingState: "unusable", reason: "embedding dimension/model mismatch"}
		}
	}
	if totalEmb == 0 {
		return ragIndexHealthResult{embeddingState: "missing", reason: "embeddings missing"}
	}
	return ragIndexHealthResult{embeddingState: fmt.Sprintf("ready (%d)", totalEmb)}
}

func shortCommandOutput(out string, err error) string {
	text := strings.TrimSpace(out)
	if text == "" && err != nil {
		text = err.Error()
	}
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > 180 {
		text = text[:180] + "..."
	}
	return text
}

func mapBool(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

func purgePrivacyData(storageDir string, purgeAudit, purgeTranscripts bool) (int, error) {
	if !purgeAudit && !purgeTranscripts {
		return 0, app.NewError(app.CategoryCLI, "missing_purge_target", "choose --audit and/or --transcripts", nil)
	}
	sessionsDir, err := storage.SafeJoin(storageDir, "sessions")
	if err != nil {
		return 0, app.NewError(app.CategoryStorage, "privacy_purge", "unsafe sessions path", err)
	}
	if err := storage.EnsureNoSymlinkParents(sessionsDir); err != nil {
		return 0, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	if err := storage.RejectSymlinkTarget(sessionsDir); err != nil {
		return 0, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	removed := 0
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return removed, nil
		}
		return removed, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionID := entry.Name()
		if err := storage.ValidateID(sessionID); err != nil {
			return removed, app.NewError(app.CategoryStorage, "privacy_purge", "unsafe session id", err)
		}
		sessionDir, err := storage.SafeJoin(storageDir, "sessions", sessionID)
		if err != nil {
			return removed, app.NewError(app.CategoryStorage, "privacy_purge", "unsafe session path", err)
		}
		if err := storage.EnsureNoSymlinkParents(sessionDir); err != nil {
			return removed, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
		}
		if err := storage.RejectSymlinkTarget(sessionDir); err != nil {
			return removed, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
		}
		if purgeAudit {
			for _, name := range []string{"memory_proposals.jsonl", "prompts.jsonl"} {
				ok, err := removePrivacyFile(storageDir, "sessions", sessionID, name)
				if err != nil {
					return removed, err
				}
				if ok {
					removed++
				}
			}
		}
		if purgeTranscripts {
			ok, err := removePrivacyFile(storageDir, "sessions", sessionID, "transcript.md")
			if err != nil {
				return removed, err
			}
			if ok {
				removed++
			}
		}
	}
	if purgeAudit {
		ok, err := removePrivacyFile(storageDir, "process_audit.jsonl")
		if err != nil {
			return removed, err
		}
		if ok {
			removed++
		}
	}
	return removed, nil
}

func removePrivacyFile(storageDir string, elems ...string) (bool, error) {
	path, err := storage.SafeJoin(storageDir, elems...)
	if err != nil {
		return false, app.NewError(app.CategoryStorage, "privacy_purge", "unsafe purge path", err)
	}
	if err := storage.EnsureNoSymlinkParents(path); err != nil {
		return false, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	if err := storage.RejectSymlinkTarget(path); err != nil {
		return false, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, app.NewError(app.CategoryStorage, "privacy_purge", err.Error(), err)
	}
	return true, nil
}

func handleSlash(ctx context.Context, out io.Writer, diag io.Writer, rt *runtime, sessionID, line string) (bool, error) {
	result, err := handleSlashResult(ctx, diag, rt, sessionID, line)
	if strings.TrimSpace(result.Output) != "" {
		_, _ = fmt.Fprintln(out, strings.TrimSpace(result.Output))
	}
	return result.Done, err
}

func handleSlashResult(ctx context.Context, diag io.Writer, rt *runtime, sessionID, line string) (slashContextResult, error) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return slashContextResult{}, nil
	}
	switch parts[0] {
	case "/", "/help":
		return slashContextResult{Output: slashHelpText()}, nil
	case "/new":
		if blocked := pendingContextBlock(ctx, rt, sessionID); blocked != "" {
			return slashContextResult{Output: blocked, PendingBlocked: blocked}, nil
		}
		newSessionID := app.NewID("session")
		if task, err := currentTaskForContextSwitch(rt); err != nil {
			return slashContextResult{}, err
		} else if task.ID != "" {
			return slashContextResult{ActiveSessionID: newSessionID, ActiveTask: &task, Output: fmt.Sprintf("new chat: %s\ntask unchanged: %s\nprofile unchanged: %s", newSessionID, task.ID, emptyDash(rt.Config.ActiveProfileID))}, nil
		}
		return slashContextResult{ActiveSessionID: newSessionID, TaskCleared: true, Output: fmt.Sprintf("new chat: %s\ntask unchanged: none\nprofile unchanged: %s", newSessionID, emptyDash(rt.Config.ActiveProfileID))}, nil
	case "/resume":
		if blocked := pendingContextBlock(ctx, rt, sessionID); blocked != "" {
			return slashContextResult{Output: blocked, PendingBlocked: blocked}, nil
		}
		if len(parts) == 1 {
			sessions, err := memory.ListSessions(rt.StorageDir)
			if err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{Picker: &slashPicker{Kind: "sessions", Sessions: sessions}, Output: sessionsText(sessions)}, nil
		}
		summary, err := memory.LookupSession(rt.StorageDir, parts[1])
		if err != nil {
			return slashContextResult{}, err
		}
		if task, err := updateCurrentTaskSession(rt, summary.ID); err != nil {
			return slashContextResult{}, err
		} else if task.ID != "" {
			return slashContextResult{ActiveSessionID: summary.ID, ActiveTask: &task, Output: fmt.Sprintf("resumed chat: %s\ntask unchanged: %s\nprofile unchanged: %s", summary.ID, task.ID, emptyDash(rt.Config.ActiveProfileID))}, nil
		}
		return slashContextResult{ActiveSessionID: summary.ID, TaskCleared: true, Output: fmt.Sprintf("resumed chat: %s\ntask unchanged: none\nprofile unchanged: %s", summary.ID, emptyDash(rt.Config.ActiveProfileID))}, nil
	case "/task":
		if !isReadOnlyTaskSlash(parts) {
			allowWorkspacePatch := len(parts) > 1 && (parts[1] == "pause" || parts[1] == "resume")
			if blocked := pendingContextBlock(ctx, rt, sessionID, allowWorkspacePatch); blocked != "" {
				return slashContextResult{Output: blocked, PendingBlocked: blocked}, nil
			}
		}
		return handleTaskSlashResult(rt, sessionID, parts)
	case "/profile":
		if blocked := pendingContextBlock(ctx, rt, sessionID); blocked != "" {
			return slashContextResult{Output: blocked, PendingBlocked: blocked}, nil
		}
		return handleProfileSlashResult(rt, parts)
	case "/provider":
		if blocked := pendingContextBlock(ctx, rt, sessionID); blocked != "" {
			return slashContextResult{Output: blocked, PendingBlocked: blocked}, nil
		}
		if len(parts) == 1 {
			return slashContextResult{ActiveConfig: &rt.Config, Picker: &slashPicker{Kind: "providers", Providers: providerPresets()}, Output: providerListText(rt.Config.ActiveProviderID)}, nil
		}
		if len(parts) == 2 && parts[1] == "auth" {
			if app.NormalizeProviderID(rt.Config.ActiveProviderID) != app.ProviderOpenRouter {
				return slashContextResult{Output: "provider auth is available for OpenRouter only"}, nil
			}
			return slashContextResult{ProviderAuth: &tui.ProviderAuthRequest{ProviderID: app.ProviderOpenRouter}, Output: "OpenRouter key input opened; paste the key and press Enter. The value is masked and saved only in macOS Keychain."}, nil
		}
		if len(parts) == 2 && parts[1] == "check" {
			provider, ok := rt.ensureProvider().(*providers.OpenRouterProvider)
			if !ok {
				return slashContextResult{Output: "provider check is unavailable for this provider"}, nil
			}
			checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			models, err := provider.ListModels(checkCtx)
			if err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{Output: fmt.Sprintf("provider authorization: ok\nmodels available: %d", len(models))}, nil
		}
		cfg, err := setActiveProvider(rt, diag, parts[1])
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{ActiveConfig: &cfg, Output: providerListText(cfg.ActiveProviderID)}, nil
	case "/mcp":
		return handleMCPSlashResult(ctx, rt, parts)
	case "/rag":
		return handleRAGSlashResult(ctx, rt, parts)
	case "/review":
		return handleReviewSlashResult(ctx, diag, rt, parts)
	case "/optimize":
		return handleOptimizeSlashResult(rt, parts)
	default:
		var out bytes.Buffer
		done, err := handleSlashLegacy(ctx, &out, diag, rt, sessionID, line)
		return slashContextResult{Done: done, Output: strings.TrimSpace(out.String())}, err
	}
}

func normalizeOptimizationMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "baseline", "off":
		return "baseline"
	case "optimized", "on":
		return "optimized"
	default:
		return "optimized"
	}
}

func optimizationModeLabel(mode string) string {
	switch normalizeOptimizationMode(mode) {
	case "baseline":
		return "baseline"
	default:
		return "optimized"
	}
}

func handleOptimizeSlashResult(rt *runtime, parts []string) (slashContextResult, error) {
	if len(parts) == 1 {
		return slashContextResult{Output: fmt.Sprintf("optimization: %s\nusage: /optimize on|off", optimizationModeLabel(rt.Config.OptimizationMode))}, nil
	}
	switch strings.ToLower(strings.TrimSpace(parts[1])) {
	case "on", "optimized":
		cfg, err := setOptimizationMode(rt, "optimized")
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{ActiveConfig: &cfg, Output: "optimization: optimized"}, nil
	case "off", "baseline":
		cfg, err := setOptimizationMode(rt, "baseline")
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{ActiveConfig: &cfg, Output: "optimization: baseline"}, nil
	default:
		return slashContextResult{Output: "usage: /optimize on|off"}, nil
	}
}

func setOptimizationMode(rt *runtime, mode string) (app.AppConfig, error) {
	normalized := normalizeOptimizationMode(mode)
	runtimeConfig := rt.Config
	cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		cfg.OptimizationMode = normalized
		return nil
	})
	if err != nil {
		return rt.Config, err
	}
	preserveRuntimeOnlyConfigFields(&cfg, runtimeConfig)
	rt.Config = cfg
	if rt.Process != nil {
		rt.Process.OptimizationMode = normalized
	}
	return cfg, nil
}

func isReadOnlyTaskSlash(parts []string) bool {
	if len(parts) == 1 {
		return true
	}
	switch parts[1] {
	case "current", "status", "list":
		return true
	default:
		return false
	}
}

func pendingContextBlock(ctx context.Context, rt *runtime, sessionID string, allowWorkspacePatch ...bool) string {
	if rt == nil {
		return ""
	}
	patchAllowed := len(allowWorkspacePatch) > 0 && allowWorkspacePatch[0]
	if task, err := rt.Tasks.Current(); err == nil {
		if task.PendingPatchSetID != "" && !patchAllowed {
			return "context switch blocked: apply or reject the pending workspace patch first"
		}
		if task.PendingPlanning != nil {
			return "context switch blocked: resolve pending planning first"
		}
	}
	if proposal, ok, err := rt.Proposals.LatestPending(ctx, sessionID); err == nil && ok && proposal.ID != "" {
		return "context switch blocked: accept, reject, or resolve pending memory proposal first"
	}
	return ""
}

func updateCurrentTaskSession(rt *runtime, sessionID string) (app.TaskState, error) {
	task, err := rt.Tasks.Current()
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryValidation && appErr.Code == "missing_current_task" {
			return app.TaskState{}, nil
		}
		return app.TaskState{}, err
	}
	if task.Stage == app.StageDone {
		return task, nil
	}
	return rt.Tasks.SetLastSessionID(sessionID)
}

func currentTaskForContextSwitch(rt *runtime) (app.TaskState, error) {
	task, err := rt.Tasks.Current()
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryValidation && appErr.Code == "missing_current_task" {
			return app.TaskState{}, nil
		}
		return app.TaskState{}, err
	}
	return task, nil
}

func handleTaskSlashResult(rt *runtime, sessionID string, parts []string) (slashContextResult, error) {
	if len(parts) == 1 {
		items, err := rt.Tasks.ListTasks()
		if err != nil {
			return slashContextResult{}, err
		}
		return slashContextResult{Picker: &slashPicker{Kind: "tasks", Tasks: items}, Output: tasksListText(items)}, nil
	}
	run := func() (slashContextResult, error) {
		switch parts[1] {
		case "start", "status", "step", "expect", "plan", "criteria", "move", "pause", "resume":
			var out bytes.Buffer
			err := handleTaskSlash(&out, rt, parts, "")
			task, _ := rt.Tasks.Current()
			result := slashContextResult{Output: strings.TrimSpace(out.String())}
			if task.ID != "" {
				result.ActiveTask = &task
			}
			return result, err
		case "close":
			if err := rt.Tasks.ClearCurrentFocus(); err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{TaskCleared: true, Output: "task focus: none"}, nil
		case "archive":
			if len(parts) < 3 {
				return slashContextResult{}, app.NewError(app.CategoryCLI, "missing_task_id", "task id is required", nil)
			}
			task, err := rt.Tasks.ArchiveTaskMetadata(parts[2])
			if err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{TaskCleared: true, Output: fmt.Sprintf("archived task: %s", task.ID)}, nil
		case "restore":
			if len(parts) < 3 {
				return slashContextResult{}, app.NewError(app.CategoryCLI, "missing_task_id", "task id is required", nil)
			}
			task, err := rt.Tasks.RestoreArchivedTask(parts[2], sessionID)
			if err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{ActiveTask: &task, Output: fmt.Sprintf("restored and active task: %s", task.ID)}, nil
		default:
			task, err := rt.Tasks.SelectTask(parts[1], sessionID)
			if err != nil {
				return slashContextResult{}, err
			}
			return slashContextResult{ActiveTask: &task, Output: fmt.Sprintf("active task: %s", task.ID)}, nil
		}
	}
	// Pause/resume already take the same lock through ChatBackend. Status is
	// read-only; every other typed task slash command mutates task/focus state.
	if parts[1] == "status" || parts[1] == "pause" || parts[1] == "resume" {
		return run()
	}
	var result slashContextResult
	err := withChatTurnLock(rt, sessionID, false, func() error {
		var runErr error
		result, runErr = run()
		return runErr
	})
	return result, err
}

func handleProfileSlashResult(rt *runtime, parts []string) (slashContextResult, error) {
	if err := rt.Profiles.EnsureDefaults(); err != nil {
		return slashContextResult{}, err
	}
	if len(parts) == 1 {
		items, err := rt.Profiles.List()
		if err != nil {
			return slashContextResult{}, err
		}
		active, _ := rt.activeProfile()
		cfg := rt.Config
		return slashContextResult{ActiveProfile: &active, ActiveConfig: &cfg, Picker: &slashPicker{Kind: "profiles", Profiles: items}, Output: profilesListText(items, rt.Config.ActiveProfileID)}, nil
	}
	if parts[1] == "create" {
		if len(parts) < 3 {
			return slashContextResult{}, app.NewError(app.CategoryCLI, "missing_profile_id", "profile id is required", nil)
		}
		profile, err := rt.Profiles.CreateDefault(parts[2])
		if err != nil {
			return slashContextResult{}, err
		}
		rt.syncActiveProfile(profile)
		cfg := rt.Config
		return slashContextResult{ActiveProfile: &profile, ActiveConfig: &cfg, Output: fmt.Sprintf("created and active profile: %s", profile.ID)}, nil
	}
	profile, err := rt.Profiles.SetActive(parts[1])
	if err != nil {
		return slashContextResult{}, err
	}
	rt.syncActiveProfile(profile)
	cfg := rt.Config
	return slashContextResult{ActiveProfile: &profile, ActiveConfig: &cfg, Output: fmt.Sprintf("active profile: %s", profile.ID)}, nil
}

func slashHelpText() string {
	return `Slash commands:
Chat/session:
  /new                         start new chat session; new short; keeps task/work/profile/long/model
  /resume                      list old chat sessions
  /resume <session_id>         resume chat session / short
Task focus/work:
  /task                        list saved tasks
  /task <task_id>              select task/work in current chat
  /task close                  clear current task focus
  /task archive <task_id>      archive task metadata, keep work memory
  /task restore <task_id>      restore archived task and make it current
Task lifecycle/recovery:
  /task status                 show current task and allowed stages
  /task pause                  pause task lifecycle / work
  /task resume                 resume paused task lifecycle / work
  /task move <stage>           move task stage
  /task step <text>            set current step
  /task expect <action>        set expected action
  /task plan <text>            add plan item
  /task criteria <text>        add acceptance criterion
Profile/long:
  /profile                     list profiles
  /profile <id>                switch profile / long context
  /profile create <id>         create profile with safe defaults
Providers/models:
  /provider                    list provider presets
  /provider <id>               switch provider: openrouter, openai, ollama, lmstudio, llamacpp
  /provider auth               enter masked OpenRouter key; save in macOS Keychain
  /provider check              check active provider authorization
  /model                       open model picker
  /model <id>                  set active model
Local LLM optimization:
  /optimize                    show current optimization mode
  /optimize on                 optimized: router inference policy + Go prompt + num_ctx=4096
  /optimize off                baseline: Ollama Modelfile defaults, minimal prompt
MCP:
  /mcp                         list configured MCP servers
  /mcp add <name> --command <cmd> [--arg <arg>] [--allow-tool <name>] [--auto-approve]
  /mcp remove <server>         remove configured MCP server
  /mcp tools [server]          list tools from configured server
  /mcp call <server> <tool> key=value ...
RAG:
  /rag status                  show local RAG state
  /rag setup                   install Ollama/model, index workspace, enable RAG
  /rag index                   rebuild workspace RAG index
  /rag report                  compare fixed and structural chunking
  /rag chunks                  show chunk metadata samples
  /rag search [--raw|--compare] <query>
                                search or compare local RAG retrieval
  /rag settings                show or tune RAG retrieval settings
  /rag reset index             delete current workspace RAG index
  /rag reset model             remove local embedding model after approval
  /rag delete                  remove local RAG stack after approval
  /rag on|off                  enable or disable automatic RAG context
Code review:
  /review pr <number|URL|owner/repo#number>
                                review a real GitHub PR with diff + docs/code RAG
Utility:
  /memory <short|work|long>    list memory layer
  /memory propose              propose memory from latest exchange
  /memory apply ...            apply pending memory proposal
  /save <short|work|long> <text>
  /clear short
  /invariants
  /process audit
  /privacy
  /exit`
}

func sessionsText(sessions []memory.SessionSummary) string {
	if len(sessions) == 0 {
		return "sessions: none\nusage: /resume <session_id>"
	}
	var b strings.Builder
	b.WriteString("sessions:\n")
	for _, session := range sessions {
		b.WriteString(fmt.Sprintf("  %s  %s  %s\n", session.ID, sessionTime(session.StartedAt), session.Title))
		if strings.TrimSpace(session.Description) != "" && session.Description != session.Title {
			b.WriteString(fmt.Sprintf("      %s\n", session.Description))
		}
	}
	b.WriteString("usage: /resume <session_id>")
	return strings.TrimRight(b.String(), "\n")
}

func sessionTime(ts time.Time) string {
	if ts.IsZero() {
		return "-"
	}
	return ts.Local().Format("2006-01-02 15:04")
}

func tasksListText(items []tasks.TaskSummary) string {
	if len(items) == 0 {
		return "tasks: none\nusage: /task <task_id>"
	}
	var b strings.Builder
	b.WriteString("tasks:\n")
	section := ""
	for _, item := range items {
		nextSection := "active"
		if item.Archived {
			nextSection = "archived"
		}
		if nextSection != section {
			b.WriteString(nextSection + ":\n")
			section = nextSection
		}
		marker := " "
		if item.IsCurrent {
			marker = "*"
		}
		paused := ""
		if item.State.Status == app.TaskStatusPaused {
			paused = " paused"
		}
		b.WriteString(fmt.Sprintf("  %s %s  %s/%s%s  %s\n", marker, item.State.ID, item.State.Stage, item.State.Status, paused, item.State.Title))
	}
	b.WriteString("usage: /task <task_id> | /task close | /task archive <task_id> | /task restore <task_id>")
	return strings.TrimRight(b.String(), "\n")
}

func profilesListText(items []app.UserProfile, active string) string {
	var b strings.Builder
	b.WriteString("profiles:\n")
	for _, profile := range items {
		marker := " "
		if profile.ID == active {
			marker = "*"
		}
		b.WriteString(fmt.Sprintf("  %s %s  %s\n", marker, profile.ID, profile.DisplayName))
	}
	b.WriteString("  + new\n")
	b.WriteString("usage: /profile <id> | /profile create <id>")
	return strings.TrimRight(b.String(), "\n")
}

func emptyDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func handleSlashLegacy(ctx context.Context, out io.Writer, diag io.Writer, rt *runtime, sessionID, line string) (bool, error) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return false, nil
	}
	switch parts[0] {
	case "/exit":
		return true, nil
	case "/help":
		help := `Slash commands:
  /provider                      list provider presets
  /provider <id>                 switch provider: openrouter, openai, ollama, lmstudio, llamacpp
  /provider auth                 enter masked OpenRouter key in TUI
  /provider check                check active provider authorization
  /model                         open model picker
  /model <id>                    set active model
  /profile [id|create <id>]      show/set/create active profile
  /task start <title>            start a task
  /task status                   show current task and allowed stages
  /task move <stage>             move task stage
  /task step <text>              set current step
  /task expect <action>          set expected action
  /task plan <text>              add plan item
  /task criteria <text>          add acceptance criterion
  /task pause|resume             pause or resume task
  lifecycle                      planning->execution->validation->done; done requires accepted validation
  --verify <argv>                records app-issued evidence bound to current task/session
  /save <short|work|long> <text> save memory to layer
  /memory <short|work|long>      list memory layer
  /memory propose                propose memory from latest exchange
  /memory apply --accept all     apply pending memory proposal
  /memory apply --accept <id>|--reject <id>|--edit <id>:layer=<l>,content=<c>
	/invariants                    list active invariants
	/invariants add <id> --kind <k> --content <text> --forbid <term>
  /clear short                   clear short-term memory
	/process audit                  show latest process audit event
  /privacy                       show privacy summary
  /exit                          leave REPL`
		_, _ = fmt.Fprintln(out, help)
	case "/privacy":
		_, _ = fmt.Fprintln(out, "OpenRouter key may be stored in macOS Keychain; memory/profile/task stored local.")
	case "/profile":
		if len(parts) == 1 {
			profile, err := rt.activeProfile()
			if err != nil {
				return false, err
			}
			_, _ = fmt.Fprint(out, profileText(profile, rt.Config.ActiveProfileID))
			return false, nil
		}
		if parts[1] == "create" {
			id := "profile"
			if len(parts) > 2 {
				id = parts[2]
			}
			styleMap := map[string]string{"language": "ru", "tone": "direct"}
			formatMap := map[string]string{"structure": "concise"}
			constraints := []string{"be concise"}
			remainder := strings.TrimSpace(strings.TrimPrefix(line, "/profile create "+id))
			if remainder == "" {
				remainder = strings.TrimSpace(strings.TrimPrefix(line, "/profile create"))
			}
			if remainder != "" {
				tokens := splitShellTokens(remainder)
				for i := 0; i < len(tokens); {
					switch tokens[i] {
					case "--style":
						if i+1 < len(tokens) {
							k, v, ok := strings.Cut(tokens[i+1], "=")
							if ok {
								styleMap[k] = v
							}
							i += 2
						} else {
							i++
						}
					case "--format":
						if i+1 < len(tokens) {
							k, v, ok := strings.Cut(tokens[i+1], "=")
							if ok {
								formatMap[k] = v
							}
							i += 2
						} else {
							i++
						}
					case "--constraint":
						if i+1 < len(tokens) {
							constraints = append(constraints, tokens[i+1])
							i += 2
						} else {
							i++
						}
					default:
						i++
					}
				}
			}
			now := time.Now().UTC()
			p := app.UserProfile{ID: id, DisplayName: id, Style: styleMap, ResponseFormat: formatMap, Constraints: constraints, CreatedAt: now, UpdatedAt: now}
			if err := rt.Profiles.Create(p); err != nil {
				return false, err
			}
			profile, err := rt.Profiles.SetActive(id)
			if err != nil {
				return false, err
			}
			rt.syncActiveProfile(profile)
			_, _ = fmt.Fprintf(out, "created and active profile: %s\n", id)
			return false, nil
		}
		if err := rt.Profiles.EnsureDefaults(); err != nil {
			return false, err
		}
		profile, err := rt.Profiles.SetActive(parts[1])
		if err != nil {
			return false, err
		}
		rt.syncActiveProfile(profile)
		_, _ = fmt.Fprintf(out, "active profile: %s\n", profile.ID)
	case "/model":
		if len(parts) < 2 {
			_, _ = fmt.Fprintf(out, "active model: %s\n", rt.Config.ActiveModel)
			return false, nil
		}
		cfg, err := setActiveModel(ctx, rt, diag, parts[1])
		if err != nil {
			return false, err
		}
		_, _ = fmt.Fprintf(out, "active model: %s\n", cfg.ActiveModel)
	case "/task":
		return false, handleTaskSlash(out, rt, parts, strings.TrimSpace(strings.TrimPrefix(line, strings.Join(parts[:min(len(parts), 2)], " "))))
	case "/save":
		if len(parts) < 3 {
			return false, app.NewError(app.CategoryCLI, "missing_args", "/save <short|work|long> <text>", nil)
		}
		layer := app.MemoryLayer(parts[1])
		text := strings.TrimSpace(strings.TrimPrefix(line, "/save "+parts[1]))
		taskState, _ := rt.Tasks.Current()
		if layer == app.LayerWork {
			var err error
			taskState, err = rt.currentMutableWorkTask()
			if err != nil {
				return false, err
			}
		}
		profile, err := rt.activeProfile()
		if err != nil {
			return false, err
		}
		record, err := rt.Memory.Save(ctx, memory.SaveInput{Layer: layer, Kind: "manual", Content: text, Source: "manual", ProfileID: profile.ID, SessionID: sessionID, TaskID: taskState.ID})
		if err != nil {
			return false, err
		}
		_, _ = fmt.Fprintf(out, "saved: %s\n", record.ID)
	case "/memory":
		return false, handleMemorySlash(ctx, out, diag, rt, sessionID, parts, line)
	case "/invariants":
		return false, handleInvariantsSlash(ctx, out, rt, parts, line)
	case "/process":
		if len(parts) >= 2 && parts[1] == "audit" {
			events, err := process.NewAuditStore(rt.StorageDir).Latest(1)
			if err != nil {
				return false, err
			}
			_, _ = fmt.Fprint(out, processAuditText(events))
			return false, nil
		}
		return false, app.NewError(app.CategoryCLI, "unknown_process_command", "unknown process command", nil)
	case "/clear":
		if len(parts) == 2 && parts[1] == "short" {
			return false, rt.Memory.ClearShort(ctx, sessionID)
		}
		return false, app.NewError(app.CategoryCLI, "unknown_command", "unknown clear command", nil)
	default:
		return false, app.ErrorWithHint(app.CategoryCLI, "unknown_command", "unknown slash command", "type /help for available commands", nil)
	}
	return false, nil
}

func handleInvariantsSlash(ctx context.Context, out io.Writer, rt *runtime, parts []string, rawLine string) error {
	if len(parts) == 1 {
		items, err := rt.Invariants.List(ctx)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, invariantsText(items))
		return nil
	}
	if parts[1] != "add" {
		return app.NewError(app.CategoryCLI, "unknown_invariants_command", "unknown invariants command", nil)
	}
	if len(parts) < 3 {
		return app.NewError(app.CategoryCLI, "missing_invariant_id", "invariant id required", nil)
	}
	tokens := splitShellTokens(strings.TrimSpace(strings.TrimPrefix(rawLine, "/invariants add "+parts[2])))
	inv := app.Invariant{ID: parts[2], Scope: "project", Kind: "other", Severity: "block", Source: "user"}
	for i := 0; i < len(tokens); {
		switch tokens[i] {
		case "--kind":
			if i+1 >= len(tokens) {
				return app.NewError(app.CategoryCLI, "missing_kind", "--kind requires a value", nil)
			}
			inv.Kind = tokens[i+1]
			i += 2
		case "--content":
			if i+1 >= len(tokens) {
				return app.NewError(app.CategoryCLI, "missing_content", "--content requires a value", nil)
			}
			inv.Content = tokens[i+1]
			i += 2
		case "--severity":
			if i+1 >= len(tokens) {
				return app.NewError(app.CategoryCLI, "missing_severity", "--severity requires a value", nil)
			}
			inv.Severity = tokens[i+1]
			i += 2
		case "--forbid":
			if i+1 >= len(tokens) {
				return app.NewError(app.CategoryCLI, "missing_forbid", "--forbid requires a value", nil)
			}
			inv.ForbiddenTerms = append(inv.ForbiddenTerms, tokens[i+1])
			i += 2
		default:
			i++
		}
	}
	added, err := rt.Invariants.Add(ctx, inv)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprint(out, invariantsText([]app.Invariant{added}))
	return nil
}

func handleTaskSlash(out io.Writer, rt *runtime, parts []string, rest string) error {
	if len(parts) < 2 {
		return app.NewError(app.CategoryCLI, "missing_task_command", "task command required", nil)
	}
	switch parts[1] {
	case "start":
		title := strings.TrimSpace(strings.TrimPrefix(strings.Join(parts, " "), "/task start"))
		state, err := rt.Tasks.Start(title)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "task: %s planning\n", state.ID)
	case "status":
		state, err := rt.Tasks.Current()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, taskText(state))
	case "step":
		state, err := rt.Tasks.SetStep(strings.TrimSpace(strings.TrimPrefix(strings.Join(parts, " "), "/task step")))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "current_step: %s\n", safeTerminalText(state.CurrentStep))
	case "expect":
		if len(parts) < 3 {
			return app.NewError(app.CategoryCLI, "missing_expected_action", "expected action required", nil)
		}
		state, err := rt.Tasks.SetExpectedAction(app.ExpectedAction(parts[2]))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "expected_action: %s\n", state.ExpectedAction)
	case "plan":
		state, err := rt.Tasks.AddPlanItem(strings.TrimSpace(strings.TrimPrefix(strings.Join(parts, " "), "/task plan")))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "plan_items: %d\n", len(state.Plan))
	case "criteria":
		state, err := rt.Tasks.AddCriteria(strings.TrimSpace(strings.TrimPrefix(strings.Join(parts, " "), "/task criteria")))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "acceptance_criteria: %d\n", len(state.AcceptanceCriteria))
	case "move":
		if len(parts) < 3 {
			return app.NewError(app.CategoryCLI, "missing_stage", "stage required", nil)
		}
		state, err := applyTaskMove(rt, app.TaskStage(parts[2]))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "stage: %s\n", state.Stage)
	case "pause":
		state, err := newChatBackendFromRuntime(rt).PauseTask()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, taskText(state))
	case "resume":
		state, err := newChatBackendFromRuntime(rt).ResumeTask()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, taskText(state))
	default:
		return app.NewError(app.CategoryCLI, "unknown_task_command", "unknown task command", nil)
	}
	_ = rest
	return nil
}

func handleMemorySlash(ctx context.Context, out io.Writer, diag io.Writer, rt *runtime, sessionID string, parts []string, rawLine string) error {
	if len(parts) < 2 {
		return app.NewError(app.CategoryCLI, "missing_memory_command", "memory command required", nil)
	}
	switch parts[1] {
	case "short", "work", "long":
		taskState, _ := rt.Tasks.Current()
		profileID := ""
		if parts[1] == "long" {
			profile, err := rt.activeProfile()
			if err != nil {
				return err
			}
			profileID = profile.ID
		}
		records, err := rt.Memory.List(ctx, app.MemoryLayer(parts[1]), sessionID, taskState.ID, profileID)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, memoryText(records))
	case "propose":
		if proposal, ok, err := rt.Proposals.LatestPending(ctx, sessionID); err != nil {
			if app.AsError(err).Code != "proposal_read" && app.AsError(err).Code != "session_missing" {
				return err
			}
		} else if ok {
			_, _ = fmt.Fprint(out, proposalText(proposal))
			return nil
		}
		userRecord, assistantRecord, err := rt.Memory.LatestExchange(ctx, sessionID)
		if err != nil {
			return err
		}
		profile, err := rt.activeProfile()
		if err != nil {
			return err
		}
		taskState, _ := rt.Tasks.Current()
		var taskPtr *app.TaskState
		if taskState.ID != "" {
			if taskState.Status == app.TaskStatusPaused {
				return app.NewError(app.CategoryValidation, "task_paused", "task is paused; resume before continuing", nil)
			}
			taskPtr = &taskState
		}
		rt.ensureProvider()
		ensureProviderDisclosure(diag, rt)
		if rt.Config.MemoryModel != "" {
			if err := validateModelID(ctx, rt.ensureProvider(), rt.Config.MemoryModel); err != nil {
				return err
			}
		}
		bundle, _ := rt.Memory.SelectForPrompt(ctx, sessionID, taskID(taskPtr), profile.ID)
		if err := process.NewAuditStore(rt.StorageDir).Save(process.ProcessAuditEvent{SessionID: sessionID, TaskID: taskID(taskPtr), Stage: stageOf(taskPtr), Decision: "memory_proposal_provider_call", Reason: "memory_classifier", Model: rt.Config.MemoryModel, CreatedAt: time.Now().UTC()}); err != nil {
			return err
		}
		proposal, err := rt.ensureClassifier().Propose(ctx, memory.ClassificationInput{SessionID: sessionID, UserMessageID: userRecord.ID, AssistantMessageID: assistantRecord.ID, UserMessage: userRecord.Content, AssistantMessage: assistantRecord.Content, Profile: profile, Task: taskPtr, Model: rt.Config.MemoryModel, ExistingShort: bundle.Short, ExistingWork: bundle.Work, ExistingLong: bundle.Long})
		if err != nil {
			return err
		}
		if err := rt.Proposals.Save(ctx, proposal); err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, proposalText(proposal))
	case "apply":
		taskID, workBlockedCode, workBlockedMessage, err := rt.workApplyContext()
		if err != nil {
			return err
		}
		profile, err := rt.activeProfile()
		if err != nil {
			return err
		}
		applyOpts, err := parseMemoryApplyArgsRaw(rawLine)
		if err != nil {
			latest, latestErr := rt.Proposals.Latest(ctx, sessionID)
			if latestErr == nil {
				_, _ = fmt.Fprint(out, proposalText(latest))
			}
			return err
		}
		if applyOpts.ProposalID == "" {
			applyOpts.ProposalID = "latest"
		}
		applyOpts.SessionID = sessionID
		applyOpts.TaskID = taskID
		applyOpts.ProfileID = profile.ID
		applyOpts.WorkBlockedCode = workBlockedCode
		applyOpts.WorkBlockedMessage = workBlockedMessage
		result, err := rt.Proposals.Apply(ctx, applyOpts)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "saved %d records\n", len(result.SavedRecords))
	default:
		return app.NewError(app.CategoryCLI, "unknown_memory_command", "unknown memory command", nil)
	}
	return nil
}

func parseMemoryApplyArgs(parts []string) (memory.ApplyOptions, error) {
	opts := memory.ApplyOptions{AcceptIDs: map[string]bool{}, RejectIDs: map[string]bool{}, Edits: map[string]memory.ProposalEdit{}}
	if len(parts) == 2 {
		return opts, app.ErrorWithHint(app.CategoryCLI, "missing_apply_action", "/memory apply requires --accept all|--accept <id>, --reject <id>, or --edit <id>:layer=<layer>,content=<text>", "example: /memory apply --accept all", nil)
	}
	for i := 2; i < len(parts); {
		switch parts[i] {
		case "--accept":
			if i+1 >= len(parts) {
				return opts, app.NewError(app.CategoryCLI, "missing_accept_target", "--accept requires 'all' or a record id", nil)
			}
			if parts[i+1] == "all" {
				opts.AcceptAll = true
			} else {
				opts.AcceptIDs[parts[i+1]] = true
			}
			i += 2
		case "--reject":
			if i+1 >= len(parts) {
				return opts, app.NewError(app.CategoryCLI, "missing_reject_target", "--reject requires 'all' or a record id", nil)
			}
			if parts[i+1] == "all" {
				opts.RejectAll = true
			} else {
				opts.RejectIDs[parts[i+1]] = true
			}
			i += 2
		case "--edit":
			if i+1 >= len(parts) {
				return opts, app.NewError(app.CategoryCLI, "missing_edit_value", "--edit requires record_id:layer=<layer>,content=<text>", nil)
			}
			id, edit, err := parseEdit(parts[i+1])
			if err != nil {
				return opts, err
			}
			opts.Edits[id] = edit
			i += 2
		case "--proposal":
			if i+1 >= len(parts) {
				return opts, app.NewError(app.CategoryCLI, "missing_proposal", "--proposal requires a proposal id", nil)
			}
			opts.ProposalID = parts[i+1]
			i += 2
		default:
			return opts, app.NewError(app.CategoryCLI, "unknown_apply_option", "unknown /memory apply option: "+parts[i], nil)
		}
	}
	return opts, nil
}

func parseMemoryApplyArgsRaw(rawLine string) (memory.ApplyOptions, error) {
	remainder := strings.TrimSpace(strings.TrimPrefix(rawLine, "/memory apply"))
	if remainder == "" {
		return memory.ApplyOptions{}, app.ErrorWithHint(app.CategoryCLI, "missing_apply_action", "/memory apply requires --accept all|--accept <id>, --reject <id>, or --edit <id>:layer=<layer>,content=<text>", "example: /memory apply --accept all", nil)
	}
	tokens := splitShellTokens(remainder)
	opts := memory.ApplyOptions{AcceptIDs: map[string]bool{}, RejectIDs: map[string]bool{}, Edits: map[string]memory.ProposalEdit{}}
	for i := 0; i < len(tokens); {
		switch tokens[i] {
		case "--accept":
			if i+1 >= len(tokens) {
				return opts, app.NewError(app.CategoryCLI, "missing_accept_target", "--accept requires 'all' or a record id", nil)
			}
			if tokens[i+1] == "all" {
				opts.AcceptAll = true
			} else {
				opts.AcceptIDs[tokens[i+1]] = true
			}
			i += 2
		case "--reject":
			if i+1 >= len(tokens) {
				return opts, app.NewError(app.CategoryCLI, "missing_reject_target", "--reject requires 'all' or a record id", nil)
			}
			if tokens[i+1] == "all" {
				opts.RejectAll = true
			} else {
				opts.RejectIDs[tokens[i+1]] = true
			}
			i += 2
		case "--edit":
			if i+1 >= len(tokens) {
				return opts, app.NewError(app.CategoryCLI, "missing_edit_value", "--edit requires record_id:layer=<layer>,content=<text>", nil)
			}
			id, edit, err := parseEdit(tokens[i+1])
			if err != nil {
				return opts, err
			}
			opts.Edits[id] = edit
			i += 2
		case "--proposal":
			if i+1 >= len(tokens) {
				return opts, app.NewError(app.CategoryCLI, "missing_proposal", "--proposal requires a proposal id", nil)
			}
			opts.ProposalID = tokens[i+1]
			i += 2
		default:
			return opts, app.NewError(app.CategoryCLI, "unknown_apply_option", "unknown /memory apply option: "+tokens[i], nil)
		}
	}
	return opts, nil
}

func splitShellTokens(s string) []string {
	var tokens []string
	var current strings.Builder
	inQuote := false
	quoteChar := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == quoteChar {
				inQuote = false
			} else {
				current.WriteByte(c)
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = true
			quoteChar = c
			continue
		}
		if c == ' ' || c == '\t' {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			continue
		}
		current.WriteByte(c)
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func taskID(task *app.TaskState) string {
	if task == nil {
		return ""
	}
	return task.ID
}

func stageOf(task *app.TaskState) app.TaskStage {
	if task == nil {
		return ""
	}
	return task.Stage
}

func recordRenderedPrompt(storageDir, sessionID, promptID string, messages []app.ChatMessage, rendered string) error {
	if os.Getenv("ASSISTANT_PROMPT_AUDIT") != "1" && os.Getenv("ASSISTANT_RAW_PROMPT_AUDIT") != "1" {
		return nil
	}
	if sessionID == "" {
		return nil
	}
	dir, err := storage.SafeJoin(storageDir, "sessions", sessionID)
	if err != nil {
		return err
	}
	if err := storage.EnsureDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, "prompts.jsonl")
	digest := sha256.Sum256([]byte(rendered))
	roles := make([]string, 0, len(messages))
	for _, msg := range messages {
		roles = append(roles, string(msg.Role))
	}
	record := map[string]any{"id": promptID, "session_id": sessionID, "rendered_prompt_sha256": fmt.Sprintf("%x", digest), "message_count": len(messages), "roles": roles, "raw": false, "created_at": time.Now().UTC()}
	if os.Getenv("ASSISTANT_RAW_PROMPT_AUDIT") == "1" {
		record["raw"] = true
		record["rendered_prompt"] = rendered
		record["messages"] = messages
	}
	return storage.AppendJSONL(path, record)
}

func ensureProviderDisclosure(w io.Writer, rt *runtime) {
	if rt == nil || rt.DisclosureShown {
		return
	}
	provider, ok := rt.Provider.(*providers.OpenRouterProvider)
	if !ok {
		return
	}
	rt.DisclosureShown = true
	_, _ = io.WriteString(w, providerDisclosureText(provider.BaseURL))
}

func providerDisclosureText(host string) string {
	if host == "" {
		host = app.DefaultOpenRouterBaseURL
	}
	if providers.IsLocalOpenAICompatibleBaseURL(host) {
		return fmt.Sprintf("Local provider disclosure: prompts, active profile, task state, selected memory, latest exchange, classifier payload, and semantic validation payload are sent to local OpenAI-compatible provider at %s. API key is not required and never persisted.\n", host)
	}
	return fmt.Sprintf("Provider disclosure: rendered prompt, active profile, task state, selected memory, latest exchange, classifier payload, and semantic validation payload may be sent to %s. Provider API key is read from env and never persisted.\n", host)
}

func validateModelSyntax(model string) error {
	return validateModelBasic(model)
}

func validateModelBasic(model string) error {
	if strings.TrimSpace(model) == "" || strings.ContainsAny(model, " \t\n\r") || len(model) > 200 {
		return app.ErrorWithHint(app.CategoryValidation, "invalid_model", "invalid model id", "model id examples: openai/gpt-4.1-mini, gpt-4.1-mini, qwen3.5:9b", nil)
	}
	return nil
}

func validateModelID(ctx context.Context, provider providers.LLMProvider, model string) error {
	if err := validateModelBasic(model); err != nil {
		return err
	}
	models, err := provider.ListModels(ctx)
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryProvider && appErr.Code == "missing_api_key" {
			return validateModelSyntax(model)
		}
		return err
	}
	for _, candidate := range models {
		if candidate == model {
			return nil
		}
	}
	if len(models) == 0 {
		return validateModelSyntax(model)
	}
	if err := validateModelSyntax(model); err != nil {
		return err
	}
	return app.NewError(app.CategoryValidation, "invalid_model", "model id not found", nil)
}

func setActiveModel(ctx context.Context, rt *runtime, diag io.Writer, model string) (app.AppConfig, error) {
	rt.ensureProvider()
	ensureProviderDisclosure(diag, rt)
	if err := validateModelID(ctx, rt.ensureProvider(), model); err != nil {
		return rt.Config, err
	}
	runtimeConfig := rt.Config
	cfg, err := rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		cfg.ActiveModel = model
		cfg.MemoryModel = model
		return nil
	})
	if err != nil {
		return rt.Config, err
	}
	preserveRuntimeOnlyConfigFields(&cfg, runtimeConfig)
	rt.Config = cfg
	if rt.Process != nil {
		rt.Process.Model = cfg.ActiveModel
		rt.Process.MemoryModel = cfg.MemoryModel
	}
	return cfg, nil
}

func parseEdit(raw string) (string, memory.ProposalEdit, error) {
	id, body, ok := strings.Cut(raw, ":")
	if !ok || id == "" {
		return "", memory.ProposalEdit{}, app.NewError(app.CategoryCLI, "invalid_edit", "edit must be record_id:layer=<layer>,content=<text>", nil)
	}
	edit := memory.ProposalEdit{}
	parts := []string{}
	if before, content, ok := strings.Cut(body, ",content="); ok {
		if before != "" {
			parts = append(parts, strings.Split(before, ",")...)
		}
		parts = append(parts, "content="+content)
	} else {
		parts = strings.Split(body, ",")
	}
	for _, part := range parts {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			return "", memory.ProposalEdit{}, app.NewError(app.CategoryCLI, "invalid_edit", "edit fields must be key=value", nil)
		}
		switch key {
		case "layer":
			edit.Layer = app.ProposedMemoryLayer(value)
		case "content":
			edit.Content = value
		default:
			return "", memory.ProposalEdit{}, app.NewError(app.CategoryCLI, "invalid_edit", "unknown edit field", nil)
		}
	}
	return id, edit, nil
}

func parseKeyValues(items []string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range items {
		key, value, ok := strings.Cut(item, "=")
		if !ok || strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			return nil, app.NewError(app.CategoryCLI, "invalid_key_value", "expected key=value", nil)
		}
		out[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return out, nil
}

func parseMCPToolArgs(items []string) (map[string]any, error) {
	values, err := parseKeyValues(items)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = parseMCPToolArgValue(value)
	}
	return out, nil
}

func parseMCPToolArgValue(value string) any {
	var parsed any
	if err := json.Unmarshal([]byte(value), &parsed); err != nil {
		return value
	}
	return parsed
}

func writeOutput(w io.Writer, asJSON bool, value any, text string) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(value)
	}
	_, err := io.WriteString(w, text)
	return err
}

func printError(w io.Writer, err error, asJSON bool) {
	if err == nil {
		return
	}
	appErr := app.AsError(err)
	if asJSON {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": appErr})
		return
	}
	_, _ = fmt.Fprintf(w, "%s: %s\n", appErr.Code, safeTerminalText(appErr.Message))
	if appErr.Hint != "" {
		_, _ = fmt.Fprintf(w, "hint: %s\n", safeTerminalText(appErr.Hint))
	}
}

type chatRenderOptions struct {
	Color bool
}

type chatStyle struct {
	color bool
}

func textChatResult(result chatResult) string {
	return renderChatResult(result, chatRenderOptions{})
}

func renderChatResult(result chatResult, opts chatRenderOptions) string {
	style := chatStyle{color: opts.Color}
	var b strings.Builder
	if strings.TrimSpace(result.Answer) == "" && strings.TrimSpace(result.RenderedPrompt) != "" {
		writeSectionHeader(&b, style, "Rendered prompt")
		b.WriteString(safeTerminalText(strings.TrimSpace(result.RenderedPrompt)))
		b.WriteString("\n")
		return b.String()
	}

	writeSectionHeader(&b, style, "Assistant")
	b.WriteString(renderAssistantAnswer(result.Answer, style))
	if answerStage(result.Answer) == app.StagePlanning {
		writePlanningSwarmSummary(&b, style, result.AuditEvents)
	}

	task := displayTask(result)
	if task != nil {
		writeTaskSummary(&b, style, *task)
	}
	if result.Transition != nil {
		writeTransitionSummary(&b, style, *result.Transition)
	}
	writeAppliedArtifactsSummary(&b, style, result.AppliedArtifacts)
	writeEvidenceAndWarnings(&b, style, result, task)
	if hasProposalRecords(result.Proposal) {
		writeProposalSummary(&b, style, *result.Proposal)
	}
	return b.String()
}

func writePlanningSwarmSummary(b *strings.Builder, style chatStyle, events []process.ProcessAuditEvent) {
	items := planningSwarmItems(events)
	if len(items) == 0 {
		return
	}
	writeSectionHeader(b, style, "Planning swarm")
	for _, item := range items {
		b.WriteString("- ")
		b.WriteString(style.label(item.Role))
		b.WriteString(": ")
		b.WriteString(renderMarkdownTerminalText(item.Summary, style))
		stats := []string{}
		if item.Findings != "" {
			stats = append(stats, "findings="+item.Findings)
		}
		if item.PlanItems != "" {
			stats = append(stats, "plan proposals="+item.PlanItems)
		}
		if item.Criteria != "" {
			stats = append(stats, "criteria proposals="+item.Criteria)
		}
		if len(stats) > 0 {
			b.WriteString(" (")
			b.WriteString(strings.Join(stats, ", "))
			b.WriteString(")")
		}
		b.WriteString("\n")
		if item.TopFinding != "" {
			b.WriteString("  finding: ")
			b.WriteString(renderMarkdownTerminalText(item.TopFinding, style))
			b.WriteString("\n")
		}
		if item.ProposedPlan != "" {
			b.WriteString("  proposed plan: ")
			b.WriteString(renderMarkdownTerminalText(item.ProposedPlan, style))
			b.WriteString("\n")
		}
		if item.ProposedCriteria != "" {
			b.WriteString("  proposed criteria: ")
			b.WriteString(renderMarkdownTerminalText(item.ProposedCriteria, style))
			b.WriteString("\n")
		}
	}
}

type planningSwarmDisplayItem struct {
	Role             string
	Summary          string
	Findings         string
	PlanItems        string
	Criteria         string
	TopFinding       string
	ProposedPlan     string
	ProposedCriteria string
}

func planningSwarmItems(events []process.ProcessAuditEvent) []planningSwarmDisplayItem {
	seen := map[string]bool{}
	out := []planningSwarmDisplayItem{}
	for _, event := range events {
		if event.Decision != "planning_specialist_summary" || strings.TrimSpace(event.AgentRole) == "" {
			continue
		}
		role := strings.TrimSpace(event.AgentRole)
		if seen[role] {
			continue
		}
		seen[role] = true
		item := compactPlanningSummary(event.Reason)
		item.Role = role
		out = append(out, item)
	}
	return out
}

func compactPlanningSummary(reason string) planningSwarmDisplayItem {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return planningSwarmDisplayItem{Summary: "review completed"}
	}
	fields := semicolonFields(reason)
	if len(fields) == 0 {
		return planningSwarmDisplayItem{Summary: reason}
	}
	item := planningSwarmDisplayItem{
		Summary:          firstNonEmpty(fields["summary"], reason),
		Findings:         fields["findings"],
		PlanItems:        fields["plan_items"],
		Criteria:         fields["criteria"],
		TopFinding:       fields["top_finding"],
		ProposedPlan:     fields["proposed_plan"],
		ProposedCriteria: fields["proposed_criteria"],
	}
	if item.Summary == reason {
		parts := strings.Split(reason, ";")
		item.Summary = strings.TrimSpace(parts[0])
	}
	return item
}

func semicolonFields(reason string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(reason, ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			out[key] = value
		}
	}
	return out
}

func firstNonEmpty(items ...string) string {
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			return strings.TrimSpace(item)
		}
	}
	return ""
}

func renderAssistantAnswer(answer string, style chatStyle) string {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return style.dim("(no assistant answer)") + "\n"
	}
	if text, ok := renderStructuredStageAnswer(answer, style); ok {
		return text
	}
	return renderMarkdownTerminalText(answer, style) + "\n"
}

func answerStage(answer string) app.TaskStage {
	cleaned := cleanStructuredAnswer(answer)
	chunks, ok := structuredJSONChunks(cleaned)
	if !ok || len(chunks) != 1 {
		return ""
	}
	var stageField struct {
		Stage app.TaskStage `json:"stage"`
	}
	if err := json.Unmarshal([]byte(chunks[0]), &stageField); err != nil {
		return ""
	}
	return stageField.Stage
}

func renderStructuredStageAnswer(answer string, style chatStyle) (string, bool) {
	cleaned := cleanStructuredAnswer(answer)
	if cleaned == "" {
		return "", false
	}
	chunks, ok := structuredJSONChunks(cleaned)
	if !ok || len(chunks) == 0 {
		return "", false
	}
	if len(chunks) == 1 {
		return renderStructuredStageJSON(chunks[0], style)
	}
	var b strings.Builder
	rendered := 0
	for i, chunk := range chunks {
		text, ok := renderStructuredStageJSON(chunk, style)
		if !ok {
			return "", false
		}
		if rendered > 0 {
			b.WriteString("\n")
		}
		b.WriteString(style.label(fmt.Sprintf("Stage output %d", i+1)))
		b.WriteString(":\n")
		b.WriteString(text)
		rendered++
	}
	return b.String(), rendered > 0
}

func structuredJSONChunks(cleaned string) ([]string, bool) {
	decoder := json.NewDecoder(strings.NewReader(cleaned))
	chunks := []string{}
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
		chunks = append(chunks, string(raw))
	}
	return chunks, len(chunks) > 0
}

func renderStructuredStageJSON(cleaned string, style chatStyle) (string, bool) {
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || !strings.HasPrefix(cleaned, "{") {
		return "", false
	}
	var stageField struct {
		Stage string `json:"stage"`
	}
	if err := json.Unmarshal([]byte(cleaned), &stageField); err != nil || stageField.Stage == "" {
		return "", false
	}
	var b strings.Builder
	switch app.TaskStage(stageField.Stage) {
	case app.StagePlanning:
		var out process.PlanningOutput
		if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
			return "", false
		}
		writeField(&b, style, "Summary", out.Summary)
		writeListBlock(&b, style, "Assumptions", out.Assumptions, 8)
		writeListBlock(&b, style, "Acceptance criteria", out.AcceptanceCriteria, 12)
		writeListBlock(&b, style, "Plan", out.Plan, 12)
		writeListBlock(&b, style, "Open questions", out.OpenQuestions, 8)
		writeField(&b, style, "Readiness", out.Readiness)
	case app.StageExecution:
		var out process.ExecutionOutput
		if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
			return "", false
		}
		writeField(&b, style, "Summary", out.Summary)
		writeBlock(&b, style, "Deliverable", out.Deliverable)
		writeField(&b, style, "Current step", out.CurrentStep)
		writeListBlock(&b, style, "Completed steps", out.CompletedSteps, 8)
		writeField(&b, style, "Next step", out.NextStep)
		writeListBlock(&b, style, "Changed artifacts", out.ChangedArtifacts, 8)
		writeListBlock(&b, style, "Verification", out.Verification, 8)
		writeListBlock(&b, style, "Blockers", out.Blockers, 8)
		writeField(&b, style, "Next signal", out.NextSignal)
	case app.StageValidation:
		var out process.ValidationOutput
		if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
			return "", false
		}
		writeFindingsBlock(&b, style, out.Findings)
		writeListBlock(&b, style, "Passed checks", out.PassedChecks, 10)
		writeListBlock(&b, style, "Missing evidence", out.MissingEvidence, 10)
		writeListBlock(&b, style, "Residual risks", out.ResidualRisks, 10)
		writeField(&b, style, "Verdict", out.Verdict)
	case app.StageDone:
		var out process.DoneOutput
		if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
			return "", false
		}
		writeField(&b, style, "Summary", out.Summary)
		writeListBlock(&b, style, "Acceptance status", out.AcceptanceStatus, 12)
		writeListBlock(&b, style, "Validation evidence", out.ValidationEvidence, 12)
		writeListBlock(&b, style, "Follow-up tasks", out.FollowUpTaskProposals, 8)
	default:
		return "", false
	}
	if b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

func cleanStructuredAnswer(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```")
		if firstLine, rest, ok := strings.Cut(text, "\n"); ok && !strings.HasPrefix(strings.TrimSpace(firstLine), "{") {
			text = rest
		}
		text = strings.TrimSpace(text)
		text = strings.TrimSuffix(text, "```")
	}
	return strings.TrimSpace(text)
}

func displayTask(result chatResult) *app.TaskState {
	if result.Task != nil {
		return result.Task
	}
	if result.Transition != nil && strings.TrimSpace(result.Transition.State.ID) != "" {
		return &result.Transition.State
	}
	return nil
}

func writeTaskSummary(b *strings.Builder, style chatStyle, state app.TaskState) {
	writeSectionHeader(b, style, "Task")
	writeKVLine(b, style, "id", state.ID)
	writeKVLine(b, style, "stage", string(state.Stage))
	writeKVLine(b, style, "expected", string(state.ExpectedAction))
	writeKVLine(b, style, "status", string(state.Status))
	writeKVLine(b, style, "current_step", state.CurrentStep)
	if state.ValidationStatus != "" {
		writeKVLine(b, style, "validation", state.ValidationStatus)
	}
	if len(state.Microtasks) > 0 {
		done := 0
		for _, mt := range state.Microtasks {
			if strings.EqualFold(mt.Status, "done") || strings.EqualFold(mt.Status, "completed") || strings.TrimSpace(mt.ResultSummary) != "" {
				done++
			}
		}
		writeKVLine(b, style, "microtasks", fmt.Sprintf("%d/%d with results", done, len(state.Microtasks)))
	}
	if len(state.Plan) > 0 {
		writeListBlock(b, style, "Plan", state.Plan, 5)
	}
	if len(state.AcceptanceCriteria) > 0 {
		writeListBlock(b, style, "Acceptance criteria", state.AcceptanceCriteria, 5)
	}
}

func writeTransitionSummary(b *strings.Builder, style chatStyle, transition process.TransitionResult) {
	writeSectionHeader(b, style, "Transition")
	from := string(transition.From)
	if strings.TrimSpace(from) == "" {
		from = "new_task"
	}
	writeKVLine(b, style, "move", fmt.Sprintf("%s -> %s", from, transition.To))
	if transition.Reason != "" {
		writeKVLine(b, style, "reason", transition.Reason)
	}
	if transition.State.ExpectedAction != "" {
		writeKVLine(b, style, "next_expected", string(transition.State.ExpectedAction))
	}
}

func writeAppliedArtifactsSummary(b *strings.Builder, style chatStyle, artifacts []string) {
	if len(artifacts) == 0 {
		return
	}
	writeSectionHeader(b, style, "Files")
	for _, artifact := range artifacts {
		b.WriteString("- ")
		b.WriteString(style.label("applied"))
		b.WriteString(": ")
		b.WriteString(safeTerminalText(artifact))
		b.WriteString("\n")
	}
}

func writeEvidenceAndWarnings(b *strings.Builder, style chatStyle, result chatResult, task *app.TaskState) {
	evidenceWarnings := []string{}
	otherWarnings := []string{}
	for _, warning := range result.Warnings {
		if strings.HasPrefix(warning, "auto verification:") {
			evidenceWarnings = append(evidenceWarnings, warning)
			continue
		}
		otherWarnings = append(otherWarnings, warning)
	}
	evidenceRefs := []string{}
	if task != nil {
		evidenceRefs = append(evidenceRefs, task.ValidationEvidence...)
	}
	if len(evidenceRefs) == 0 && result.Transition != nil {
		evidenceRefs = append(evidenceRefs, result.Transition.State.ValidationEvidence...)
	}
	if len(evidenceRefs) > 0 || len(evidenceWarnings) > 0 {
		writeSectionHeader(b, style, "Evidence")
		if len(evidenceRefs) > 0 {
			writeKVLine(b, style, "trusted_refs", strconv.Itoa(len(evidenceRefs)))
		}
		for _, warning := range evidenceWarnings {
			b.WriteString("- ")
			b.WriteString(safeTerminalText(warning))
			b.WriteString("\n")
		}
	}
	if len(otherWarnings) > 0 {
		writeSectionHeader(b, style, "Warnings")
		for _, warning := range otherWarnings {
			b.WriteString("- ")
			b.WriteString(safeTerminalText(warning))
			b.WriteString("\n")
		}
	}
}

func hasProposalRecords(proposal *app.MemoryProposal) bool {
	return proposal != nil && len(proposal.Records) > 0
}

func writeProposalSummary(b *strings.Builder, style chatStyle, proposal app.MemoryProposal) {
	writeSectionHeader(b, style, "Memory proposal")
	writeKVLine(b, style, "id", proposal.ID)
	for _, record := range proposal.Records {
		b.WriteString("- ")
		b.WriteString(record.ID)
		b.WriteString(" [")
		b.WriteString(string(record.Layer))
		b.WriteString("] ")
		b.WriteString(string(record.Status))
		if record.Kind != "" {
			b.WriteString(" ")
			b.WriteString(record.Kind)
		}
		b.WriteString(": ")
		b.WriteString(safeTerminalText(record.Content))
		if record.BlockReason != "" {
			b.WriteString(" (blocked: ")
			b.WriteString(safeTerminalText(record.BlockReason))
			b.WriteString(")")
		}
		b.WriteString("\n")
	}
	writeSectionHeader(b, style, "Next")
	b.WriteString("- Review memory proposal; apply it only if these records should be saved.\n")
	b.WriteString("- CLI: assistant memory apply --proposal ")
	b.WriteString(proposal.ID)
	b.WriteString(" --accept all\n")
	b.WriteString("- REPL: /memory apply --proposal ")
	b.WriteString(proposal.ID)
	b.WriteString(" --accept all\n")
}

func writeSectionHeader(b *strings.Builder, style chatStyle, title string) {
	if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n\n") {
		b.WriteString("\n")
	}
	b.WriteString(style.header("== " + title + " =="))
	b.WriteString("\n")
}

func writeField(b *strings.Builder, style chatStyle, label, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	b.WriteString(style.label(label))
	b.WriteString(": ")
	b.WriteString(renderMarkdownTerminalText(value, style))
	b.WriteString("\n")
}

func writeKVLine(b *strings.Builder, style chatStyle, key, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	b.WriteString(style.label(key))
	b.WriteString(": ")
	b.WriteString(safeTerminalText(value))
	b.WriteString("\n")
}

func writeBlock(b *strings.Builder, style chatStyle, title, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	b.WriteString(style.label(title))
	b.WriteString(":\n")
	b.WriteString(renderMarkdownTerminalText(value, style))
	b.WriteString("\n")
}

func renderMarkdownTerminalText(text string, style chatStyle) string {
	text = safeTerminalText(text)
	if !style.color || !strings.Contains(text, "```") {
		return text
	}
	var b strings.Builder
	remaining := text
	inCode := false
	lang := ""
	for {
		idx := strings.Index(remaining, "```")
		if idx < 0 {
			if inCode {
				b.WriteString(highlightCode(remaining, lang, style))
			} else {
				b.WriteString(remaining)
			}
			break
		}
		if inCode {
			b.WriteString(highlightCode(remaining[:idx], lang, style))
			b.WriteString(style.dim("```"))
			remaining = remaining[idx+3:]
			inCode = false
			lang = ""
			continue
		}
		b.WriteString(remaining[:idx])
		remaining = remaining[idx+3:]
		firstLine, rest, ok := strings.Cut(remaining, "\n")
		if !ok {
			b.WriteString(style.dim("```"))
			b.WriteString(remaining)
			break
		}
		lang = strings.TrimSpace(firstLine)
		b.WriteString(style.dim("```" + lang))
		b.WriteString("\n")
		remaining = rest
		inCode = true
	}
	return b.String()
}

func highlightCode(code, lang string, style chatStyle) string {
	if strings.EqualFold(strings.TrimSpace(lang), "go") || strings.TrimSpace(lang) == "" {
		return highlightGoCode(code, style)
	}
	return style.paint("38;5;250", code)
}

func highlightGoCode(code string, style chatStyle) string {
	keywords := map[string]bool{
		"break": true, "case": true, "chan": true, "const": true, "continue": true, "default": true,
		"defer": true, "else": true, "fallthrough": true, "for": true, "func": true, "go": true,
		"goto": true, "if": true, "import": true, "interface": true, "map": true, "package": true,
		"range": true, "return": true, "select": true, "struct": true, "switch": true, "type": true, "var": true,
	}
	var b strings.Builder
	for i := 0; i < len(code); {
		if i+1 < len(code) && code[i] == '/' && code[i+1] == '/' {
			end := strings.IndexByte(code[i:], '\n')
			if end < 0 {
				b.WriteString(style.paint("38;5;244", code[i:]))
				break
			}
			b.WriteString(style.paint("38;5;244", code[i:i+end]))
			i += end
			continue
		}
		if code[i] == '"' || code[i] == '`' {
			quote := code[i]
			j := i + 1
			for j < len(code) {
				if code[j] == quote && (quote == '`' || code[j-1] != '\\') {
					j++
					break
				}
				j++
			}
			b.WriteString(style.paint("38;5;214", code[i:j]))
			i = j
			continue
		}
		if isIdentStart(code[i]) {
			j := i + 1
			for j < len(code) && isIdentPart(code[j]) {
				j++
			}
			word := code[i:j]
			if keywords[word] {
				b.WriteString(style.paint("38;5;81", word))
			} else {
				b.WriteString(word)
			}
			i = j
			continue
		}
		b.WriteByte(code[i])
		i++
	}
	return b.String()
}

func isIdentStart(b byte) bool {
	return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || b >= '0' && b <= '9'
}

func writeListBlock(b *strings.Builder, style chatStyle, title string, items []string, limit int) {
	if len(items) == 0 {
		return
	}
	b.WriteString(style.label(title))
	b.WriteString(":\n")
	visible := len(items)
	if limit > 0 && visible > limit {
		visible = limit
	}
	for i := 0; i < visible; i++ {
		item := strings.TrimSpace(items[i])
		if item == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("%d. %s\n", i+1, safeTerminalText(item)))
	}
	if visible < len(items) {
		b.WriteString(fmt.Sprintf("... %d more\n", len(items)-visible))
	}
}

func writeFindingsBlock(b *strings.Builder, style chatStyle, findings []process.ValidationFinding) {
	b.WriteString(style.label("Findings"))
	b.WriteString(":\n")
	if len(findings) == 0 {
		b.WriteString("- none\n")
		return
	}
	for _, finding := range findings {
		severity := strings.TrimSpace(finding.Severity)
		if severity == "" {
			severity = "finding"
		}
		b.WriteString("- ")
		b.WriteString(safeTerminalText(severity))
		if finding.Location != "" {
			b.WriteString(" at ")
			b.WriteString(safeTerminalText(finding.Location))
		}
		if finding.Problem != "" {
			b.WriteString(": ")
			b.WriteString(safeTerminalText(finding.Problem))
		}
		if finding.Fix != "" {
			b.WriteString(" fix: ")
			b.WriteString(safeTerminalText(finding.Fix))
		}
		b.WriteString("\n")
	}
}

func terminalColorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("ASSISTANT_NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func (s chatStyle) header(text string) string {
	return s.paint("1;36", text)
}

func (s chatStyle) label(text string) string {
	return s.paint("1", text)
}

func (s chatStyle) dim(text string) string {
	return s.paint("2", text)
}

func (s chatStyle) paint(code, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func profileListText(items []app.UserProfile, active string) string {
	var b strings.Builder
	for _, profile := range items {
		mark := ""
		if profile.ID == active {
			mark = "*"
		}
		b.WriteString(mark)
		b.WriteString(profile.ID)
		if profile.DisplayName != "" {
			b.WriteString(" ")
			b.WriteString(safeTerminalText(profile.DisplayName))
		}
		if len(profile.Style) > 0 {
			b.WriteString(" style=")
			b.WriteString(safeTerminalText(formatStringMap(profile.Style)))
		}
		if len(profile.ResponseFormat) > 0 {
			b.WriteString(" format=")
			b.WriteString(safeTerminalText(formatStringMap(profile.ResponseFormat)))
		}
		if len(profile.Constraints) > 0 {
			b.WriteString(" constraints=")
			b.WriteString(safeTerminalText(strings.Join(profile.Constraints, "; ")))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func profileText(profile app.UserProfile, active string) string {
	var b strings.Builder
	if profile.ID == active {
		b.WriteString("active ")
	}
	b.WriteString("profile: ")
	b.WriteString(profile.ID)
	b.WriteByte('\n')
	b.WriteString("display_name: ")
	b.WriteString(safeTerminalText(profile.DisplayName))
	b.WriteByte('\n')
	b.WriteString("style: ")
	b.WriteString(safeTerminalText(formatStringMap(profile.Style)))
	b.WriteByte('\n')
	b.WriteString("response_format: ")
	b.WriteString(safeTerminalText(formatStringMap(profile.ResponseFormat)))
	b.WriteByte('\n')
	b.WriteString("constraints: ")
	b.WriteString(safeTerminalText(strings.Join(profile.Constraints, "; ")))
	b.WriteByte('\n')
	return b.String()
}

func formatStringMap(values map[string]string) string {
	if len(values) == 0 {
		return ""
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+values[key])
	}
	return strings.Join(parts, ",")
}

func memoryListHeader(layer app.MemoryLayer, sessionID, taskID string) string {
	var b strings.Builder
	b.WriteString("layer=")
	b.WriteString(string(layer))
	if sessionID != "" {
		b.WriteString(" session=")
		b.WriteString(sessionID)
	}
	if taskID != "" {
		b.WriteString(" task=")
		b.WriteString(taskID)
	}
	b.WriteByte('\n')
	return b.String()
}

func memoryText(records []app.MemoryRecord) string {
	var b strings.Builder
	for _, record := range records {
		b.WriteString("[")
		b.WriteString(string(record.Layer))
		b.WriteString("] ")
		b.WriteString(record.Kind)
		if record.Source != "" {
			b.WriteString(" source=")
			b.WriteString(record.Source)
		}
		b.WriteString(": ")
		b.WriteString(safeTerminalText(record.Content))
		b.WriteByte('\n')
	}
	return b.String()
}

func proposalText(proposal app.MemoryProposal) string {
	var b strings.Builder
	b.WriteString("== Memory proposal ==\n")
	b.WriteString("id: ")
	b.WriteString(proposal.ID)
	b.WriteByte('\n')
	for _, record := range proposal.Records {
		b.WriteString("- ")
		b.WriteString(record.ID)
		b.WriteString(" ")
		b.WriteString("[")
		b.WriteString(string(record.Layer))
		b.WriteString("] ")
		b.WriteString(string(record.Status))
		b.WriteString(" ")
		b.WriteString(record.Kind)
		if record.Scope != "" {
			b.WriteString(" scope=")
			b.WriteString(safeTerminalText(record.Scope))
		}
		if record.ProfileID != "" {
			b.WriteString(" profile=")
			b.WriteString(safeTerminalText(record.ProfileID))
		}
		b.WriteString(": ")
		b.WriteString(safeTerminalText(record.Content))
		if record.Reason != "" {
			b.WriteString(" reason=")
			b.WriteString(safeTerminalText(record.Reason))
		}
		if record.Confidence != 0 {
			b.WriteString(fmt.Sprintf(" confidence=%.2f", record.Confidence))
		}
		b.WriteByte('\n')
	}
	b.WriteString("Next: assistant memory apply --proposal ")
	b.WriteString(proposal.ID)
	b.WriteString(" --accept all | --reject <record_id> | --edit <record_id>:layer=<layer>,content=<text>\n")
	b.WriteString("REPL: /memory apply --proposal ")
	b.WriteString(proposal.ID)
	b.WriteString(" --accept all | --reject <record_id> | --edit <record_id>:layer=<layer>,content=<text>\n")
	return b.String()
}

func proposalsText(proposals []app.MemoryProposal) string {
	if len(proposals) == 0 {
		return "no pending proposals\n"
	}
	var b strings.Builder
	for _, p := range proposals {
		b.WriteString(fmt.Sprintf("proposal=%s session=%s records=%d\n", p.ID, p.SessionID, len(p.Records)))
	}
	return b.String()
}

func invariantsText(items []app.Invariant) string {
	if len(items) == 0 {
		return "no invariants\n"
	}
	var b strings.Builder
	for _, inv := range items {
		b.WriteString(inv.ID)
		b.WriteString(" [")
		b.WriteString(inv.Severity)
		b.WriteString("] ")
		b.WriteString(inv.Kind)
		b.WriteString(": ")
		b.WriteString(safeTerminalText(redactSecretLikeDisplay(inv.Content)))
		if len(inv.ForbiddenTerms) > 0 {
			b.WriteString(" forbid=")
			b.WriteString(safeTerminalText(redactSecretLikeDisplay(strings.Join(inv.ForbiddenTerms, ","))))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func redactSecretLikeDisplay(text string) string {
	redacted, findings := validation.RedactText(text)
	for _, marker := range []string{"OPENROUTER_API_KEY", "openrouter_api_key"} {
		redacted = strings.ReplaceAll(redacted, marker, "[REDACTED_SECRET_PATTERN]")
	}
	if len(findings) == 0 {
		return redacted
	}
	return strings.ReplaceAll(redacted, "[REDACTED_SECRET]", "[REDACTED_SECRET_PATTERN]")
}

func processAuditText(events []process.ProcessAuditEvent) string {
	if len(events) == 0 {
		return "no process audit events\n"
	}
	var b strings.Builder
	for _, e := range events {
		b.WriteString(fmt.Sprintf("%s session=%s task=%s stage=%s action=%s decision=%s", e.CreatedAt.Format(time.RFC3339), e.SessionID, e.TaskID, e.Stage, e.ActionKind, e.Decision))
		if len(e.ValidatorErrors) > 0 {
			b.WriteString(" errors=")
			b.WriteString(safeTerminalText(strings.Join(e.ValidatorErrors, "; ")))
		}
		if e.TransitionFrom != "" || e.TransitionTo != "" {
			b.WriteString(fmt.Sprintf(" transition=%s->%s", e.TransitionFrom, e.TransitionTo))
		}
		if e.Decision == "llm_call" {
			b.WriteString(fmt.Sprintf(" llm=%d purpose=%s attempt=%d duration_ms=%d success=%t", e.LLMOrdinal, e.LLMPurpose, e.LLMAttempt, e.LLMDurationMS, e.LLMSuccess != nil && *e.LLMSuccess))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func safeTerminalText(text string) string {
	var b strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) && !unicode.Is(unicode.Bidi_Control, r) && !unicode.Is(unicode.Cf, r) {
			b.WriteRune(r)
			continue
		}
		b.WriteString(strconv.QuoteRuneToASCII(r)[1 : len(strconv.QuoteRuneToASCII(r))-1])
	}
	return b.String()
}

func taskText(state app.TaskState) string {
	var b strings.Builder
	style := chatStyle{}
	writeTaskSummary(&b, style, state)
	writeField(&b, style, "Title", state.Title)
	writeField(&b, style, "Objective", state.Objective)
	if state.TaskMemory != nil {
		writeField(&b, style, "Task memory goal", state.TaskMemory.Goal)
		writeListBlock(&b, style, "Task memory clarifications", state.TaskMemory.Clarifications, 10)
		writeListBlock(&b, style, "Task memory constraints", state.TaskMemory.Constraints, 10)
		writeListBlock(&b, style, "Task memory terms", state.TaskMemory.Terms, 10)
	}
	writeListBlock(&b, style, "Decisions", state.Decisions, 10)
	writeListBlock(&b, style, "Open questions", state.OpenQuestions, 10)
	allowed := tasks.AllowedNext(state.Stage)
	if len(allowed) > 0 {
		items := make([]string, 0, len(allowed))
		for _, stage := range allowed {
			items = append(items, string(stage))
		}
		writeListBlock(&b, style, "Allowed next stages", items, 10)
	}
	return b.String()
}
