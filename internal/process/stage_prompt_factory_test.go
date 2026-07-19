package process

import (
	"strings"
	"testing"

	"github.com/nikbrik/coding_writer/internal/app"
)

func TestStagePromptPlanningForCodeTasksAvoidsManualShellSteps(t *testing.T) {
	factory := NewStagePromptFactory(NewStagePolicyRegistry())
	prompt, err := factory.StagePrompt(app.StagePlanning, ActionPlanTask)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"plan user-visible deliverables and files",
		"not shell steps for the user",
		"Do not create standalone setup-only steps",
		"Combine directory/package scaffolding",
		`"mkdir"`,
		`"run command manually"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("planning prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestStagePromptExecutionUsesWorkspacePatchTools(t *testing.T) {
	factory := NewStagePromptFactory(NewStagePolicyRegistry())
	prompt, err := factory.StagePrompt(app.StageExecution, ActionExecutePlanStep)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"autonomously use the attached project tools",
		"stage_file_change",
		"exact staged paths in changed_artifacts",
		`verification=["pending user Apply"]`,
		"explicit TUI Apply/Reject",
		"Do not substitute fenced code",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("execution prompt missing %q:\n%s", want, prompt)
		}
	}
}
