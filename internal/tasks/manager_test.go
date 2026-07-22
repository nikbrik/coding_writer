package tasks

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
)

func TestTaskStateMachinePauseResume(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	state, err := mgr.Start("CLI assistant MVP")
	if err != nil {
		t.Fatal(err)
	}
	if state.Stage != app.StagePlanning || state.Status != app.TaskStatusActive || state.ExpectedAction != app.ExpectedUserInput {
		t.Fatalf("bad initial state: %+v", state)
	}
	if state.TaskMemory == nil || state.TaskMemory.Goal != "CLI assistant MVP" {
		t.Fatalf("task memory goal not initialized: %+v", state.TaskMemory)
	}
	state, err = mgr.SetStep("реализовать MemoryManager")
	if err != nil {
		t.Fatal(err)
	}
	state, err = mgr.SetExpectedAction(app.ExpectedLLMResponse)
	if err != nil {
		t.Fatal(err)
	}
	state, err = mgr.Move(app.StageExecution)
	if err != nil {
		t.Fatal(err)
	}
	if state.Stage != app.StageExecution || state.CurrentStep != "реализовать MemoryManager" || state.ExpectedAction != app.ExpectedLLMResponse {
		t.Fatalf("state not persisted: %+v", state)
	}
	state, err = mgr.Pause()
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != app.TaskStatusPaused || state.Stage != app.StageExecution || state.CurrentStep != "реализовать MemoryManager" {
		t.Fatalf("pause lost state: %+v", state)
	}
	restarted := NewManager(dir)
	state, err = restarted.Resume()
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != app.TaskStatusActive || state.Stage != app.StageExecution || state.ExpectedAction != app.ExpectedLLMResponse {
		t.Fatalf("resume lost state: %+v", state)
	}
}

func TestTaskListSelectClearArchiveRestorePreservesState(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	first, err := mgr.Start("first task")
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "tasks", first.ID)
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	workPath := filepath.Join(workDir, "work_memory.jsonl")
	if err := os.WriteFile(workPath, []byte(`{"content":"keep me"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearCurrentFocus(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Current(); err == nil || !strings.Contains(err.Error(), "missing_current_task") {
		t.Fatalf("want no current task, got %v", err)
	}
	selected, err := mgr.SelectTask(first.ID, "session_one")
	if err != nil {
		t.Fatal(err)
	}
	if selected.LastSessionID != "session_one" {
		t.Fatalf("last session not updated: %+v", selected)
	}
	items, err := mgr.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !items[0].IsCurrent || items[0].Archived {
		t.Fatalf("bad task list: %+v", items)
	}
	archived, err := mgr.ArchiveTaskMetadata(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if archived.ArchivedAt == nil {
		t.Fatal("archive metadata not set")
	}
	if _, err := mgr.SelectTask(first.ID, "session_two"); err == nil || !strings.Contains(err.Error(), "task_archived") {
		t.Fatalf("archived task should not select directly, got %v", err)
	}
	if _, err := os.Stat(workPath); err != nil {
		t.Fatalf("work memory not preserved: %v", err)
	}
	restored, err := mgr.RestoreArchivedTask(first.ID, "session_two")
	if err != nil {
		t.Fatal(err)
	}
	if restored.ArchivedAt != nil || restored.LastSessionID != "session_two" {
		t.Fatalf("bad restored state: %+v", restored)
	}
	current, err := mgr.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != first.ID {
		t.Fatalf("restored task not current: %+v", current)
	}
}

func TestPausedTaskSelectionUpdatesOnlyLastSessionID(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	state, err := mgr.Start("paused task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Pause(); err != nil {
		t.Fatal(err)
	}
	selected, err := mgr.SelectTask(state.ID, "session_paused")
	if err != nil {
		t.Fatal(err)
	}
	if selected.Status != app.TaskStatusPaused || selected.LastSessionID != "session_paused" {
		t.Fatalf("paused metadata update wrong: %+v", selected)
	}
	if selected.Stage != state.Stage || selected.Title != state.Title {
		t.Fatalf("selection mutated lifecycle fields: before=%+v after=%+v", state, selected)
	}
}

func TestStartCanReplacePausedCurrentTask(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	paused, err := mgr.Start("paused task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Pause(); err != nil {
		t.Fatal(err)
	}
	next, err := mgr.Start("new task")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == paused.ID || next.Title != "new task" {
		t.Fatalf("new task not started: %+v", next)
	}
	old, err := mgr.Get(paused.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != app.TaskStatusPaused {
		t.Fatalf("old paused task not preserved: %+v", old)
	}
}

func TestTaskPlanCriteriaPersistAfterRestart(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	if _, err := mgr.Start("test"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AddPlanItem("build memory manager"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AddCriteria("memory layers are separate files"); err != nil {
		t.Fatal(err)
	}
	restarted := NewManager(dir)
	state, err := restarted.Current()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Plan) != 1 || state.Plan[0] != "build memory manager" || len(state.AcceptanceCriteria) != 1 || state.AcceptanceCriteria[0] != "memory layers are separate files" {
		t.Fatalf("plan/criteria not restored: %+v", state)
	}
}

func TestTaskMemoryMergePersistsAndRejectsSecrets(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	if _, err := mgr.Start("day 25"); err != nil {
		t.Fatal(err)
	}
	state, err := mgr.MergeTaskMemory(app.TaskMemoryState{
		Goal:           "держать цель длинного RAG диалога",
		Clarifications: []string{"проверять через TUI", "проверять через TUI"},
		Constraints:    []string{"каждый ответ содержит источники"},
		Terms:          []string{"task memory = цель, уточнения, ограничения, термины"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.TaskMemory == nil || state.TaskMemory.Goal == "" || len(state.TaskMemory.Clarifications) != 1 || state.TaskMemory.UpdatedAt == nil {
		t.Fatalf("bad task memory merge: %+v", state.TaskMemory)
	}
	restarted := NewManager(dir)
	state, err = restarted.Current()
	if err != nil {
		t.Fatal(err)
	}
	if state.TaskMemory == nil || state.TaskMemory.Goal != "держать цель длинного RAG диалога" {
		t.Fatalf("task memory not restored: %+v", state.TaskMemory)
	}
	if _, err := restarted.MergeTaskMemory(app.TaskMemoryState{Constraints: []string{"token: sk-abcdefghijklmnopqrstuvwxyz1234567890ABCDE"}}); err == nil || !strings.Contains(err.Error(), "secret_blocked") {
		t.Fatalf("expected secret_blocked, got %v", err)
	}
}

func TestForbiddenTransitionDoesNotMutateCurrentFile(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	if _, err := mgr.Start("test"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tasks", "current.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageValidation); err == nil {
		t.Fatal("expected forbidden transition")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("current.json mutated after forbidden transition")
	}
}

func TestDoneStageUsesExpectedNoneNoStatusDone(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	if _, err := mgr.Start("test"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RecordAcceptedValidation("ready_for_done", nil); err != nil {
		t.Fatal(err)
	}
	state, err := mgr.Move(app.StageDone)
	if err != nil {
		t.Fatal(err)
	}
	if state.Stage != app.StageDone || state.ExpectedAction != app.ExpectedNone || state.Status != app.TaskStatusActive {
		t.Fatalf("bad done state: %+v", state)
	}
	path := filepath.Join(dir, "tasks", "current.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mgr.Pause(); err == nil || app.AsError(err).Code != "task_done" {
		t.Fatalf("done pause should return task_done, got %v", err)
	}
	if _, err = mgr.Resume(); err == nil || app.AsError(err).Code != "task_done" {
		t.Fatalf("done resume should return task_done, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("done pause/resume should be terminal no-op without rewriting state")
	}
}

func TestReadyForDoneMarksPendingMicrotasksAccepted(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	if _, err := mgr.Start("test"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SavePendingPlanningProposal("plan", []string{"criteria"}, []string{"step one", "step two"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RecordPlanningApproval("approved", "ok", 1, "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ApprovePendingPlanningProposal(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageValidation); err != nil {
		t.Fatal(err)
	}
	state, err := mgr.RecordAcceptedValidation("ready_for_done", []string{"app:evidence:v2:e1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, mt := range state.Microtasks {
		if mt.Status != "accepted_validation" || mt.ResultSummary != "ready_for_done" || len(mt.EvidenceRefs) != 1 {
			t.Fatalf("microtask not accepted by validation: %+v", mt)
		}
	}
}

func TestTaskLostUpdateGuard(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	state, err := mgr.Start("test")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := mgr.currentSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := mgr.SetStep("newer step"); err != nil {
		t.Fatal(err)
	}
	state.CurrentStep = "stale step"
	err = mgr.saveBothIfUnchanged(state, &snapshot)
	if err == nil || !strings.Contains(err.Error(), "task_lost_update") {
		t.Fatalf("want task_lost_update, got %v", err)
	}
	current, err := mgr.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.CurrentStep != "newer step" {
		t.Fatalf("lost update guard failed: %+v", current)
	}
}

func TestTaskLostUpdateGuardDetectsSameStatDigestChange(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir)
	state, err := mgr.Start("test")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := mgr.currentSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	path, err := mgr.currentPath()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.ReplaceAll(body, []byte("test"), []byte("evil"))
	if len(changed) != len(body) || bytes.Equal(changed, body) {
		t.Fatal("test fixture did not preserve size while changing content")
	}
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, snapshot.MTime, snapshot.MTime); err != nil {
		t.Fatal(err)
	}
	state.CurrentStep = "stale step"
	err = mgr.saveBothIfUnchanged(state, &snapshot)
	if err == nil || !strings.Contains(err.Error(), "task_lost_update") {
		t.Fatalf("want task_lost_update for same stat digest change, got %v", err)
	}
}

func TestTaskRejectsSecretContent(t *testing.T) {
	mgr := NewManager(t.TempDir())
	if _, err := mgr.Start("OPENROUTER_API_KEY=sk-secret123456789"); err == nil || !strings.Contains(err.Error(), "secret_blocked") {
		t.Fatalf("want secret blocked on start, got %v", err)
	}
	if _, err := mgr.Start("safe task"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetStep("Bearer abcdefghijklmnop"); err == nil || !strings.Contains(err.Error(), "secret_blocked") {
		t.Fatalf("want secret blocked on step, got %v", err)
	}
}

func TestCurrentRejectsInvalidPersistedState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasks")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "current.json"), []byte(`{"id":"task_bad","title":"bad","stage":"done","status":"active","expected_action":"llm_response","updated_at":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewManager(dir).Current()
	if err == nil || !strings.Contains(err.Error(), "invalid_task_state") {
		t.Fatalf("want invalid_task_state, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "current.json"), []byte(`{"id":"task_bad","title":"bad","stage":"done","status":"paused","expected_action":"none","updated_at":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = NewManager(dir).Current()
	if err == nil || !strings.Contains(err.Error(), "invalid_task_state") {
		t.Fatalf("want invalid_task_state for paused done, got %v", err)
	}
}

func TestValidateStateBindsPendingPatchSetToExecutionConfirmation(t *testing.T) {
	base := app.TaskState{ID: "task_test", Title: "test", Stage: app.StageExecution, Status: app.TaskStatusActive, ExpectedAction: app.ExpectedUserConfirmation, PendingPatchSetID: "patch_test"}
	if err := ValidateState(base); err != nil {
		t.Fatal(err)
	}
	badAction := base
	badAction.ExpectedAction = app.ExpectedLLMResponse
	if err := ValidateState(badAction); err == nil {
		t.Fatal("pending patchset accepted without user confirmation")
	}
	badStage := base
	badStage.Stage = app.StageValidation
	if err := ValidateState(badStage); err == nil {
		t.Fatal("pending patchset accepted outside execution")
	}
	badID := base
	badID.PendingPatchSetID = "../patch"
	if err := ValidateState(badID); err == nil {
		t.Fatal("unsafe pending patchset id accepted")
	}
}

func TestAcceptPendingPatchSetFinalizesExecutionAtomically(t *testing.T) {
	mgr := NewManager(t.TempDir())
	if _, err := mgr.Start("update docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetPlanningOutput("update", []string{"docs updated"}, []string{"edit docs"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RecordPlanningApproval("approved", "test", 1, "approved"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ApproveCurrentPlanning(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetPendingPatchSet("patch_test"); err != nil {
		t.Fatal(err)
	}
	state, err := mgr.AcceptPendingPatchSet("patch_test", "workspace patch applied", []string{"app:evidence:v2:evidence_test"})
	if err != nil {
		t.Fatal(err)
	}
	if state.PendingPatchSetID != "" || state.ExpectedAction != app.ExpectedLLMResponse || state.CurrentStep != "edit docs" || state.LastAcceptedExecutionID == "" || len(state.ValidationEvidence) != 1 {
		t.Fatalf("bad applied state: %+v", state)
	}
	if len(state.AppliedPatchEvidence) != 1 || state.AppliedPatchEvidence[0] != "app:evidence:v2:evidence_test" {
		t.Fatalf("first applied patch evidence missing: %+v", state.AppliedPatchEvidence)
	}
	if _, err := mgr.SetPendingPatchSet("patch_second"); err != nil {
		t.Fatal(err)
	}
	state, err = mgr.AcceptPendingPatchSet("patch_second", "second workspace patch applied", []string{"app:evidence:v2:evidence_second"})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.ValidationEvidence) != 1 || state.ValidationEvidence[0] != "app:evidence:v2:evidence_second" || len(state.AppliedPatchEvidence) != 2 {
		t.Fatalf("applied patch evidence was overwritten: %+v", state)
	}
}

func TestPendingPatchSetBlocksTaskFocusLoss(t *testing.T) {
	mgr := NewManager(t.TempDir())
	first, err := mgr.Start("first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetPendingPatchSet("patch_test"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearCurrentFocus(); err == nil || app.AsError(err).Code != "patchset_pending" {
		t.Fatalf("pending patch focus cleared: %v", err)
	}
	if _, err := mgr.ArchiveTaskMetadata(first.ID); err == nil || app.AsError(err).Code != "patchset_pending" {
		t.Fatalf("pending patch task archived: %v", err)
	}
	current, err := mgr.Current()
	if err != nil || current.ID != first.ID || current.PendingPatchSetID != "patch_test" {
		t.Fatalf("pending task focus changed: %+v err=%v", current, err)
	}
}

func TestPausedPendingPatchSetBlocksStartingReplacementTask(t *testing.T) {
	mgr := NewManager(t.TempDir())
	first, err := mgr.Start("first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetPendingPatchSet("patch_test"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Pause(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start("replacement"); err == nil || app.AsError(err).Code != "patchset_pending" {
		t.Fatalf("paused pending task was replaced: %v", err)
	}
	current, err := mgr.Current()
	if err != nil || current.ID != first.ID || current.PendingPatchSetID != "patch_test" || current.Status != app.TaskStatusPaused {
		t.Fatalf("pending task focus changed: %+v err=%v", current, err)
	}
}

func TestPendingPatchSetBlocksRestoringTaskOverCurrentFocus(t *testing.T) {
	mgr := NewManager(t.TempDir())
	archived, err := mgr.Start("archived")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Pause(); err != nil {
		t.Fatal(err)
	}
	current, err := mgr.Start("current")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ArchiveTaskMetadata(archived.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Move(app.StageExecution); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetPendingPatchSet("patch_current"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RestoreArchivedTask(archived.ID, "session_restore"); err == nil || app.AsError(err).Code != "patchset_pending" {
		t.Fatalf("archived task replaced pending current focus: %v", err)
	}
	gotCurrent, err := mgr.Current()
	if err != nil || gotCurrent.ID != current.ID || gotCurrent.PendingPatchSetID != "patch_current" {
		t.Fatalf("pending current task changed: %+v err=%v", gotCurrent, err)
	}
	gotArchived, err := mgr.Get(archived.ID)
	if err != nil || gotArchived.ArchivedAt == nil {
		t.Fatalf("blocked restore mutated archived task: %+v err=%v", gotArchived, err)
	}
}
