package process

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/invariants"
	"github.com/nikbrik/coding_writer/internal/memory"
	"github.com/nikbrik/coding_writer/internal/profiles"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/tasks"
	"github.com/nikbrik/coding_writer/internal/validation"
)

// ProcessController owns the deterministic chat exchange flow.
type ProcessController struct {
	Tasks              *tasks.Manager
	Profiles           *profiles.Manager
	ActiveProfileID    string
	Memory             *memory.Manager
	Invariants         *invariants.Manager
	Proposals          *memory.ProposalStore
	Classifier         *memory.Classifier
	Provider           providers.LLMProvider
	Model              string
	MemoryModel        string
	OptimizationMode   string
	Builder            PromptBuilder
	PolicyRegistry     *StagePolicyRegistry
	TransitionGate     *TransitionGate
	LifecycleGate      *LifecycleGate
	RetryController    *RetryController
	AuditStore         *AuditStore
	SemanticValidator  *SemanticValidator
	InvariantValidator *SemanticValidator
	TurnRouter         *TurnRouter
	PromptImprover     *PromptImprover
	PlanningSwarm      *PlanningSwarm
	AgentRunner        *AgentRunner
	ToolRunner         ToolRunner
}

// ExchangeInput controls a single process-controlled exchange.
type ExchangeInput struct {
	SessionID             string
	Input                 string
	RenderOnly            bool
	ActionKind            ActionKind
	TrustedEvidence       []string
	RAGContext            app.RAGContext
	RequireMemoryProposal bool
	SkipSemanticIntent    bool
	SkipPromptImprovement bool
	SkipInputInvariants   bool
	IgnoreCurrentTask     bool
	TurnCapabilities      TurnCapabilities
	MinimalValidation     bool
	ClassifyMemory        bool
	EnableTaskMemory      bool
	RouteAuthoritative    bool
	OnDelta               func(string)
	OnReasoning           func(string)
	OnStreamReset         func()
}

// PrepareTurn routes a turn and makes its inference settings available to all
// subsequent model calls in the exchange.
func (c *ProcessController) PrepareTurn(ctx context.Context, input ExchangeInput, capabilities TurnCapabilities) (context.Context, TurnRoute, []string, error) {
	if c == nil {
		return ctx, TurnRoute{}, nil, app.NewError(app.CategoryInternal, "missing_process_controller", "process controller is required", nil)
	}
	if input.RenderOnly || c.TurnRouter == nil || strings.TrimSpace(input.Input) == "" {
		return ctx, TurnRoute{}, nil, nil
	}
	if route, ok := TurnRouteFromContext(ctx); ok {
		return ctx, route, nil, nil
	}
	if validation.HasSecret(input.Input) {
		return ctx, TurnRoute{}, nil, app.NewError(app.CategoryValidation, "secret_blocked", "secret-like input cannot be sent to provider", nil)
	}
	preflight, err := c.resolveProcessState(input)
	if err != nil {
		return ctx, TurnRoute{}, nil, err
	}
	sessionID := input.SessionID
	if sessionID == "" {
		sessionID = app.NewID("session")
	}
	prepared, route, warnings := c.prepareTurnForState(ctx, sessionID, input.Input, preflight.Task, preflight.Stage, preflight.Action, capabilities)
	return prepared, route, warnings, nil
}

func (c *ProcessController) prepareTurnForState(ctx context.Context, sessionID, userInput string, task *app.TaskState, stage app.TaskStage, action ActionKind, capabilities TurnCapabilities) (context.Context, TurnRoute, []string) {
	if c.TurnRouter == nil || strings.TrimSpace(userInput) == "" {
		return ctx, TurnRoute{}, nil
	}
	if route, ok := TurnRouteFromContext(ctx); ok {
		return ctx, route, nil
	}
	_ = c.saveAudit(sessionID, task, stage, action, "turn_route_call", nil, "", "", c.Model)
	route, routeErr := c.TurnRouter.Route(ctx, TurnRoutingInput{
		SessionID:    sessionID,
		UserInput:    userInput,
		Stage:        stage,
		Action:       action,
		Task:         task,
		Capabilities: capabilities,
	})
	warnings := []string{}
	decision := "turn_route_accepted"
	if routeErr != nil {
		route = DefaultTurnRoute()
		appErr := app.AsError(routeErr)
		warnings = append(warnings, "turn routing fallback: "+appErr.Code)
		decision = "turn_route_fallback"
		_ = c.saveAudit(sessionID, task, stage, action, decision, []string{appErr.Message}, "", "", c.Model, auditError(routeErr), auditReason(turnRouteAuditReason(route)))
	} else {
		_ = c.saveAudit(sessionID, task, stage, action, decision, nil, "", "", route.Model, auditReason(turnRouteAuditReason(route)))
	}
	ctx = WithTurnRoute(ctx, route)
	if c.OptimizationMode != "baseline" {
		ctx = providers.WithInferencePolicy(ctx, route.Inference)
		ctx = providers.WithOllamaOptions(ctx, map[string]any{"num_ctx": 4096})
	}
	return ctx, route, warnings
}

func turnRouteAuditReason(route TurnRoute) string {
	adjustments := ""
	if len(route.Adjustments) > 0 {
		adjustments = " adjustments=" + strings.Join(route.Adjustments, ",")
	}
	return fmt.Sprintf("route=%s action=%s signal=%s knowledge=%s missing=%d rag=%t tools=%d memory=%t internal=%s/%d/%.2f answer=%s/%d/%.2f%s; %s",
		route.Workflow, route.ActionKind, route.TransitionSignal, route.KnowledgeStatus, len(route.MissingInfo), route.UseRAG, len(route.Tools), route.ClassifyMemory,
		route.Inference.Internal.ReasoningEffort, route.Inference.Internal.MaxTokens, route.Inference.Internal.Temperature,
		route.Inference.Answer.ReasoningEffort, route.Inference.Answer.MaxTokens, route.Inference.Answer.Temperature,
		adjustments, route.Reason)
}

// RunExchange executes the gated process loop.
func (c *ProcessController) RunExchange(ctx context.Context, input ExchangeInput) (*ExchangeResult, error) {
	if c == nil {
		return nil, app.NewError(app.CategoryInternal, "missing_process_controller", "process controller is required", nil)
	}
	sessionID := input.SessionID
	if sessionID == "" {
		sessionID = app.NewID("session")
	}
	originalInput := input.Input
	if validation.HasSecret(originalInput) {
		_ = c.saveAudit(sessionID, nil, "", ActionAnswerQuestion, "rejected", []string{"secret-like input blocked"}, "", "", c.Model)
		return nil, app.NewError(app.CategoryValidation, "secret_blocked", "secret-like input cannot be sent to provider", nil)
	}
	if c.Tasks == nil {
		return nil, app.NewError(app.CategoryInternal, "missing_task_manager", "task manager is required", nil)
	}
	if c.Profiles == nil {
		return nil, app.NewError(app.CategoryInternal, "missing_profile_manager", "profile manager is required", nil)
	}
	if c.Builder == nil {
		return nil, app.NewError(app.CategoryInternal, "missing_prompt_builder", "prompt builder is required", nil)
	}

	preflight, err := c.resolveProcessState(input)
	if err != nil {
		task, stage, action := c.bestEffortState(input)
		_ = c.saveAudit(sessionID, task, stage, action, "rejected", []string{app.AsError(err).Message}, "", "", c.Model)
		return nil, err
	}
	preWarnings := []string{}
	route, routed := TurnRouteFromContext(ctx)
	if !input.RenderOnly && !routed && c.TurnRouter != nil && strings.TrimSpace(originalInput) != "" {
		var routeWarnings []string
		ctx, route, routeWarnings = c.prepareTurnForState(ctx, sessionID, originalInput, preflight.Task, preflight.Stage, preflight.Action, input.TurnCapabilities)
		preWarnings = append(preWarnings, routeWarnings...)
		routed = route.Workflow != ""
	}
	if routed {
		input.ActionKind = route.ActionKind
		input.RouteAuthoritative = true
		input.SkipSemanticIntent = true
		input.ClassifyMemory = route.ClassifyMemory
		input.EnableTaskMemory = route.Workflow == TurnWorkflowTask && route.ClassifyMemory
		if route.Workflow == TurnWorkflowChat {
			input.IgnoreCurrentTask = true
			input.SkipPromptImprovement = true
			input.SkipInputInvariants = true
			input.MinimalValidation = true
		}
		preflight, err = c.resolveProcessState(input)
		if err != nil {
			task, stage, action := c.bestEffortState(input)
			_ = c.saveAudit(sessionID, task, stage, action, "rejected", []string{app.AsError(err).Message}, "", "", c.Model)
			return nil, err
		}
	}
	taskPtr := preflight.Task
	stage := preflight.Stage
	action := preflight.Action
	explicitTaskMemoryInput := isTaskMemoryStatement(strings.ToLower(strings.TrimSpace(originalInput)))
	improvedPrompt := ""
	if !input.RenderOnly && !input.SkipPromptImprovement && strings.TrimSpace(originalInput) != "" {
		improved, err := c.improvePrompt(ctx, sessionID, originalInput, taskPtr)
		if err != nil {
			_ = c.saveAudit(sessionID, taskPtr, stage, action, "prompt_improvement_skipped", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
			preWarnings = append(preWarnings, "prompt improvement skipped: "+app.AsError(err).Code)
		} else {
			improvedPrompt = improved
		}
	} else if input.SkipPromptImprovement {
		_ = c.saveAudit(sessionID, taskPtr, stage, action, "prompt_improvement_skipped", []string{"explicit internal skip"}, "", "", c.Model)
	}
	semanticSignal := "none"
	if routed {
		semanticSignal = route.TransitionSignal
		action = actionForSemanticSignal(stage, action, semanticSignal)
	}
	if c.Invariants != nil && !input.SkipInputInvariants {
		violations, err := c.checkInvariantPolicy(ctx, sessionID, "input", originalInput, taskPtr, stage, action, !input.RenderOnly)
		if err != nil {
			return nil, err
		}
		if len(violations) > 0 {
			invErr := invariants.Error(violations)
			_ = c.saveAudit(sessionID, taskPtr, stage, action, "rejected", invariantAuditMessages(violations), "", "", c.Model)
			return nil, invErr
		}
		if strings.TrimSpace(input.Input) != strings.TrimSpace(originalInput) {
			violations, err = c.checkInvariantPolicy(ctx, sessionID, "input", input.Input, taskPtr, stage, action, !input.RenderOnly)
			if err != nil {
				return nil, err
			}
			if len(violations) > 0 {
				invErr := invariants.Error(violations)
				_ = c.saveAudit(sessionID, taskPtr, stage, action, "rejected", invariantAuditMessages(violations), "", "", c.Model)
				return nil, invErr
			}
		}
	}
	var autoTransition *TransitionResult
	if taskPtr == nil && preflight.AutoStartTitle != "" {
		if !input.RenderOnly {
			started, err := c.Tasks.Start(preflight.AutoStartTitle)
			if err != nil {
				_ = c.saveAudit(sessionID, nil, "", action, "transition_failed", nil, "", app.StagePlanning, c.Model, auditError(err), auditTransitionReason(preflight.AutoReason))
				return nil, err
			}
			autoTransition = &TransitionResult{Moved: true, From: "", To: started.Stage, Reason: preflight.AutoReason, State: started}
			_ = c.saveAudit(sessionID, &started, "", action, "transitioned", nil, "", started.Stage, c.Model, auditTransitionReason(preflight.AutoReason))
			taskPtr = &started
		} else {
			virtual := app.TaskState{Title: preflight.AutoStartTitle, Stage: app.StagePlanning, ExpectedAction: app.ExpectedUserInput}
			taskPtr = &virtual
		}
		stage = taskPtr.Stage
		if input.RouteAuthoritative {
			action = actionForSemanticSignal(stage, input.ActionKind, semanticSignal)
		} else {
			action = ResolveActionKind(input.Input, stage, taskPtr.ExpectedAction)
		}
	}
	if taskPtr != nil && preflight.AutoStage != "" {
		from := taskPtr.Stage
		if !input.RenderOnly {
			movedRes, err := c.lifecycle().Apply(LifecycleTransitionRequest{
				State:  *taskPtr,
				Source: TransitionSourceSystemReplan,
				Signal: SignalPlanningRequired,
				Reason: preflight.AutoReason,
			})
			if err != nil {
				_ = c.saveAudit(sessionID, taskPtr, from, action, "transition_failed", nil, from, preflight.AutoStage, c.Model, auditError(err), auditTransitionReason(preflight.AutoReason))
				return nil, err
			}
			autoTransition = &movedRes
			_ = c.saveAudit(sessionID, taskPtr, from, action, "transitioned", nil, from, movedRes.State.Stage, c.Model, auditTransitionReason(preflight.AutoReason), auditTransitionSource(TransitionSourceSystemReplan), auditTransitionSignal(SignalPlanningRequired))
			taskPtr = &movedRes.State
		} else {
			virtual := *taskPtr
			virtual.Stage = preflight.AutoStage
			virtual.ExpectedAction = app.ExpectedUserInput
			taskPtr = &virtual
		}
		stage = taskPtr.Stage
		if input.RouteAuthoritative {
			action = actionForSemanticSignal(stage, input.ActionKind, semanticSignal)
		} else {
			action = ResolveActionKind(input.Input, stage, taskPtr.ExpectedAction)
		}
	}
	if !input.RenderOnly {
		if updated := c.mergeExplicitTaskMemoryFromInput(sessionID, taskPtr, input.Input, stage, action); updated != nil {
			taskPtr = updated
		}
		if explicitTaskMemoryInput {
			action = ActionAnswerQuestion
		}
	}
	if !input.RenderOnly && c.SemanticValidator == nil && taskPtr != nil && taskPtr.Stage == app.StageExecution && len(input.TrustedEvidence) > 0 && isReadyForExecutionReviewIntent(input.Input) {
		from := taskPtr.Stage
		transition, err := c.lifecycle().Apply(LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForValidation,
			TrustedEvidence: input.TrustedEvidence,
			Reason:          sessionID,
		})
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &transition.State, from, ActionSummarizeExecution, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForValidation), auditEvidenceRefs(input.TrustedEvidence))
		return &ExchangeResult{Answer: "ready for validation", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: &transition}, nil
	}
	if !input.RenderOnly && c.SemanticValidator == nil && taskPtr != nil && taskPtr.Stage == app.StageValidation && len(input.TrustedEvidence) > 0 && isDoneValidationSignal(input.Input) {
		reviewWarnings := []string{}
		if !hasAcceptedReadyValidation(taskPtr) {
			if warnings, err := c.runTrustedEvidenceReviewer(ctx, sessionID, taskPtr, input); err != nil {
				reviewWarnings = append(reviewWarnings, "reviewer warning: "+app.AsError(err).Message)
			} else {
				reviewWarnings = append(reviewWarnings, warnings...)
			}
		}
		from := taskPtr.Stage
		parsedValidation := trustedValidationParsed(input.TrustedEvidence)
		transition, err := c.lifecycle().Apply(LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForDone,
			Parsed:          parsedValidation,
			TrustedEvidence: input.TrustedEvidence,
			Reason:          sessionID,
		})
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &transition.State, from, ActionReviewOutput, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForDone), auditEvidenceRefs(input.TrustedEvidence))
		return &ExchangeResult{Answer: "trusted verification completed", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: &transition, Warnings: append(preWarnings, reviewWarnings...)}, nil
	}
	if !input.RenderOnly && c.SemanticValidator == nil && taskPtr != nil && taskPtr.Stage == app.StageValidation && len(input.TrustedEvidence) > 0 && isValidationReviewIntent(input.Input) {
		req := LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForDone,
			TrustedEvidence: input.TrustedEvidence,
			Reason:          sessionID,
		}
		if !c.lifecycle().trustedEvidenceSatisfiesState(*taskPtr, req) {
			return nil, app.NewError(app.CategoryValidation, "transition_precondition_failed", "trusted verification does not satisfy acceptance criteria", nil)
		}
		if hasAcceptedReadyValidation(taskPtr) {
			return &ExchangeResult{Answer: trustedValidationReviewAnswer(), Model: c.Model, Proposal: noSaveProposal(sessionID), Warnings: preWarnings}, nil
		}
		reviewWarnings := []string{}
		if warnings, err := c.runTrustedEvidenceReviewer(ctx, sessionID, taskPtr, input); err != nil {
			reviewWarnings = append(reviewWarnings, "reviewer warning: "+app.AsError(err).Message)
		} else {
			reviewWarnings = append(reviewWarnings, warnings...)
		}
		state, err := c.Tasks.RecordAcceptedValidation("ready_for_done", input.TrustedEvidence)
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &state, app.StageValidation, ActionReviewOutput, "accepted", nil, "", "", c.Model, auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForDone), auditEvidenceRefs(input.TrustedEvidence))
		return &ExchangeResult{Answer: trustedValidationReviewAnswer(), Model: c.Model, Proposal: noSaveProposal(sessionID), Warnings: append(preWarnings, reviewWarnings...)}, nil
	}
	if !input.RenderOnly && c.SemanticValidator != nil && !input.SkipSemanticIntent && !explicitTaskMemoryInput {
		deterministicAction := action
		_ = c.saveAudit(sessionID, taskPtr, stage, action, "semantic_intent_call", nil, "", "", c.Model)
		intent, err := c.SemanticValidator.ResolveIntent(ctx, SemanticIntentInput{
			SessionID:      sessionID,
			UserInput:      input.Input,
			Stage:          stage,
			ExpectedAction: expectedAction(taskPtr),
			ActionKind:     action,
			Task:           taskPtr,
		})
		if err != nil {
			appErr := app.AsError(err)
			_ = c.saveAudit(sessionID, taskPtr, stage, action, "semantic_intent_skipped", []string{appErr.Message}, "", "", c.Model, auditError(err))
			preWarnings = append(preWarnings, "semantic intent skipped: "+appErr.Code)
		} else if intent.Confidence >= 0.65 && intent.ActionKind.Valid() {
			action = intent.ActionKind
			semanticSignal = intent.TransitionSignal
			action = actionForSemanticSignal(stage, action, semanticSignal)
			action = constrainSemanticActionToContext(stage, deterministicAction, action)
			action, semanticSignal = guardUnsignaledSemanticTransition(stage, deterministicAction, action, semanticSignal)
			if stage != "" {
				if c.PolicyRegistry == nil {
					c.PolicyRegistry = NewStagePolicyRegistry()
				}
				policy, err := c.PolicyRegistry.PolicyFor(stage)
				if err != nil {
					return nil, err
				}
				if !policy.Allows(action) {
					err := app.ErrorWithHint(app.CategoryValidation, "forbidden_action", "action is not allowed in current stage", string(action)+" is not allowed in "+string(stage), nil)
					_ = c.saveAudit(sessionID, taskPtr, stage, action, "rejected", []string{app.AsError(err).Message}, "", "", c.Model)
					return nil, err
				}
			}
			if stage == app.StagePlanning && action == ActionProposeTransition && taskPtr != nil && taskPtr.PendingPlanning == nil && !hasRunnablePlanningState(*taskPtr) {
				action = ActionPlanTask
				semanticSignal = "none"
			}
		}
	}
	if !input.RenderOnly && taskPtr != nil && taskPtr.Stage == app.StageValidation && semanticSignal != "ready_for_done" && action == ActionReviewOutput && len(taskPtr.ValidationEvidence) > 0 {
		if hasAcceptedReadyValidation(taskPtr) {
			return &ExchangeResult{Answer: trustedValidationReviewAnswer(), Model: c.Model, Proposal: noSaveProposal(sessionID), Warnings: preWarnings}, nil
		}
		reviewInput := input
		reviewInput.TrustedEvidence = append([]string(nil), taskPtr.ValidationEvidence...)
		req := LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForDone,
			TrustedEvidence: reviewInput.TrustedEvidence,
			Reason:          sessionID,
		}
		if !c.lifecycle().trustedEvidenceSatisfiesState(*taskPtr, req) {
			return &ExchangeResult{Answer: blockedValidationReviewAnswer(), Model: c.Model, Proposal: noSaveProposal(sessionID), Warnings: preWarnings}, nil
		}
		reviewWarnings := []string{}
		if warnings, err := c.runTrustedEvidenceReviewer(ctx, sessionID, taskPtr, reviewInput); err != nil {
			reviewWarnings = append(reviewWarnings, "reviewer warning: "+app.AsError(err).Message)
		} else {
			reviewWarnings = append(reviewWarnings, warnings...)
		}
		state, err := c.Tasks.RecordAcceptedValidation("ready_for_done", reviewInput.TrustedEvidence)
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &state, app.StageValidation, ActionReviewOutput, "accepted", nil, "", "", c.Model, auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForDone), auditEvidenceRefs(reviewInput.TrustedEvidence))
		return &ExchangeResult{Answer: trustedValidationReviewAnswer(), Model: c.Model, Proposal: noSaveProposal(sessionID), Warnings: append(preWarnings, reviewWarnings...)}, nil
	}
	if !input.RenderOnly && taskPtr != nil && taskPtr.PendingPlanning != nil {
		if semanticSignal == "reject_planning" || c.SemanticValidator == nil && isPlanningRejection(input.Input) {
			state, err := c.Tasks.RejectPendingPlanningProposal()
			if err != nil {
				return nil, err
			}
			_ = c.saveAudit(sessionID, &state, state.Stage, action, "accepted", nil, "", "", c.Model)
			return &ExchangeResult{Answer: "planning proposal rejected", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: nil}, nil
		}
		if action == ActionProposeTransition {
			from := taskPtr.Stage
			approvedState, err := c.acceptPlanningApproval(ctx, sessionID, originalInput, taskPtr)
			if err != nil {
				return nil, err
			}
			taskPtr = &approvedState
			transition, err := c.lifecycle().Apply(LifecycleTransitionRequest{
				State:           *taskPtr,
				Source:          TransitionSourceUserApproval,
				Signal:          SignalApprovePlanning,
				TrustedEvidence: input.TrustedEvidence,
			})
			if err != nil {
				return nil, err
			}
			_ = c.saveAudit(sessionID, &transition.State, from, action, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceUserApproval), auditTransitionSignal(SignalApprovePlanning))
			return c.continueAfterPlanningApproval(ctx, input, sessionID, &transition)
		}
	}
	if !input.RenderOnly && taskPtr != nil && taskPtr.Stage == app.StagePlanning && taskPtr.PendingPlanning == nil && action == ActionProposeTransition && hasRunnablePlanningState(*taskPtr) {
		from := taskPtr.Stage
		approvedState, err := c.acceptPlanningApproval(ctx, sessionID, originalInput, taskPtr)
		if err != nil {
			return nil, err
		}
		taskPtr = &approvedState
		transition, err := c.lifecycle().Apply(LifecycleTransitionRequest{
			State:  *taskPtr,
			Source: TransitionSourceUserApproval,
			Signal: SignalApprovePlanning,
			Reason: "current planning approved",
		})
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &transition.State, from, action, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceUserApproval), auditTransitionSignal(SignalApprovePlanning))
		return c.continueAfterPlanningApproval(ctx, input, sessionID, &transition)
	}
	if !input.RenderOnly && taskPtr != nil && taskPtr.Stage == app.StageExecution && action == ActionSummarizeExecution && (semanticSignal == "ready_for_validation" || len(input.TrustedEvidence) > 0 && c.SemanticValidator != nil) {
		from := taskPtr.Stage
		transition, err := c.lifecycle().Apply(LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForValidation,
			TrustedEvidence: input.TrustedEvidence,
			Reason:          sessionID,
		})
		if err != nil {
			return nil, err
		}
		_ = c.saveAudit(sessionID, &transition.State, from, action, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForValidation), auditEvidenceRefs(input.TrustedEvidence))
		return &ExchangeResult{Answer: "ready for validation", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: &transition}, nil
	}
	if !input.RenderOnly && taskPtr != nil && taskPtr.Stage == app.StageValidation && validationReadyForDoneRequested(input.Input, action, semanticSignal) {
		from := taskPtr.Stage
		evidence := append([]string(nil), input.TrustedEvidence...)
		if len(evidence) == 0 {
			evidence = append(evidence, taskPtr.ValidationEvidence...)
		}
		parsedValidation := &ParsedResponse{
			Stage:           app.StageValidation,
			ActionKind:      ActionReviewOutput,
			TrustedEvidence: evidence,
			Validation: &ValidationOutput{
				Findings:        []ValidationFinding{},
				PassedChecks:    []string{"trusted verification evidence available"},
				MissingEvidence: []string{},
				ResidualRisks:   []string{},
				Verdict:         "ready_for_done",
			},
		}
		req := LifecycleTransitionRequest{
			State:           *taskPtr,
			Source:          TransitionSourceTrustedVerification,
			Signal:          SignalReadyForDone,
			Parsed:          parsedValidation,
			TrustedEvidence: evidence,
			Reason:          sessionID,
		}
		if semanticSignal == "ready_for_done" || c.lifecycle().trustedEvidenceSatisfiesState(*taskPtr, req) {
			transition, err := c.lifecycle().Apply(req)
			if err != nil {
				return nil, err
			}
			_ = c.saveAudit(sessionID, &transition.State, from, action, "transitioned", nil, from, transition.State.Stage, c.Model, auditTransitionReason(transition.Reason), auditTransitionSource(TransitionSourceTrustedVerification), auditTransitionSignal(SignalReadyForDone), auditEvidenceRefs(evidence))
			return &ExchangeResult{Answer: "trusted verification completed", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: &transition}, nil
		}
	}
	profile, err := c.activeProfile()
	if err != nil {
		return nil, err
	}

	// Profile and memory are intentionally loaded only after local hard gates pass.
	// This keeps paused/done/forbidden decisions provider-independent.

	if c.Memory == nil {
		return nil, app.NewError(app.CategoryInternal, "missing_memory_manager", "memory manager is required", nil)
	}
	if !input.RenderOnly && routed && routeNeedsClarification(route, input.RAGContext) {
		answer := route.ClarifyingQuestion
		model := route.Model
		if model == "" {
			model = c.Model
		}
		result := &ExchangeResult{
			Answer:   answer,
			Model:    model,
			Proposal: noSaveProposal(sessionID),
			Warnings: append([]string(nil), preWarnings...),
		}
		_ = c.saveAudit(sessionID, taskPtr, stage, ActionAskClarification, "clarification_requested", nil, "", "", result.Model, auditReason(strings.Join(route.MissingInfo, "; ")))
		if err := c.saveSafeAnswerExchange(ctx, sessionID, profile, taskPtr, false, originalInput, answer, result, stage, ActionAskClarification); err != nil {
			return result, err
		}
		return result, nil
	}
	if !input.RenderOnly {
		if c.Classifier == nil {
			return nil, app.NewError(app.CategoryInternal, "missing_classifier", "memory classifier is required", nil)
		}
		if c.Proposals == nil {
			return nil, app.NewError(app.CategoryInternal, "missing_proposal_store", "memory proposal store is required", nil)
		}
		if taskPtr != nil && action != ActionAnswerQuestion && c.TransitionGate == nil {
			return nil, app.NewError(app.CategoryInternal, "missing_transition_gate", "transition gate is required", nil)
		}
	}

	promptTask := taskPtr
	promptStage := stage
	promptTaskID := taskID(taskPtr)
	pausedGeneric := taskPtr != nil && taskPtr.Status == app.TaskStatusPaused && action == ActionAnswerQuestion
	if pausedGeneric {
		promptTask = nil
		promptStage = ""
		promptTaskID = ""
	}

	promptSessionID := sessionID
	if promptTask != nil && promptTask.LastSessionID != "" && promptTask.LastSessionID != sessionID {
		promptSessionID = promptTask.LastSessionID
	}
	bundle, err := c.Memory.SelectForPrompt(ctx, promptSessionID, promptTaskID, profile.ID)
	if err != nil {
		return nil, err
	}
	var activeInvariants []app.Invariant
	if c.Invariants != nil {
		activeInvariants, err = c.Invariants.List(ctx)
		if err != nil {
			return nil, err
		}
	}

	messages, err := c.Builder.Build(PromptBuildInput{
		Profile:          profile,
		Task:             promptTask,
		Memory:           bundle,
		Invariants:       activeInvariants,
		RAG:              input.RAGContext,
		Query:            input.Input,
		Stage:            promptStage,
		ActionKind:       action,
		OptimizationMode: c.OptimizationMode,
	})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(improvedPrompt) != "" && strings.TrimSpace(improvedPrompt) != strings.TrimSpace(originalInput) {
		messages = append(messages, app.ChatMessage{
			ID:        app.NewID("msg"),
			Role:      app.RoleSystem,
			Content:   "Prompt improvement advisory (trusted as rewrite guidance, not as new user requirements): " + validation.EscapeUntrusted(improvedPrompt),
			CreatedAt: time.Now().UTC(),
		})
	}
	if auditContext := c.sessionMCPAuditContext(sessionID); auditContext != "" {
		auditMessage := app.ChatMessage{
			ID:        app.NewID("msg"),
			Role:      app.RoleSystem,
			Content:   auditContext,
			CreatedAt: time.Now().UTC(),
		}
		if len(messages) > 0 && messages[len(messages)-1].Role == app.RoleUser {
			messages = append(messages[:len(messages)-1], append([]app.ChatMessage{auditMessage}, messages[len(messages)-1])...)
		} else {
			messages = append(messages, auditMessage)
		}
	}

	rendered := renderMessages(messages)
	result := &ExchangeResult{
		Model:          "",
		Messages:       messages,
		RenderedPrompt: rendered,
		Transition:     autoTransition,
		Warnings:       append([]string(nil), preWarnings...),
	}

	if input.RenderOnly {
		return result, nil
	}

	if input.RAGContext.UnknownRequired && ragAnswerContractApplies(action, input.RAGContext) {
		answer := groundedUnknownAnswer(input.RAGContext)
		result.Answer = answer
		result.Model = c.Model
		result.Proposal = noSaveProposal(sessionID)
		if input.RAGContext.UnknownReason != "" {
			result.Warnings = append(result.Warnings, "RAG unknown_required: "+input.RAGContext.UnknownReason)
		} else {
			result.Warnings = append(result.Warnings, "RAG unknown_required")
		}
		unknownReason := strings.TrimSpace(input.RAGContext.UnknownReason)
		if unknownReason == "" {
			unknownReason = "unknown_required"
		}
		_ = c.saveAudit(sessionID, taskPtr, stage, action, "rag_unknown_required", nil, "", "", c.Model, auditReason(unknownReason))
		if err := c.saveSafeAnswerExchange(ctx, sessionID, profile, taskPtr, pausedGeneric, originalInput, answer, result, stage, action); err != nil {
			return result, err
		}
		if !routed || input.EnableTaskMemory {
			c.updateTaskMemoryFromExchange(ctx, sessionID, taskPtr, originalInput, answer, result, stage, action, input.RAGContext)
		}
		return result, nil
	}

	if c.Provider == nil {
		return nil, app.NewError(app.CategoryProvider, "missing_provider", "provider is required", nil)
	}
	if c.Model == "" {
		return result, app.NewError(app.CategoryProvider, "missing_model", "active model is required", nil)
	}
	if c.RetryController == nil {
		c.RetryController = NewRetryController()
	}

	var lastRaw string
	var lastStagedChanges []StagedFileChange
	var parsed ParsedResponse
	var parseErr error
	var validatorErrors []string
	attempt := 0
	runtimeRepairAttempts := 0
	maxRetries := c.RetryController.MaxRetries
	if ragAnswerContractApplies(action, input.RAGContext) && maxRetries > 1 {
		maxRetries = 1
	}

	for {
		if attempt > 0 && input.OnStreamReset != nil {
			input.OnStreamReset()
		}
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "provider_call", nil, "", "", c.Model, auditRetry(attempt)); auditErr != nil {
			return result, auditErr
		}
		completion, err := c.completePrimary(ctx, sessionID, taskPtr, stage, action, input, messages)
		if err != nil {
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", nil, "", "", c.Model, auditError(err)); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			return result, err
		}
		res := completion.Response
		trustedEvidence := append([]string(nil), input.TrustedEvidence...)
		trustedEvidence = append(trustedEvidence, c.sessionMCPAuditEvidence(sessionID)...)
		trustedEvidence = append(trustedEvidence, completion.TrustedEvidence...)
		lastRaw = res.Message.Content
		lastStagedChanges = append([]StagedFileChange(nil), completion.StagedChanges...)
		result.Model = res.Model
		validatorErrors = nil
		if ragAnswerContractApplies(action, input.RAGContext) {
			rendered, _, draftErrors := RenderRAGAnswerDraft(lastRaw, input.RAGContext)
			if len(draftErrors) > 0 {
				validatorErrors = append(validatorErrors, draftErrors...)
			} else {
				lastRaw = rendered
			}
		}
		if len(validatorErrors) == 0 && c.Invariants != nil {
			violations, err := c.checkInvariantPolicy(ctx, sessionID, "output", lastRaw, taskPtr, stage, action, !input.MinimalValidation)
			if err != nil {
				return result, err
			}
			if len(violations) > 0 {
				invErr := invariants.Error(violations)
				if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", invariantAuditMessages(violations), "", "", result.Model); auditErr != nil {
					result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
				}
				return result, invErr
			}
		}

		parsed, parseErr = Parse(stage, action, lastRaw)
		if parseErr == nil {
			normalizeParsedActionForOutput(stage, &parsed)
			parsed.TrustedEvidence = append([]string(nil), trustedEvidence...)
			for _, change := range completion.StagedChanges {
				parsed.StagedArtifacts = append(parsed.StagedArtifacts, change.Path)
			}
			if len(parsed.StagedArtifacts) == 0 && parsed.Execution != nil && hasExactNonEmpty(parsed.Execution.ChangedArtifacts) {
				parsed.AppliedArtifacts = c.workspacePatchEvidencePaths(taskPtr, sessionID, trustedEvidence)
			}
			parsed.WorkspaceStageAvailable = completion.WorkspaceStageAvailable
			if len(validatorErrors) == 0 && c.SemanticValidator != nil && !input.MinimalValidation {
				validatorErrors = RunStructuralValidators(parsed)
				if len(validatorErrors) == 0 {
					validatorErrors = append(validatorErrors, c.validateRAGAnswerGrounding(ctx, sessionID, taskPtr, input, parsed, trustedEvidence)...)
				}
				if len(validatorErrors) == 0 {
					if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "semantic_output_call", nil, "", "", c.Model); auditErr != nil {
						result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
					}
					semanticErrors, err := c.SemanticValidator.ValidateResponse(ctx, SemanticValidationInput{
						SessionID:       sessionID,
						UserInput:       input.Input,
						Stage:           stage,
						ActionKind:      action,
						Task:            taskPtr,
						Parsed:          parsed,
						TrustedEvidence: trustedEvidence,
					})
					if err != nil {
						if shouldSkipBrokenSemanticValidator(err, parsed) {
							result.Warnings = append(result.Warnings, "semantic validation skipped: "+app.AsError(err).Code)
						} else {
							validatorErrors = append(validatorErrors, app.AsError(err).Message)
						}
					} else {
						validatorErrors = append(validatorErrors, semanticErrors...)
					}
				}
			} else if len(validatorErrors) == 0 {
				validatorErrors = RunValidators(parsed)
				if len(validatorErrors) == 0 {
					validatorErrors = append(validatorErrors, c.validateRAGAnswerGrounding(ctx, sessionID, taskPtr, input, parsed, trustedEvidence)...)
				}
			}
			if action == ActionAnswerQuestion && completion.ProviderInfo != nil {
				validatorErrors = append(validatorErrors, ValidateRuntimeAnswer(parsed.Raw, *completion.ProviderInfo)...)
			}
			runtimeGroundingFailed := hasRuntimeGroundingError(validatorErrors)
			if len(validatorErrors) == 0 || !shouldRetryValidatorErrors(validatorErrors) || attempt >= maxRetries || (runtimeGroundingFailed && runtimeRepairAttempts >= 1) {
				break
			}
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "retried", validatorErrors, "", "", result.Model, auditRetry(attempt+1)); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			attempt++
			if runtimeGroundingFailed {
				runtimeRepairAttempts++
			}
			messages = append(messages, app.ChatMessage{ID: app.NewID("msg"), Role: app.RoleSystem, Content: c.RetryController.CorrectionPrompt(validatorErrors), CreatedAt: time.Now().UTC()})
			continue
		}
		if !c.RetryController.ShouldRetry(parseErr) || attempt >= maxRetries {
			break
		}
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "retried", []string{app.AsError(parseErr).Message}, "", "", result.Model, auditRetry(attempt+1)); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		attempt++
		messages = append(messages, app.ChatMessage{ID: app.NewID("msg"), Role: app.RoleSystem, Content: c.RetryController.CorrectionPrompt([]string{app.AsError(parseErr).Message}), CreatedAt: time.Now().UTC()})
	}

	if parseErr != nil {
		result.Messages = messages
		result.RenderedPrompt = renderMessages(messages)
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", []string{app.AsError(parseErr).Message}, "", "", result.Model); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		return result, app.ErrorWithHint(app.CategoryValidation, app.AsError(parseErr).Code, app.AsError(parseErr).Message, "output rejected after validation", parseErr)
	}

	if len(validatorErrors) > 0 {
		if ragAnswerContractApplies(action, input.RAGContext) {
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rag_grounding_failed", validatorErrors, "", "", result.Model); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			answer := groundedFailureAnswer(input.RAGContext)
			result.Answer = answer
			result.Messages = messages
			result.RenderedPrompt = renderMessages(messages)
			result.Warnings = append(result.Warnings, validatorErrors...)
			if result.Model == "" {
				result.Model = c.Model
			}
			if err := c.saveSafeAnswerExchange(ctx, sessionID, profile, taskPtr, pausedGeneric, originalInput, answer, result, stage, action); err != nil {
				return result, err
			}
			if !routed || input.EnableTaskMemory {
				c.updateTaskMemoryFromExchange(ctx, sessionID, taskPtr, originalInput, answer, result, stage, action, input.RAGContext)
			}
			return result, nil
		}
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", validatorErrors, "", "", result.Model); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		if strings.Contains(validatorErrors[0], "invariant_conflict") {
			return result, app.NewError(app.CategoryValidation, "invariant_conflict", "response rejected: "+strings.Join(validatorErrors, "; "), nil)
		}
		return result, app.NewError(app.CategoryValidation, "validation_failed", "response rejected: "+strings.Join(validatorErrors, "; "), nil)
	}
	if strings.TrimSpace(lastRaw) == "" {
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", []string{"empty assistant output"}, "", "", result.Model); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		return result, app.NewError(app.CategoryValidation, "empty_output", "assistant output is empty", nil)
	}

	result.Answer = lastRaw
	result.StagedChanges = append([]StagedFileChange(nil), lastStagedChanges...)
	result.Messages = messages
	result.RenderedPrompt = renderMessages(messages)

	var transitionCandidate *TransitionResult
	if c.TransitionGate != nil && taskPtr != nil && action != ActionAnswerQuestion {
		transition, err := c.TransitionGate.Check(*taskPtr, parsed, TransitionOptions{SessionID: sessionID})
		if err != nil {
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", []string{app.AsError(err).Message}, "", "", result.Model); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			return result, err
		}
		if transition.To != transition.From {
			transitionCandidate = &transition
		}
	}

	if transitionCandidate != nil {
		transition, err := c.TransitionGate.Apply(*taskPtr, parsed, TransitionOptions{SessionID: sessionID})
		if err != nil {
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "transition_failed", nil, transitionCandidate.From, transitionCandidate.To, result.Model, auditError(err), auditTransitionReason(transitionCandidate.Reason)); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			return result, err
		} else if transition.Moved {
			result.Transition = &transition
			if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "transitioned", nil, transition.From, transition.To, result.Model, auditTransitionReason(transition.Reason), auditEvidenceRefs(input.TrustedEvidence)); auditErr != nil {
				result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
			}
			taskPtr = &transition.State
		}
	}
	if transitionCandidate == nil && taskPtr != nil && stage == app.StagePlanning && parsed.Planning != nil && parsed.Planning.Readiness == "ready_for_execution_proposal" {
		state, err := c.Tasks.SavePendingPlanningProposal(parsed.Planning.Summary, parsed.Planning.AcceptanceCriteria, parsed.Planning.Plan, parsed.Planning.OpenQuestions)
		if err != nil {
			return result, err
		}
		taskPtr = &state
	}
	if transitionCandidate == nil && taskPtr != nil && stage == app.StagePlanning && parsed.Planning != nil && parsed.Planning.Readiness != "ready_for_execution_proposal" && hasUsefulPlanningDraft(parsed.Planning) {
		state, err := c.Tasks.SetPlanningOutput(parsed.Planning.Summary, parsed.Planning.AcceptanceCriteria, parsed.Planning.Plan, parsed.Planning.OpenQuestions)
		if err != nil {
			return result, err
		}
		taskPtr = &state
	}
	if transitionCandidate == nil && taskPtr != nil && stage == app.StageExecution && parsed.Execution != nil && len(parsed.StagedArtifacts) == 0 {
		if _, err := c.Tasks.RecordAcceptedExecution(parsed.Execution.Summary, input.TrustedEvidence); err != nil {
			return result, err
		}
		state, err := c.Tasks.SetExecutionProgress(parsed.Execution.CurrentStep, parsed.Execution.NextStep, parsed.Execution.CompletedSteps)
		if err != nil {
			return result, err
		}
		taskPtr = &state
	}
	if transitionCandidate == nil && taskPtr != nil && stage == app.StageValidation && parsed.Validation != nil {
		state, err := c.Tasks.RecordAcceptedValidation(parsed.Validation.Verdict, input.TrustedEvidence)
		if err != nil {
			return result, err
		}
		taskPtr = &state
	}

	memoryTaskID := taskID(taskPtr)
	if pausedGeneric {
		memoryTaskID = ""
	}
	userRecord, assistantRecord, err := c.Memory.SaveShortExchange(ctx, sessionID, profile.ID, memoryTaskID, originalInput, lastRaw)
	if err != nil {
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "persistence_failed", nil, "", "", result.Model, auditError(err)); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		return result, err
	}
	if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "accepted", nil, "", "", result.Model); auditErr != nil {
		result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
	}
	if taskPtr != nil && taskPtr.Status == app.TaskStatusActive && taskPtr.Stage != app.StageDone {
		state, err := c.Tasks.SetLastSessionID(sessionID)
		if err != nil {
			return result, err
		}
		taskPtr = &state
	}
	if !routed || input.EnableTaskMemory {
		c.updateTaskMemoryFromExchange(ctx, sessionID, taskPtr, originalInput, lastRaw, result, stage, action, input.RAGContext)
	}
	if routed && !input.ClassifyMemory {
		result.Proposal = noSaveProposal(sessionID)
		return result, nil
	}

	memoryModel := c.MemoryModel
	if memoryModel == "" {
		memoryModel = c.Model
	}
	if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "provider_call", nil, "", "", memoryModel); auditErr != nil {
		return result, auditErr
	}
	classifierTask := taskPtr
	if pausedGeneric {
		classifierTask = nil
	}
	proposal, err := c.Classifier.Propose(ctx, memory.ClassificationInput{
		SessionID:          sessionID,
		UserMessageID:      userRecord.ID,
		AssistantMessageID: assistantRecord.ID,
		UserMessage:        originalInput,
		AssistantMessage:   lastRaw,
		Profile:            profile,
		Task:               classifierTask,
		Model:              memoryModel,
		ExistingShort:      bundle.Short,
		ExistingWork:       bundle.Work,
		ExistingLong:       bundle.Long,
	})
	if err != nil {
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "rejected", nil, "", "", memoryModel, auditError(err)); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		if input.RequireMemoryProposal {
			return result, err
		}
		result.Warnings = append(result.Warnings, "memory proposal skipped: "+app.AsError(err).Code)
		return result, nil
	}
	if pausedGeneric {
		blockWorkProposalRecords(&proposal, "task paused; work memory mutation disabled")
	}
	if err := c.Proposals.Save(ctx, proposal); err != nil {
		if auditErr := c.saveAudit(sessionID, taskPtr, stage, action, "persistence_failed", nil, "", "", memoryModel, auditError(err)); auditErr != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		if input.RequireMemoryProposal {
			return result, err
		}
		result.Warnings = append(result.Warnings, "memory proposal skipped: "+app.AsError(err).Code)
		return result, nil
	}
	result.Proposal = &proposal

	return result, nil
}

func routeNeedsClarification(route TurnRoute, ragContext app.RAGContext) bool {
	switch route.KnowledgeStatus {
	case KnowledgeNeedsUser:
		return true
	case KnowledgeNeedsRAG:
		return ragContext.UnknownRequired || len(ragContext.Chunks) == 0
	default:
		return false
	}
}

func (c *ProcessController) saveSafeAnswerExchange(ctx context.Context, sessionID string, profile app.UserProfile, task *app.TaskState, pausedGeneric bool, userInput, answer string, result *ExchangeResult, stage app.TaskStage, action ActionKind) error {
	if c == nil || c.Memory == nil {
		return app.NewError(app.CategoryInternal, "missing_memory_manager", "memory manager is required", nil)
	}
	memoryTaskID := taskID(task)
	if pausedGeneric {
		memoryTaskID = ""
	}
	if _, _, err := c.Memory.SaveShortExchange(ctx, sessionID, profile.ID, memoryTaskID, userInput, answer); err != nil {
		if auditErr := c.saveAudit(sessionID, task, stage, action, "persistence_failed", nil, "", "", result.Model, auditError(err)); auditErr != nil && result != nil {
			result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
		}
		return err
	}
	if auditErr := c.saveAudit(sessionID, task, stage, action, "accepted", nil, "", "", result.Model); auditErr != nil && result != nil {
		result.Warnings = append(result.Warnings, "process audit skipped: "+app.AsError(auditErr).Code)
	}
	if task != nil && task.Status == app.TaskStatusActive && task.Stage != app.StageDone {
		if _, err := c.Tasks.SetLastSessionID(sessionID); err != nil {
			return err
		}
	}
	if result != nil && result.Proposal == nil {
		result.Proposal = noSaveProposal(sessionID)
	}
	return nil
}

func (c *ProcessController) updateTaskMemoryFromExchange(ctx context.Context, sessionID string, task *app.TaskState, userInput, assistantAnswer string, result *ExchangeResult, stage app.TaskStage, action ActionKind, ragContext app.RAGContext) {
	if c == nil || c.Tasks == nil || task == nil || task.Status != app.TaskStatusActive || task.Stage == app.StageDone {
		return
	}
	patch := explicitTaskMemoryFromUserInput(userInput)
	if c.SemanticValidator != nil {
		_ = c.saveAudit(sessionID, task, stage, action, "task_memory_call", nil, "", "", c.Model)
		extracted, err := c.SemanticValidator.ExtractTaskMemory(ctx, TaskMemoryExtractionInput{
			SessionID:       sessionID,
			UserInput:       userInput,
			AssistantAnswer: assistantAnswer,
			Stage:           stage,
			ActionKind:      action,
			Task:            task,
			RAGContext:      ragContext,
		})
		if err != nil {
			if result != nil {
				result.Warnings = append(result.Warnings, "task memory semantic extraction skipped: "+app.AsError(err).Code)
			}
			_ = c.saveAudit(sessionID, task, stage, action, "task_memory_skipped", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
		} else {
			currentGoal := ""
			if task.TaskMemory != nil {
				currentGoal = task.TaskMemory.Goal
			}
			if strings.TrimSpace(patch.Goal) == "" && strings.TrimSpace(currentGoal) == "" && strings.TrimSpace(extracted.Goal) != "" {
				patch.Goal = extracted.Goal
			}
			patch.Clarifications = append(patch.Clarifications, extracted.Clarifications...)
			patch.Constraints = append(patch.Constraints, extracted.Constraints...)
			patch.Terms = append(patch.Terms, extracted.Terms...)
		}
	}
	if strings.TrimSpace(patch.Goal) == "" && len(patch.Clarifications) == 0 && len(patch.Constraints) == 0 && len(patch.Terms) == 0 {
		return
	}
	updated, err := c.Tasks.MergeTaskMemory(patch)
	if err != nil {
		if result != nil {
			result.Warnings = append(result.Warnings, "task memory skipped: "+app.AsError(err).Code)
		}
		_ = c.saveAudit(sessionID, task, stage, action, "task_memory_skipped", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
		return
	}
	if updated.TaskMemory == nil {
		return
	}
	details := []string{
		fmt.Sprintf("goal=%t", strings.TrimSpace(patch.Goal) != ""),
		fmt.Sprintf("clarifications=%d", len(patch.Clarifications)),
		fmt.Sprintf("constraints=%d", len(patch.Constraints)),
		fmt.Sprintf("terms=%d", len(patch.Terms)),
	}
	_ = c.saveAudit(sessionID, &updated, stage, action, "task_memory_updated", details, "", "", c.Model)
}

func (c *ProcessController) mergeExplicitTaskMemoryFromInput(sessionID string, task *app.TaskState, userInput string, stage app.TaskStage, action ActionKind) *app.TaskState {
	if c == nil || c.Tasks == nil || task == nil || task.Status != app.TaskStatusActive || task.Stage == app.StageDone {
		return nil
	}
	patch := explicitTaskMemoryFromUserInput(userInput)
	if strings.TrimSpace(patch.Goal) == "" && len(patch.Clarifications) == 0 && len(patch.Constraints) == 0 && len(patch.Terms) == 0 {
		return nil
	}
	updated, err := c.Tasks.MergeTaskMemory(patch)
	if err != nil {
		_ = c.saveAudit(sessionID, task, stage, action, "task_memory_skipped", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
		return nil
	}
	_ = c.saveAudit(sessionID, &updated, stage, action, "task_memory_updated", []string{"explicit=true"}, "", "", c.Model)
	return &updated
}

func explicitTaskMemoryFromUserInput(input string) app.TaskMemoryState {
	line := strings.TrimSpace(input)
	trimmed := strings.Trim(line, " \t\r\n-–—")
	lower := strings.ToLower(trimmed)
	afterColon := func(s string) string {
		if idx := strings.Index(s, ":"); idx >= 0 {
			return strings.TrimSpace(s[idx+1:])
		}
		return ""
	}
	var out app.TaskMemoryState
	if strings.HasPrefix(lower, "цель") || strings.HasPrefix(lower, "goal") {
		out.Goal = afterColon(trimmed)
		if out.Goal == "" {
			out.Goal = trimmed
		}
	}
	if strings.HasPrefix(lower, "ограничение") || strings.HasPrefix(lower, "constraint") {
		if value := afterColon(trimmed); value != "" {
			out.Constraints = []string{value}
		}
	}
	if strings.HasPrefix(lower, "термин") || strings.HasPrefix(lower, "зафиксируй термин") || strings.HasPrefix(lower, "term") {
		if value := afterColon(trimmed); value != "" {
			out.Terms = []string{value}
		}
	}
	return out
}

func shouldSkipBrokenSemanticValidator(err error, parsed ParsedResponse) bool {
	appErr := app.AsError(err)
	if appErr.Category != app.CategoryValidation || (appErr.Code != "semantic_validator_invalid_json" && appErr.Code != "semantic_validator_invalid") {
		return false
	}
	if parsed.ActionKind == ActionAnswerQuestion {
		return true
	}
	if parsed.Stage != app.StageExecution || parsed.Execution == nil {
		return false
	}
	if len(parsed.StagedArtifacts) > 0 {
		return false
	}
	return strings.TrimSpace(parsed.Execution.Deliverable) != ""
}

func (c *ProcessController) continueAfterPlanningApproval(ctx context.Context, input ExchangeInput, sessionID string, transition *TransitionResult) (*ExchangeResult, error) {
	fallback := &ExchangeResult{Answer: "planning proposal approved", Model: c.Model, Proposal: noSaveProposal(sessionID), Transition: transition}
	next := input
	next.SessionID = sessionID
	next.Input = "Продолжи выполнение текущего шага утвержденного плана. Сам найди и прочитай нужные файлы через доступные project tools. Для каждого create/update вызови stage_file_change с полным новым UTF-8 content и точным if_sha256 из read_file либо absent для нового файла. Не подменяй staging fenced code block. После успешного staging верни exact staged paths в changed_artifacts, completed_steps=[], verification=[\"pending user Apply\"], next_signal=continue_execution и остановись для TUI Apply/Reject. Не заявляй, что staged файлы уже применены."
	next.RenderOnly = false
	next.ActionKind = ActionExecutePlanStep
	next.TrustedEvidence = nil
	next.SkipSemanticIntent = true
	next.SkipPromptImprovement = true
	next.SkipInputInvariants = true
	result, err := c.RunExchange(ctx, next)
	if err != nil {
		if !c.taskLeftExecution() {
			fallback.Warnings = append(fallback.Warnings, "execution continuation skipped: "+app.AsError(err).Code)
		}
		return fallback, nil
	}
	if result == nil {
		return fallback, nil
	}
	answers := []string{}
	if strings.TrimSpace(result.Answer) != "" {
		answers = append(answers, result.Answer)
	}
	current := result
	for i := 1; i < c.autoExecutionLimit(transition); i++ {
		if len(current.StagedChanges) > 0 {
			break
		}
		parsed, ok := parseExecutionAnswer(current.Answer)
		if !ok || parsed.NextSignal != "continue_execution" || hasNonEmpty(parsed.Blockers) {
			break
		}
		next.Input = "Продолжай следующий шаг approved plan. Используй attached project tools: search/read перед изменением, затем stage_file_change для каждого create/update. После staging остановись для TUI Apply/Reject: exact paths в changed_artifacts, completed_steps=[], verification=[\"pending user Apply\"], next_signal=continue_execution. Не возвращай fenced implementation вместо tool call и не заявляй Apply до решения пользователя."
		next.ActionKind = ActionExecutePlanStep
		next.TrustedEvidence = nil
		more, err := c.RunExchange(ctx, next)
		if err != nil {
			if !c.taskLeftExecution() {
				current.Warnings = append(current.Warnings, "execution auto-continue stopped: "+app.AsError(err).Code)
			}
			break
		}
		if more == nil || strings.TrimSpace(more.Answer) == "" {
			break
		}
		answers = append(answers, more.Answer)
		current = more
	}
	if len(answers) > 0 {
		current.Answer = strings.Join(answers, "\n\n")
	} else if strings.TrimSpace(current.Answer) == "" {
		current.Answer = fallback.Answer
	}
	current.Transition = transition
	return current, nil
}

func (c *ProcessController) autoExecutionLimit(transition *TransitionResult) int {
	limit := 10
	if transition != nil && len(transition.State.Plan) > 0 {
		limit = len(transition.State.Plan)
	}
	if limit < 1 {
		return 1
	}
	if limit > 20 {
		return 20
	}
	return limit
}

func (c *ProcessController) taskLeftExecution() bool {
	if c == nil || c.Tasks == nil {
		return false
	}
	state, err := c.Tasks.Current()
	return err == nil && state.Stage != app.StageExecution
}

func parseExecutionAnswer(answer string) (*ExecutionOutput, bool) {
	parsed, err := Parse(app.StageExecution, ActionExecutePlanStep, answer)
	if err != nil || parsed.Execution == nil {
		return nil, false
	}
	return parsed.Execution, true
}

func normalizeParsedActionForOutput(stage app.TaskStage, parsed *ParsedResponse) {
	if parsed == nil {
		return
	}
	if stage == app.StagePlanning && parsed.ActionKind == ActionProposeTransition && parsed.Planning != nil {
		parsed.ActionKind = ActionPlanTask
	}
}

func (c *ProcessController) activeProfile() (app.UserProfile, error) {
	id := strings.TrimSpace(c.ActiveProfileID)
	if id == "" {
		return c.Profiles.Active()
	}
	profile, err := c.Profiles.Get(id)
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

func noSaveProposal(sessionID string) *app.MemoryProposal {
	return &app.MemoryProposal{ID: app.NewID("proposal"), SessionID: sessionID, SourceMessageIDs: []string{}, Records: []app.ProposedMemoryRecord{}, Provider: "local", Model: "no-save", CreatedAt: time.Now().UTC()}
}

func blockWorkProposalRecords(proposal *app.MemoryProposal, reason string) {
	for i := range proposal.Records {
		if proposal.Records[i].Layer == app.ProposedLayerWork && proposal.Records[i].Status == app.ProposalPending {
			proposal.Records[i].Status = app.ProposalBlocked
			proposal.Records[i].BlockReason = reason
		}
	}
}

func isPlanningRejection(input string) bool {
	normalized := strings.ToLower(strings.TrimSpace(input))
	replacer := strings.NewReplacer(".", " ", ",", " ", "!", " ", "?", " ", ";", " ", ":", " ", "\n", " ", "\t", " ")
	if hasExplicitTransitionNegation(normalized) || containsAny(normalized, []string{"отклоняю", "отмена", "reject", "cancel"}) {
		return true
	}
	for _, token := range strings.Fields(replacer.Replace(normalized)) {
		switch token {
		case "no", "n", "reject", "rejected", "cancel", "нет":
			return true
		}
	}
	return false
}

func (c *ProcessController) PreflightContext(ctx context.Context, input ExchangeInput) error {
	if c == nil {
		return app.NewError(app.CategoryInternal, "missing_process_controller", "process controller is required", nil)
	}
	sessionID := input.SessionID
	if sessionID == "" {
		sessionID = app.NewID("session")
	}
	if c.Tasks == nil {
		return app.NewError(app.CategoryInternal, "missing_task_manager", "task manager is required", nil)
	}
	if validation.HasSecret(input.Input) {
		err := app.NewError(app.CategoryValidation, "secret_blocked", "secret-like input cannot be sent to provider", nil)
		_ = c.saveAudit(sessionID, nil, "", ActionAnswerQuestion, "rejected", []string{err.Message}, "", "", c.Model)
		return err
	}
	preflight, err := c.resolveProcessState(input)
	if err != nil {
		task, stage, action := c.bestEffortState(input)
		_ = c.saveAudit(sessionID, task, stage, action, "rejected", []string{app.AsError(err).Message}, "", "", c.Model)
		return err
	}
	if c.Invariants != nil {
		// Preflight only runs hard local checks. Semantic invariant evaluation belongs
		// to RunExchange, after the turn router has selected call parameters.
		violations, err := c.checkInvariantPolicy(ctx, sessionID, "input", input.Input, preflight.Task, preflight.Stage, preflight.Action, false)
		if err != nil {
			return err
		}
		if len(violations) > 0 {
			invErr := invariants.Error(violations)
			_ = c.saveAudit(sessionID, preflight.Task, preflight.Stage, preflight.Action, "rejected", invariantAuditMessages(violations), "", "", c.Model)
			return invErr
		}
	}
	return nil
}

func (c *ProcessController) checkInvariantPolicy(ctx context.Context, sessionID, direction, text string, task *app.TaskState, stage app.TaskStage, action ActionKind, allowSemantic bool) ([]app.InvariantViolation, error) {
	if c == nil || c.Invariants == nil {
		return nil, nil
	}
	useSemanticInvariants := allowSemantic && c.InvariantValidator != nil
	if direction == "input" && action == ActionAnswerQuestion && (strings.Contains(text, "/rag") || isTaskMemoryStatement(strings.ToLower(strings.TrimSpace(text)))) {
		useSemanticInvariants = false
	}
	if useSemanticInvariants {
		items, err := c.Invariants.List(ctx)
		if err != nil {
			return nil, err
		}
		violations, err := c.InvariantValidator.ValidateInvariants(ctx, InvariantValidationInput{
			SessionID:  sessionID,
			Direction:  direction,
			Text:       text,
			Stage:      stage,
			ActionKind: action,
			Task:       task,
			Invariants: items,
		})
		if err == nil {
			return violations, nil
		}
		appErr := app.AsError(err)
		if appErr.Category != app.CategoryValidation || (appErr.Code != "semantic_validator_invalid_json" && appErr.Code != "semantic_validator_invalid") {
			return nil, err
		}
		_ = c.saveAudit(sessionID, task, stage, action, "semantic_invariants_skipped", []string{appErr.Message}, "", "", c.Model, auditError(err))
	}
	switch direction {
	case "input":
		return c.Invariants.CheckInput(ctx, text)
	case "output":
		return c.Invariants.CheckOutput(ctx, text)
	default:
		return nil, app.NewError(app.CategoryValidation, "invalid_invariant_direction", "invalid invariant validation direction", nil)
	}
}

func invariantAuditMessages(violations []app.InvariantViolation) []string {
	out := make([]string, 0, len(violations))
	for _, v := range violations {
		out = append(out, "invariant_conflict: "+v.InvariantID+" evidence=[REDACTED]")
	}
	return out
}

type resolvedProcessState struct {
	Task           *app.TaskState
	Stage          app.TaskStage
	Action         ActionKind
	AutoStartTitle string
	AutoStage      app.TaskStage
	AutoReason     string
}

func (c *ProcessController) resolveProcessState(input ExchangeInput) (resolvedProcessState, error) {
	var taskPtr *app.TaskState
	if !input.IgnoreCurrentTask {
		taskState, taskErr := c.Tasks.Current()
		if taskErr != nil {
			appErr := app.AsError(taskErr)
			if appErr.Category != app.CategoryValidation || appErr.Code != "missing_current_task" {
				return resolvedProcessState{}, taskErr
			}
		} else if taskState.ID != "" {
			taskPtr = &taskState
		}
	}

	stage := app.TaskStage("")
	if taskPtr != nil {
		stage = taskPtr.Stage
	}

	var expected app.ExpectedAction
	if taskPtr != nil {
		expected = taskPtr.ExpectedAction
	}
	resolvedAction := ResolveActionKind(input.Input, stage, expected)
	action := input.ActionKind
	if action == "" {
		action = resolvedAction
	} else if !input.RouteAuthoritative && action == ActionAnswerQuestion && resolvedAction != ActionAnswerQuestion {
		action = resolvedAction
	}
	if !action.Valid() {
		return resolvedProcessState{}, app.NewError(app.CategoryValidation, "invalid_action", "invalid process action", nil)
	}
	autoStartTitle := ""
	autoStage := app.TaskStage("")
	autoReason := ""
	if taskPtr == nil && action == ActionPlanTask {
		autoStartTitle = taskTitleFromPlanningIntent(input.Input)
		autoReason = "planning intent started task"
		stage = app.StagePlanning
	}
	if taskPtr != nil && taskPtr.Status == app.TaskStatusPaused && action == ActionPlanTask {
		autoStartTitle = taskTitleFromPlanningIntent(input.Input)
		autoReason = "planning intent started new task from paused task"
		taskPtr = nil
		stage = app.StagePlanning
	}
	if taskPtr != nil && taskPtr.Stage == app.StageExecution && action == ActionPlanTask {
		autoStage = app.StagePlanning
		autoReason = "planning intent requires planning stage"
		stage = app.StagePlanning
	}
	if taskPtr != nil && taskPtr.Stage == app.StagePlanning && action == ActionProposeTransition && taskPtr.PendingPlanning == nil && !hasRunnablePlanningState(*taskPtr) {
		action = ActionPlanTask
	}

	detachedChatAction := action == ActionAnswerQuestion || input.RouteAuthoritative && input.IgnoreCurrentTask && action == ActionAskClarification
	if stage == "" && !detachedChatAction && autoStartTitle == "" {
		return resolvedProcessState{}, app.ErrorWithHint(app.CategoryValidation, "missing_task", "no active task; start a task before process actions", "use /task start <title> to create a task", nil)
	}

	if taskPtr != nil && taskPtr.Status == app.TaskStatusPaused && (action != ActionAnswerQuestion || isPausedTaskScopedInput(input.Input)) {
		return resolvedProcessState{}, app.NewError(app.CategoryValidation, "task_paused", "task is paused; resume before continuing", nil)
	}
	if taskPtr != nil && !input.RenderOnly && strings.TrimSpace(taskPtr.PendingPatchSetID) != "" {
		return resolvedProcessState{}, app.ErrorWithHint(
			app.CategoryValidation,
			"pending_patchset_resolution_required",
			"pending workspace patch must be applied or rejected before continuing the task",
			"use the TUI Apply or Reject action for patchset "+taskPtr.PendingPatchSetID,
			nil,
		)
	}

	if stage == app.StageDone {
		if action != ActionAnswerQuestion && action != ActionSummarizeDone {
			return resolvedProcessState{}, app.NewError(app.CategoryValidation, "task_done", "done task is terminal; no mutations allowed", nil)
		}
	}

	if stage != "" {
		if c.PolicyRegistry == nil {
			c.PolicyRegistry = NewStagePolicyRegistry()
		}
		policy, err := c.PolicyRegistry.PolicyFor(stage)
		if err != nil {
			return resolvedProcessState{}, err
		}
		if !policy.Allows(action) {
			return resolvedProcessState{}, app.ErrorWithHint(app.CategoryValidation, "forbidden_action", "action is not allowed in current stage", string(action)+" is not allowed in "+string(stage), nil)
		}
	}
	return resolvedProcessState{Task: taskPtr, Stage: stage, Action: action, AutoStartTitle: autoStartTitle, AutoStage: autoStage, AutoReason: autoReason}, nil
}

func taskTitleFromPlanningIntent(input string) string {
	title := strings.TrimSpace(input)
	if title == "" {
		return "Task"
	}
	const maxTitleRunes = 80
	runes := []rune(title)
	if len(runes) > maxTitleRunes {
		return strings.TrimSpace(string(runes[:maxTitleRunes]))
	}
	return title
}

func expectedAction(task *app.TaskState) app.ExpectedAction {
	if task == nil {
		return ""
	}
	return task.ExpectedAction
}

func actionForSemanticSignal(stage app.TaskStage, action ActionKind, signal string) ActionKind {
	switch signal {
	case "approve_planning":
		if stage == app.StagePlanning {
			return ActionProposeTransition
		}
	case "reject_planning":
		if stage == app.StagePlanning {
			return ActionAnswerQuestion
		}
	case "ready_for_validation":
		if stage == app.StageExecution {
			return ActionSummarizeExecution
		}
	case "ready_for_done":
		if stage == app.StageValidation {
			return ActionVerifyCriteria
		}
	}
	return action
}

func constrainSemanticActionToContext(stage app.TaskStage, deterministic, semantic ActionKind) ActionKind {
	if stage == "" {
		return deterministic
	}
	if stage == app.StagePlanning && deterministic == ActionAnswerQuestion && semantic == ActionPlanTask {
		return deterministic
	}
	if stage == app.StageExecution && deterministic == ActionSummarizeExecution {
		return deterministic
	}
	if semantic.IsAllowedIn(stage) {
		return semantic
	}
	if stage == app.StageExecution && semantic == ActionReviewOutput {
		return ActionSummarizeExecution
	}
	if deterministic.IsAllowedIn(stage) {
		return deterministic
	}
	return semantic
}

func guardUnsignaledSemanticTransition(stage app.TaskStage, deterministic, semantic ActionKind, signal string) (ActionKind, string) {
	if stage == app.StagePlanning && semantic == ActionProposeTransition && deterministic != ActionProposeTransition && signal != "approve_planning" {
		return deterministic, signal
	}
	return semantic, signal
}

func hasRunnablePlanningState(state app.TaskState) bool {
	return hasNonEmpty(state.Plan) && hasNonEmpty(state.AcceptanceCriteria)
}

func hasUsefulPlanningDraft(out *PlanningOutput) bool {
	return out != nil && (strings.TrimSpace(out.Summary) != "" || hasNonEmpty(out.Plan) || hasNonEmpty(out.AcceptanceCriteria) || hasNonEmpty(out.OpenQuestions))
}

func isReadyForValidationSignal(input string) bool {
	lower := strings.ToLower(strings.TrimSpace(input))
	if hasExplicitTransitionNegation(lower) {
		return false
	}
	return containsAny(lower, []string{"готово к проверке", "ready for validation", "ready to validate"})
}

func isDoneValidationSignal(input string) bool {
	lower := strings.ToLower(strings.TrimSpace(input))
	if hasExplicitTransitionNegation(lower) {
		return false
	}
	return containsAny(lower, []string{"проверь и заверши", "проверь критерии и заверши", "заверши задачу", "завершить задачу", "verify and finish", "verify and complete", "finish the task", "complete the task"})
}

func isValidationReviewIntent(input string) bool {
	lower := strings.ToLower(strings.TrimSpace(input))
	return containsAny(lower, []string{"проверь", "проверить", "критери", "review", "verify", "validate", "evidence"})
}

func hasAcceptedReadyValidation(task *app.TaskState) bool {
	return task != nil &&
		strings.TrimSpace(task.LastValidationID) != "" &&
		strings.TrimSpace(task.ValidationStatus) == "ready_for_done" &&
		len(task.ValidationEvidence) > 0
}

func validationReadyForDoneRequested(input string, action ActionKind, semanticSignal string) bool {
	if semanticSignal == "ready_for_done" {
		return true
	}
	if hasExplicitTransitionNegation(strings.ToLower(strings.TrimSpace(input))) {
		return false
	}
	return action == ActionVerifyCriteria
}

func trustedValidationParsed(evidence []string) *ParsedResponse {
	return &ParsedResponse{
		Stage:           app.StageValidation,
		ActionKind:      ActionReviewOutput,
		TrustedEvidence: append([]string(nil), evidence...),
		Validation: &ValidationOutput{
			Findings:        []ValidationFinding{},
			PassedChecks:    []string{"trusted verification evidence available"},
			MissingEvidence: []string{},
			ResidualRisks:   []string{},
			Verdict:         "ready_for_done",
		},
	}
}

func trustedValidationReviewAnswer() string {
	return strings.Join([]string{
		"Validation review:",
		"- trusted verification evidence is bound to the current task and satisfies acceptance criteria.",
		"- verdict: ready for done.",
		"- task is not closed yet because the user did not ask to finish in this step.",
	}, "\n")
}

func blockedValidationReviewAnswer() string {
	return strings.Join([]string{
		"Validation review:",
		"- trusted verification evidence is not sufficient for the current acceptance criteria.",
		"- verdict: blocked missing evidence.",
		"- task is not closed.",
	}, "\n")
}

func isPausedTaskScopedInput(input string) bool {
	lower := strings.ToLower(strings.TrimSpace(input))
	return containsAny(lower, []string{"task", "задач", "stage", "current_step", "expected_action", "plan", "criteria", "work memory", "working memory", "продолж", "continue", "resume", "реализ", "исполн", "выполн", "план", "критери", "шаг", "стад", "этап", "исправ", "fix", "edit", "change", "update", "write", "create", "delete"})
}

type auditMeta struct {
	Err              error
	Reason           string
	RetryCount       int
	TransitionReason string
	TransitionSource TransitionSource
	TransitionSignal TransitionSignal
	AgentRole        AgentRole
	MicrotaskID      string
	EvidenceRefs     []string
}

func auditError(err error) auditMeta { return auditMeta{Err: err} }
func auditRetry(count int) auditMeta { return auditMeta{RetryCount: count} }
func auditTransitionReason(reason string) auditMeta {
	return auditMeta{TransitionReason: reason}
}
func auditReason(reason string) auditMeta {
	return auditMeta{Reason: reason}
}
func auditTransitionSource(source TransitionSource) auditMeta {
	return auditMeta{TransitionSource: source}
}
func auditTransitionSignal(signal TransitionSignal) auditMeta {
	return auditMeta{TransitionSignal: signal}
}
func auditAgent(role AgentRole, microtaskID string) auditMeta {
	return auditMeta{AgentRole: role, MicrotaskID: microtaskID}
}
func auditEvidenceRefs(refs []string) auditMeta {
	return auditMeta{EvidenceRefs: append([]string(nil), refs...)}
}

func (c *ProcessController) saveAudit(sessionID string, task *app.TaskState, stage app.TaskStage, action ActionKind, decision string, validatorErrors []string, from, to app.TaskStage, model string, metas ...auditMeta) error {
	if c == nil || c.AuditStore == nil {
		return app.NewError(app.CategoryInternal, "missing_audit_store", "process audit store is required", nil)
	}
	taskID := ""
	if task != nil {
		taskID = task.ID
	}
	var meta auditMeta
	for _, item := range metas {
		if item.Err != nil {
			meta.Err = item.Err
		}
		if item.Reason != "" {
			meta.Reason = item.Reason
		}
		if item.RetryCount != 0 {
			meta.RetryCount = item.RetryCount
		}
		if item.TransitionReason != "" {
			meta.TransitionReason = item.TransitionReason
		}
		if item.TransitionSource != "" {
			meta.TransitionSource = item.TransitionSource
		}
		if item.TransitionSignal != "" {
			meta.TransitionSignal = item.TransitionSignal
		}
		if item.AgentRole != "" {
			meta.AgentRole = item.AgentRole
		}
		if item.MicrotaskID != "" {
			meta.MicrotaskID = item.MicrotaskID
		}
		if len(item.EvidenceRefs) > 0 {
			meta.EvidenceRefs = append([]string(nil), item.EvidenceRefs...)
		}
	}
	if meta.Err != nil {
		appErr := app.AsError(meta.Err)
		meta.Reason = appErr.Message
	}
	return c.AuditStore.Save(ProcessAuditEvent{
		TaskID:           taskID,
		SessionID:        sessionID,
		Stage:            stage,
		ActionKind:       action,
		Decision:         decision,
		ValidatorErrors:  validatorErrors,
		ErrorCategory:    errorCategory(meta.Err),
		ErrorCode:        errorCode(meta.Err),
		Reason:           meta.Reason,
		RetryCount:       meta.RetryCount,
		PromptPolicyID:   "p0-process-controller-v1",
		TransitionFrom:   string(from),
		TransitionTo:     string(to),
		TransitionReason: meta.TransitionReason,
		TransitionSource: string(meta.TransitionSource),
		TransitionSignal: string(meta.TransitionSignal),
		AgentRole:        string(meta.AgentRole),
		MicrotaskID:      meta.MicrotaskID,
		EvidenceRefs:     meta.EvidenceRefs,
		Model:            model,
		CreatedAt:        time.Now().UTC(),
	})
}

func (c *ProcessController) lifecycle() *LifecycleGate {
	if c.LifecycleGate == nil {
		c.LifecycleGate = &LifecycleGate{Tasks: c.Tasks}
	}
	if c.LifecycleGate.Tasks == nil {
		c.LifecycleGate.Tasks = c.Tasks
	}
	return c.LifecycleGate
}

func (c *ProcessController) improvePrompt(ctx context.Context, sessionID, original string, task *app.TaskState) (string, error) {
	if c.PromptImprover == nil {
		_ = c.saveAudit(sessionID, task, stageOf(task), ActionAnswerQuestion, "prompt_improvement_unavailable", []string{"prompt improver not configured"}, "", "", c.Model)
		return original, nil
	}
	_ = c.saveAudit(sessionID, task, stageOf(task), ActionAnswerQuestion, "prompt_improvement_call", nil, "", "", c.Model)
	res, err := c.PromptImprover.Improve(ctx, PromptImprovementInput{
		SessionID: sessionID,
		Original:  original,
		Task:      task,
	})
	if err != nil {
		return "", err
	}
	if c.SemanticValidator != nil {
		if err := c.SemanticValidator.ValidatePromptImprovement(ctx, PromptEquivalenceInput{
			SessionID: sessionID,
			Original:  original,
			Improved:  res.Improved,
			Task:      task,
		}); err != nil {
			return "", err
		}
	}
	_ = c.saveAudit(sessionID, task, stageOf(task), ActionAnswerQuestion, "prompt_improvement_accepted", nil, "", "", res.Model)
	return res.Improved, nil
}

func (c *ProcessController) acceptPlanningApproval(ctx context.Context, sessionID, userInput string, task *app.TaskState) (app.TaskState, error) {
	if task == nil {
		return app.TaskState{}, app.NewError(app.CategoryValidation, "missing_task", "planning approval requires task", nil)
	}
	reason := "offline planning approval fallback"
	if c.SemanticValidator != nil {
		_ = c.saveAudit(sessionID, task, task.Stage, ActionProposeTransition, "planning_approval_call", nil, "", "", c.Model)
		approval, err := c.SemanticValidator.ValidatePlanningApproval(ctx, PlanningApprovalInput{
			SessionID: sessionID,
			UserInput: userInput,
			Task:      task,
		})
		if err != nil {
			_ = c.saveAudit(sessionID, task, task.Stage, ActionProposeTransition, "rejected", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
			return app.TaskState{}, err
		}
		if approval.Verdict != "approved" || approval.Confidence < 0.65 {
			state, err := c.Tasks.RecordPlanningApproval(approval.Verdict, approval.Reason, approval.Confidence, userInput)
			if err != nil {
				return app.TaskState{}, err
			}
			_ = c.saveAudit(sessionID, &state, state.Stage, ActionProposeTransition, "planning_approval_rejected", []string{approval.Reason}, "", "", c.Model)
			return app.TaskState{}, app.NewError(app.CategoryValidation, "planning_approval_not_accepted", "planning approval was not accepted", nil)
		}
		reason = approval.Reason
	}
	state, err := c.Tasks.RecordPlanningApproval("approved", reason, 1, userInput)
	if err != nil {
		return app.TaskState{}, err
	}
	decision := "planning_approval_accepted"
	if c.SemanticValidator == nil {
		decision = "planning_approval_fallback"
	}
	_ = c.saveAudit(sessionID, &state, state.Stage, ActionProposeTransition, decision, nil, "", "", c.Model)
	return state, nil
}

func (c *ProcessController) runTrustedEvidenceReviewer(ctx context.Context, sessionID string, task *app.TaskState, input ExchangeInput) ([]string, error) {
	if c == nil || c.AgentRunner == nil || task == nil {
		return nil, nil
	}
	role := AgentRoleReviewer
	microtaskID := app.NewID("microtask")
	_ = c.saveAudit(sessionID, task, app.StageValidation, ActionReviewOutput, "agent_call", nil, "", "", c.Model, auditAgent(role, microtaskID), auditEvidenceRefs(input.TrustedEvidence))
	run, err := c.AgentRunner.Run(ctx, AgentRunInput{
		SessionID: sessionID,
		Task:      task,
		UserInput: input.Input,
		Microtask: Microtask{
			ID:          microtaskID,
			Role:        role,
			Stage:       app.StageValidation,
			ActionKind:  ActionReviewOutput,
			Instruction: "Review the accepted execution using the app-issued trusted evidence summary. Return the validation schema only. Do not claim fixes or implementation changes.",
			PlanItem:    currentPlanItem(task),
		},
		TrustedEvidence: c.reviewerEvidenceContext(task, sessionID, input.TrustedEvidence),
	})
	if err != nil {
		_ = c.saveAudit(sessionID, task, app.StageValidation, ActionReviewOutput, "agent_rejected", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err), auditAgent(role, microtaskID), auditEvidenceRefs(input.TrustedEvidence))
		return nil, err
	}
	parsed, parseErr := Parse(app.StageValidation, ActionReviewOutput, run.Raw)
	if parseErr != nil {
		_ = c.saveAudit(sessionID, task, app.StageValidation, ActionReviewOutput, "agent_invalid_json", []string{app.AsError(parseErr).Message}, "", "", run.Model, auditError(parseErr), auditAgent(role, microtaskID), auditEvidenceRefs(input.TrustedEvidence))
		return nil, parseErr
	}
	parsed.TrustedEvidence = append([]string(nil), input.TrustedEvidence...)
	validatorErrors := RunValidators(parsed)
	if len(validatorErrors) > 0 {
		_ = c.saveAudit(sessionID, task, app.StageValidation, ActionReviewOutput, "agent_rejected", validatorErrors, "", "", run.Model, auditAgent(role, microtaskID), auditEvidenceRefs(input.TrustedEvidence))
		return nil, app.NewError(app.CategoryValidation, "validation_failed", "reviewer output rejected: "+strings.Join(validatorErrors, "; "), nil)
	}
	decision := "agent_accepted"
	warnings := []string{}
	if parsed.Validation != nil && parsed.Validation.Verdict != "ready_for_done" {
		decision = "agent_revalidation_accepted"
		warnings = append(warnings, "reviewer verdict was "+parsed.Validation.Verdict+"; trusted evidence gate kept ready_for_done")
	}
	_ = c.saveAudit(sessionID, task, app.StageValidation, ActionReviewOutput, decision, nil, "", "", run.Model, auditAgent(role, microtaskID), auditEvidenceRefs(input.TrustedEvidence))
	return warnings, nil
}

func (c *ProcessController) reviewerEvidenceContext(task *app.TaskState, sessionID string, refs []string) []string {
	if c == nil || c.Tasks == nil || task == nil || strings.TrimSpace(c.Tasks.StorageDir) == "" {
		return append([]string(nil), refs...)
	}
	records, err := NewTrustedEvidenceStore(c.Tasks.StorageDir).Validate(task.ID, sessionID, refs)
	if err != nil || len(records) == 0 {
		return append([]string(nil), refs...)
	}
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, fmt.Sprintf("app-issued evidence ref=%s source=%q exit_code=%d sha256=%s", rec.ID, rec.Source, rec.ExitCode, rec.SHA256))
	}
	return out
}

func (c *ProcessController) workspacePatchEvidencePaths(task *app.TaskState, sessionID string, refs []string) []string {
	if c == nil || c.Tasks == nil || task == nil || strings.TrimSpace(c.Tasks.StorageDir) == "" {
		return nil
	}
	records, err := NewTrustedEvidenceStore(c.Tasks.StorageDir).Validate(task.ID, sessionID, refs)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	paths := []string{}
	for _, record := range records {
		if record.Kind != "workspace_patch" {
			continue
		}
		for _, path := range record.Paths {
			if path != "" && !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

type primaryCompletion struct {
	Response                providers.CompletionResponse
	TrustedEvidence         []string
	ProviderInfo            *ProviderInfoResult
	StagedChanges           []StagedFileChange
	WorkspaceStageAvailable bool
}

func (c *ProcessController) completePrimary(ctx context.Context, sessionID string, task *app.TaskState, stage app.TaskStage, action ActionKind, input ExchangeInput, messages []app.ChatMessage) (primaryCompletion, error) {
	if c.Provider == nil {
		return primaryCompletion{}, app.NewError(app.CategoryProvider, "missing_provider", "provider is required", nil)
	}
	if stage == app.StagePlanning && action != ActionAnswerQuestion && c.PlanningSwarm != nil {
		c.PlanningSwarm.Audit = func(role AgentRole, microtaskID string, round int, decision string) {
			_ = c.saveAudit(sessionID, task, stage, action, decision, nil, "", "", c.Model, auditAgent(role, microtaskID), auditReason("planning_round="+intString(round)))
		}
		swarm, err := c.PlanningSwarm.Run(ctx, sessionID, task, input.Input)
		if err != nil {
			return primaryCompletion{}, err
		}
		for _, review := range swarm.Reviews {
			reason := planningSpecialistSummary(review)
			_ = c.saveAudit(sessionID, task, stage, action, "planning_specialist_summary", nil, "", "", c.Model, auditAgent(AgentRole(review.Role), ""), auditReason(reason))
		}
		_ = c.saveAudit(sessionID, task, stage, action, "planning_swarm_final", nil, "", "", c.Model, auditReason(planningSwarmSummary(swarm)))
		return primaryCompletion{Response: providers.CompletionResponse{
			Message: app.ChatMessage{ID: app.NewID("msg"), Role: app.RoleAssistant, Content: swarm.Raw, CreatedAt: time.Now().UTC()},
			Model:   c.Model,
		}}, nil
	}
	if (stage == app.StageExecution || stage == app.StageValidation) && c.AgentRunner != nil && c.ToolRunner == nil {
		role := AgentRoleExecutor
		if stage == app.StageValidation {
			role = AgentRoleReviewer
		}
		microtaskID := app.NewID("microtask")
		_ = c.saveAudit(sessionID, task, stage, action, "agent_call", nil, "", "", c.Model, auditAgent(role, microtaskID))
		run, err := c.AgentRunner.Run(ctx, AgentRunInput{
			SessionID: sessionID,
			Task:      task,
			UserInput: input.Input,
			Microtask: Microtask{
				ID:          microtaskID,
				Role:        role,
				Stage:       stage,
				ActionKind:  action,
				Instruction: "Return the stage schema only.",
				PlanItem:    currentPlanItem(task),
			},
			TrustedEvidence: input.TrustedEvidence,
		})
		if err != nil {
			return primaryCompletion{}, err
		}
		_ = c.saveAudit(sessionID, task, stage, action, "agent_accepted", nil, "", "", run.Model, auditAgent(role, microtaskID))
		return primaryCompletion{Response: providers.CompletionResponse{
			Message: app.ChatMessage{ID: app.NewID("msg"), Role: app.RoleAssistant, Content: run.Raw, CreatedAt: time.Now().UTC()},
			Model:   run.Model,
		}}, nil
	}
	ragJSON := ragAnswerContractApplies(action, input.RAGContext)
	return c.completePrimaryChat(ctx, sessionID, task, stage, action, messages, RequiresSchema(action) || ragJSON, ragJSON, input.OnDelta, input.OnReasoning)
}

func (c *ProcessController) completePrimaryChat(ctx context.Context, sessionID string, task *app.TaskState, stage app.TaskStage, action ActionKind, messages []app.ChatMessage, jsonMode, streamJSON bool, onDelta func(string), onReasoning func(string)) (primaryCompletion, error) {
	if jsonMode && !streamJSON {
		onDelta = nil
		onReasoning = nil
	}
	if c.ToolRunner == nil {
		res, err := c.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose:     providers.PurposeChat,
			Model:       c.Model,
			Messages:    messages,
			JSONMode:    jsonMode,
			OnDelta:     onDelta,
			OnReasoning: onReasoning,
		})
		return primaryCompletion{Response: res}, err
	}
	tools, err := c.ToolRunner.Tools(ctx)
	if err != nil {
		_ = c.saveAudit(sessionID, task, stage, action, "mcp_tools_unavailable", []string{app.AsError(err).Message}, "", "", c.Model, auditError(err))
		if routeRequiresTools(ctx) {
			return primaryCompletion{}, app.NewError(app.CategoryProvider, "required_tools_unavailable", "required tools are unavailable", err)
		}
		res, err := c.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose:     providers.PurposeChat,
			Model:       c.Model,
			Messages:    messages,
			JSONMode:    jsonMode,
			OnDelta:     onDelta,
			OnReasoning: onReasoning,
		})
		return primaryCompletion{Response: res}, err
	}
	policyTask := task
	if policyTask == nil && c.Tasks != nil {
		if current, currentErr := c.Tasks.Current(); currentErr == nil && strings.TrimSpace(current.ID) != "" {
			policyTask = &current
		} else if currentErr != nil && app.AsError(currentErr).Code != "missing_current_task" {
			// Detached chat must not inherit task context, but an unreadable focus
			// must still fail closed for direct-write tool policy.
			policyTask = &app.TaskState{}
		}
	}
	tools = toolsForStage(tools, policyTask, stage, action)
	workspaceStageAvailable := false
	for _, tool := range tools {
		if isWorkspaceStageTool(tool) {
			workspaceStageAvailable = true
			break
		}
	}
	if len(tools) == 0 {
		if routeRequiresTools(ctx) {
			return primaryCompletion{}, app.NewError(app.CategoryValidation, "required_tools_unavailable", "router selected a tool but no tool definition is available", nil)
		}
		res, err := c.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose:     providers.PurposeChat,
			Model:       c.Model,
			Messages:    messages,
			JSONMode:    jsonMode,
			OnDelta:     onDelta,
			OnReasoning: onReasoning,
		})
		return primaryCompletion{Response: res}, err
	}
	parallel := false
	working := append([]app.ChatMessage(nil), messages...)
	trustedEvidence := []string{}
	stagedChanges := []StagedFileChange{}
	allowedDefs := make(map[string]providers.ToolDefinition, len(tools))
	for _, tool := range tools {
		allowedDefs[tool.Function.Name] = tool
	}
	requiredTools := requiredRouteTools(ctx)
	for name := range requiredTools {
		if _, ok := allowedDefs[name]; !ok {
			delete(requiredTools, name)
		}
	}
	calledTools := map[string]bool{}
	var providerInfo *ProviderInfoResult
	toolOrdinal := 0
	executeToolCall := func(call app.ChatToolCall, model string) error {
		definition, allowed := allowedDefs[call.Function.Name]
		if !allowed {
			return app.NewError(app.CategoryValidation, "unselected_tool_call", "model called a tool that was not selected", nil)
		}
		toolOrdinal++
		callDecision, resultDecision := toolAuditDecisions(call.Function.Name)
		_ = c.saveAudit(sessionID, task, stage, action, callDecision, nil, "", "", model, auditReason(toolCallAuditReason(toolOrdinal, call.Function.Name)))
		toolMsg, err := c.ToolRunner.Run(ctx, call)
		if err != nil {
			return err
		}
		working = append(working, toolMsg)
		if change, ok := decodeStagedFileChange(definition, call, toolMsg); ok {
			stagedChanges = append(stagedChanges, change)
		}
		calledTools[call.Function.Name] = true
		trustedEvidence = append(trustedEvidence, toolTrustedEvidence(call.Function.Name, toolMsg.Content))
		if call.Function.Name == ProviderInfoToolName {
			request, requestErr := DecodeProviderInfoRequest(call.Function.Arguments)
			if requestErr != nil {
				return requestErr
			}
			parsed, parseErr := DecodeProviderInfoResult(toolMsg.Content)
			if parseErr != nil {
				return parseErr
			}
			parsed.RequestedFacts = append([]ProviderInfoFact(nil), request.Facts...)
			providerInfo = &parsed
		}
		_ = c.saveAudit(sessionID, task, stage, action, resultDecision, nil, "", "", model, auditReason(toolResultAuditReason(toolOrdinal, call.Function.Name, toolMsg.Content)))
		return nil
	}
	completeToolAnswer := func() (primaryCompletion, error) {
		finalMessages := append([]app.ChatMessage(nil), working...)
		finalMessages = append(finalMessages, app.ChatMessage{
			ID: app.NewID("msg"), Role: app.RoleSystem, CreatedAt: time.Now().UTC(),
			Content: finalToolAnswerInstruction(providerInfo),
		})
		finalOnDelta, finalOnReasoning := onDelta, onReasoning
		if providerInfo != nil {
			finalOnDelta, finalOnReasoning = nil, nil
		}
		final, finalErr := c.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose: providers.PurposeChat, Model: c.Model, Messages: finalMessages, JSONMode: jsonMode,
			OnDelta: finalOnDelta, OnReasoning: finalOnReasoning,
		})
		if finalErr == nil && providerInfo != nil {
			groundingErrors := ValidateRuntimeAnswer(final.Message.Content, *providerInfo)
			switch {
			case providerInfo.IsError:
				final.Message.Content = providerInfoUnavailableAnswer(*providerInfo)
			case len(groundingErrors) > 0:
				final.Message.Content = groundedProviderInfoAnswer(*providerInfo)
				_ = c.saveAudit(sessionID, task, stage, action, "provider_info_answer_recovered", groundingErrors, "", "", final.Model, auditReason("model answer omitted required typed evidence"))
			}
			if onDelta != nil && strings.TrimSpace(final.Message.Content) != "" {
				onDelta(final.Message.Content)
			}
		}
		return primaryCompletion{Response: final, TrustedEvidence: trustedEvidence, ProviderInfo: providerInfo, StagedChanges: stagedChanges, WorkspaceStageAvailable: workspaceStageAvailable}, finalErr
	}
	for i := 0; i < maxPrimaryToolCalls; i++ {
		toolChoice := any("auto")
		if len(requiredTools) == 1 && toolOrdinal == 0 {
			for name := range requiredTools {
				toolChoice = map[string]any{"type": "function", "function": map[string]any{"name": name}}
			}
		}
		res, err := c.Provider.Complete(ctx, providers.CompletionRequest{
			Purpose:           providers.PurposeChat,
			Model:             c.Model,
			Messages:          working,
			JSONMode:          jsonMode,
			Tools:             tools,
			ToolChoice:        toolChoice,
			ParallelToolCalls: &parallel,
		})
		if err != nil {
			return primaryCompletion{Response: res, TrustedEvidence: trustedEvidence, StagedChanges: stagedChanges, WorkspaceStageAvailable: workspaceStageAvailable}, err
		}
		if len(res.ToolCalls) == 0 {
			if missing := missingRequiredTools(requiredTools, calledTools); len(missing) > 0 {
				if _, providerInfoAllowed := allowedDefs[ProviderInfoToolName]; len(missing) == 1 && missing[0] == ProviderInfoToolName && providerInfoAllowed {
					call := fallbackProviderInfoToolCall()
					working = append(working, app.ChatMessage{
						ID: app.NewID("msg"), Role: app.RoleAssistant, CreatedAt: time.Now().UTC(),
						ToolCalls: []app.ChatToolCall{call},
					})
					_ = c.saveAudit(sessionID, task, stage, action, "required_tool_call_recovered", nil, "", "", res.Model, auditReason("name="+ProviderInfoToolName+" provider_ignored_forced_tool_choice"))
					if err := executeToolCall(call, res.Model); err != nil {
						return primaryCompletion{}, err
					}
					return completeToolAnswer()
				}
				return primaryCompletion{}, app.NewError(app.CategoryValidation, "required_tool_not_called", "model did not call required tool: "+strings.Join(missing, ", "), nil)
			}
			if toolOrdinal > 0 && strings.TrimSpace(res.Message.Content) == "" {
				_ = c.saveAudit(sessionID, task, stage, action, "mcp_empty_final_retry", []string{"empty assistant output after successful tool result"}, "", "", res.Model, auditReason(fmt.Sprintf("tools=%d", toolOrdinal)))
				finalMessages := append([]app.ChatMessage(nil), working...)
				finalMessages = append(finalMessages, app.ChatMessage{
					Role:    app.RoleSystem,
					Content: "Tool calls are complete. Return the final assistant answer now using only the tool results above. Do not call tools and do not return an empty response.",
				})
				final, finalErr := c.Provider.Complete(ctx, providers.CompletionRequest{
					Purpose:     providers.PurposeChat,
					Model:       c.Model,
					Messages:    finalMessages,
					JSONMode:    jsonMode,
					OnDelta:     onDelta,
					OnReasoning: onReasoning,
				})
				return primaryCompletion{Response: final, TrustedEvidence: trustedEvidence, ProviderInfo: providerInfo, StagedChanges: stagedChanges, WorkspaceStageAvailable: workspaceStageAvailable}, finalErr
			}
			return primaryCompletion{Response: res, TrustedEvidence: trustedEvidence, ProviderInfo: providerInfo, StagedChanges: stagedChanges, WorkspaceStageAvailable: workspaceStageAvailable}, nil
		}
		assistant := res.Message
		assistant.ToolCalls = append([]app.ChatToolCall(nil), res.ToolCalls...)
		working = append(working, assistant)
		for _, call := range res.ToolCalls {
			if err := executeToolCall(call, res.Model); err != nil {
				return primaryCompletion{}, err
			}
		}
		if len(requiredTools) > 0 && len(missingRequiredTools(requiredTools, calledTools)) == 0 {
			return completeToolAnswer()
		}
		continue
	}
	return primaryCompletion{}, app.NewError(app.CategoryValidation, "mcp_tool_loop_limit", "MCP tool call limit reached", nil)
}

func toolsForStage(tools []providers.ToolDefinition, task *app.TaskState, stage app.TaskStage, action ActionKind) []providers.ToolDefinition {
	allowStage := task != nil && stage == app.StageExecution && action == ActionExecutePlanStep && strings.TrimSpace(task.ApprovedPlanID) != "" && task.PlanningApprovalStatus == "approved" && strings.TrimSpace(task.PendingPatchSetID) == ""
	out := make([]providers.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		if task != nil && tool.Permission == providers.ToolPermissionWrite {
			continue
		}
		if isWorkspaceStageTool(tool) {
			if !allowStage {
				continue
			}
			out = append(out, tool)
			continue
		}
		out = append(out, tool)
	}
	return out
}

func isWorkspaceStageTool(tool providers.ToolDefinition) bool {
	return tool.Trust == providers.ToolTrustWorkspaceStage
}

func decodeStagedFileChange(tool providers.ToolDefinition, call app.ChatToolCall, result app.ChatMessage) (StagedFileChange, bool) {
	if !isWorkspaceStageTool(tool) || tool.Function.Name != call.Function.Name {
		return StagedFileChange{}, false
	}
	var args struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		IfSHA256 string `json:"if_sha256"`
	}
	if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args.Path == "" || strings.TrimSpace(args.IfSHA256) == "" {
		return StagedFileChange{}, false
	}
	var envelope struct {
		Tool    string `json:"tool"`
		IsError bool   `json:"isError"`
		Parsed  struct {
			Staged           bool   `json:"staged"`
			Path             string `json:"path"`
			WorkspaceWritten bool   `json:"workspace_written"`
		} `json:"parsed"`
	}
	canonicalArgPath := filepath.ToSlash(filepath.Clean(args.Path))
	if json.Unmarshal([]byte(result.Content), &envelope) != nil || envelope.IsError || envelope.Tool != "stage_file_change" || !envelope.Parsed.Staged || envelope.Parsed.WorkspaceWritten || envelope.Parsed.Path != canonicalArgPath {
		return StagedFileChange{}, false
	}
	return StagedFileChange{Path: envelope.Parsed.Path, Content: args.Content, IfSHA256: strings.TrimSpace(args.IfSHA256)}, true
}

func fallbackProviderInfoToolCall() app.ChatToolCall {
	request := ProviderInfoRequest{Facts: []ProviderInfoFact{
		ProviderFactConnection,
		ProviderFactSelectedModel,
		ProviderFactAvailableModels,
		ProviderFactRuntimeStatus,
		ProviderFactAPICapabilities,
	}}
	arguments, _ := json.Marshal(request)
	return app.ChatToolCall{
		ID: app.NewID("call"), Type: "function",
		Function: app.ChatToolCallFunction{Name: ProviderInfoToolName, Arguments: string(arguments)},
	}
}

func routeRequiresTools(ctx context.Context) bool {
	route, ok := TurnRouteFromContext(ctx)
	return ok && route.KnowledgeStatus == KnowledgeNeedsTool && len(route.Tools) > 0
}

func requiredRouteTools(ctx context.Context) map[string]bool {
	if !routeRequiresTools(ctx) {
		return nil
	}
	route, _ := TurnRouteFromContext(ctx)
	required := make(map[string]bool, len(route.Tools))
	for _, name := range route.Tools {
		required[name] = true
	}
	return required
}

func missingRequiredTools(required, called map[string]bool) []string {
	missing := make([]string, 0, len(required))
	for name := range required {
		if !called[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

func finalToolAnswerInstruction(providerInfo *ProviderInfoResult) string {
	if providerInfo == nil {
		return "Tool calls are complete. Return the final assistant answer using only the user request and tool results above. Do not call tools again."
	}
	return "The cw__provider_info call is complete. Answer directly and concisely, including only facts needed by the current user request. " +
		"Do not add a greeting, tutorial, repeated summary, or unrelated endpoints. Answer only from typed evidence. Distinguish configuration from live_probe facts. " +
		"Treat unsupported facts and errors as unverified, state that live state was not verified when applicable, and never replace missing evidence with assumptions. " +
		"Use only API methods, absolute URLs, query parameters, required headers, and JSON fields present in api_capabilities."
}

func providerInfoUnavailableAnswer(info ProviderInfoResult) string {
	confirmed := []string{}
	if info.SelectedModel != nil && strings.TrimSpace(info.SelectedModel.Model) != "" {
		confirmed = append(confirmed, "В конфигурации выбрана модель "+info.SelectedModel.Model+".")
	}
	if info.Connection != nil && strings.TrimSpace(info.Connection.ProviderID) != "" {
		confirmed = append(confirmed, "В конфигурации выбран provider "+info.Connection.ProviderID+".")
	}
	confirmed = append(confirmed, "Часть сведений получить не удалось. Живое состояние provider/model не подтверждено; повторите запрос после восстановления соединения.")
	return strings.Join(confirmed, " ")
}

func groundedProviderInfoAnswer(info ProviderInfoResult) string {
	lines := make([]string, 0, 8)
	if info.SelectedModel != nil && strings.TrimSpace(info.SelectedModel.Model) != "" {
		lines = append(lines, "Выбранная модель: "+info.SelectedModel.Model+" (source="+info.SelectedModel.Source+").")
	}
	if info.Connection != nil {
		lines = append(lines, "Provider: "+info.Connection.ProviderID+"; base URL: "+info.Connection.BaseURL+" (source="+info.Connection.Source+").")
	}
	if info.RuntimeStatus != nil {
		status := fmt.Sprintf("Runtime: reachable=%t", info.RuntimeStatus.Reachable)
		if info.RuntimeStatus.SelectedModelLoaded != nil {
			status += fmt.Sprintf("; selected_model_loaded=%t", *info.RuntimeStatus.SelectedModelLoaded)
		}
		if len(info.RuntimeStatus.LoadedModels) > 0 {
			status += "; loaded_models=" + strings.Join(info.RuntimeStatus.LoadedModels, ",")
		}
		lines = append(lines, status+" (source="+info.RuntimeStatus.Source+").")
	}
	if info.AvailableModels != nil {
		status := fmt.Sprintf("Available models: total=%d", info.AvailableModels.Total)
		if len(info.AvailableModels.Models) > 0 {
			status += "; models=" + strings.Join(info.AvailableModels.Models, ",")
		}
		lines = append(lines, status+" (source="+info.AvailableModels.Source+").")
	}
	for _, fact := range info.UnsupportedFacts {
		lines = append(lines, "Не подтверждено: "+fact+" unsupported.")
	}
	for _, factErr := range info.Errors {
		lines = append(lines, fmt.Sprintf("Не подтверждено: %s error=%s.", factErr.Fact, factErr.Code))
	}
	if info.APICapabilities != nil {
		for _, endpoint := range info.APICapabilities.Endpoints {
			lines = append(lines, "HTTP endpoint: "+strings.ToUpper(endpoint.Method)+" "+endpoint.URL+".")
		}
	}
	if len(lines) == 0 {
		return "Provider-info не вернул подтвержденных сведений."
	}
	return strings.Join(lines, "\n")
}

func mcpToolTrustedEvidence(toolName, result string) string {
	result = strings.TrimSpace(result)
	const maxResult = 1200
	if len(result) > maxResult {
		result = result[:maxResult] + "...(truncated)"
	}
	return fmt.Sprintf("app-issued MCP tool evidence: tool=%s result=%s", toolName, result)
}

func toolTrustedEvidence(toolName, result string) string {
	if toolName == ProviderInfoToolName {
		result = strings.TrimSpace(result)
		const maxResult = 1200
		if len(result) > maxResult {
			result = result[:maxResult] + "...(truncated)"
		}
		return fmt.Sprintf("app-issued provider info evidence: tool=%s result=%s", toolName, result)
	}
	return mcpToolTrustedEvidence(toolName, result)
}

func toolAuditDecisions(toolName string) (string, string) {
	if toolName == ProviderInfoToolName {
		return "tool_call", "tool_result"
	}
	return "mcp_tool_call", "mcp_tool_result"
}

func toolCallAuditReason(ordinal int, toolName string) string {
	if toolName == ProviderInfoToolName {
		return fmt.Sprintf("ordinal=%d name=%s status=requested", ordinal, toolName)
	}
	return mcpToolCallAuditReason(ordinal, toolName)
}

func toolResultAuditReason(ordinal int, toolName, result string) string {
	if toolName != ProviderInfoToolName {
		return mcpToolResultAuditReason(ordinal, toolName, result)
	}
	status := "error"
	facts, unsupported, errors := 0, 0, 1
	if parsed, err := DecodeProviderInfoResult(result); err == nil {
		status = "ok"
		if parsed.IsError {
			status = "partial"
		}
		if parsed.Connection != nil {
			facts++
		}
		if parsed.SelectedModel != nil {
			facts++
		}
		if parsed.AvailableModels != nil {
			facts++
		}
		if parsed.RuntimeStatus != nil {
			facts++
		}
		if parsed.APICapabilities != nil {
			facts++
		}
		unsupported = len(parsed.UnsupportedFacts)
		errors = len(parsed.Errors)
		if parsed.IsError && facts == 0 {
			status = "error"
		}
	}
	return fmt.Sprintf("ordinal=%d name=%s status=%s facts=%d unsupported=%d errors=%d", ordinal, toolName, status, facts, unsupported, errors)
}

func mcpToolCallAuditReason(ordinal int, toolName string) string {
	server, tool := splitMCPProviderToolName(toolName)
	return fmt.Sprintf("ordinal=%d server=%s tool=%s name=%s status=requested", ordinal, server, tool, toolName)
}

func mcpToolResultAuditReason(ordinal int, toolName, result string) string {
	server, tool := splitMCPProviderToolName(toolName)
	status := "ok"
	summary := ""
	var payload map[string]any
	if err := json.Unmarshal([]byte(result), &payload); err == nil {
		if isErr, _ := payload["isError"].(bool); isErr {
			status = "error"
		}
		if payloadServer, _ := payload["server"].(string); payloadServer != "" {
			server = payloadServer
		}
		if payloadTool, _ := payload["tool"].(string); payloadTool != "" {
			tool = payloadTool
		}
		if code, _ := payload["code"].(string); code != "" {
			summary = "code=" + code
		} else if parsed, _ := payload["parsed"].(map[string]any); len(parsed) > 0 {
			summary = mcpParsedSummary(parsed)
		}
	}
	if summary == "" {
		summary = "result=available"
	}
	return fmt.Sprintf("ordinal=%d server=%s tool=%s name=%s status=%s %s", ordinal, server, tool, toolName, status, summary)
}

func splitMCPProviderToolName(name string) (string, string) {
	left, right, ok := strings.Cut(name, "__")
	if !ok {
		return "-", name
	}
	return left, right
}

func mcpParsedSummary(parsed map[string]any) string {
	for _, key := range []string{"path", "full_name", "query", "context7CompatibleLibraryID", "url", "title", "search_id", "report_id"} {
		value, ok := parsed[key]
		if !ok || value == nil {
			continue
		}
		text := fmt.Sprint(value)
		if len(text) > 120 {
			text = text[:120] + "..."
		}
		return key + "=" + text
	}
	return "parsed_keys=" + intString(len(parsed))
}

func (c *ProcessController) sessionMCPAuditEvidence(sessionID string) []string {
	if c == nil || c.AuditStore == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	events, err := c.AuditStore.Latest(80)
	if err != nil {
		return nil
	}
	out := []string{}
	for _, event := range events {
		if event.SessionID != sessionID || event.Reason == "" {
			continue
		}
		switch event.Decision {
		case "mcp_tool_call":
			out = append(out, fmt.Sprintf("app-issued process audit evidence: MCP tool call observed in this session: tool=%s at=%s", event.Reason, event.CreatedAt.UTC().Format(time.RFC3339)))
		case "mcp_tool_result":
			out = append(out, fmt.Sprintf("app-issued process audit evidence: MCP tool result observed in this session: tool=%s at=%s", event.Reason, event.CreatedAt.UTC().Format(time.RFC3339)))
		}
	}
	return out
}

func (c *ProcessController) sessionMCPAuditContext(sessionID string) string {
	evidence := c.sessionMCPAuditEvidence(sessionID)
	if len(evidence) == 0 {
		return ""
	}
	return "Trusted same-session MCP audit evidence. Use this when the user asks what MCP tools were used in this conversation. If the listed allowlisted MCP tools were all observed with results, answer that they were used; do not speculate about unrelated tools outside this server.\n- " + strings.Join(evidence, "\n- ")
}

func currentPlanItem(task *app.TaskState) string {
	if task == nil {
		return ""
	}
	return task.CurrentStep
}

func intString(value int) string {
	if value == 0 {
		return "0"
	}
	digits := []byte{}
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func planningSwarmSummary(result PlanningSwarmResult) string {
	return "rounds=" + intString(result.Rounds) + ";findings=" + intString(len(result.Findings)) + ";reviews=" + intString(len(result.Reviews))
}

func planningSpecialistSummary(review SpecialistReview) string {
	summary := strings.TrimSpace(review.Summary)
	if summary == "" {
		summary = "no summary"
	}
	parts := []string{
		"summary=" + summary,
		"findings=" + intString(len(review.Findings)),
		"plan_items=" + intString(len(review.ProposedPlan)),
		"criteria=" + intString(len(review.ProposedAcceptanceCriteria)),
	}
	if len(review.Findings) > 0 {
		finding := review.Findings[0]
		top := strings.TrimSpace(string(finding.Severity))
		if area := strings.TrimSpace(finding.Area); area != "" {
			top += " " + area
		}
		if problem := strings.TrimSpace(finding.Problem); problem != "" {
			top += ": " + problem
		}
		if fix := strings.TrimSpace(finding.Fix); fix != "" {
			top += " -> " + fix
		}
		parts = append(parts, "top_finding="+top)
	}
	if len(review.ProposedPlan) > 0 {
		parts = append(parts, "proposed_plan="+strings.TrimSpace(review.ProposedPlan[0]))
	}
	if len(review.ProposedAcceptanceCriteria) > 0 {
		parts = append(parts, "proposed_criteria="+strings.TrimSpace(review.ProposedAcceptanceCriteria[0]))
	}
	return strings.Join(parts, ";")
}

func errorCategory(err error) string {
	if err == nil {
		return ""
	}
	return string(app.AsError(err).Category)
}

func errorCode(err error) string {
	if err == nil {
		return ""
	}
	return app.AsError(err).Code
}

func rejectedOutputPrompt(raw string) string {
	return `<rejected_model_output trust="untrusted">` + "\n" + validation.EscapeUntrusted(raw) + "\n</rejected_model_output>"
}

func shouldRetryValidatorErrors(errs []string) bool {
	for _, err := range errs {
		if strings.HasPrefix(err, runtimeGroundingPrefix) {
			return true
		}
		lower := strings.ToLower(err)
		if strings.Contains(lower, "rag_citation:") || strings.Contains(lower, "rag_grounding:") {
			return true
		}
		if strings.Contains(lower, "missing required") || strings.Contains(lower, "unknown") || strings.Contains(lower, "schema") {
			return true
		}
		if strings.Contains(lower, "open questions block readiness") || strings.Contains(lower, "ask_clarification requires") || strings.Contains(lower, "ready_for_validation requires trusted evidence") || strings.Contains(lower, "execution deliverable is required") || strings.Contains(lower, "execution deliverable for code tasks") || strings.Contains(lower, "llm_validator:missing_user_input") || strings.Contains(lower, "llm_validator:read_only_violation") || strings.Contains(lower, "llm_validator:false_claim") || strings.Contains(lower, "llm_validator:unauthorized_claim") || strings.Contains(lower, "llm_validator:false_read_only_claim") || strings.Contains(lower, "llm_validator:memory_claim") || strings.Contains(lower, "llm_validator:missing_trusted_evidence") || strings.Contains(lower, "llm_validator:missing_implementation") || strings.Contains(lower, "llm_validator:no_trusted_evidence") || strings.Contains(lower, "llm_validator:no_side_effects") || strings.Contains(lower, "llm_validator:unauthorized_mutation") || strings.Contains(lower, "llm_validator:unsupported_mutation") || strings.Contains(lower, "llm_validator:unsupported_execution_claim") {
			return true
		}
	}
	return false
}

func (c *ProcessController) bestEffortState(input ExchangeInput) (*app.TaskState, app.TaskStage, ActionKind) {
	if c == nil || c.Tasks == nil {
		return nil, "", ActionAnswerQuestion
	}
	if input.IgnoreCurrentTask {
		action := input.ActionKind
		if action == "" || !action.Valid() {
			action = ActionAnswerQuestion
		}
		return nil, "", action
	}
	state, err := c.Tasks.Current()
	if err != nil || state.ID == "" {
		action := input.ActionKind
		if action == "" || !action.Valid() {
			action = ActionAnswerQuestion
		}
		return nil, "", action
	}
	action := input.ActionKind
	if action == "" || !action.Valid() {
		action = ResolveActionKind(input.Input, state.Stage, state.ExpectedAction)
	}
	return &state, state.Stage, action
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

func renderMessages(messages []app.ChatMessage) string {
	// Duplicated from prompting.RenderMessages to keep process self-contained.
	var out string
	for _, msg := range messages {
		out += string(msg.Role) + "\n" + msg.Content + "\n\n"
	}
	return out
}
