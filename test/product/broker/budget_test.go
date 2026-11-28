package broker_test

import (
	"context"
	"encoding/json"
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

func TestModelRequestBudgetIsOptInAndCountsTheProxyAudit(t *testing.T) {
	h := startHost(t)
	registration := h.bound("run-a", "container-a")
	ask := func(path string) (int, string) {
		return post(t, runClient(registration), "/model/claude"+path, broker.Placeholder("claude"), "application/json", `{"messages":[]}`)
	}
	if status, _ := ask("/v1/messages"); status != http.StatusOK {
		t.Fatalf("a run without budget settings was refused: %d", status)
	}
	root, err := evidence.Open(h.evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []struct{ agent, path string }{
		{"claude", "/v1/messages/count_tokens"},
		{"codex", "/backend-api/codex/responses"},
	} {
		if err := root.AppendAudit("run-a", "model."+legacy.agent, map[string]string{"decision": "forwarded", "method": "POST", "path": legacy.path}); err != nil {
			t.Fatal(err)
		}
	}
	setRequestBudget(t, `{"model_requests_per_run": 5}`)
	h.restart(syscall.SIGTERM, false)
	registration = h.attach("run-a")
	for range 3 {
		if status, _ := ask("/v1/messages"); status != http.StatusOK {
			t.Fatalf("request within the budget failed: %d", status)
		}
	}
	if status, _ := ask("/v1/messages/count_tokens"); status != http.StatusOK {
		t.Fatalf("a non-generation request was refused: %d", status)
	}
	forwarded := h.provider.requests()
	status, body := ask("/v1/messages")
	if status != http.StatusTooManyRequests || !strings.Contains(body, "budget of 5 model requests") || !strings.Contains(body, "ai logs") {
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
	count, unreadable, err := root.ModelRequests("run-a")
	if err != nil || unreadable != 0 || count.Forwarded != 5 || count.ByAgent["codex"] != 1 || !count.Warned || !count.Exhausted {
		t.Fatalf("restored request evidence %+v, unreadable %d, err %v", count, unreadable, err)
	}
	setRequestBudget(t, `{"model_requests_per_run": 0}`)
	h.restart(syscall.SIGTERM, false)
	registration = h.attach("run-a")
	if status, _ := ask("/v1/messages"); status != http.StatusOK {
		t.Fatalf("opting out did not restore model access: %d", status)
	}
	var budget []string
	var forwardedGenerations, refusedGenerations int
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)) {
		switch {
		case event.Event == evidence.RunBoundEvent || event.Event == evidence.RunReboundEvent:
			var binding struct {
				RequestBudget int64 `json:"request_budget"`
			}
			if err := json.Unmarshal(event.Data, &binding); err != nil {
				t.Fatal(err)
			}
			budget = append(budget, fmt.Sprintf("%s %d", event.Event, binding.RequestBudget))
		case strings.HasPrefix(event.Event, "run.request_budget"):
			budget = append(budget, event.Event+" "+string(event.Data))
		case event.Event == "model.claude" && strings.Contains(string(event.Data), `"generation":true`):
			if strings.Contains(string(event.Data), `"decision":"forwarded"`) {
				forwardedGenerations++
			}
			if strings.Contains(string(event.Data), `"decision":"refused"`) {
				refusedGenerations++
			}
		}
	}
	want := []string{
		`run.bound 0`,
		`run.broker_rebound 5`,
		`run.request_budget_warning {"limit":5,"used":4}`,
		`run.request_budget_exhausted {"limit":5}`,
		`run.broker_rebound 5`,
		`run.broker_rebound 0`,
	}
	if strings.Join(budget, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the audit records\n%s\ninstead of\n%s", strings.Join(budget, "\n"), strings.Join(want, "\n"))
	}
	if forwardedGenerations != 5 || refusedGenerations != 2 {
		t.Fatalf("the audit holds %d forwarded and %d refused generation requests, want 5 and 2", forwardedGenerations, refusedGenerations)
	}
}

func TestInvalidRequestBudgetSettingsRefuseTheRun(t *testing.T) {
	h := startHost(t)
	for index, settings := range []string{`{"model_requests_per_run": -1}`, `{"model_requests": 5}`, `{}`, `{"model_requests_per_run": 5} {}`, `{"model_requests_per_run": 5}]`} {
		setRequestBudget(t, settings)
		if _, err := h.client.Create(context.Background(), spec(fmt.Sprintf("run-%d", index))); err == nil {
			t.Fatalf("settings %s opened a run", settings)
		}
	}
}

func TestLargeRequestBudgetDoesNotWarnOnFirstRequest(t *testing.T) {
	h := startHost(t)
	setRequestBudget(t, `{"model_requests_per_run": 9223372036854775807}`)
	registration := h.bound("run-a", "container-a")
	status, _ := post(t, runClient(registration), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{"messages":[]}`)
	if status != http.StatusOK {
		t.Fatalf("request within the budget failed: %d", status)
	}
	for _, event := range events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)) {
		if event.Event == evidence.RequestBudgetWarningEvent {
			t.Fatalf("the first request produced a budget warning: %s", event.Data)
		}
	}
}
