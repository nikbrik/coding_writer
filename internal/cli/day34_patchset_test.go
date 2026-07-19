package cli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/patchset"
	"github.com/nikbrik/coding_writer/internal/process"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

func TestTUIBackendApplyPatchSetPersistsEvidenceAcrossRestart(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "before\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	task, err := rt.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	readme, _, err := ws.Read("README.md", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{
		{Path: "README.md", Content: "after\n", IfSHA256: readme.SHA256},
		{Path: "docs/day34-map.md", Content: "map\n", IfSHA256: "absent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := patchset.Store{StorageDir: storageDir}
	if err := store.Save(patch); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
		t.Fatal(err)
	}

	restarted, err := newRuntime(ctx, &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newChatBackendFromRuntime(restarted).ApplyPatchSet(ctx, "session_new", patch.ID, patch.DiffSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.PatchSet == nil || resp.PatchSet.Status != string(patchset.Applied) || resp.Task == nil {
		t.Fatalf("bad apply response: %+v", resp)
	}
	if resp.Task.PendingPatchSetID != "" || resp.Task.ExpectedAction != app.ExpectedLLMResponse || resp.Task.CurrentStep != "update project docs" || resp.Task.LastAcceptedExecutionID == "" {
		t.Fatalf("bad finalized task: %+v", resp.Task)
	}
	if len(resp.AppliedArtifacts) != 2 || resp.AppliedArtifacts[0] != "README.md" || resp.AppliedArtifacts[1] != "docs/day34-map.md" {
		t.Fatalf("wrong applied paths: %#v", resp.AppliedArtifacts)
	}
	day34AssertFile(t, filepath.Join(root, "README.md"), "after\n")
	day34AssertFile(t, filepath.Join(root, "docs/day34-map.md"), "map\n")

	current, err := restarted.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	refs := durableWorkspacePatchEvidence(storageDir, current.ID, "session_after_restart", current.ValidationEvidence)
	if len(refs) != 1 {
		t.Fatalf("workspace evidence was not propagated after restart: %#v", refs)
	}
	records, err := process.NewTrustedEvidenceStore(storageDir).Validate(current.ID, "session_after_restart", refs)
	if err != nil || len(records) != 1 || records[0].PatchSetID != patch.ID || len(records[0].Paths) != 2 {
		t.Fatalf("bad workspace evidence: %#v %v", records, err)
	}
}

func TestTUIBackendKeepsEvidenceForTwoAppliedPatchSetsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	backend := newChatBackendFromRuntime(rt)
	store := patchset.Store{StorageDir: storageDir}
	task, _ := rt.Tasks.Current()
	ws, _ := workspace.Open(ctx, root)
	readme, _, _ := ws.Read("README.md", 1, 10)
	first, err := patchset.Create(ctx, ws, "session_one", task.ID, []workspace.Change{{Path: "README.md", Content: "first\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(first); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(first.ID); err != nil {
		t.Fatal(err)
	}
	firstResp, err := backend.ApplyPatchSet(ctx, "session_one", first.ID, first.DiffSHA256)
	if err != nil || !firstResp.OK {
		t.Fatalf("first apply: %+v %v", firstResp, err)
	}
	second, err := patchset.Create(ctx, ws, "session_two", task.ID, []workspace.Change{{Path: "docs/map.md", Content: "map\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(second); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(second.ID); err != nil {
		t.Fatal(err)
	}
	secondResp, err := backend.ApplyPatchSet(ctx, "session_two", second.ID, second.DiffSHA256)
	if err != nil || !secondResp.OK {
		t.Fatalf("second apply: %+v %v", secondResp, err)
	}
	restarted, err := newRuntime(ctx, &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	recovered, ok, err := newChatBackendFromRuntime(restarted).CurrentTask()
	if err != nil || !ok {
		t.Fatalf("restart task: %+v ok=%v err=%v", recovered, ok, err)
	}
	if len(recovered.ValidationEvidence) != 1 || len(recovered.AppliedPatchEvidence) != 2 || recovered.ValidationEvidence[0] != recovered.AppliedPatchEvidence[1] {
		t.Fatalf("wrong latest/cumulative evidence: %+v", recovered)
	}
	records, err := process.NewTrustedEvidenceStore(storageDir).Validate(recovered.ID, "session_after_restart", recovered.AppliedPatchEvidence)
	if err != nil || len(records) != 2 || records[0].PatchSetID == records[1].PatchSetID {
		t.Fatalf("two applied PatchSets not visible after restart: %#v err=%v", records, err)
	}
}

func TestTUIBackendRejectAndForeignApplyDoNotMutateWorkspace(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	task, _ := rt.Tasks.Current()
	ws, _ := workspace.Open(ctx, root)
	readme, _, _ := ws.Read("README.md", 1, 10)
	store := patchset.Store{StorageDir: storageDir}

	foreign, err := patchset.Create(ctx, ws, "session_old", "task_foreign", []workspace.Change{{Path: "README.md", Content: "foreign\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(foreign.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := newChatBackendFromRuntime(rt).ApplyPatchSet(ctx, "session_new", foreign.ID, foreign.DiffSHA256); err == nil {
		t.Fatal("foreign patch applied")
	}
	day34AssertFile(t, filepath.Join(root, "README.md"), "base\n")
	if _, err := rt.Tasks.ClearPendingPatchSet(foreign.ID); err != nil {
		t.Fatal(err)
	}

	rejected, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "rejected\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(rejected); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(rejected.ID); err != nil {
		t.Fatal(err)
	}
	resp, err := newChatBackendFromRuntime(rt).RejectPatchSet(ctx, "session_new", rejected.ID)
	if err != nil || !resp.OK || resp.PatchSet == nil || resp.PatchSet.Status != string(patchset.Rejected) {
		t.Fatalf("bad reject response: %+v %v", resp, err)
	}
	day34AssertFile(t, filepath.Join(root, "README.md"), "base\n")
	state, _ := rt.Tasks.Current()
	if state.PendingPatchSetID != "" || state.LastAcceptedExecutionID != "" {
		t.Fatalf("reject mutated accepted execution state: %+v", state)
	}
}

func TestTUIBackendPausedTaskCannotApplyOrRejectPatchSet(t *testing.T) {
	for _, decision := range []string{"apply", "reject"} {
		t.Run(decision, func(t *testing.T) {
			ctx := context.Background()
			root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
			t.Chdir(root)
			storageDir := t.TempDir()
			rt := day34RuntimeWithExecutionTask(t, storageDir)
			task, _ := rt.Tasks.Current()
			ws, _ := workspace.Open(ctx, root)
			readme, _, _ := ws.Read("README.md", 1, 10)
			patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
			if err != nil {
				t.Fatal(err)
			}
			store := patchset.Store{StorageDir: storageDir}
			if err := store.Save(patch); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Tasks.Pause(); err != nil {
				t.Fatal(err)
			}
			backend := newChatBackendFromRuntime(rt)
			if decision == "apply" {
				_, err = backend.ApplyPatchSet(ctx, "session_new", patch.ID, patch.DiffSHA256)
			} else {
				_, err = backend.RejectPatchSet(ctx, "session_new", patch.ID)
			}
			if err == nil || app.AsError(err).Code != "task_paused" {
				t.Fatalf("paused %s error=%v", decision, err)
			}
			day34AssertFile(t, filepath.Join(root, "README.md"), "base\n")
			stored, err := store.Load(patch.ID)
			if err != nil || stored.Status != patchset.Pending {
				t.Fatalf("paused %s changed patchset: %+v %v", decision, stored, err)
			}
			state, _ := rt.Tasks.Current()
			if state.PendingPatchSetID != patch.ID || state.Status != app.TaskStatusPaused {
				t.Fatalf("paused %s changed task: %+v", decision, state)
			}
		})
	}
}

func TestTUIBackendReconcilesTerminalPatchSetAfterRestart(t *testing.T) {
	for _, terminal := range []string{"applied", "rejected"} {
		t.Run(terminal, func(t *testing.T) {
			ctx := context.Background()
			root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
			t.Chdir(root)
			storageDir := t.TempDir()
			rt := day34RuntimeWithExecutionTask(t, storageDir)
			task, _ := rt.Tasks.Current()
			ws, _ := workspace.Open(ctx, root)
			readme, _, _ := ws.Read("README.md", 1, 10)
			patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
			if err != nil {
				t.Fatal(err)
			}
			store := patchset.Store{StorageDir: storageDir}
			if err := store.Save(patch); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
				t.Fatal(err)
			}
			if terminal == "applied" {
				if _, err := store.Apply(ctx, patch.ID, patch.DiffSHA256); err != nil {
					t.Fatal(err)
				}
			} else if _, err := store.Reject(patch.ID); err != nil {
				t.Fatal(err)
			}

			restarted, err := newRuntime(ctx, &globalOptions{StorageDir: storageDir, Model: "fake/model"})
			if err != nil {
				t.Fatal(err)
			}
			recovered, ok, err := newChatBackendFromRuntime(restarted).CurrentTask()
			if err != nil || !ok || recovered.PendingPatchSetID != "" {
				t.Fatalf("terminal %s not reconciled: %+v ok=%v err=%v", terminal, recovered, ok, err)
			}
			if terminal == "applied" {
				day34AssertFile(t, filepath.Join(root, "README.md"), "changed\n")
				if len(recovered.ValidationEvidence) != 1 || len(recovered.AppliedPatchEvidence) != 1 {
					t.Fatalf("applied recovery lost evidence: %+v", recovered)
				}
			} else {
				day34AssertFile(t, filepath.Join(root, "README.md"), "base\n")
				if len(recovered.Decisions) == 0 || recovered.Decisions[len(recovered.Decisions)-1] != "workspace patch rejected after restart: "+patch.ID {
					t.Fatalf("rejected recovery not visible: %+v", recovered.Decisions)
				}
			}
		})
	}
}

func TestTUIBackendResumeReconcilesApplyThatFinishedBeforeTaskPause(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	task, _ := rt.Tasks.Current()
	ws, _ := workspace.Open(ctx, root)
	readme, _, _ := ws.Read("README.md", 1, 10)
	patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := patchset.Store{StorageDir: storageDir}
	if err := store.Save(patch); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(ctx, patch.ID, patch.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	backend := newChatBackendFromRuntime(rt)
	if _, _, err := backend.CurrentTask(); err == nil || app.AsError(err).Code != "task_paused" {
		t.Fatalf("paused terminal patch must require resume: %v", err)
	}
	recovered, err := backend.ResumeTask()
	if err != nil || recovered.Status != app.TaskStatusActive || recovered.PendingPatchSetID != "" || len(recovered.AppliedPatchEvidence) != 1 {
		t.Fatalf("resume did not reconcile applied patch: %+v err=%v", recovered, err)
	}
	day34AssertFile(t, filepath.Join(root, "README.md"), "changed\n")
}

func TestTUIBackendResumeReconcilesRejectThatFinishedBeforeTaskPause(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	task, _ := rt.Tasks.Current()
	ws, _ := workspace.Open(ctx, root)
	readme, _, _ := ws.Read("README.md", 1, 10)
	patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := patchset.Store{StorageDir: storageDir}
	if err := store.Save(patch); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reject(patch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Pause(); err != nil {
		t.Fatal(err)
	}
	recovered, err := newChatBackendFromRuntime(rt).ResumeTask()
	if err != nil || recovered.Status != app.TaskStatusActive || recovered.PendingPatchSetID != "" {
		t.Fatalf("resume did not reconcile rejected patch: %+v err=%v", recovered, err)
	}
	day34AssertFile(t, filepath.Join(root, "README.md"), "base\n")
}

func TestTUIBackendTerminalRecoveryRejectsForeignMetadata(t *testing.T) {
	ctx := context.Background()
	for _, mismatch := range []string{"task", "workspace"} {
		t.Run(mismatch, func(t *testing.T) {
			root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
			t.Chdir(root)
			storageDir := t.TempDir()
			rt := day34RuntimeWithExecutionTask(t, storageDir)
			task, _ := rt.Tasks.Current()
			patchRoot := root
			patchTaskID := task.ID
			wantCode := "patchset_task_mismatch"
			if mismatch == "task" {
				patchTaskID = "task_foreign"
			} else {
				patchRoot = day34GitRepo(t, map[string]string{"README.md": "other\n"})
				wantCode = "patchset_workspace_mismatch"
			}
			ws, err := workspace.Open(ctx, patchRoot)
			if err != nil {
				t.Fatal(err)
			}
			readme, _, _ := ws.Read("README.md", 1, 10)
			patch, err := patchset.Create(ctx, ws, "session_old", patchTaskID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
			if err != nil {
				t.Fatal(err)
			}
			store := patchset.Store{StorageDir: storageDir}
			if err := store.Save(patch); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Reject(patch.ID); err != nil {
				t.Fatal(err)
			}
			_, _, err = newChatBackendFromRuntime(rt).CurrentTask()
			if err == nil || app.AsError(err).Code != wantCode {
				t.Fatalf("%s mismatch accepted: %v", mismatch, err)
			}
			state, _ := rt.Tasks.Current()
			if state.PendingPatchSetID != patch.ID {
				t.Fatalf("%s mismatch cleared pending task: %+v", mismatch, state)
			}
		})
	}
}

func TestTUIBackendLifecycleUsesSameTaskTurnLock(t *testing.T) {
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	backend := newChatBackendFromRuntime(rt)
	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- withChatTurnLock(rt, "holder", false, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	pauseDone := make(chan error, 1)
	go func() {
		_, err := backend.PauseTask()
		pauseDone <- err
	}()
	select {
	case err := <-pauseDone:
		t.Fatalf("pause bypassed active task turn lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	if err := <-pauseDone; err != nil {
		t.Fatal(err)
	}
}

func TestTypedTaskMutationsUseStableTaskTurnLock(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) *runtime
		line  string
	}{
		{
			name: "pause",
			setup: func(t *testing.T) *runtime {
				return day34RuntimeWithExecutionTask(t, t.TempDir())
			},
			line: "/task pause",
		},
		{
			name: "start",
			setup: func(t *testing.T) *runtime {
				rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rt.Tasks.Start("paused"); err != nil {
					t.Fatal(err)
				}
				if _, err := rt.Tasks.Pause(); err != nil {
					t.Fatal(err)
				}
				return rt
			},
			line: "/task start replacement",
		},
		{
			name: "restore",
			setup: func(t *testing.T) *runtime {
				rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: t.TempDir(), Model: "fake/model"})
				if err != nil {
					t.Fatal(err)
				}
				task, err := rt.Tasks.Start("archived")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rt.Tasks.ArchiveTaskMetadata(task.ID); err != nil {
					t.Fatal(err)
				}
				return rt
			},
			line: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := tt.setup(t)
			line := tt.line
			if tt.name == "restore" {
				items, err := rt.Tasks.ListTasks()
				if err != nil || len(items) != 1 {
					t.Fatalf("archived task missing: %+v err=%v", items, err)
				}
				line = "/task restore " + items[0].State.ID
			}
			locked := make(chan struct{})
			release := make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- withChatTurnLock(rt, "holder", false, func() error {
					close(locked)
					<-release
					return nil
				})
			}()
			<-locked
			commandDone := make(chan error, 1)
			go func() {
				_, err := handleSlashResult(context.Background(), io.Discard, rt, "session_typed", line)
				commandDone <- err
			}()
			select {
			case err := <-commandDone:
				t.Fatalf("typed task mutation bypassed task turn lock: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			if err := <-holderDone; err != nil {
				t.Fatal(err)
			}
			if err := <-commandDone; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPendingPatchSetBlocksNewContextAfterPause(t *testing.T) {
	rt := day34RuntimeWithExecutionTask(t, t.TempDir())
	if _, err := rt.Tasks.SetPendingPatchSet("patch_pending"); err != nil {
		t.Fatal(err)
	}
	if _, err := newChatBackendFromRuntime(rt).PauseTask(); err != nil {
		t.Fatal(err)
	}
	result, err := handleSlashResult(context.Background(), io.Discard, rt, "session_old", "/new")
	if err != nil {
		t.Fatal(err)
	}
	if result.ActiveSessionID != "" || result.PendingBlocked == "" {
		t.Fatalf("/new bypassed pending patch: %+v", result)
	}
	current, err := rt.Tasks.Current()
	if err != nil || current.PendingPatchSetID != "patch_pending" || current.Status != app.TaskStatusPaused {
		t.Fatalf("pending paused task changed: %+v err=%v", current, err)
	}
}

func TestTypedPauseResumeRemainAvailableWithPendingPatchSet(t *testing.T) {
	root := day34GitRepo(t, map[string]string{"README.md": "before\n"})
	t.Chdir(root)
	rt := day34RuntimeWithExecutionTask(t, t.TempDir())
	task, err := rt.Tasks.Current()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	readme, _, err := ws.Read("README.md", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := patchset.Create(context.Background(), ws, "session_typed", task.ID, []workspace.Change{{Path: "README.md", Content: "after\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (patchset.Store{StorageDir: rt.StorageDir}).Save(patch); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
		t.Fatal(err)
	}
	paused, err := handleSlashResult(context.Background(), io.Discard, rt, "session_typed", "/task pause")
	if err != nil || paused.ActiveTask == nil || paused.ActiveTask.Status != app.TaskStatusPaused || paused.ActiveTask.PendingPatchSetID != patch.ID {
		t.Fatalf("typed pause failed with pending patch: %+v err=%v", paused, err)
	}
	resumed, err := handleSlashResult(context.Background(), io.Discard, rt, "session_typed", "/task resume")
	if err != nil || resumed.ActiveTask == nil || resumed.ActiveTask.Status != app.TaskStatusActive || resumed.ActiveTask.PendingPatchSetID != patch.ID {
		t.Fatalf("typed resume failed with pending patch: %+v err=%v", resumed, err)
	}
}

func TestTUIBackendConcurrentRecoveryReusesWorkspaceEvidence(t *testing.T) {
	ctx := context.Background()
	root := day34GitRepo(t, map[string]string{"README.md": "base\n"})
	t.Chdir(root)
	storageDir := t.TempDir()
	rt := day34RuntimeWithExecutionTask(t, storageDir)
	task, _ := rt.Tasks.Current()
	ws, _ := workspace.Open(ctx, root)
	readme, _, _ := ws.Read("README.md", 1, 10)
	patch, err := patchset.Create(ctx, ws, "session_old", task.ID, []workspace.Change{{Path: "README.md", Content: "changed\n", IfSHA256: readme.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := patchset.Store{StorageDir: storageDir}
	if err := store.Save(patch); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPendingPatchSet(patch.ID); err != nil {
		t.Fatal(err)
	}
	paths := []string{"README.md"}
	wantToken, _, err := process.NewTrustedEvidenceStore(storageDir).IssueWorkspacePatch(task.ID, "session_old", patch.ID, patch.DiffSHA256, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(ctx, patch.ID, patch.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	backend := newChatBackendFromRuntime(rt)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state, ok, currentErr := backend.CurrentTask()
			if currentErr != nil {
				errs <- currentErr
				return
			}
			if !ok || state.PendingPatchSetID != "" {
				errs <- app.NewError(app.CategoryValidation, "bad_recovery", "concurrent recovery did not finalize task", nil)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	state, _ := rt.Tasks.Current()
	if len(state.ValidationEvidence) != 1 || state.ValidationEvidence[0] != wantToken || len(state.AppliedPatchEvidence) != 1 {
		t.Fatalf("recovery did not reuse evidence: %+v want=%s", state, wantToken)
	}
	entries, err := os.ReadDir(filepath.Join(storageDir, "trusted_evidence"))
	jsonFiles := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			jsonFiles++
		}
	}
	if err != nil || jsonFiles != 1 {
		t.Fatalf("recovery duplicated evidence: entries=%v err=%v", entries, err)
	}
}

func day34RuntimeWithExecutionTask(t *testing.T, storageDir string) *runtime {
	t.Helper()
	rt, err := newRuntime(context.Background(), &globalOptions{StorageDir: storageDir, Model: "fake/model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.Start("Day 34 workspace task"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.SetPlanningOutput("update docs", []string{"docs updated"}, []string{"update project docs"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.RecordPlanningApproval("approved", "test", 1, "approved"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Tasks.ApproveCurrentPlanning(); err != nil {
		t.Fatal(err)
	}
	return rt
}

func day34GitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	day34Git(t, root, "init")
	day34Git(t, root, "config", "user.email", "test@example.com")
	day34Git(t, root, "config", "user.name", "Test")
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	day34Git(t, root, "add", ".")
	day34Git(t, root, "commit", "-m", "base")
	return root
}

func day34Git(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func day34AssertFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("%s=%q want %q", path, data, want)
	}
}
