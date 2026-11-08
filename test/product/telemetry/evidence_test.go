package blackbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func TestEvidenceRootIsCreatedOwnerOnlyAndUnsafeRootsAreRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence")
	if _, err := evidence.Open(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("%s mode %v, want 0700", path, info.Mode().Perm())
	}

	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.Open(shared); err == nil {
		t.Error("a group-readable evidence root was accepted")
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.Open(link); err == nil {
		t.Error("a symlinked evidence root was accepted")
	}

	if _, err := evidence.Open("relative/evidence"); err == nil {
		t.Error("a relative evidence root was accepted")
	}
}

func TestEvidenceVolumeBelowTheFreeSpaceFloorIsRefused(t *testing.T) {
	root, err := evidence.Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	if err := root.RequireFreeSpace(1); err != nil {
		t.Fatalf("a one-byte floor was refused: %v", err)
	}
	if err := root.RequireFreeSpace(math.MaxUint64); err == nil {
		t.Fatal("an unreachable floor was accepted")
	}
}

func TestLatestRunUsesEvidenceFileActivityAndSkipsStrayEntries(t *testing.T) {
	root, err := evidence.Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	writeRunFile(t, root, "run-old", evidence.RunFile, 1, base)
	oldTelemetry := writeRunFile(t, root, "run-old", evidence.TelemetryFile, 1, base.Add(time.Minute))
	writeRunFile(t, root, "run-new", evidence.RunFile, 1, base.Add(2*time.Minute))
	stray := filepath.Join(root.RootPath(), evidence.RunsDir, "not a run")
	if err := os.Mkdir(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(oldTelemetry); err != nil {
		t.Fatal(err)
	}
	latest, err := root.LatestRun()
	if err != nil {
		t.Fatal(err)
	}
	if latest != "run-new" {
		t.Fatalf("latest run = %q, want run-new", latest)
	}
	runs, err := root.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0] != "run-old" || runs[1] != "run-new" {
		t.Fatalf("runs = %v", runs)
	}
}

func writeRunFile(t *testing.T, root *evidence.Root, run, name string, size int, modified time.Time) string {
	t.Helper()
	dir, err := root.RunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTelemetryBudgetPrunesOldestInactiveRunsAndRecordsEachDeletion(t *testing.T) {
	root, err := evidence.Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	activeOldest := writeRunFile(t, root, "run-active", evidence.TelemetryFile, 400, base)
	oldest := writeRunFile(t, root, "run-a", evidence.TelemetryFile, 300, base.Add(time.Minute))
	middle := writeRunFile(t, root, "run-b", evidence.TelemetryFile, 300, base.Add(2*time.Minute))
	newest := writeRunFile(t, root, "run-c", evidence.TelemetryFile, 300, base.Add(3*time.Minute))
	audit := writeRunFile(t, root, "run-a", evidence.AuditFile, 10_000, base)
	lifecycle := writeRunFile(t, root, "run-a", evidence.RunFile, 10_000, base)

	pruned, err := root.PruneTelemetry(800, map[string]bool{"run-active": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{oldest, middle} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived pruning", path)
		}
	}
	for _, path := range []string{activeOldest, newest, audit, lifecycle} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was pruned: %v", path, err)
		}
	}
	if len(pruned) != 2 || pruned[0].Run != "run-a" || pruned[1].Run != "run-b" {
		t.Fatalf("pruned %+v, want run-a then run-b", pruned)
	}

	f, err := os.Open(root.PruningPath())
	if err != nil {
		t.Fatalf("pruning was not recorded: %v", err)
	}
	defer func() { _ = f.Close() }()
	var recorded []evidence.PrunedTelemetry
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var p evidence.PrunedTelemetry
		if err := json.Unmarshal(scanner.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, p)
	}
	if len(recorded) != 2 || recorded[0].Run != "run-a" || recorded[0].Bytes != 300 || recorded[1].Run != "run-b" {
		t.Fatalf("pruning record %+v", recorded)
	}

	if again, err := root.PruneTelemetry(800, map[string]bool{"run-active": true}); err != nil || len(again) != 0 {
		t.Fatalf("pruning within budget deleted %+v (err %v)", again, err)
	}

	overActive, err := root.PruneTelemetry(100, map[string]bool{"run-active": true})
	if !errors.Is(err, evidence.ErrTelemetryBudgetExceeded) {
		t.Fatalf("active runs over budget returned %v, want ErrTelemetryBudgetExceeded", err)
	}
	if len(overActive) != 0 {
		t.Fatalf("pruned %+v before refusing, though no deletion could meet the budget", overActive)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("history was deleted by a prune that could not succeed: %v", err)
	}
	if _, err := os.Stat(activeOldest); err != nil {
		t.Fatalf("an active run was pruned: %v", err)
	}
}

func pruningRecords(t *testing.T, root *evidence.Root) []evidence.PrunedTelemetry {
	t.Helper()
	data, err := os.ReadFile(root.PruningPath())
	if err != nil {
		t.Fatal(err)
	}
	var records []evidence.PrunedTelemetry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record evidence.PrunedTelemetry
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

func TestInterruptedPrunesAreFinishedAndRecordedExactlyOnce(t *testing.T) {
	root := newRoot(t)
	base := time.Now().Add(-time.Hour)
	unrecordedID, recordedID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	setAside := writeRunFile(t, root, "run-a", ".pruned-"+unrecordedID+"-"+evidence.TelemetryFile, 300, base)
	alreadyRecorded := writeRunFile(t, root, "run-b", ".pruned-"+recordedID+"-"+evidence.TelemetryFile, 200, base)
	if err := os.WriteFile(root.PruningPath(), []byte(`{"id":"`+recordedID+`","run":"run-b","file":"otel.jsonl","bytes":200}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruned, err := root.PruneTelemetry(1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0].ID != unrecordedID || pruned[0].Run != "run-a" || pruned[0].Bytes != 300 {
		t.Fatalf("finished prunes %+v, want only the unrecorded one", pruned)
	}
	for _, path := range []string{setAside, alreadyRecorded} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived recovery: %v", path, err)
		}
	}
	records := pruningRecords(t, root)
	if len(records) != 2 || records[0].ID != recordedID || records[1].ID != unrecordedID {
		t.Fatalf("pruning records %+v, want one per interrupted prune", records)
	}
}

func TestPruneThatCannotBeRecordedDeletesNothing(t *testing.T) {
	root := newRoot(t)
	telemetry := writeRunFile(t, root, "run-a", evidence.TelemetryFile, 300, time.Now().Add(-time.Hour))
	if err := os.WriteFile(root.PruningPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if pruned, err := root.PruneTelemetry(0, nil); err == nil {
		t.Fatalf("an unrecordable prune succeeded: %+v", pruned)
	}
	if info, err := os.Stat(telemetry); err != nil || info.Size() != 300 {
		t.Fatalf("unrecorded telemetry was removed or hidden: %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(telemetry), ".pruned-*")); len(leftovers) != 0 {
		t.Fatalf("an unrecorded prune left %v behind", leftovers)
	}
	if err := os.Chmod(root.PruningPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	pruned, err := root.PruneTelemetry(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(telemetry); !os.IsNotExist(err) || len(pruned) != 1 || len(pruningRecords(t, root)) != 1 {
		t.Fatalf("prune after repair: %+v, %v", pruned, err)
	}
}
