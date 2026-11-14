//go:build acceptance

package acceptance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/runevidence"
)

const refreshJournal = "refresh.jsonl"

var identifierHeader = regexp.MustCompile(`(?i)(^|[-_])id$`)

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
	generations := 0
	err = runevidence.New().Export(run, func(exchange runevidence.Exchange, _, _ []byte) error {
		generation := strings.HasSuffix(exchange.Path, "/messages") || strings.HasSuffix(exchange.Path, "/responses")
		if exchange.Method != http.MethodPost || exchange.Status != http.StatusOK || !generation {
			return nil
		}
		generations++
		var candidates []string
		for _, headers := range []map[string][]string{exchange.RequestHeaders, exchange.ResponseHeaders} {
			for name, values := range headers {
				if !identifierHeader.MatchString(name) {
					continue
				}
				candidates = append(candidates, name)
				for _, value := range values {
					if len(value) >= 8 && bytes.Contains(telemetry, []byte(value)) {
						return nil
					}
				}
			}
		}
		t.Errorf("captured %s %s carries no identifier that its telemetry also records; identifier headers seen: %s", exchange.Method, exchange.Path, strings.Join(candidates, ", "))
		return nil
	})
	if err != nil || generations == 0 {
		t.Fatalf("the run captured no successful model exchange: %v", err)
	}
}

func requireRefreshedLogin(t *testing.T, agent string) {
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
	for _, record := range records {
		var refresh struct {
			Agent    string `json:"agent"`
			Decision string `json:"decision"`
		}
		if json.Unmarshal(record, &refresh) == nil && refresh.Agent == agent && refresh.Decision == string(modelproxy.RefreshRotated) {
			return
		}
	}
	t.Skipf("not run: %s just answered through the model proxy, but this host has never refreshed its login; run acceptance again after the access token has expired once", agent)
}
