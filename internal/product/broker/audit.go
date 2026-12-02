package broker

import (
	"errors"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
)

const (
	refreshJournal        = "refresh.jsonl"
	DefaultRunAuditBudget = 256 << 20
)

var (
	ErrAuditStopped   = errors.New("audit storage failed; fix the evidence volume and restart the broker")
	ErrRunAuditBudget = errors.New("this run has used its audit budget, so the host releases and publishes nothing more for it; start a new run")
)

type audit struct {
	root      *evidence.Root
	runBudget int64
	mu        sync.Mutex
	broken    bool
	spent     map[string]bool
}

func (a *audit) write(append func() error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.broken {
		return ErrAuditStopped
	}
	if err := append(); err != nil {
		a.broken = true
		return errors.Join(ErrAuditStopped, err)
	}
	return nil
}

func (a *audit) run(run, event string, data any) error {
	return a.write(func() error { return a.root.AppendAudit(run, event, data) })
}

func (a *audit) chargeCheck(run, event string, data any) error {
	err := a.charged(run, event, data)
	if errors.Is(err, ErrRunAuditBudget) {
		return checks.Refusal{Reason: err.Error()}
	}
	return err
}

func (a *audit) replayCheck(run, event, execution string, data any) error {
	return a.write(func() error {
		return a.root.ReplayCheckAudit(run, event, execution, data, max(a.runBudget, DefaultRunAuditBudget))
	})
}

func (a *audit) charged(run, event string, data any) error {
	over := false
	err := a.write(func() error {
		used, err := a.root.AuditSize(run)
		if err != nil {
			return err
		}
		if used < a.runBudget {
			return a.root.AppendAudit(run, event, data)
		}
		over = true
		if a.spent[run] {
			return nil
		}
		a.spent[run] = true
		return a.root.AppendAudit(run, "audit.budget_spent", map[string]int64{"bytes": used, "budget": a.runBudget})
	})
	if err == nil && over {
		return ErrRunAuditBudget
	}
	return err
}

type modelAudit struct {
	audit *audit
	run   string
	agent string
}

func (m modelAudit) Record(event modelproxy.Event) error {
	return m.audit.charged(m.run, evidence.ModelAuditPrefix+m.agent, event)
}

type refreshAudit struct {
	audit *audit
	agent string
}

type refreshEvent struct {
	Time       time.Time `json:"time"`
	Agent      string    `json:"agent"`
	Decision   string    `json:"decision"`
	Reason     string    `json:"reason,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
}

func (c refreshAudit) Record(event modelproxy.Event) error {
	record := refreshEvent{Time: time.Now().UTC(), Agent: c.agent, Decision: string(event.Decision), Reason: event.Reason, DurationMS: event.DurationMS}
	return c.audit.write(func() error { return c.audit.root.Append(refreshJournal, record) })
}
