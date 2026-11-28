package evidence

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

const (
	ModelAuditPrefix            = "model."
	RunBoundEvent               = "run.bound"
	RunReboundEvent             = "run.broker_rebound"
	RequestBudgetWarningEvent   = "run.request_budget_warning"
	RequestBudgetExhaustedEvent = "run.request_budget_exhausted"
	forwardedDecision           = "forwarded"
)

type RequestBudget struct {
	Limit int64 `json:"limit"`
}

type RequestBudgetWarning struct {
	Limit int64 `json:"limit"`
	Used  int64 `json:"used"`
}

type RequestCount struct {
	Limit     *int64
	Forwarded int64
	ByAgent   map[string]int64
	Warned    bool
	Exhausted bool
}

func (r *Root) ModelRequests(run string) (RequestCount, int, error) {
	count := RequestCount{ByAgent: map[string]int64{}}
	dir, err := r.RunDir(run)
	if err != nil {
		return count, 0, err
	}
	unreadable, err := EachLine(filepath.Join(dir, AuditFile), func(line []byte) error {
		var event RunEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		return count.apply(event)
	})
	return count, unreadable, err
}

func (c *RequestCount) apply(event RunEvent) error {
	if agent, ok := strings.CutPrefix(event.Event, ModelAuditPrefix); ok {
		var request struct {
			Decision   string `json:"decision"`
			Method     string `json:"method"`
			Path       string `json:"path"`
			Generation *bool  `json:"generation"`
		}
		if err := json.Unmarshal(event.Data, &request); err != nil {
			return err
		}
		if request.Decision == "" || request.Decision == forwardedDecision && (request.Method == "" || request.Path == "") {
			return errors.New("incomplete model audit record")
		}
		if request.Decision != forwardedDecision {
			return nil
		}
		generation := request.Method == "POST" && (agent == "claude" && request.Path == "/v1/messages" || agent == "codex" && request.Path == "/backend-api/codex/responses")
		if request.Generation != nil {
			generation = *request.Generation
		}
		if generation {
			c.Forwarded++
			c.ByAgent[agent]++
		}
		return nil
	}
	switch event.Event {
	case RunBoundEvent, RunReboundEvent:
		var binding struct {
			RequestBudget *int64 `json:"request_budget"`
		}
		if err := json.Unmarshal(event.Data, &binding); err != nil {
			return err
		}
		if event.Event == RunBoundEvent || c.Limit == nil || binding.RequestBudget == nil || *c.Limit != *binding.RequestBudget {
			c.Warned, c.Exhausted = false, false
		}
		c.Limit = binding.RequestBudget
	case RequestBudgetWarningEvent:
		c.Warned = true
	case RequestBudgetExhaustedEvent:
		c.Exhausted = true
	}
	return nil
}
