//go:build acceptance

package acceptance

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/runevidence"
)

const refreshJournal = "refresh.jsonl"

func latestRun(t *testing.T) (*evidence.Root, string) {
	t.Helper()
	path, err := paths.Evidence()
	if err != nil {
		t.Fatal(err)
	}
	root, err := evidence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	run, err := root.LatestRun()
	if err != nil {
		t.Fatal(err)
	}
	return root, run
}

func latestRunFile(t *testing.T, name string) []byte {
	t.Helper()
	root, run := latestRun(t)
	dir, err := root.RunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dir + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requireCaptureLinkedToTelemetry(t *testing.T) {
	root, run := latestRun(t)
	path, err := root.TelemetryPath(run)
	if err != nil {
		t.Fatal(err)
	}
	telemetry, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the run stored no telemetry: %v", err)
	}
	records, err := telemetryCorrelations(telemetry)
	if err != nil {
		t.Fatalf("read native request correlation records: %v", err)
	}
	generations := 0
	seen := map[string]bool{}
	err = runevidence.New().Export(run, func(exchange runevidence.Exchange, _, _ []byte) error {
		generation := strings.HasSuffix(exchange.Path, "/messages") || strings.HasSuffix(exchange.Path, "/responses")
		if exchange.Method != http.MethodPost || exchange.Status != http.StatusOK || !generation {
			return nil
		}
		generations++
		key := exchangeCorrelationKey(exchange)
		if key != "" && seen[key] {
			t.Error("generation exchanges share a correlation identifier; request-level linkage is ambiguous")
			return nil
		}
		seen[key] = true
		if exchangeMatchesTelemetry(exchange, records) {
			return nil
		}
		t.Errorf("captured %s %s has no matching native request record; Claude requires response request-id, Codex requires request traceparent with matching trace and span IDs", exchange.Method, exchange.Path)
		return nil
	})
	if err != nil || generations == 0 {
		t.Fatalf("the run captured no successful model exchange: %v", err)
	}
}

func requireRefreshedLogin(t *testing.T, agent string, started time.Time) {
	path, err := paths.Evidence()
	if err != nil {
		t.Fatal(err)
	}
	root, err := evidence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	records, err := root.Records(refreshJournal, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, run := latestRun(t)
	dir, err := root.RunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	var audit []evidence.RunEvent
	malformed, err := evidence.EachLine(filepath.Join(dir, evidence.AuditFile), func(line []byte) error {
		var event evidence.RunEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		audit = append(audit, event)
		return nil
	})
	if err != nil || malformed > 0 {
		t.Fatalf("read the candidate run's refresh outcome: %v (%d malformed records)", err, malformed)
	}
	if candidateRefreshVerified(records, audit, agent, started) {
		return
	}
	t.Skipf("not run: the candidate has not refreshed %s and completed a model request with that refresh; rerun acceptance when the access token expires", agent)
}
