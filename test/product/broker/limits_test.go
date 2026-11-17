package broker_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func TestUsageLimitsAreRecordedWithTheirResetTimeAndWithoutTheResponseBody(t *testing.T) {
	h := startHost(t)
	client := runClient(h.register("run-a"))
	ask := func() int {
		status, _ := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{"messages":[]}`)
		return status
	}
	reset := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	stated := fmt.Sprint(reset.Unix())
	for _, limit := range []*refusal{
		{header: map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-Reset": stated}, body: `{"error":{"message":"REFUSAL-TEXT"}}`},
		{body: `{"error":{"type":"usage_limit_reached","message":"REFUSAL-TEXT","resets_at":` + stated + `}}`},
		{body: `{"error":{"type":"usage_limit_reached","message":"REFUSAL-TEXT"}}`},
		{body: `{"error":{"type":"rate_limit_exceeded","message":"REFUSAL-TEXT"}}`},
	} {
		h.provider.refuse(limit)
		if status := ask(); status != http.StatusTooManyRequests {
			t.Fatalf("the provider's refusal did not reach the agent unchanged: %d", status)
		}
	}
	h.provider.refuse(nil)
	if status := ask(); status != http.StatusOK {
		t.Fatalf("the agent's next request failed: %d", status)
	}
	runFile := filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)
	var limits []string
	for _, event := range events(t, runFile) {
		if strings.HasPrefix(event.Event, "run.usage_limit") {
			limits = append(limits, event.Event+" "+string(event.Data))
		}
	}
	timed := `{"agent":"claude","reset_at":"` + reset.Format(time.RFC3339) + `"}`
	want := []string{"run.usage_limit " + timed, "run.usage_limit " + timed, `run.usage_limit {"agent":"claude"}`, `run.usage_limit_cleared {"agent":"claude"}`}
	if strings.Join(limits, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the run records\n%s\ninstead of\n%s", strings.Join(limits, "\n"), strings.Join(want, "\n"))
	}
	if recorded, err := os.ReadFile(runFile); err != nil || strings.Contains(string(recorded), "REFUSAL-TEXT") {
		t.Fatalf("the run file holds the refusal's body: %v", err)
	}
}

func TestUsageLimitSurvivesBrokerRestartAndClearsOnSuccess(t *testing.T) {
	h := startHost(t)
	registration := h.bound("run-a", "container-a")
	h.provider.refuse(&refusal{header: map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"}, body: "{}"})
	if status, _ := post(t, runClient(registration), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}"); status != http.StatusTooManyRequests {
		t.Fatalf("refusal status: %d", status)
	}
	h.restart(syscall.SIGTERM, false)
	registration = h.attach("run-a")
	h.provider.refuse(nil)
	if status, _ := post(t, runClient(registration), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}"); status != http.StatusOK {
		t.Fatalf("success status: %d", status)
	}
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)) {
		if event.Event == broker.UsageLimitClearedEvent {
			return
		}
	}
	t.Fatal("the successful request after broker rebind did not clear the recorded limit")
}

func TestInvalidUsageResetIsRecordedWithoutStoppingModelTraffic(t *testing.T) {
	h := startHost(t)
	client := runClient(h.register("run-a"))
	invalid := []*refusal{
		{header: map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-Reset": "253402300800"}, body: "{}"},
		{body: `{"error":{"type":"usage_limit_reached","resets_at":9223372036854775808}}`},
		{body: `{"error":{"type":"usage_limit_reached","resets_at":1700000000.5}}`},
		{body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":9223372036854775807}}`},
		{body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":1.5}}`},
	}
	for _, limit := range invalid {
		h.provider.refuse(limit)
		status, _ := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}")
		if status != http.StatusTooManyRequests {
			t.Fatalf("the provider's refusal did not reach the agent: %d", status)
		}
	}
	h.provider.refuse(nil)
	status, _ := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}")
	if status != http.StatusOK {
		t.Fatalf("an invalid reset stopped subsequent model requests: %d", status)
	}
	var recorded int
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)) {
		if event.Event == broker.UsageLimitEvent {
			recorded++
			if string(event.Data) != `{"agent":"claude"}` {
				t.Fatalf("an invalid reset was recorded as usable: %s", event.Data)
			}
		}
	}
	if recorded != len(invalid) {
		t.Fatalf("recorded %d of %d invalid reset refusals", recorded, len(invalid))
	}
}

func TestUsageLimitEvidenceFailureStopsFurtherModelRequests(t *testing.T) {
	h := startHost(t)
	registration := h.register("run-a")
	runFile := filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)
	if err := os.Rename(runFile, runFile+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(runFile, 0o700); err != nil {
		t.Fatal(err)
	}
	h.provider.refuse(&refusal{header: map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"}, body: "{}"})
	client := runClient(registration)
	_, _ = post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}")
	before := len(h.provider.calls())
	status, _ := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", "{}")
	if status != http.StatusServiceUnavailable || len(h.provider.calls()) != before {
		t.Fatal("the broker forwarded another request after required evidence could not be stored")
	}
}
