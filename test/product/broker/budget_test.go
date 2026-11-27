package broker_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func setRequestBudget(t *testing.T, settings string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ai-crew")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "budget.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p *provider) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.auth)
}

func TestModelRequestBudgetStopsGenerationAndSurvivesBrokerRestart(t *testing.T) {
	h := startHost(t)
	setRequestBudget(t, `{"model_requests_per_run": 2}`)
	registration := h.bound("run-a", "container-a")
	ask := func(path string) (int, string) {
		return post(t, runClient(registration), "/model/claude"+path, broker.Placeholder("claude"), "application/json", `{"messages":[]}`)
	}
	for range 2 {
		if status, _ := ask("/v1/messages"); status != http.StatusOK {
			t.Fatalf("request within the budget failed: %d", status)
		}
	}
	if status, _ := ask("/v1/messages/count_tokens"); status != http.StatusOK {
		t.Fatalf("a non-generation request was refused: %d", status)
	}
	forwarded := h.provider.requests()
	status, body := ask("/v1/messages")
	if status != http.StatusTooManyRequests || !strings.Contains(body, "budget of 2 model requests") || !strings.Contains(body, "ai logs") {
		t.Fatalf("request over the budget returned %d %s", status, body)
	}
	if h.provider.requests() != forwarded {
		t.Fatal("a request over the budget reached the provider")
	}
	h.restart(syscall.SIGTERM, false)
	registration = h.attach("run-a")
	if status, _ := ask("/v1/messages"); status != http.StatusTooManyRequests {
		t.Fatalf("broker restart reset the spent budget: %d", status)
	}
	setRequestBudget(t, `{"model_requests_per_run": 0}`)
	h.restart(syscall.SIGTERM, false)
	registration = h.attach("run-a")
	if status, _ := ask("/v1/messages"); status != http.StatusOK {
		t.Fatalf("opting out did not restore model access: %d", status)
	}
	var recorded []string
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.RunFile)) {
		if strings.HasPrefix(event.Event, "run.model_request") || strings.HasPrefix(event.Event, "run.request_budget") {
			recorded = append(recorded, event.Event+" "+string(event.Data))
		}
	}
	want := []string{
		`run.request_budget {"limit":2}`,
		`run.model_request {"agent":"claude"}`,
		`run.model_request {"agent":"claude"}`,
		`run.request_budget_exhausted {"limit":2}`,
		`run.request_budget {"limit":2}`,
		`run.request_budget_exhausted {"limit":2}`,
		`run.request_budget {"limit":0}`,
		`run.model_request {"agent":"claude"}`,
	}
	if strings.Join(recorded, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the run records\n%s\ninstead of\n%s", strings.Join(recorded, "\n"), strings.Join(want, "\n"))
	}
}

func TestInvalidRequestBudgetSettingsRefuseTheRun(t *testing.T) {
	h := startHost(t)
	for index, settings := range []string{`{"model_requests_per_run": -1}`, `{"model_requests": 5}`, `{}`, `{"model_requests_per_run": 5} {}`} {
		setRequestBudget(t, settings)
		if _, err := h.client.Create(context.Background(), spec(fmt.Sprintf("run-%d", index))); err == nil {
			t.Fatalf("settings %s opened a run", settings)
		}
	}
}
