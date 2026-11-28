package evidence

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
)

const (
	ModelAuditPrefix            = "model."
	RunBoundEvent               = "run.bound"
	RunReboundEvent             = "run.broker_rebound"
	RequestBudgetWarningEvent   = "run.request_budget_warning"
	RequestBudgetExhaustedEvent = "run.request_budget_exhausted"
	forwardedDecision           = "forwarded"
	completedDecision           = "completed"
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
	Usage     []CountedUsage
	sessions  map[[2]string]int
}

type CountedTokens struct {
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	CacheRead  *int64 `json:"cache_read_tokens"`
	CacheWrite *int64 `json:"cache_write_tokens"`
	Reasoning  *int64 `json:"reasoning_tokens"`
}

type CountedUsage struct {
	Agent    string
	Session  string
	Requests int64
	CountedTokens
}

func (u *CountedUsage) add(tokens CountedTokens) {
	u.Requests++
	for _, field := range []struct{ total, part **int64 }{
		{&u.Input, &tokens.Input},
		{&u.Output, &tokens.Output},
		{&u.CacheRead, &tokens.CacheRead},
		{&u.CacheWrite, &tokens.CacheWrite},
		{&u.Reasoning, &tokens.Reasoning},
	} {
		if *field.part == nil {
			continue
		}
		if *field.total == nil {
			*field.total = new(int64)
		}
		**field.total += **field.part
	}
}

func (c *RequestCount) count(agent, session string, tokens CountedTokens) {
	key := [2]string{agent, session}
	index, ok := c.sessions[key]
	if !ok {
		index = len(c.Usage)
		c.sessions[key] = index
		c.Usage = append(c.Usage, CountedUsage{Agent: agent, Session: session})
	}
	c.Usage[index].add(tokens)
}

func (r *Root) ModelRequests(run string) (RequestCount, int, error) {
	count := RequestCount{ByAgent: map[string]int64{}, sessions: map[[2]string]int{}}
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
	sort.Slice(count.Usage, func(i, j int) bool {
		a, b := count.Usage[i], count.Usage[j]
		return a.Agent < b.Agent || a.Agent == b.Agent && a.Session < b.Session
	})
	return count, unreadable, err
}

func (c *RequestCount) apply(event RunEvent) error {
	if agent, ok := strings.CutPrefix(event.Event, ModelAuditPrefix); ok {
		var request struct {
			Decision   string         `json:"decision"`
			Method     string         `json:"method"`
			Path       string         `json:"path"`
			Generation *bool          `json:"generation"`
			SessionID  string         `json:"session_id"`
			Usage      *CountedTokens `json:"usage"`
		}
		if err := json.Unmarshal(event.Data, &request); err != nil {
			return err
		}
		if request.Decision == "" || request.Decision == forwardedDecision && (request.Method == "" || request.Path == "") {
			return errors.New("incomplete model audit record")
		}
		if request.Decision == completedDecision && request.Usage != nil {
			c.count(agent, request.SessionID, *request.Usage)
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
