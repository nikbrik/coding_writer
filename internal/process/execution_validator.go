package process

import "strings"

// validateExecution validates execution stage structured output.
func validateExecution(out *ExecutionOutput, trustedEvidence ...string) []string {
	return validateExecutionWithStaged(out, nil, trustedEvidence...)
}

func validateExecutionWithStaged(out *ExecutionOutput, stagedArtifacts []string, trustedEvidence ...string) []string {
	return validateExecutionWithWorkspace(out, stagedArtifacts, nil, false, trustedEvidence...)
}

func validateExecutionWithWorkspace(out *ExecutionOutput, stagedArtifacts, appliedArtifacts []string, workspaceStageAvailable bool, trustedEvidence ...string) []string {
	if out == nil {
		return []string{"missing execution output"}
	}
	errs := validateExecutionStructuralWithWorkspace(out, stagedArtifacts, appliedArtifacts, workspaceStageAvailable, trustedEvidence...)
	progressClaims := []string{out.CurrentStep, out.NextStep}
	progressClaims = append(progressClaims, out.CompletedSteps...)
	combinedParts := append([]string{out.Summary}, progressClaims...)
	combinedParts = append(combinedParts, out.ChangedArtifacts...)
	combinedParts = append(combinedParts, out.Verification...)
	combined := strings.Join(combinedParts, " ")
	if containsTestPassClaim(combined) && !hasTrustedEvidence(trustedEvidence) {
		errs = append(errs, "test/tool claims require trusted application evidence")
	}
	if containsSideEffectClaim(combined) && !hasTrustedEvidence(trustedEvidence) {
		errs = append(errs, "side-effect claims require trusted application evidence")
	}
	for _, claim := range progressClaims {
		if containsProgressToolClaim(claim) && !hasTrustedEvidence(trustedEvidence) {
			errs = append(errs, "execution progress claims require trusted application evidence")
		}
	}
	for _, v := range out.Verification {
		lower := strings.ToLower(v)
		claimsRun := strings.Contains(lower, "test") || strings.Contains(lower, "passed")
		if claimsRun && isExplicitNotRun(v) && (strings.Contains(lower, "passed") || strings.Contains(lower, "pass")) {
			errs = append(errs, "verification must not mix passed and not-run claims")
			continue
		}
		if claimsRun && !isExplicitNotRun(v) && !hasTrustedEvidence(trustedEvidence) {
			errs = append(errs, "verification claim requires tool evidence")
		}
	}
	return errs
}

func validateExecutionStructural(out *ExecutionOutput, trustedEvidence ...string) []string {
	return validateExecutionStructuralWithStaged(out, nil, trustedEvidence...)
}

func validateExecutionStructuralWithStaged(out *ExecutionOutput, stagedArtifacts []string, trustedEvidence ...string) []string {
	return validateExecutionStructuralWithWorkspace(out, stagedArtifacts, nil, false, trustedEvidence...)
}

func validateExecutionStructuralWithWorkspace(out *ExecutionOutput, stagedArtifacts, appliedArtifacts []string, workspaceStageAvailable bool, trustedEvidence ...string) []string {
	if out == nil {
		return []string{"missing execution output"}
	}
	var errs []string
	if strings.TrimSpace(out.Summary) == "" || strings.TrimSpace(out.NextSignal) == "" {
		errs = append(errs, "execution output missing required summary/next_signal")
	}
	hasStaged := len(trimNonEmptyStrings(stagedArtifacts)) > 0
	hasApplied := len(trimNonEmptyStrings(appliedArtifacts)) > 0
	if workspaceStageAvailable && !hasStaged && !hasApplied {
		if strings.TrimSpace(out.Deliverable) != "" || hasExactNonEmpty(out.ChangedArtifacts) {
			errs = append(errs, "workspace changes must use successful stage_file_change instead of a text deliverable")
		}
	} else if !hasTrustedEvidence(trustedEvidence) && !hasStaged && strings.TrimSpace(out.Deliverable) == "" && !hasNonEmpty(out.Blockers) {
		errs = append(errs, "execution deliverable is required without trusted evidence")
	}
	if !workspaceStageAvailable && !hasTrustedEvidence(trustedEvidence) && !hasStaged && !hasNonEmpty(out.Blockers) && strings.TrimSpace(out.Deliverable) != "" && !looksLikeCodeDeliverable(out.Deliverable) {
		errs = append(errs, "execution deliverable for code tasks must include fenced code or unified diff")
	}
	switch out.NextSignal {
	case "continue_execution", "planning_required", "ready_for_validation":
		// allowed
	default:
		errs = append(errs, "unknown execution next_signal")
	}
	if out.NextSignal == "ready_for_validation" {
		if hasNonEmpty(out.Blockers) {
			errs = append(errs, "ready_for_validation is blocked by active blockers")
		}
		if !hasTrustedEvidence(trustedEvidence) {
			errs = append(errs, "ready_for_validation requires trusted evidence")
		}
		if !hasExactNonEmpty(out.ChangedArtifacts) || !hasNonEmpty(out.Verification) {
			errs = append(errs, "ready_for_validation requires changed artifacts and verification evidence")
		}
	}
	if hasStaged {
		errs = append(errs, validateStagedArtifactClaims(out, stagedArtifacts)...)
	} else if hasApplied {
		errs = append(errs, validateAppliedArtifactClaims(out, appliedArtifacts)...)
	}
	return errs
}

func validateStagedArtifactClaims(out *ExecutionOutput, stagedArtifacts []string) []string {
	staged, stagedDup := normalizedArtifactSet(stagedArtifacts)
	claimed, claimedDup := normalizedArtifactSet(out.ChangedArtifacts)
	var errs []string
	if stagedDup {
		errs = append(errs, "staged artifacts must be unique and non-empty")
	}
	if claimedDup {
		errs = append(errs, "changed_artifacts must be unique and non-empty")
	}
	if !sameStringSet(staged, claimed) {
		errs = append(errs, "changed_artifacts must exactly match successful stage_file_change paths")
	}
	if out.NextSignal != "continue_execution" {
		errs = append(errs, "staged workspace patch must wait for user Apply before validation")
	}
	if hasNonEmpty(out.CompletedSteps) {
		errs = append(errs, "staged workspace patch cannot complete plan steps before user Apply")
	}
	if hasNonEmpty(out.Blockers) {
		errs = append(errs, "successful staged workspace patch cannot include blockers")
	}
	if len(out.Verification) != 1 || strings.TrimSpace(out.Verification[0]) != "pending user Apply" {
		errs = append(errs, `staged workspace patch verification must be exactly ["pending user Apply"]`)
	}
	return errs
}

func validateAppliedArtifactClaims(out *ExecutionOutput, appliedArtifacts []string) []string {
	applied, appliedDup := normalizedArtifactSet(appliedArtifacts)
	claimed, claimedDup := normalizedArtifactSet(out.ChangedArtifacts)
	var errs []string
	if appliedDup {
		errs = append(errs, "applied artifacts must be unique and non-empty")
	}
	if claimedDup {
		errs = append(errs, "changed_artifacts must be unique and non-empty")
	}
	if !sameStringSet(applied, claimed) {
		errs = append(errs, "changed_artifacts must exactly match applied workspace patch paths")
	}
	for _, verification := range out.Verification {
		if strings.TrimSpace(verification) == "pending user Apply" {
			errs = append(errs, "applied workspace patch must not remain pending user Apply")
		}
	}
	return errs
}

func normalizedArtifactSet(items []string) (map[string]bool, bool) {
	out, invalid := map[string]bool{}, false
	for _, item := range items {
		if item == "" || out[item] {
			invalid = true
			continue
		}
		out[item] = true
	}
	return out, invalid
}

func sameStringSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for item := range a {
		if !b[item] {
			return false
		}
	}
	return true
}

func trimNonEmptyStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func looksLikeCodeDeliverable(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.Contains(trimmed, "```") || strings.HasPrefix(trimmed, "diff --git ") || strings.Contains(trimmed, "\n--- ") && strings.Contains(trimmed, "\n+++ ") || strings.Contains(trimmed, "\n@@ ")
}

func containsProgressToolClaim(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, "tool_result") || strings.Contains(lower, "tool result") {
		return true
	}
	claimVerb := strings.Contains(lower, "ran ") || strings.Contains(lower, "executed ") || strings.Contains(lower, "запустил")
	if claimVerb && strings.Contains(lower, "test") {
		return true
	}
	if strings.Contains(lower, "go test") && (strings.Contains(lower, "passed") || strings.Contains(lower, "ok") || strings.Contains(lower, "success")) {
		return true
	}
	return false
}
