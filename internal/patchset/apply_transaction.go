package patchset

import (
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	journalApplying    = "applying"
	journalRollingBack = "rolling_back"
)

// ApplyJournal is persisted before the first workspace mutation. Artifact
// names are derived from the patch ID and file index, so a restarted process
// can deterministically continue or roll back without an in-memory journal.
type ApplyJournal struct {
	Phase         string `json:"phase"`
	FailureStatus Status `json:"failure_status,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
}

type applyFileState uint8

const (
	applyFileAbsent applyFileState = iota
	applyFileBase
	applyFileNew
	applyFileOther
)

type applyConflictError struct{ error }

func conflictErrorf(format string, args ...any) error {
	return applyConflictError{error: fmt.Errorf(format, args...)}
}

func isApplyConflict(err error) bool {
	var target applyConflictError
	return errors.As(err, &target)
}

// workspaceApplyTransaction is implemented with held directory descriptors on
// darwin/linux. The fallback implementation uses os.Root confinement.
type workspaceApplyTransaction interface {
	Close() error
	EnsureArtifacts(index int) error
	Install(index int) error
	Rollback(index int) error
	Cleanup(index int) error
	SyncFileDir(index int) error
	SyncAll() error
	ValidateBindings() error
	VerifyAllNew() error
}

// errSimulatedApplyCrash is test-only: afterInstall returns it to model an
// abrupt process stop. The durable journal and workspace are intentionally
// left untouched so a fresh Store can prove restart recovery.
var errSimulatedApplyCrash = errors.New("simulated apply crash")

func artifactNames(patchID string, index int) (temp, backup string) {
	suffix := fmt.Sprintf("%s-%02d", patchID, index)
	return ".cw-patch-" + suffix, ".cw-backup-" + suffix
}

func (s Store) applyDurable(p PatchSet, preflightErr error) (PatchSet, error) {
	recovering := p.Journal != nil
	if p.Journal == nil {
		p.Journal = &ApplyJournal{Phase: journalApplying}
		p.UpdatedAt = time.Now().UTC()
		if err := s.Save(p); err != nil {
			p.Journal = nil
			return p, err
		}
	}

	createDirs := p.Journal.Phase == journalApplying
	txn, err := newWorkspaceApplyTransaction(p.WorkspaceRoot, p, s, createDirs, recovering)
	if err != nil {
		return p, err
	}
	defer txn.Close()

	if p.Journal.Phase == journalRollingBack {
		return s.finishRollback(p, txn, errors.New(p.Journal.FailureReason))
	}
	if preflightErr != nil {
		status := Failed
		if isApplyConflict(preflightErr) {
			status = Conflicted
		}
		return s.startRollback(p, txn, preflightErr, status)
	}

	for i := range p.Files {
		if err := txn.EnsureArtifacts(i); err != nil {
			status := Failed
			if isApplyConflict(err) {
				status = Conflicted
			}
			return s.startRollback(p, txn, err, status)
		}
	}
	if err := txn.SyncAll(); err != nil {
		return s.startRollback(p, txn, fmt.Errorf("sync prepared workspace transaction: %w", err), Failed)
	}

	for i := range p.Files {
		if s.beforeInstall != nil {
			s.beforeInstall(i)
		}
		if err := txn.ValidateBindings(); err != nil {
			return s.startRollback(p, txn, conflictErrorf("workspace directory changed before install: %v", err), Conflicted)
		}
		// Re-read through the held parent descriptor after the test/user hook.
		// This catches concurrent content changes and adopts a concurrent chmod
		// without reopening the path through a replaceable parent directory.
		if err := txn.EnsureArtifacts(i); err != nil {
			status := Failed
			if isApplyConflict(err) {
				status = Conflicted
			}
			return s.startRollback(p, txn, err, status)
		}
		if s.afterArtifactCheck != nil {
			s.afterArtifactCheck(i)
		}
		if err := txn.Install(i); err != nil {
			status := Failed
			if isApplyConflict(err) || os.IsExist(err) {
				status = Conflicted
			}
			return s.startRollback(p, txn, err, status)
		}
		if err := txn.SyncFileDir(i); err != nil {
			return s.startRollback(p, txn, fmt.Errorf("sync installed workspace file: %w", err), Failed)
		}
		if s.afterInstall != nil {
			if err := s.afterInstall(i); err != nil {
				// Deliberately no rollback: this hook models a process that stopped
				// after a durable mutation and before the status save.
				return p, err
			}
		}
	}

	if err := txn.VerifyAllNew(); err != nil {
		return s.startRollback(p, txn, err, Conflicted)
	}
	if err := txn.ValidateBindings(); err != nil {
		return s.startRollback(p, txn, conflictErrorf("workspace directory changed before commit: %v", err), Conflicted)
	}
	if err := txn.SyncAll(); err != nil {
		return s.startRollback(p, txn, fmt.Errorf("sync workspace transaction: %w", err), Failed)
	}

	applied := p
	applied.Status, applied.Reason, applied.Journal, applied.UpdatedAt = Applied, "", nil, time.Now().UTC()
	if err := s.Save(applied); err != nil {
		// The persisted applying journal remains authoritative. A restart sees
		// all new hashes, persists Applied, and then removes the artifacts.
		return p, err
	}
	for i := range applied.Files {
		_ = txn.Cleanup(i)
	}
	_ = txn.SyncAll()
	return applied, nil
}

func (s Store) startRollback(p PatchSet, txn workspaceApplyTransaction, cause error, status Status) (PatchSet, error) {
	rolling := p
	rolling.Status = Pending
	rolling.Reason = ""
	rolling.Journal = &ApplyJournal{Phase: journalRollingBack, FailureStatus: status, FailureReason: cause.Error()}
	rolling.UpdatedAt = time.Now().UTC()
	if err := s.Save(rolling); err != nil {
		return p, errors.Join(cause, fmt.Errorf("persist rollback journal: %w", err))
	}
	return s.finishRollback(rolling, txn, cause)
}

func (s Store) finishRollback(p PatchSet, txn workspaceApplyTransaction, cause error) (PatchSet, error) {
	var rollbackErr error
	for i := len(p.Files) - 1; i >= 0; i-- {
		if err := txn.Rollback(i); err != nil {
			rollbackErr = errors.Join(rollbackErr, err)
		} else if err := txn.Cleanup(i); err != nil {
			rollbackErr = errors.Join(rollbackErr, err)
		}
	}
	if err := txn.SyncAll(); err != nil {
		rollbackErr = errors.Join(rollbackErr, fmt.Errorf("sync rollback directories: %w", err))
	}
	if rollbackErr != nil {
		failed := p
		failed.Status = Failed
		failed.Reason = errors.Join(cause, fmt.Errorf("rollback failed: %w", rollbackErr)).Error()
		failed.UpdatedAt = time.Now().UTC()
		if saveErr := s.Save(failed); saveErr != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("persist failed rollback: %w", saveErr))
		}
		return failed, errors.Join(cause, fmt.Errorf("rollback failed: %w", rollbackErr))
	}

	for i := range p.Files {
		_ = txn.Cleanup(i)
	}
	_ = txn.SyncAll()
	final := p
	final.Status = p.Journal.FailureStatus
	final.Reason = p.Journal.FailureReason
	final.Journal = nil
	final.UpdatedAt = time.Now().UTC()
	if err := s.Save(final); err != nil {
		// The rolling_back journal remains durable and retryable. Rollback is
		// idempotent, so a restarted Store can persist the terminal status.
		return p, errors.Join(cause, fmt.Errorf("persist rollback status: %w", err))
	}
	return final, fmt.Errorf("patchset_%s: %w", final.Status, cause)
}
