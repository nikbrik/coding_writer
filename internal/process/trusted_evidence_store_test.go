package process

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspacePatchEvidenceSurvivesSessionRestart(t *testing.T) {
	store := NewTrustedEvidenceStore(t.TempDir())
	token, _, err := store.IssueWorkspacePatch("task_test", "session_old", "patch_test", "diff-sha", []string{"README.md", "docs/map.md"})
	if err != nil {
		t.Fatal(err)
	}
	records, err := store.Validate("task_test", "session_new", []string{token})
	if err != nil || len(records) != 1 || records[0].Kind != "workspace_patch" || len(records[0].Paths) != 2 {
		t.Fatalf("durable workspace evidence not restored: %#v %v", records, err)
	}
	if _, err := store.Validate("task_other", "session_new", []string{token}); err == nil {
		t.Fatal("workspace evidence crossed task boundary")
	}
}

func TestWorkspacePatchEvidenceIsIdempotentAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store := NewTrustedEvidenceStore(dir)
	firstToken, first, err := store.IssueWorkspacePatch("task_test", "session_old", "patch_test", "diff-sha", []string{"docs/map.md", "README.md"})
	if err != nil {
		t.Fatal(err)
	}
	secondToken, second, err := store.IssueWorkspacePatch("task_test", "session_new", "patch_test", "diff-sha", []string{"README.md", "docs/map.md"})
	if err != nil {
		t.Fatal(err)
	}
	if firstToken != secondToken || first.ID != second.ID || second.SessionID != "session_old" {
		t.Fatalf("workspace evidence duplicated: first=%+v second=%+v", first, second)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "trusted_evidence"))
	jsonFiles := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			jsonFiles++
		}
	}
	if err != nil || jsonFiles != 1 {
		t.Fatalf("want one durable evidence JSON, entries=%v err=%v", entries, err)
	}
}

func TestWorkspacePatchEvidencePreservesExactPaths(t *testing.T) {
	store := NewTrustedEvidenceStore(t.TempDir())
	token, _, err := store.IssueWorkspacePatch("task_test", "session_old", "patch_test", "diff-sha", []string{"docs/name "})
	if err != nil {
		t.Fatal(err)
	}
	records, err := store.Validate("task_test", "session_new", []string{token})
	if err != nil || len(records) != 1 || len(records[0].Paths) != 1 || records[0].Paths[0] != "docs/name " {
		t.Fatalf("workspace evidence path was retargeted: %#v err=%v", records, err)
	}
}
