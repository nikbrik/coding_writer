package process

import (
	"regexp"
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
)

var explicitTransitionNegationPattern = regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(do\s+not\s+(proceed|continue|move|finish|complete)|don['’]t\s+(proceed|continue|move|finish|complete)|not\s+yet|not\s+ready|no\s+transition|не\s+(продолжай|переходи|запускай|реализуй|выполняй|готово?|завершай|закрывай)|пока\s+нет|ещ[её]\s+не)([^\p{L}\p{N}_]|$)`)

// ResolveActionKind maps user input and current stage to a deterministic ActionKind.
func ResolveActionKind(input string, stage app.TaskStage, expectedAction app.ExpectedAction) ActionKind {
	normalized := strings.ToLower(strings.TrimSpace(input))
	if stage == "" {
		if isNewTaskPlanningIntent(normalized) {
			return ActionPlanTask
		}
		return ActionAnswerQuestion
	}
	if expectedAction == app.ExpectedUserConfirmation && isConfirmation(normalized) {
		if stage == app.StagePlanning || stage == app.StageExecution || stage == app.StageValidation {
			return ActionProposeTransition
		}
	}

	switch stage {
	case app.StagePlanning:
		if isNewTaskPlanningIntent(normalized) {
			return ActionPlanTask
		}
		if looksLikeClarification(normalized) {
			return ActionAnswerQuestion
		}
		if hasExplicitTransitionNegation(normalized) {
			return ActionAnswerQuestion
		}
		if isTaskMemoryStatement(normalized) {
			return ActionAnswerQuestion
		}
		if containsAny(normalized, []string{"готов", "ready", "execute", "реализуй", "implement", "proceed", "продолжай", "continue"}) {
			return ActionProposeTransition
		}
		if containsAny(normalized, []string{"уточни", "clarify", "ask clarification", "open question"}) {
			return ActionAskClarification
		}
		return ActionAnswerQuestion
	case app.StageExecution:
		if isPlanningIntent(normalized) {
			return ActionPlanTask
		}
		if hasExplicitTransitionNegation(normalized) {
			return ActionAnswerQuestion
		}
		if containsAny(normalized, []string{"продолжай", "continue", "выполняй", "execute next", "next step"}) {
			return ActionExecutePlanStep
		}
		if looksLikeClarification(normalized) {
			return ActionAnswerQuestion
		}
		if isReadyForExecutionReviewIntent(normalized) {
			return ActionSummarizeExecution
		}
		return ActionExecutePlanStep
	case app.StageValidation:
		if hasExplicitTransitionNegation(normalized) {
			return ActionAnswerQuestion
		}
		if containsAny(normalized, []string{"verify", "criteria", "проверь критерии"}) {
			return ActionVerifyCriteria
		}
		if looksLikeClarification(normalized) {
			return ActionAnswerQuestion
		}
		return ActionReviewOutput
	case app.StageDone:
		if containsAny(normalized, []string{"summary", "summarize", "итог", "резюме", "final summary", "what was done", "status", "what changed", "что изменилось"}) {
			return ActionSummarizeDone
		}
		if isInformationalQuestion(normalized) {
			return ActionAnswerQuestion
		}
		if containsDoneMutationIntent(normalized) {
			return ActionExecutePlanStep
		}
		if looksLikeClarification(normalized) {
			return ActionAnswerQuestion
		}
		return ActionAnswerQuestion
	default:
		return ActionAnswerQuestion
	}
}

func isPlanningIntent(normalized string) bool {
	if containsAny(normalized, []string{"спланируй", "спланировать", "plan the", "please plan"}) {
		return true
	}
	return strings.HasPrefix(normalized, "plan ") || normalized == "plan"
}

func isNewTaskPlanningIntent(normalized string) bool {
	if isPlanningIntent(normalized) {
		return true
	}
	if strings.HasPrefix(normalized, "нужно ли") || strings.HasPrefix(normalized, "надо ли") {
		return false
	}
	if startsWithAny(normalized, []string{"нужно ", "надо ", "необходимо ", "требуется ", "хочу ", "сделай ", "реализуй ", "проверь ", "please ", "need to ", "we need to "}) &&
		containsAny(normalized, []string{"провер", "реализ", "сдел", "исправ", "добав", "обнов", "go пакет", "package", "verify", "implement", "fix", "add", "update"}) {
		return true
	}
	return false
}

func startsWithAny(text string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func looksLikeClarification(normalized string) bool {
	return containsAny(normalized, []string{"?", "что", "как", "почему", "какой", "какие", "объясни", "расскажи", "what", "how", "why", "which", "explain"})
}

func isTaskMemoryStatement(normalized string) bool {
	return startsWithAny(normalized, []string{"цель ", "цель:", "цель диалога", "goal ", "goal:", "ограничение ", "ограничение:", "constraint ", "constraint:", "термин ", "термин:", "зафиксируй термин", "term ", "term:", "сохрани цель", "save goal"})
}

func isReadyForExecutionReviewIntent(normalized string) bool {
	normalized = strings.ToLower(strings.TrimSpace(normalized))
	if hasExplicitTransitionNegation(normalized) {
		return false
	}
	return containsAny(normalized, []string{
		"готово к проверке",
		"готово, проверь",
		"работа завершена",
		"задача выполнена",
		"work is complete",
		"ready for validation",
		"ready to validate",
		"please review it now",
		"review it now",
	})
}

func isInformationalQuestion(normalized string) bool {
	tokens := words(normalized)
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "what", "how", "why", "which", "что", "как", "почему", "какой", "какие":
		return true
	}
	return false
}

func hasExplicitTransitionNegation(normalized string) bool {
	return explicitTransitionNegationPattern.MatchString(normalized)
}

func isConfirmation(normalized string) bool {
	for _, token := range words(normalized) {
		switch token {
		case "yes", "y", "approve", "approved", "confirm", "confirmed", "да", "ок", "подтверждаю", "согласен":
			return true
		}
	}
	return false
}

func containsDoneMutationIntent(normalized string) bool {
	if strings.Contains(normalized, "continue work") {
		return true
	}
	tokens := words(normalized)
	for i, token := range tokens {
		if token == "update" && i+1 < len(tokens) && tokens[i+1] == "me" {
			continue
		}
		switch token {
		case "реализуй", "implement", "execute", "edit", "change", "fix", "доделай", "доработай", "add", "update", "write", "create", "delete", "remove", "make", "build", "refactor", "rename", "modify", "создай", "добавь", "измени", "обнови", "удали", "исправь":
			return true
		}
	}
	return false
}

func words(s string) []string {
	replacer := strings.NewReplacer(".", " ", ",", " ", "!", " ", "?", " ", ";", " ", ":", " ", "\n", " ", "\t", " ", "(", " ", ")", " ", "[", " ", "]", " ")
	return strings.Fields(replacer.Replace(s))
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}
