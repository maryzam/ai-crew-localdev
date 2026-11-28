package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	requestBudgetFile            = "budget.json"
	requestBudgetSettingsMaximum = 4 << 10
)

func loadRequestBudget(configDir string) (int64, error) {
	path := filepath.Join(configDir, requestBudgetFile)
	raw, err := securefile.ReadOwnerOnly(path, requestBudgetSettingsMaximum)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("request budget settings %s: %w", path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var settings struct {
		ModelRequestsPerRun *int64 `json:"model_requests_per_run"`
	}
	if err := decoder.Decode(&settings); err != nil || settings.ModelRequestsPerRun == nil || *settings.ModelRequestsPerRun < 0 || decoder.Decode(new(any)) != io.EOF {
		return 0, fmt.Errorf("request budget settings %s must hold only {\"model_requests_per_run\": N} with N >= 0, where 0 disables the budget", path)
	}
	return *settings.ModelRequestsPerRun, nil
}

type modelRequestBudget struct {
	limit     int64
	warnAt    int64
	record    func(event string, data any) error
	mu        sync.Mutex
	used      int64
	warned    bool
	exhausted bool
	failure   error
}

func (d *Daemon) restoreRequestBudget(run string) (*modelRequestBudget, error) {
	limit, err := loadRequestBudget(d.configDir)
	if err != nil {
		return nil, err
	}
	budget := &modelRequestBudget{limit: limit, warnAt: limit - limit/5, record: func(event string, data any) error {
		return d.audit.charged(run, event, data)
	}}
	if limit == 0 {
		return budget, nil
	}
	count, unreadable, err := d.root.ModelRequests(run)
	if err != nil || unreadable > 0 {
		return nil, errors.Join(errors.New("cannot restore the run's model request count from its audit"), err)
	}
	budget.used = count.Forwarded
	if count.Limit != nil && *count.Limit == limit {
		budget.warned = count.Warned
		budget.exhausted = count.Exhausted
	}
	return budget, nil
}

func (b *modelRequestBudget) Admit(recordForward func() error) (string, error) {
	if b.limit == 0 {
		return "", recordForward()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil {
		return "", b.failure
	}
	if err := b.warn(); err != nil {
		return "", err
	}
	if b.used >= b.limit {
		if !b.exhausted {
			if err := b.record(evidence.RequestBudgetExhaustedEvent, evidence.RequestBudget{Limit: b.limit}); err != nil {
				b.failure = err
				return "", err
			}
			b.exhausted = true
		}
		return fmt.Sprintf("this run used its budget of %d model requests; run evidence stays readable with 'ai logs'; raise model_requests_per_run in %s (0 opts out) and restart the broker, or start a new run", b.limit, requestBudgetFile), nil
	}
	if err := recordForward(); err != nil {
		b.failure = err
		return "", err
	}
	b.used++
	return "", b.warn()
}

func (b *modelRequestBudget) warn() error {
	if b.warned || b.used < b.warnAt {
		return nil
	}
	if err := b.record(evidence.RequestBudgetWarningEvent, evidence.RequestBudgetWarning{Limit: b.limit, Used: b.used}); err != nil {
		b.failure = err
		return err
	}
	b.warned = true
	return nil
}
