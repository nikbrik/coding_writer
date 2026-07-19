package process

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/storage"
)

const trustedEvidenceV2Prefix = "app:evidence:v2:"

type TrustedEvidenceRecord struct {
	ID         string    `json:"id"`
	TaskID     string    `json:"task_id"`
	SessionID  string    `json:"session_id"`
	Source     string    `json:"source"`
	ExitCode   int       `json:"exit_code"`
	SHA256     string    `json:"sha256"`
	CreatedAt  time.Time `json:"created_at"`
	Kind       string    `json:"kind,omitempty"`
	PatchSetID string    `json:"patchset_id,omitempty"`
	Paths      []string  `json:"paths,omitempty"`
}

type TrustedEvidenceStore struct {
	StorageDir string
}

func NewTrustedEvidenceStore(storageDir string) *TrustedEvidenceStore {
	return &TrustedEvidenceStore{StorageDir: storageDir}
}

func (s *TrustedEvidenceStore) Issue(taskID, sessionID, source string, exitCode int, output string) (string, TrustedEvidenceRecord, error) {
	if s == nil || strings.TrimSpace(s.StorageDir) == "" {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryInternal, "missing_evidence_store", "trusted evidence store is required", nil)
	}
	if err := storage.ValidateID(taskID); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "unsafe_task_id", "unsafe task id", err)
	}
	if err := storage.ValidateID(sessionID); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "unsafe_session_id", "unsafe session id", err)
	}
	source = sanitizeEvidenceSource(source)
	digest := sha256.Sum256([]byte(output))
	record := TrustedEvidenceRecord{
		ID:        app.NewID("evidence"),
		TaskID:    taskID,
		SessionID: sessionID,
		Source:    source,
		ExitCode:  exitCode,
		SHA256:    hex.EncodeToString(digest[:]),
		CreatedAt: time.Now().UTC(),
	}
	return s.persist(record)
}

func (s *TrustedEvidenceStore) IssueWorkspacePatch(taskID, sessionID, patchSetID, diffSHA256 string, paths []string) (string, TrustedEvidenceRecord, error) {
	if s == nil || strings.TrimSpace(s.StorageDir) == "" {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryInternal, "missing_evidence_store", "trusted evidence store is required", nil)
	}
	if err := storage.ValidateID(taskID); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "unsafe_task_id", "unsafe task id", err)
	}
	if err := storage.ValidateID(sessionID); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "unsafe_session_id", "unsafe session id", err)
	}
	if err := storage.ValidateID(patchSetID); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "unsafe_patchset_id", "unsafe patchset id", err)
	}
	cleanPaths := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, path := range paths {
		if path == "" || seen[path] {
			return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "invalid_patch_paths", "workspace patch paths must be unique", nil)
		}
		seen[path] = true
		cleanPaths = append(cleanPaths, path)
	}
	if len(cleanPaths) == 0 {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "missing_patch_paths", "workspace patch paths are required", nil)
	}
	sort.Strings(cleanPaths)
	digest := sha256.Sum256([]byte(diffSHA256 + "\n" + strings.Join(cleanPaths, "\n")))
	identity := sha256.Sum256([]byte(taskID + "\x00" + patchSetID + "\x00" + diffSHA256 + "\x00" + strings.Join(cleanPaths, "\x00")))
	record := TrustedEvidenceRecord{ID: "evidence_patch_" + hex.EncodeToString(identity[:16]), TaskID: taskID, SessionID: sessionID, Source: "workspace_patch", ExitCode: 0, SHA256: hex.EncodeToString(digest[:]), CreatedAt: time.Now().UTC(), Kind: "workspace_patch", PatchSetID: patchSetID, Paths: cleanPaths}
	path, err := s.path(record.ID)
	if err != nil {
		return "", TrustedEvidenceRecord{}, err
	}
	err = storage.WithFileLock(path, true, func() error {
		var existing TrustedEvidenceRecord
		if readErr := storage.ReadJSON(path, &existing); readErr == nil {
			if existing.ID != record.ID || existing.TaskID != record.TaskID || existing.Source != record.Source || existing.ExitCode != 0 || existing.SHA256 != record.SHA256 || existing.Kind != record.Kind || existing.PatchSetID != record.PatchSetID || !reflect.DeepEqual(existing.Paths, record.Paths) {
				return app.NewError(app.CategoryValidation, "workspace_evidence_collision", "existing workspace patch evidence does not match", nil)
			}
			record = existing
			return nil
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return readErr
		}
		return storage.AtomicWriteJSON(path, record)
	})
	if err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryStorage, "evidence_write", "failed to persist trusted evidence", err)
	}
	return trustedEvidenceV2Prefix + record.ID, record, nil
}

func (s *TrustedEvidenceStore) persist(record TrustedEvidenceRecord) (string, TrustedEvidenceRecord, error) {
	path, err := s.path(record.ID)
	if err != nil {
		return "", TrustedEvidenceRecord{}, err
	}
	if err := storage.AtomicWriteJSON(path, record); err != nil {
		return "", TrustedEvidenceRecord{}, app.NewError(app.CategoryStorage, "evidence_write", "failed to persist trusted evidence", err)
	}
	return trustedEvidenceV2Prefix + record.ID, record, nil
}

func (s *TrustedEvidenceStore) Validate(taskID, sessionID string, evidence []string) ([]TrustedEvidenceRecord, error) {
	if s == nil || strings.TrimSpace(s.StorageDir) == "" {
		return nil, app.NewError(app.CategoryInternal, "missing_evidence_store", "trusted evidence store is required", nil)
	}
	out := []TrustedEvidenceRecord{}
	for _, token := range evidence {
		id, ok := trustedEvidenceID(token)
		if !ok {
			continue
		}
		rec, err := s.read(id)
		if err != nil {
			return nil, err
		}
		durableWorkspacePatch := rec.Kind == "workspace_patch"
		if rec.TaskID != taskID || (!durableWorkspacePatch && rec.SessionID != sessionID) || rec.ExitCode != 0 || strings.TrimSpace(rec.SHA256) == "" {
			return nil, app.NewError(app.CategoryValidation, "invalid_trusted_evidence", "trusted evidence is not bound to this task/session", nil)
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *TrustedEvidenceStore) path(id string) (string, error) {
	if err := storage.ValidateID(id); err != nil {
		return "", app.NewError(app.CategoryValidation, "unsafe_evidence_id", "unsafe evidence id", err)
	}
	path, err := storage.SafeJoin(s.StorageDir, "trusted_evidence", id+".json")
	if err != nil {
		return "", app.NewError(app.CategoryValidation, "unsafe_evidence_path", "unsafe trusted evidence path", err)
	}
	return path, nil
}

func (s *TrustedEvidenceStore) read(id string) (TrustedEvidenceRecord, error) {
	path, err := s.path(id)
	if err != nil {
		return TrustedEvidenceRecord{}, err
	}
	var rec TrustedEvidenceRecord
	if err := storage.ReadJSON(path, &rec); err != nil {
		return TrustedEvidenceRecord{}, app.NewError(app.CategoryValidation, "invalid_trusted_evidence", "trusted evidence record is missing or unreadable", err)
	}
	return rec, nil
}

func trustedEvidenceID(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, trustedEvidenceV2Prefix) {
		return "", false
	}
	id := strings.TrimSpace(strings.TrimPrefix(token, trustedEvidenceV2Prefix))
	return id, id != ""
}

func sanitizeEvidenceSource(source string) string {
	source = strings.NewReplacer(";", "_", "=", "_", "\n", "_", "\r", "_").Replace(strings.TrimSpace(source))
	if source == "" {
		return "tool"
	}
	return source
}
