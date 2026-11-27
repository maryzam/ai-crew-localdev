package evidence

import "encoding/json"

const (
	ModelRequestEvent           = "run.model_request"
	RequestBudgetEvent          = "run.request_budget"
	RequestBudgetExhaustedEvent = "run.request_budget_exhausted"
)

type ModelRequest struct {
	Agent string `json:"agent"`
}

type RequestBudget struct {
	Limit int64 `json:"limit"`
}

type RequestCount struct {
	Limit     *int64
	Admitted  int64
	ByAgent   map[string]int64
	Exhausted bool
}

func (r *Root) ModelRequests(run string) (RequestCount, int, error) {
	count := RequestCount{ByAgent: map[string]int64{}}
	invalid := 0
	malformed, err := r.RunEvents(run, func(event RunEvent) {
		switch event.Event {
		case ModelRequestEvent:
			var request ModelRequest
			if json.Unmarshal(event.Data, &request) != nil || request.Agent == "" {
				invalid++
				return
			}
			count.Admitted++
			count.ByAgent[request.Agent]++
		case RequestBudgetEvent:
			var budget RequestBudget
			if json.Unmarshal(event.Data, &budget) != nil || budget.Limit < 0 {
				invalid++
				return
			}
			count.Limit, count.Exhausted = &budget.Limit, false
		case RequestBudgetExhaustedEvent:
			count.Exhausted = true
		}
	})
	return count, malformed + invalid, err
}
