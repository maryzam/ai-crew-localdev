package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	requestBudgetFile            = "budget.json"
	DefaultModelRequestsPerRun   = 2000
	requestBudgetSettingsMaximum = 4 << 10
)

var errRequestBudgetExhausted = errors.New("request budget exhausted")

func loadRequestBudget(configDir string) (int64, error) {
	path := filepath.Join(configDir, requestBudgetFile)
	raw, err := securefile.ReadOwnerOnly(path, requestBudgetSettingsMaximum)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultModelRequestsPerRun, nil
	}
	if err != nil {
		return 0, fmt.Errorf("request budget settings %s: %w", path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var settings struct {
		ModelRequestsPerRun *int64 `json:"model_requests_per_run"`
	}
	if err := decoder.Decode(&settings); err != nil || settings.ModelRequestsPerRun == nil || *settings.ModelRequestsPerRun < 0 || decoder.More() {
		return 0, fmt.Errorf("request budget settings %s must hold only {\"model_requests_per_run\": N} with N >= 0, where 0 disables the budget", path)
	}
	return *settings.ModelRequestsPerRun, nil
}

type modelRequestBudget struct {
	limit     int64
	record    func(event string, data any) error
	mu        sync.Mutex
	used      int64
	exhausted bool
	failure   error
}

func (d *Daemon) openRequestBudget(run string) (*modelRequestBudget, error) {
	limit, err := loadRequestBudget(d.configDir)
	if err != nil {
		return nil, err
	}
	count, malformed, err := d.root.ModelRequests(run)
	if err != nil || malformed > 0 {
		return nil, errors.Join(errors.New("cannot restore model request evidence"), err)
	}
	budget := &modelRequestBudget{limit: limit, used: count.Admitted, record: func(event string, data any) error {
		return d.root.AppendRunEvent(run, event, data)
	}}
	if err := budget.record(evidence.RequestBudgetEvent, evidence.RequestBudget{Limit: limit}); err != nil {
		return nil, err
	}
	return budget, nil
}

func (b *modelRequestBudget) guard(agent string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !generationRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		switch err := b.admit(agent); {
		case errors.Is(err, errRequestBudgetExhausted):
			refuseModel(w, http.StatusTooManyRequests, fmt.Sprintf("this run used its budget of %d model requests; run evidence stays readable with 'ai logs'; raise model_requests_per_run in %s (0 opts out) and restart the broker, or start a new run", b.limit, requestBudgetFile))
		case err != nil:
			refuseModel(w, http.StatusServiceUnavailable, "model request evidence is unavailable; fix storage and restart the broker")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (b *modelRequestBudget) admit(agent string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil {
		return b.failure
	}
	if b.limit > 0 && b.used >= b.limit {
		if !b.exhausted {
			b.exhausted = true
			if err := b.record(evidence.RequestBudgetExhaustedEvent, evidence.RequestBudget{Limit: b.limit}); err != nil {
				b.failure = err
				return err
			}
		}
		return errRequestBudgetExhausted
	}
	if err := b.record(evidence.ModelRequestEvent, evidence.ModelRequest{Agent: agent}); err != nil {
		b.failure = err
		return err
	}
	b.used++
	return nil
}

func generationRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/responses"))
}
