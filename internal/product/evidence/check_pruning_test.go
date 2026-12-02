package evidence

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckRetentionPrunesOldArtifactsAndKeepsEvidence(t *testing.T) {
	r, err := Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(r.path, "checks")
	now := time.Now()
	write := func(relative string, data string, modified time.Time) string {
		t.Helper()
		path := filepath.Join(checks, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		return path
	}
	interrupted := write(".unfinished/abandoned/log", "old", now.Add(-3*time.Hour))
	old := write("example/demo/key.superseded-1/log", "old", now.Add(-2*time.Hour))
	retained := write("example/demo/key/out/report", "fresh", now)
	active := write(".work/execution/src/log", "working", now.Add(-4*time.Hour))
	metadata := write("example/demo/key.superseded-1/result.json", "historical result", now)
	if err := r.AppendAudit("run-a", "check.finished", "the check finished"); err != nil {
		t.Fatal(err)
	}
	if err := r.PruneCheckArtifacts(checks, 5); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{old, interrupted} {
		if _, err := os.Lstat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old artifact survived: %s, %v", removed, err)
		}
	}
	for _, kept := range []string{retained, active, metadata} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("retention removed %s: %v", kept, err)
		}
	}
	if auditBytes, err := r.AuditSize("run-a"); err != nil || auditBytes == 0 {
		t.Fatalf("retention affected the run audit: %d, %v", auditBytes, err)
	}
	records, err := r.Records(checkPruningJournal, 1<<20)
	if err != nil || len(records) != 3 ||
		!strings.Contains(string(records[0]), `"artifact_bytes":11`) ||
		!strings.Contains(string(records[1]), ".unfinished/abandoned/log") ||
		!strings.Contains(string(records[2]), "example/demo/key.superseded-1/log") {
		t.Fatalf("retention evidence = %s, %v", records, err)
	}
	if err := r.PruneCheckArtifacts(checks, 5); err != nil {
		t.Fatal(err)
	}
	if again, err := r.Records(checkPruningJournal, 1<<20); err != nil || len(again) != len(records) {
		t.Fatalf("a sweep within budget wrote retention records: %d, %v", len(again), err)
	}
}

func TestCheckRetentionKeepsArtifactsWhenAuditCannotBeWritten(t *testing.T) {
	r, err := Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(r.path, "checks")
	path := filepath.Join(checks, "example", "demo", "key", "log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("audit first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r.path, "missing"), filepath.Join(r.path, checkPruningJournal)); err != nil {
		t.Fatal(err)
	}
	if err := r.PruneCheckArtifacts(checks, 0); err == nil {
		t.Fatal("retention continued without an audit")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "audit first" {
		t.Fatalf("retention discarded the artifact: %q, %v", data, err)
	}
}
