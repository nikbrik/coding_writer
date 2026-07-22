package patchset

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/nikbrik/coding_writer/internal/storage"
	"github.com/nikbrik/coding_writer/internal/workspace"
)

func TestApplyAndConflictLeaveWorkspaceSafe(t *testing.T) {
	root := t.TempDir()
	testGit(t, root, "init")
	testGit(t, root, "config", "user.email", "test@example.com")
	testGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "add", "a.txt")
	testGit(t, root, "commit", "-m", "base")
	ws, err := workspace.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := ws.Read("a.txt", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}, {Path: "docs/map.md", Content: "map\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	applied, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err != nil || applied.Status != Applied {
		t.Fatalf("apply: %#v %v", applied, err)
	}
	data, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	if string(data) != "next\n" {
		t.Fatalf("got %q", data)
	}
	if recovered, err := store.Apply(context.Background(), p.ID, p.DiffSHA256); err != nil || recovered.Status != Applied {
		t.Fatalf("applied patch recovery must be idempotent: %#v %v", recovered, err)
	}
}

func TestApplyRecoversAfterProcessStopsWithDurableJournal(t *testing.T) {
	for _, crashIndex := range []int{0, 1} {
		t.Run(fmt.Sprintf("after_file_%d", crashIndex), func(t *testing.T) {
			root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"})
			a, _, _ := ws.Read("a.txt", 1, 10)
			b, _, _ := ws.Read("b.txt", 1, 10)
			p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{
				{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256},
				{Path: "b.txt", Content: "b1\n", IfSHA256: b.SHA256},
			})
			if err != nil {
				t.Fatal(err)
			}
			storageDir := t.TempDir()
			crashed := false
			store := Store{StorageDir: storageDir, afterInstall: func(index int) error {
				if index == crashIndex && !crashed {
					crashed = true
					return errSimulatedApplyCrash
				}
				return nil
			}}
			if err := store.Save(p); err != nil {
				t.Fatal(err)
			}
			interrupted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
			if !errors.Is(err, errSimulatedApplyCrash) || interrupted.Status != Pending || interrupted.Journal == nil || interrupted.Journal.Phase != journalApplying {
				t.Fatalf("durable interruption state: patch=%#v err=%v", interrupted, err)
			}
			stored, err := (Store{StorageDir: storageDir}).Load(p.ID)
			if err != nil || stored.Status != Pending || stored.Journal == nil || stored.Journal.Phase != journalApplying {
				t.Fatalf("persisted apply journal: patch=%#v err=%v", stored, err)
			}

			recovered, err := (Store{StorageDir: storageDir}).Apply(context.Background(), p.ID, p.DiffSHA256)
			if err != nil || recovered.Status != Applied || recovered.Journal != nil {
				t.Fatalf("restart recovery: patch=%#v err=%v", recovered, err)
			}
			assertFile(t, filepath.Join(root, "a.txt"), "a1\n")
			assertFile(t, filepath.Join(root, "b.txt"), "b1\n")
			assertNoPatchTemps(t, root)
		})
	}
}

func TestRejectBlocksInterruptedApplyJournal(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	storageDir := t.TempDir()
	store := Store{StorageDir: storageDir, afterInstall: func(int) error { return errSimulatedApplyCrash }}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	interrupted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if !errors.Is(err, errSimulatedApplyCrash) || interrupted.Journal == nil {
		t.Fatalf("apply was not interrupted with a journal: patch=%#v err=%v", interrupted, err)
	}
	if rejected, err := (Store{StorageDir: storageDir}).Reject(p.ID); err == nil || rejected.Status != Pending || rejected.Journal == nil || !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("Reject did not block active journal: patch=%#v err=%v", rejected, err)
	}
	stored, err := (Store{StorageDir: storageDir}).Load(p.ID)
	if err != nil || stored.Status != Pending || stored.Journal == nil || stored.Journal.Phase != journalApplying {
		t.Fatalf("Reject changed interrupted journal: patch=%#v err=%v", stored, err)
	}
	recovered, err := (Store{StorageDir: storageDir}).Apply(context.Background(), p.ID, p.DiffSHA256)
	if err != nil || recovered.Status != Applied || recovered.Journal != nil {
		t.Fatalf("interrupted journal did not remain recoverable: patch=%#v err=%v", recovered, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "agent\n")
}

func TestRecoveryRejectsHardlinkedTransactionArtifact(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"base.txt": "base\n"})
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "new.txt", Content: "agent\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Journal = &ApplyJournal{Phase: journalApplying}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	temp, _ := artifactNames(p.ID, 0)
	if err := os.Link(outside, filepath.Join(root, temp)); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted || conflicted.Journal != nil {
		t.Fatalf("hardlinked recovery artifact was not rejected: patch=%#v err=%v", conflicted, err)
	}
	assertFile(t, outside, "agent\n")
	info, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("outside hardlink mode changed: %o", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("hardlinked artifact was installed: %v", err)
	}
	assertNoPatchTemps(t, root)
}

func TestInstallRechecksTransactionArtifactLinkCount(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"base.txt": "base\n"})
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "new.txt", Content: "agent\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	temp, _ := artifactNames(p.ID, 0)
	outsideAlias := filepath.Join(t.TempDir(), "outside-alias.txt")
	linked := false
	store := Store{StorageDir: t.TempDir(), afterArtifactCheck: func(index int) {
		if index == 0 && !linked {
			if err := os.Link(filepath.Join(root, temp), outsideAlias); err != nil {
				t.Fatal(err)
			}
			linked = true
		}
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || !linked || conflicted.Status != Conflicted || conflicted.Journal != nil {
		t.Fatalf("post-check hardlink was installed: patch=%#v linked=%v err=%v", conflicted, linked, err)
	}
	assertFile(t, outsideAlias, "agent\n")
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("hardlinked temp became target: %v", err)
	}
	assertNoPatchTemps(t, root)
}

func TestInstallRechecksTransactionArtifactIdentityAndMode(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"base.txt": "base\n"})
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "new.txt", Content: "agent\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	temp, _ := artifactNames(p.ID, 0)
	replacement := filepath.Join(root, ".replacement")
	swapped := false
	store := Store{StorageDir: t.TempDir(), afterArtifactCheck: func(index int) {
		if index != 0 || swapped {
			return
		}
		if err := os.WriteFile(replacement, []byte("agent\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(replacement, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, filepath.Join(root, temp)); err != nil {
			t.Fatal(err)
		}
		swapped = true
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || !swapped || conflicted.Status != Conflicted || conflicted.Journal != nil {
		t.Fatalf("same-content wrong-mode artifact was installed: patch=%#v err=%v", conflicted, err)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("replacement artifact became target: %v", err)
	}
	assertNoPatchTemps(t, root)
}

func TestRollbackRecoveryRejectsHardlinkedBackup(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	p.Journal = &ApplyJournal{Phase: journalRollingBack, FailureStatus: Conflicted, FailureReason: "injected rollback"}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("agent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside-base.txt")
	if err := os.WriteFile(outside, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, backup := artifactNames(p.ID, 0)
	if err := os.Link(outside, filepath.Join(root, backup)); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Failed || failed.Journal == nil || failed.Journal.Phase != journalRollingBack {
		t.Fatalf("hardlinked rollback backup was restored: patch=%#v err=%v", failed, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "agent\n")
	assertFile(t, outside, "base\n")
	info, statErr := os.Stat(outside)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("outside rollback source mode changed: %o", info.Mode().Perm())
	}
}

func TestDefaultApplyRejectsParentSymlinkSwapWithoutEscaping(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"docs/a.txt": "base\n"})
	old, _, _ := ws.Read("docs/a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "docs/a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	assertPath := filepath.Join(outside, "a.txt")
	if err := os.WriteFile(assertPath, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "docs-held")
	swapped := false
	store := Store{StorageDir: t.TempDir(), beforeInstall: func(index int) {
		if index != 0 || swapped {
			return
		}
		swapped = true
		if err := os.Rename(filepath.Join(root, "docs"), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "docs")); err != nil {
			t.Fatal(err)
		}
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted || !swapped {
		t.Fatalf("parent swap was not a conflict: patch=%#v err=%v", conflicted, err)
	}
	assertFile(t, assertPath, "outside\n")
	assertFile(t, filepath.Join(moved, "a.txt"), "base\n")
	assertNoPatchTemps(t, outside)
	assertNoPatchTemps(t, moved)
}

func TestDefaultApplySymlinkSwapAfterBindingCheckCannotEscape(t *testing.T) {
	requireUnixDirfd(t)
	root, ws := patchRepo(t, map[string]string{"docs/a.txt": "base\n"})
	old, _, _ := ws.Read("docs/a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "docs/a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "a.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "docs-held")
	syncCalls := 0
	swapped := false
	store := Store{StorageDir: t.TempDir(), syncFile: func(string) error {
		syncCalls++
		// Initial preparation syncs the backup and temp. The third call is the
		// artifact recheck after ValidateBindings and immediately before Install.
		if syncCalls == 3 {
			if err := os.Rename(filepath.Join(root, "docs"), moved); err != nil {
				return err
			}
			if err := os.Symlink(outside, filepath.Join(root, "docs")); err != nil {
				return err
			}
			swapped = true
		}
		return nil
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || !swapped || conflicted.Status != Conflicted {
		t.Fatalf("post-binding symlink swap was not confined: patch=%#v err=%v", conflicted, err)
	}
	assertFile(t, outsideFile, "outside\n")
	assertFile(t, filepath.Join(moved, "a.txt"), "base\n")
	assertNoPatchTemps(t, outside)
	assertNoPatchTemps(t, moved)
}

func TestDefaultApplyRejectsWorkspaceAncestorSymlinkSwapBeforeTransactionOpen(t *testing.T) {
	requireUnixDirfd(t)
	container := t.TempDir()
	holder := filepath.Join(container, "holder")
	root := filepath.Join(holder, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "init")
	testGit(t, root, "config", "user.email", "test@example.com")
	testGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "add", "a.txt")
	testGit(t, root, "commit", "-m", "base")
	ws, err := workspace.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}

	outsideHolder := t.TempDir()
	outsideRoot := filepath.Join(outsideHolder, "repo")
	if err := os.Mkdir(outsideRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideRoot, "a.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	movedHolder := filepath.Join(container, "holder-held")
	baseStore := Store{StorageDir: t.TempDir()}
	swapped := false
	store := Store{StorageDir: baseStore.StorageDir, save: func(next PatchSet) error {
		if err := baseStore.Save(next); err != nil {
			return err
		}
		if next.Journal == nil || next.Journal.Phase != journalApplying || swapped {
			return nil
		}
		if err := os.Rename(holder, movedHolder); err != nil {
			return err
		}
		if err := os.Symlink(outsideHolder, holder); err != nil {
			return err
		}
		swapped = true
		return nil
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	interrupted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || !swapped || interrupted.Status != Pending || interrupted.Journal == nil {
		t.Fatalf("workspace ancestor swap was not rejected: patch=%#v err=%v", interrupted, err)
	}
	assertFile(t, outsideFile, "outside\n")
	assertFile(t, filepath.Join(movedHolder, "repo", "a.txt"), "base\n")
	assertNoPatchTemps(t, outsideHolder)
	assertNoPatchTemps(t, movedHolder)

	if err := os.Remove(holder); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(movedHolder, holder); err != nil {
		t.Fatal(err)
	}
	recovered, err := baseStore.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err != nil || recovered.Status != Applied || recovered.Journal != nil {
		t.Fatalf("journal did not recover after restoring workspace binding: patch=%#v err=%v", recovered, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "agent\n")
}

func TestApplyPreservesSpaceInParentDirectoryName(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"dir /a.txt": "base\n"})
	old, _, _ := ws.Read("dir /a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "dir /a.txt", Content: "agent\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	applied, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err != nil || applied.Status != Applied {
		t.Fatalf("apply path with parent space: patch=%#v err=%v", applied, err)
	}
	assertFile(t, filepath.Join(root, "dir ", "a.txt"), "agent\n")
	if _, err := os.Stat(filepath.Join(root, "dir", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("trimmed parent path was created: %v", err)
	}
}

func TestApplyConflictAndRejectDoNotChangeWorkspace(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "agent\n", IfSHA256: old.SHA256}, {Path: "new.txt", Content: "new\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("external\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted {
		t.Fatalf("expected conflict: %#v %v", conflicted, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "external\n")
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new file exists after conflict: %v", err)
	}

	p2, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "rejected.txt", Content: "no\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(p2); err != nil {
		t.Fatal(err)
	}
	rejected, err := store.Reject(p2.ID)
	if err != nil || rejected.Status != Rejected {
		t.Fatalf("reject: %#v %v", rejected, err)
	}
	if _, err := os.Stat(filepath.Join(root, "rejected.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected file exists: %v", err)
	}
}

func TestApplyConflictsWhenBaseHeadChanges(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "commit", "--allow-empty", "-m", "move head without changing files")
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted || !strings.Contains(err.Error(), "workspace HEAD changed") {
		t.Fatalf("expected HEAD conflict: %#v %v", conflicted, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "base\n")
	stored, loadErr := store.Load(p.ID)
	if loadErr != nil || stored.Status != Conflicted {
		t.Fatalf("persisted HEAD conflict: %#v %v", stored, loadErr)
	}
}

func TestCreateInstallDoesNotReplaceAppearingTarget(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"base.txt": "base\n"})
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "new.txt", Content: "agent\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	injected := false
	store := Store{StorageDir: t.TempDir(), link: func(oldPath, newPath string) error {
		if !injected {
			injected = true
			if err := os.WriteFile(newPath, []byte("external\n"), 0o644); err != nil {
				return err
			}
		}
		return os.Link(oldPath, newPath)
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted || !injected {
		t.Fatalf("appearing create target was not a conflict: %#v %v", conflicted, err)
	}
	assertFile(t, filepath.Join(root, "new.txt"), "external\n")
	assertNoPatchTemps(t, root)
}

func TestApplyRollsBackWhenSecondInstallFails(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	b, _, _ := ws.Read("b.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256}, {Path: "b.txt", Content: "b1\n", IfSHA256: b.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	failedOnce := false
	store := Store{StorageDir: t.TempDir(), rename: func(oldPath, newPath string) error {
		if !failedOnce && strings.Contains(filepath.Base(oldPath), ".cw-patch-") && filepath.Base(newPath) == "b.txt" {
			failedOnce = true
			return errors.New("injected second install failure")
		}
		return os.Rename(oldPath, newPath)
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Failed || !failedOnce {
		t.Fatalf("expected injected failure: %#v %v", failed, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a0\n")
	assertFile(t, filepath.Join(root, "b.txt"), "b0\n")
}

func TestRollbackFailurePreservesRecoverableBackup(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	b, _, _ := ws.Read("b.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256}, {Path: "b.txt", Content: "b1\n", IfSHA256: b.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	installFailed, restoreFailed := false, false
	store := Store{StorageDir: t.TempDir(), rename: func(oldPath, newPath string) error {
		if !installFailed && strings.Contains(filepath.Base(oldPath), ".cw-patch-") && filepath.Base(newPath) == "b.txt" {
			installFailed = true
			return errors.New("injected second install failure")
		}
		if installFailed && !restoreFailed && strings.Contains(filepath.Base(oldPath), ".cw-backup-") && filepath.Base(newPath) == "a.txt" {
			restoreFailed = true
			return errors.New("injected backup restore failure")
		}
		return os.Rename(oldPath, newPath)
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Failed || !installFailed || !restoreFailed || !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("expected rollback recovery failure: patch=%#v err=%v", failed, err)
	}
	backups, globErr := filepath.Glob(filepath.Join(root, ".cw-backup-*"))
	if globErr != nil || len(backups) != 1 {
		t.Fatalf("recoverable backup was not preserved: backups=%v err=%v", backups, globErr)
	}
	assertFile(t, backups[0], "a0\n")
	recovered, recoveryErr := (Store{StorageDir: store.StorageDir}).Apply(context.Background(), p.ID, p.DiffSHA256)
	if recoveryErr == nil || recovered.Status != Failed || recovered.Journal != nil {
		t.Fatalf("fresh store did not finish durable rollback: patch=%#v err=%v", recovered, recoveryErr)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a0\n")
	assertFile(t, filepath.Join(root, "b.txt"), "b0\n")
	assertNoPatchTemps(t, root)
}

func TestApplyRollsBackWhenSecondBackupFails(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	b, _, _ := ws.Read("b.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256}, {Path: "b.txt", Content: "b1\n", IfSHA256: b.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	failedOnce := false
	store := Store{StorageDir: t.TempDir(), rename: func(oldPath, newPath string) error {
		if !failedOnce && filepath.Base(oldPath) == "b.txt" && strings.Contains(filepath.Base(newPath), ".cw-backup-") {
			failedOnce = true
			return errors.New("injected second backup failure")
		}
		return os.Rename(oldPath, newPath)
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Failed || !failedOnce {
		t.Fatalf("expected injected failure: %#v %v", failed, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a0\n")
	assertFile(t, filepath.Join(root, "b.txt"), "b0\n")
	assertNoPatchTemps(t, root)
}

func TestApplyRechecksEachFileBeforeInstall(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	b, _, _ := ws.Read("b.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256}, {Path: "b.txt", Content: "b1\n", IfSHA256: b.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir(), beforeInstall: func(index int) {
		if index == 1 {
			_ = os.WriteFile(filepath.Join(root, "b.txt"), []byte("external\n"), 0o644)
		}
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	conflicted, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || conflicted.Status != Conflicted || !strings.Contains(err.Error(), "patchset_conflict") {
		t.Fatalf("expected before-install conflict, got %#v %v", conflicted, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a0\n")
	assertFile(t, filepath.Join(root, "b.txt"), "external\n")
	assertNoPatchTemps(t, root)
}

func TestApplyUsesModeFromCapturedBackup(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"script.sh": "old\n"})
	old, _, _ := ws.Read("script.sh", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "script.sh", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir(), beforeInstall: func(index int) {
		if index == 0 {
			_ = os.Chmod(filepath.Join(root, "script.sh"), 0o755)
		}
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(context.Background(), p.ID, p.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "script.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("captured backup mode was not preserved: %o", info.Mode().Perm())
	}
}

func TestApplyRecoversWhenFinalStatusSaveFails(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256}, {Path: "new.txt", Content: "new\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	baseStore := Store{StorageDir: t.TempDir()}
	saveCalls := 0
	store := Store{StorageDir: baseStore.StorageDir, save: func(next PatchSet) error {
		saveCalls++
		if saveCalls == 3 {
			return errors.New("injected final status save failure")
		}
		return baseStore.Save(next)
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Pending {
		t.Fatalf("expected pending rollback after save failure: %#v %v", failed, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a1\n")
	assertFile(t, filepath.Join(root, "new.txt"), "new\n")
	stored, err := baseStore.Load(p.ID)
	if err != nil || stored.Status != Pending || stored.Journal == nil || stored.Journal.Phase != journalApplying {
		t.Fatalf("durable journal missing after failed status save: %#v %v", stored, err)
	}
	recovered, err := baseStore.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err != nil || recovered.Status != Applied || recovered.Journal != nil {
		t.Fatalf("failed status save did not recover after restart: %#v %v", recovered, err)
	}
	assertNoPatchTemps(t, root)
}

func TestApplySyncsFilesAndWorkspaceDirsBeforeAppliedStatus(t *testing.T) {
	_, ws := patchRepo(t, map[string]string{"a.txt": "a0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{
		{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256},
		{Path: "docs/nested/new.txt", Content: "new\n", IfSHA256: "absent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	baseStore := Store{StorageDir: t.TempDir()}
	if err := baseStore.Save(p); err != nil {
		t.Fatal(err)
	}
	fileSyncs, dirSyncs := 0, 0
	appliedObserved := false
	store := Store{
		StorageDir: baseStore.StorageDir,
		syncFile: func(string) error {
			fileSyncs++
			return nil
		},
		syncDir: func(string) error {
			dirSyncs++
			return nil
		},
		save: func(next PatchSet) error {
			if next.Status == Applied {
				// Every temp is synced after writing; the update is synced again
				// after adopting the mode captured from its backup.
				if fileSyncs < len(next.Files)+1 || dirSyncs == 0 {
					return errors.New("applied status persisted before workspace sync")
				}
				appliedObserved = true
			}
			return baseStore.Save(next)
		},
	}
	if _, err := store.Apply(context.Background(), p.ID, p.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	if !appliedObserved {
		t.Fatal("applied status was not observed after file and directory sync")
	}
}

func TestApplyRollsBackWhenWorkspaceDirSyncFails(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "a0\n"})
	a, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{
		{Path: "a.txt", Content: "a1\n", IfSHA256: a.SHA256},
		{Path: "new.txt", Content: "new\n", IfSHA256: "absent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	failedOnce := false
	store := Store{StorageDir: t.TempDir(), syncDir: func(string) error {
		if !failedOnce {
			failedOnce = true
			return errors.New("injected workspace directory sync failure")
		}
		return nil
	}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	failed, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
	if err == nil || failed.Status != Failed || !failedOnce {
		t.Fatalf("expected directory sync failure rollback: %#v %v", failed, err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "a0\n")
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("created file survived directory sync rollback: %v", err)
	}
	assertNoPatchTemps(t, root)
}

func TestApplyPreservesModeAndDiffIsApplicable(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"script.sh": "#!/bin/sh\necho old\n"})
	if err := os.Chmod(filepath.Join(root, "script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	old, _, _ := ws.Read("script.sh", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "script.sh", Content: "#!/bin/sh\necho next\n", IfSHA256: old.SHA256}, {Path: "docs/map.md", Content: "map\n", IfSHA256: "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	patchFile := filepath.Join(t.TempDir(), "patch.diff")
	if err := os.WriteFile(patchFile, []byte(p.UnifiedDiff), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "apply", "--check", patchFile)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated diff is invalid: %v\n%s\n%s", err, out, p.UnifiedDiff)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(context.Background(), p.ID, p.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "script.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode changed: %o", info.Mode().Perm())
	}
}

func TestLoadRejectsTamperedPersistedContent(t *testing.T) {
	_, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	p.Files[0].NewContent = "tampered\n"
	path, _ := storage.SafeJoin(store.StorageDir, "patchsets", p.ID+".json")
	if err := storage.AtomicWriteJSON(path, p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(p.ID); err == nil {
		t.Fatal("tampered patchset loaded")
	}
}

func TestLoadRejectsTamperedBaseHead(t *testing.T) {
	_, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	p.BaseHead = strings.Repeat("0", 40)
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(p.ID); err == nil {
		t.Fatal("tampered base HEAD loaded")
	}
}

func TestLoadRejectsTamperedJournalManifestPath(t *testing.T) {
	_, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	p.Journal = &ApplyJournal{Phase: journalApplying}
	p.Files[0].Path = "../escape.txt"
	// Recompute the internal review hash to prove path validation is independent
	// from the manifest integrity check and protects recovery before any *at call.
	p.DiffSHA256 = reviewHash(p.WorkspaceRoot, p.BaseHead, p.UnifiedDiff, p.Files)
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(p.ID); err == nil || !strings.Contains(err.Error(), "patchset file") {
		t.Fatalf("tampered journal manifest path loaded: %v", err)
	}
}

func TestApplyRejectsContentNotBoundToReviewedDiff(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "reviewed\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	expectedDiff := p.DiffSHA256
	p.Files[0].NewContent = "undisclosed\n"
	p.Files[0].NewSHA256 = workspace.Hash([]byte(p.Files[0].NewContent))
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(context.Background(), p.ID, expectedDiff); err == nil || !strings.Contains(err.Error(), "reviewed diff") {
		t.Fatalf("coherent content tamper accepted: %v", err)
	}
	assertFile(t, filepath.Join(root, "a.txt"), "base\n")
}

func TestDiffSupportsEmptyAndMissingFinalNewline(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"clear.txt": "value\n", "nonl.txt": "old"})
	clear, _, _ := ws.Read("clear.txt", 1, 10)
	nonl, _, _ := ws.Read("nonl.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{
		{Path: "empty.txt", Content: "", IfSHA256: "absent"},
		{Path: "clear.txt", Content: "", IfSHA256: clear.SHA256},
		{Path: "nonl.txt", Content: "next", IfSHA256: nonl.SHA256},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertGitApplyCheck(t, root, p.UnifiedDiff)
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Apply(context.Background(), p.ID, p.DiffSHA256); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(root, "empty.txt"), "")
	assertFile(t, filepath.Join(root, "clear.txt"), "")
	assertFile(t, filepath.Join(root, "nonl.txt"), "next")
}

func TestConcurrentApplyRejectHasSingleTerminalOutcome(t *testing.T) {
	root, ws := patchRepo(t, map[string]string{"a.txt": "base\n"})
	old, _, _ := ws.Read("a.txt", 1, 10)
	p, err := Create(context.Background(), ws, "session_test", "task_test", []workspace.Change{{Path: "a.txt", Content: "next\n", IfSHA256: old.SHA256}})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{StorageDir: t.TempDir()}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := store.Apply(context.Background(), p.ID, p.DiffSHA256)
		results <- err
	}()
	go func() { defer wg.Done(); _, err := store.Reject(p.ID); results <- err }()
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("want one successful terminal decision, got %d", successes)
	}
	stored, err := store.Load(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	switch stored.Status {
	case Applied:
		assertFile(t, filepath.Join(root, "a.txt"), "next\n")
	case Rejected:
		assertFile(t, filepath.Join(root, "a.txt"), "base\n")
	default:
		t.Fatalf("unexpected terminal status %s", stored.Status)
	}
}

func patchRepo(t *testing.T, files map[string]string) (string, workspace.Workspace) {
	t.Helper()
	root := t.TempDir()
	testGit(t, root, "init")
	testGit(t, root, "config", "user.email", "test@example.com")
	testGit(t, root, "config", "user.name", "Test")
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-m", "base")
	ws, err := workspace.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	return root, ws
}

func requireUnixDirfd(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("held-dirfd safety implementation is Unix-specific")
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("%s=%q want %q", path, data, want)
	}
}

func assertGitApplyCheck(t *testing.T, root, diff string) {
	t.Helper()
	patchFile := filepath.Join(t.TempDir(), "patch.diff")
	if err := os.WriteFile(patchFile, []byte(diff), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "apply", "--check", patchFile)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated diff is invalid: %v\n%s\n%s", err, out, diff)
	}
}

func assertNoPatchTemps(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info != nil && strings.HasPrefix(info.Name(), ".cw-") {
			t.Errorf("temporary patch file remains: %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}
