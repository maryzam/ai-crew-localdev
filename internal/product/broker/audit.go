package broker

import (
	"errors"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
)

const custodyJournal = "custody.jsonl"

var ErrAuditStopped = errors.New("audit storage failed; fix the evidence volume and restart the broker")

type audit struct {
	root   *evidence.Root
	mu     sync.Mutex
	broken bool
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

func (a *audit) stopped() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.broken
}

type modelAudit struct {
	audit *audit
	run   string
	agent string
}

func (m modelAudit) Record(event modelproxy.Event) error {
	return m.audit.run(m.run, "model."+m.agent, event)
}

type custodyAudit struct {
	audit *audit
	agent string
}

type custodyEvent struct {
	Time       time.Time `json:"time"`
	Agent      string    `json:"agent"`
	Decision   string    `json:"decision"`
	Reason     string    `json:"reason,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
}

func (c custodyAudit) Record(event modelproxy.Event) error {
	record := custodyEvent{Time: time.Now().UTC(), Agent: c.agent, Decision: string(event.Decision), Reason: event.Reason, DurationMS: event.DurationMS}
	return c.audit.write(func() error { return c.audit.root.Append(custodyJournal, record) })
}
