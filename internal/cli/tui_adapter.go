package cli

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/memory"
	"github.com/nikbrik/coding_writer/internal/patchset"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/tui"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

type ChatBackend struct {
	rt *runtime
}

func newChatBackendFromRuntime(rt *runtime) *ChatBackend {
	return &ChatBackend{rt: rt}
}

func (b *ChatBackend) Config() app.AppConfig {
	if b == nil || b.rt == nil {
		return app.AppConfig{}
	}
	return b.rt.Config
}

func (b *ChatBackend) BuildInfo() tui.BuildInfo {
	return tui.BuildInfo{Version: Version, Commit: Commit, BuildDate: BuildDate}
}

func (b *ChatBackend) StorageDir() string {
	if b == nil || b.rt == nil {
		return ""
	}
	return b.rt.StorageDir
}

func (b *ChatBackend) CurrentTask() (app.TaskState, bool, error) {
	var task app.TaskState
	var ok bool
	err := withChatTurnLock(b.rt, "lifecycle", false, func() error {
		var currentErr error
		task, currentErr = b.rt.Tasks.Current()
		if currentErr != nil {
			appErr := app.AsError(currentErr)
			if appErr.Category == app.CategoryValidation && appErr.Code == "missing_current_task" {
				return nil
			}
			return currentErr
		}
		ok = true
		task, currentErr = b.reconcileTerminalPatchSet(context.Background(), task)
		return currentErr
	})
	return task, ok, err
}

func (b *ChatBackend) reconcileTerminalPatchSet(ctx context.Context, task app.TaskState) (app.TaskState, error) {
	if task.PendingPatchSetID == "" {
		return task, nil
	}
	p, err := (patchset.Store{StorageDir: b.rt.StorageDir}).Load(task.PendingPatchSetID)
	if err != nil || p.Status == patchset.Pending {
		return task, err
	}
	if p.TaskID != task.ID {
		return task, app.NewError(app.CategoryValidation, "patchset_task_mismatch", "terminal workspace patch belongs to another task", nil)
	}
	ws, err := workspace.Open(ctx, currentWorkspaceRoot())
	if err != nil {
		return task, err
	}
	if ws.Root != p.WorkspaceRoot {
		return task, app.NewError(app.CategoryValidation, "patchset_workspace_mismatch", "terminal workspace patch belongs to another workspace", nil)
	}
	if task.Status != app.TaskStatusActive {
		return task, app.NewError(app.CategoryValidation, "task_paused", "resume task before resolving terminal workspace patch", nil)
	}
	switch p.Status {
	case patchset.Applied:
		applied, applyErr := (patchset.Store{StorageDir: b.rt.StorageDir}).Apply(ctx, p.ID, p.DiffSHA256)
		if applyErr != nil {
			return task, applyErr
		}
		paths := patchSetPaths(applied)
		sessionID := firstNonEmpty(task.LastSessionID, p.SessionID)
		token, _, evidenceErr := process.NewTrustedEvidenceStore(b.rt.StorageDir).IssueWorkspacePatch(task.ID, sessionID, p.ID, p.DiffSHA256, paths)
		if evidenceErr != nil {
			return task, evidenceErr
		}
		return b.rt.Tasks.AcceptPendingPatchSet(p.ID, "workspace patch recovered after apply: "+p.ID, []string{token})
	case patchset.Rejected, patchset.Conflicted, patchset.Failed:
		summary := "workspace patch " + string(p.Status) + " after restart: " + p.ID
		if strings.TrimSpace(p.Reason) != "" {
			summary += " (" + p.Reason + ")"
		}
		return b.rt.Tasks.ClearPendingPatchSetWithReason(p.ID, summary)
	default:
		return task, app.NewError(app.CategoryStorage, "invalid_patchset_status", "cannot reconcile workspace patch status", nil)
	}
}

func patchSetPaths(p patchset.PatchSet) []string {
	paths := make([]string, 0, len(p.Files))
	for _, file := range p.Files {
		paths = append(paths, file.Path)
	}
	return paths
}

func validatePatchDecisionState(state app.TaskState, pending patchset.PatchSet, patchSetID string) error {
	if state.Status != app.TaskStatusActive {
		return app.NewError(app.CategoryValidation, "task_paused", "resume task before deciding workspace patch", nil)
	}
	if state.Stage != app.StageExecution || state.ExpectedAction != app.ExpectedUserConfirmation {
		return app.NewError(app.CategoryValidation, "patchset_confirmation_not_expected", "workspace patch decision is not expected in current task state", nil)
	}
	if state.ID != pending.TaskID || state.PendingPatchSetID != patchSetID {
		return app.NewError(app.CategoryValidation, "patchset_not_pending", "patchset is not pending for current task", nil)
	}
	return nil
}

func (b *ChatBackend) Transcript(ctx context.Context, sessionID string) ([]tui.TranscriptEntry, error) {
	records, err := b.rt.Memory.List(ctx, app.LayerShort, sessionID, "")
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Code == "session_missing" || appErr.Code == "memory_read" {
			return nil, nil
		}
		return nil, err
	}
	out := make([]tui.TranscriptEntry, 0, len(records))
	for _, record := range records {
		switch record.Kind {
		case "history_user", "message_user":
			out = append(out, tui.TranscriptEntry{Role: app.RoleUser, Content: record.Content, CreatedAt: record.CreatedAt})
		case "history_assistant", "message_assistant":
			out = append(out, tui.TranscriptEntry{Role: app.RoleAssistant, Content: record.Content, CreatedAt: record.CreatedAt})
		}
	}
	return out, nil
}

func (b *ChatBackend) LatestAudit(limit int) ([]process.ProcessAuditEvent, error) {
	return process.NewAuditStore(b.rt.StorageDir).Latest(limit)
}

func (b *ChatBackend) LatestPendingProposal(ctx context.Context, sessionID string) (app.MemoryProposal, bool, error) {
	proposal, ok, err := b.rt.Proposals.LatestPending(ctx, sessionID)
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Code == "session_missing" || appErr.Code == "proposal_read" || appErr.Code == "missing_proposal" {
			return app.MemoryProposal{}, false, nil
		}
		return app.MemoryProposal{}, false, err
	}
	return proposal, ok, nil
}

func (b *ChatBackend) ListModels(ctx context.Context) (tui.ModelCatalog, error) {
	cfg := b.rt.Config
	catalog := tui.ModelCatalog{
		Models:    append([]string(nil), cfg.FavoriteModels...),
		Favorites: append([]string(nil), cfg.FavoriteModels...),
		Active:    cfg.ActiveModel,
	}
	if cfg.ActiveModel != "" {
		catalog.Models = append(catalog.Models, cfg.ActiveModel)
	}
	b.rt.ensureProvider()
	if _, ok := b.rt.Provider.(*providers.OpenRouterProvider); ok && !b.rt.DisclosureShown {
		catalog.Warning = strings.TrimSpace(providerDisclosureText(cfg.OpenRouterBaseURL))
		b.rt.DisclosureShown = true
	}
	models, err := b.rt.Provider.ListModels(ctx)
	if err != nil {
		appErr := app.AsError(err)
		if appErr.Category == app.CategoryProvider && appErr.Code == "missing_api_key" {
			catalog.Warning = strings.TrimSpace(firstNonEmpty(catalog.Warning, appErr.Message))
		} else {
			catalog.Warning = strings.TrimSpace(firstNonEmpty(catalog.Warning, appErr.Message))
		}
		catalog.Models = appendUniqueStrings(catalog.Models, fallbackModelIDsForProvider(cfg.ActiveProviderID)...)
		catalog.Models = uniqueSortedModels(catalog.Models)
		return catalog, nil
	}
	if len(models) == 0 {
		models = fallbackModelIDsForProvider(cfg.ActiveProviderID)
	}
	catalog.Models = appendUniqueStrings(catalog.Models, models...)
	catalog.Models = uniqueSortedModels(catalog.Models)
	return catalog, nil
}

func (b *ChatBackend) SelectModel(ctx context.Context, modelID string) (app.AppConfig, error) {
	var diag bytes.Buffer
	return setActiveModel(ctx, b.rt, &diag, modelID)
}

func (b *ChatBackend) ToggleFavoriteModel(ctx context.Context, modelID string) (app.AppConfig, error) {
	if err := validateModelSyntax(modelID); err != nil {
		return b.rt.Config, err
	}
	cfg, err := b.rt.ConfigMgr.Update(func(cfg *app.AppConfig) error {
		cfg.FavoriteModels = toggleModelID(cfg.FavoriteModels, modelID)
		return nil
	})
	if err != nil {
		return b.rt.Config, err
	}
	b.rt.Config = cfg
	return cfg, nil
}

func (b *ChatBackend) SelectSession(ctx context.Context, targetSessionID, currentSessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, currentSessionID, "/resume "+targetSessionID)
}

func (b *ChatBackend) SelectTask(ctx context.Context, taskID, sessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, sessionID, "/task "+taskID)
}

func (b *ChatBackend) ClearTask(ctx context.Context, currentSessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, currentSessionID, "/task close")
}

func (b *ChatBackend) ArchiveTask(ctx context.Context, taskID, currentSessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, currentSessionID, "/task archive "+taskID)
}

func (b *ChatBackend) RestoreTask(ctx context.Context, taskID, sessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, sessionID, "/task restore "+taskID)
}

func (b *ChatBackend) SelectProfile(ctx context.Context, profileID, currentSessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, currentSessionID, "/profile "+profileID)
}

func (b *ChatBackend) CreateProfile(ctx context.Context, profileID, currentSessionID string) (tui.SlashResponse, error) {
	return b.slashResult(ctx, currentSessionID, "/profile create "+profileID)
}

func (b *ChatBackend) Exchange(ctx context.Context, req tui.ChatRequest) (tui.ChatResponse, error) {
	ctx = providers.WithStreamObserver(ctx, providers.StreamObserver{
		OnStart: func(purpose providers.CompletionPurpose) {
			if req.OnModelCallStart != nil {
				req.OnModelCallStart(string(purpose))
			}
		},
		OnDelta:     req.OnDelta,
		OnReasoning: req.OnReasoning,
		OnDone: func(purpose providers.CompletionPurpose) {
			if req.OnModelCallDone != nil {
				req.OnModelCallDone(string(purpose))
			}
		},
	})
	if strings.TrimSpace(req.Input) != "" && !req.RenderOnly {
		if err := b.rt.preflightProcess(ctx, process.ExchangeInput{SessionID: req.SessionID, Input: req.Input, IgnoreCurrentTask: req.IgnoreCurrentTask}); err != nil {
			return tui.ChatResponse{OK: false, SessionID: req.SessionID, Model: b.rt.Config.ActiveModel}, err
		}
		b.rt.ensureProvider()
	}
	result, err := runChatExchangeWithDelta(ctx, b.rt, req.SessionID, req.Input, req.RenderOnly, req.RequireMemoryProposal, req.VerifyCommand, req.IgnoreCurrentTask, req.OnDelta, req.OnReasoning, req.OnStreamReset)
	return tui.ChatResponse{
		OK:               result.OK,
		SessionID:        result.SessionID,
		Answer:           result.Answer,
		Model:            result.Model,
		RAGContext:       result.RAGContext,
		Proposal:         result.Proposal,
		Transition:       result.Transition,
		AppliedArtifacts: result.AppliedArtifacts,
		PatchSet:         result.PatchSet,
		Warnings:         result.Warnings,
		Task:             result.Task,
		AuditEvents:      result.AuditEvents,
		RenderedPromptID: result.RenderedPromptID,
	}, err
}

func (b *ChatBackend) Slash(ctx context.Context, sessionID, line string) (tui.SlashResponse, error) {
	var diag bytes.Buffer
	result, err := handleSlashResult(ctx, &diag, b.rt, sessionID, line)
	resp := toTUISlashResponse(result)
	text := strings.TrimSpace(resp.Output)
	if diag.Len() > 0 {
		if text != "" {
			text += "\n"
		}
		text += strings.TrimSpace(diag.String())
	}
	resp.Output = text
	return resp, err
}

func (b *ChatBackend) SaveProviderCredential(ctx context.Context, providerID, key string) error {
	if app.NormalizeProviderID(providerID) != app.ProviderOpenRouter {
		return app.NewError(app.CategoryValidation, "unsupported_provider_auth", "provider auth is available for OpenRouter only", nil)
	}
	if err := providers.SaveUserCredential(key); err != nil {
		return err
	}
	b.rt.Provider = nil
	if b.rt.Process != nil {
		b.rt.Process.Provider = nil
	}
	return nil
}

func (b *ChatBackend) slashResult(ctx context.Context, sessionID, line string) (tui.SlashResponse, error) {
	var diag bytes.Buffer
	result, err := handleSlashResult(ctx, &diag, b.rt, sessionID, line)
	resp := toTUISlashResponse(result)
	if diag.Len() > 0 {
		if strings.TrimSpace(resp.Output) != "" {
			resp.Output += "\n"
		}
		resp.Output += strings.TrimSpace(diag.String())
	}
	return resp, err
}

func toTUISlashResponse(result slashContextResult) tui.SlashResponse {
	resp := tui.SlashResponse{
		Done:            result.Done,
		Output:          result.Output,
		ActiveSessionID: result.ActiveSessionID,
		ActiveTask:      result.ActiveTask,
		TaskCleared:     result.TaskCleared,
		ActiveProfile:   result.ActiveProfile,
		ActiveConfig:    result.ActiveConfig,
		PendingBlocked:  result.PendingBlocked,
		ProviderAuth:    result.ProviderAuth,
	}
	if result.PendingRAG != nil {
		resp.PendingRAG = result.PendingRAG
	}
	if result.Picker != nil {
		resp.Picker = &tui.PickerPayload{Kind: result.Picker.Kind}
		for _, session := range result.Picker.Sessions {
			resp.Picker.Sessions = append(resp.Picker.Sessions, tui.SessionSummary{
				ID:           session.ID,
				Title:        session.Title,
				Description:  session.Description,
				StartedAt:    session.StartedAt,
				LastActivity: session.LastActivity,
			})
		}
		for _, task := range result.Picker.Tasks {
			resp.Picker.Tasks = append(resp.Picker.Tasks, tui.TaskSummary{
				ID:        task.State.ID,
				Title:     task.State.Title,
				Stage:     task.State.Stage,
				Status:    task.State.Status,
				Current:   task.IsCurrent,
				Archived:  task.Archived,
				UpdatedAt: task.State.UpdatedAt,
			})
		}
		activeProfile := ""
		if result.ActiveConfig != nil {
			activeProfile = result.ActiveConfig.ActiveProfileID
		}
		for _, profile := range result.Picker.Profiles {
			resp.Picker.Profiles = append(resp.Picker.Profiles, tui.ProfileSummary{ID: profile.ID, DisplayName: profile.DisplayName, Active: profile.ID == activeProfile})
		}
		activeProvider := ""
		if result.ActiveConfig != nil {
			activeProvider = app.NormalizeProviderID(result.ActiveConfig.ActiveProviderID)
		}
		for _, provider := range result.Picker.Providers {
			resp.Picker.Providers = append(resp.Picker.Providers, tui.ProviderSummary{
				ID:           provider.ID,
				Label:        provider.Label,
				BaseURL:      provider.BaseURL,
				APIKeyEnv:    provider.APIKeyEnv,
				DefaultModel: provider.DefaultModel,
				Detail:       provider.Detail,
				Local:        provider.Local,
				Active:       provider.ID == activeProvider,
			})
		}
	}
	return resp
}

func (b *ChatBackend) ConfirmRAGAction(ctx context.Context, sessionID string, action tui.RAGPendingAction) (tui.SlashResponse, error) {
	var diag bytes.Buffer
	result, err := runRAGPendingAction(ctx, &diag, b.rt, action)
	resp := toTUISlashResponse(result)
	text := strings.TrimSpace(resp.Output)
	if diag.Len() > 0 {
		if text != "" {
			text += "\n"
		}
		text += strings.TrimSpace(diag.String())
	}
	resp.Output = text
	return resp, err
}

func (b *ChatBackend) ApplyMemory(ctx context.Context, req tui.MemoryApplyRequest) (memory.ApplyResult, error) {
	taskID, workBlockedCode, workBlockedMessage, err := b.rt.workApplyContext()
	if err != nil {
		return memory.ApplyResult{}, err
	}
	if req.TaskID != "" {
		taskID = req.TaskID
	}
	profile, err := b.rt.activeProfile()
	if err != nil {
		return memory.ApplyResult{}, err
	}
	acceptIDs := map[string]bool{}
	for _, id := range req.AcceptIDs {
		acceptIDs[id] = true
	}
	rejectIDs := map[string]bool{}
	for _, id := range req.RejectIDs {
		rejectIDs[id] = true
	}
	opts := memory.ApplyOptions{
		ProposalID:         firstNonEmpty(req.ProposalID, "latest"),
		AcceptAll:          req.AcceptAll,
		AcceptIDs:          acceptIDs,
		RejectAll:          req.RejectAll,
		RejectIDs:          rejectIDs,
		SessionID:          req.SessionID,
		TaskID:             taskID,
		ProfileID:          profile.ID,
		WorkBlockedCode:    workBlockedCode,
		WorkBlockedMessage: workBlockedMessage,
	}
	if len(acceptIDs) == 0 {
		opts.AcceptIDs = nil
	}
	if len(rejectIDs) == 0 {
		opts.RejectIDs = nil
	}
	return b.rt.Proposals.Apply(ctx, opts)
}

func (b *ChatBackend) ApprovePlanning(ctx context.Context, sessionID string) (tui.ChatResponse, error) {
	return b.Exchange(ctx, tui.ChatRequest{SessionID: sessionID, Input: "Да, план принят. Приступай к выполнению.", RequireMemoryProposal: true})
}

func (b *ChatBackend) RejectPlanning(ctx context.Context, sessionID string) (tui.ChatResponse, error) {
	return b.Exchange(ctx, tui.ChatRequest{SessionID: sessionID, Input: "План отклонён. Предложи исправленный план.", RequireMemoryProposal: true})
}

func (b *ChatBackend) ApplyPatchSet(ctx context.Context, sessionID, patchSetID, expectedDiff string) (tui.ChatResponse, error) {
	store := patchset.Store{StorageDir: b.rt.StorageDir}
	var pending patchset.PatchSet
	var resp tui.ChatResponse
	err := withChatTurnLock(b.rt, sessionID, false, func() error {
		var loadErr error
		pending, loadErr = store.Load(patchSetID)
		if loadErr != nil {
			return loadErr
		}
		state, currentErr := b.rt.Tasks.Current()
		if currentErr != nil {
			return currentErr
		}
		if stateErr := validatePatchDecisionState(state, pending, patchSetID); stateErr != nil {
			return stateErr
		}
		ws, openErr := workspace.Open(ctx, currentWorkspaceRoot())
		if openErr != nil {
			return openErr
		}
		if ws.Root != pending.WorkspaceRoot {
			return app.NewError(app.CategoryValidation, "patchset_workspace_mismatch", "patchset belongs to another workspace", nil)
		}
		if expectedDiff != pending.DiffSHA256 {
			return app.NewError(app.CategoryValidation, "patchset_diff_changed", "patchset diff changed after review", nil)
		}
		paths := patchSetPaths(pending)
		applied, applyErr := store.Apply(ctx, patchSetID, expectedDiff)
		resp = tui.ChatResponse{OK: applyErr == nil, PatchSet: patchSetView(applied)}
		if applyErr != nil {
			if applied.Status == patchset.Conflicted || applied.Status == patchset.Failed {
				cleared, clearErr := b.rt.Tasks.ClearPendingPatchSetWithReason(patchSetID, "workspace patch "+string(applied.Status)+": "+applied.Reason)
				if clearErr != nil {
					return clearErr
				}
				resp.Task = &cleared
				resp.Warnings = append(resp.Warnings, "workspace patch "+string(applied.Status)+": "+applied.Reason)
				_ = process.NewAuditStore(b.rt.StorageDir).Save(process.ProcessAuditEvent{TaskID: state.ID, SessionID: sessionID, Stage: state.Stage, ActionKind: process.ActionExecutePlanStep, Decision: "workspace_patch_" + string(applied.Status), Reason: "patchset_id=" + patchSetID})
				return nil
			}
			return applyErr
		}
		token, _, evidenceErr := process.NewTrustedEvidenceStore(b.rt.StorageDir).IssueWorkspacePatch(state.ID, sessionID, patchSetID, pending.DiffSHA256, paths)
		if evidenceErr != nil {
			return evidenceErr
		}
		accepted, acceptErr := b.rt.Tasks.AcceptPendingPatchSet(patchSetID, "workspace patch applied: "+patchSetID, []string{token})
		if acceptErr != nil {
			return acceptErr
		}
		resp.OK, resp.Task, resp.AppliedArtifacts = true, &accepted, append([]string(nil), paths...)
		resp.Warnings = append(resp.Warnings, "workspace patch evidence: "+token)
		_ = process.NewAuditStore(b.rt.StorageDir).Save(process.ProcessAuditEvent{TaskID: state.ID, SessionID: sessionID, Stage: state.Stage, ActionKind: process.ActionExecutePlanStep, Decision: "workspace_patch_applied", Reason: "patchset_id=" + patchSetID, EvidenceRefs: []string{token}})
		return nil
	})
	return resp, err
}

func (b *ChatBackend) RejectPatchSet(ctx context.Context, sessionID, patchSetID string) (tui.ChatResponse, error) {
	store := patchset.Store{StorageDir: b.rt.StorageDir}
	var pending patchset.PatchSet
	var resp tui.ChatResponse
	err := withChatTurnLock(b.rt, sessionID, false, func() error {
		var loadErr error
		pending, loadErr = store.Load(patchSetID)
		if loadErr != nil {
			return loadErr
		}
		state, currentErr := b.rt.Tasks.Current()
		if currentErr != nil {
			return currentErr
		}
		if stateErr := validatePatchDecisionState(state, pending, patchSetID); stateErr != nil {
			return stateErr
		}
		rejected, rejectErr := store.Reject(patchSetID)
		resp = tui.ChatResponse{OK: rejectErr == nil, PatchSet: patchSetView(rejected)}
		if rejectErr != nil {
			return rejectErr
		}
		cleared, clearErr := b.rt.Tasks.ClearPendingPatchSetWithReason(patchSetID, "workspace patch rejected: "+patchSetID)
		if clearErr != nil {
			return clearErr
		}
		resp.Task = &cleared
		_ = process.NewAuditStore(b.rt.StorageDir).Save(process.ProcessAuditEvent{TaskID: state.ID, SessionID: sessionID, Stage: state.Stage, ActionKind: process.ActionExecutePlanStep, Decision: "workspace_patch_rejected", Reason: "patchset_id=" + patchSetID})
		return nil
	})
	return resp, err
}

func (b *ChatBackend) PendingPatchSet(ctx context.Context, patchSetID string) (*tui.PatchSetView, error) {
	var view *tui.PatchSetView
	err := withChatTurnLock(b.rt, "lifecycle", false, func() error {
		state, currentErr := b.rt.Tasks.Current()
		if currentErr != nil {
			return currentErr
		}
		if state.PendingPatchSetID != patchSetID {
			return app.NewError(app.CategoryValidation, "patchset_not_pending", "patchset is not pending for current task", nil)
		}
		p, loadErr := (patchset.Store{StorageDir: b.rt.StorageDir}).Load(patchSetID)
		if loadErr != nil {
			return loadErr
		}
		view = patchSetView(p)
		return nil
	})
	return view, err
}

func (b *ChatBackend) PauseTask() (app.TaskState, error) {
	var task app.TaskState
	err := withChatTurnLock(b.rt, "lifecycle", false, func() error {
		var pauseErr error
		task, pauseErr = b.rt.Tasks.Pause()
		return pauseErr
	})
	return task, err
}

func (b *ChatBackend) ResumeTask() (app.TaskState, error) {
	var task app.TaskState
	err := withChatTurnLock(b.rt, "lifecycle", false, func() error {
		var resumeErr error
		task, resumeErr = b.rt.Tasks.Resume()
		if resumeErr != nil {
			return resumeErr
		}
		task, resumeErr = b.reconcileTerminalPatchSet(context.Background(), task)
		return resumeErr
	})
	return task, err
}

func (b *ChatBackend) Evidence(ctx context.Context, taskID, sessionID string, refs []string) ([]tui.EvidenceView, error) {
	records, err := process.NewTrustedEvidenceStore(b.rt.StorageDir).Validate(taskID, sessionID, refs)
	if err != nil {
		return nil, err
	}
	out := make([]tui.EvidenceView, 0, len(records))
	for _, record := range records {
		out = append(out, tui.EvidenceView{
			Ref:       "app:evidence:v2:" + record.ID,
			ID:        record.ID,
			Command:   record.Source,
			ExitCode:  record.ExitCode,
			Summary:   record.SHA256,
			CreatedAt: record.CreatedAt,
		})
	}
	return out, nil
}

func fallbackModelIDs() []string {
	return fallbackModelIDsForProvider(app.ProviderOpenRouter)
}

func fallbackModelIDsForProvider(providerID string) []string {
	switch app.NormalizeProviderID(providerID) {
	case app.ProviderOpenAI:
		return []string{"gpt-4.1-mini"}
	case app.ProviderOllama:
		return []string{"qwen3.5:9b"}
	case app.ProviderLMStudio, app.ProviderLlamaCPP:
		return nil
	}
	return []string{
		"anthropic/claude-3.5-sonnet",
		"fake/model",
		"google/gemini-3.1-flash-lite",
		"openai/gpt-4.1-mini",
	}
}

func appendUniqueStrings(values []string, more ...string) []string {
	seen := map[string]bool{}
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		seen[value] = true
	}
	for _, value := range more {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		values = append(values, value)
	}
	return values
}

func uniqueSortedModels(values []string) []string {
	out := appendUniqueStrings(nil, values...)
	sort.Strings(out)
	return out
}

func toggleModelID(values []string, modelID string) []string {
	out := make([]string, 0, len(values)+1)
	removed := false
	for _, value := range values {
		if value == modelID {
			removed = true
			continue
		}
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	if !removed {
		out = append(out, modelID)
	}
	return uniqueSortedModels(out)
}
