package broker_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
