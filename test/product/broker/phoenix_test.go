package broker_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func TestStoredTraceBatchesReachTheViewAndTheRunRecordsWhatDidNot(t *testing.T) {
	h := startHost(t)
	client := runClient(h.register("run-a"))
	store := func(signal, body string) {
		t.Helper()
		if status, said := post(t, client, "/otlp/claude/v1/"+signal, "", "application/json", body); status != http.StatusOK {
			t.Fatalf("telemetry was not stored: %d %s", status, said)
		}
	}
	trace := func(name string) string {
		return `{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"` + name + `"}]}]}]}`
	}
	await := func(status int, name string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !h.collector.received(status, name); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the view never got %s with answer %d", name, status)
			}
		}
	}
	h.collector.answer(http.StatusServiceUnavailable)
	store("traces", trace("stored-during-outage"))
	store("logs", `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"a log that mentions resourceSpans"}}]}]}]}`)
	await(http.StatusServiceUnavailable, "stored-during-outage")
	h.collector.answer(http.StatusOK)
	await(http.StatusOK, "stored-during-outage")
	if !h.collector.received(http.StatusOK, `"stringValue":"run-a"`) || h.collector.received(http.StatusOK, "a log that mentions") {
		t.Fatal("the view did not get the stamped trace batch alone")
	}
	h.collector.answer(http.StatusBadRequest)
	store("traces", trace("refused-by-the-view"))
	await(http.StatusBadRequest, "refused-by-the-view")
	h.collector.answer(http.StatusServiceUnavailable)
	store("traces", trace("never-accepted"))
	await(http.StatusServiceUnavailable, "never-accepted")
	if err := h.daemon.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = h.daemon.Wait()
	var forwarded struct {
		Batches      int64 `json:"batches"`
		Refused      int64 `json:"refused"`
		PendingBytes int64 `json:"pending_bytes"`
	}
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)) {
		if event.Event == "telemetry.phoenix" {
			if err := json.Unmarshal(event.Data, &forwarded); err != nil {
				t.Fatal(err)
			}
		}
	}
	if forwarded.Batches != 1 || forwarded.Refused != 1 || forwarded.PendingBytes < int64(len(trace("never-accepted"))) {
		t.Fatalf("the run records %+v instead of one batch forwarded, one refused, and the last one unsent", forwarded)
	}
	if strings.Contains(strings.Join(h.collector.posted, ""), "/v1/logs") {
		t.Fatal("the view was sent something other than traces")
	}
}
