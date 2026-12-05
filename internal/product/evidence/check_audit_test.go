package evidence

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestCheckAuditReplayIsIdempotentAndRejectsConflictingEvidence(t *testing.T) {
	root, err := Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]string{"execution": "attempt-1", "state": "passed"}
	if err := root.AppendAudit("run-a", "check.finished", data); err != nil {
		t.Fatal(err)
	}
	if err := root.ReplayCheckAudit("run-a", "check.finished", data["execution"], data); err != nil {
		t.Fatal(err)
	}
	dir, err := root.RunDir("run-a")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	if _, err := EachLine(filepath.Join(dir, AuditFile), func(line []byte) error {
		count++
		var event RunEvent
		return json.Unmarshal(line, &event)
	}); err != nil || count != 1 {
		t.Fatalf("replayed audit has %d records, %v", count, err)
	}
	data["state"] = "failed"
	if err := root.ReplayCheckAudit("run-a", "check.finished", data["execution"], data); err == nil {
		t.Fatal("recovery accepted a conflicting outcome")
	}
	if err := root.AppendAudit("run-a", "check.finished", data["execution"]); err != nil {
		t.Fatal(err)
	}
	data["state"] = "passed"
	if err := root.ReplayCheckAudit("run-a", "check.finished", data["execution"], data); err == nil {
		t.Fatal("recovery accepted malformed evidence for the execution")
	}
}
