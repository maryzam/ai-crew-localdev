package checks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	LogLimit  = 32 << 20
	TailLimit = 64 << 10
)

type Refusal struct{ Reason string }

func (r Refusal) Error() string { return r.Reason }

type Recorder func(run, event string, data any) error

type Source interface {
	Eligible(ctx context.Context, repository, prefix, head string) error
	CopySource(ctx context.Context, repository, head, dest string) error
}

type Options struct {
	Dir       string
	Namespace string
	Source    Source
	Charge    Recorder
	Record    Recorder
	Replay    func(run, event, execution string, data any) error
	Prune     func() error
}

type Runner struct {
	options   Options
	lock      *os.File
	ctx       context.Context
	stop      context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	working   sync.WaitGroup
	admit     sync.Mutex
	mu        sync.Mutex
	blocked   error
	pruneErr  error
	current   *job
	final     map[string]Result
	faults    map[string]Result
}

type event struct {
	Execution string `json:"execution"`
	Key       string `json:"key"`
	Check     string `json:"check"`
	Head      string `json:"head"`
	State     string `json:"state,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func NewRunner(options Options) (*Runner, error) {
	if strings.ContainsAny(options.Dir, ":,") {
		return nil, fmt.Errorf("check store %s must not contain ':' or ','", options.Dir)
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("check containers require rootless Podman")
	}
	if options.Namespace == "" || options.Source == nil || options.Charge == nil || options.Record == nil || options.Replay == nil {
		return nil, errors.New("check runner requires a namespace, a source and audit recorders")
	}
	for _, dir := range []string{options.Dir, filepath.Join(options.Dir, executionsDir), filepath.Join(options.Dir, hooksDir)} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	lock, err := securefile.LockDirectory(options.Dir, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return nil, fmt.Errorf("another broker is using the check store %s", options.Dir)
	}
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &Runner{options: options, lock: lock, ctx: ctx, stop: stop, final: map[string]Result{}, faults: map[string]Result{}}
	if err := errors.Join(securefile.SyncDirectory(options.Dir), securefile.SyncDirectory(filepath.Dir(options.Dir)), r.recover()); err != nil {
		r.blocked = fmt.Errorf("startup recovery failed: %w", err)
	}
	r.working.Add(1)
	go func() {
		defer r.working.Done()
		r.prune()
	}()
	return r, nil
}

func (r *Runner) Status(request Request) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked(request.Key()), nil
}

func (r *Runner) Request(ctx context.Context, request Request) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.admit.Lock()
	defer r.admit.Unlock()
	r.mu.Lock()
	status, err := r.admissionLocked(request)
	if err != nil || status.State != StateAbsent {
		r.mu.Unlock()
		return status, err
	}
	r.working.Add(1)
	r.mu.Unlock()
	defer r.working.Done()
	gating, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.ctx, cancel)()
	if err := r.options.Source.Eligible(gating, request.Repository, request.Prefix, request.Head); err != nil {
		return Status{}, err
	}
	if err := securefile.RequireFreeSpace(r.options.Dir, securefile.MinEvidenceFreeBytes); err != nil {
		return Status{}, Refusal{Reason: err.Error()}
	}
	current, err := r.create(request)
	if err != nil {
		return Status{}, err
	}
	if err := r.options.Charge(request.Run, "check.queued", current.event()); err != nil {
		var refused Refusal
		if errors.As(err, &refused) {
			return Status{}, errors.Join(err, os.RemoveAll(current.dir))
		}
		r.release(nil, err)
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current = current
	r.working.Add(1)
	go r.serve(current)
	return Status{State: StateRunning, Execution: current.execution}, nil
}

func (r *Runner) Supersede(execution string) (Result, error) {
	if !executionShape.MatchString(execution) {
		return Result{}, Refusal{Reason: "an execution ID is 16 lowercase hexadecimal characters"}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var result Result
	if err := readJSON(filepath.Join(r.executionDir(execution), resultFile), &result); errors.Is(err, os.ErrNotExist) {
		return Result{}, Refusal{Reason: "execution " + execution + " has no stored result"}
	} else if err != nil {
		return Result{}, err
	}
	if indexed, ok := r.final[result.Key]; !ok || indexed.Execution != execution {
		return Result{}, Refusal{Reason: "execution " + execution + " ended " + result.State + " or was already set aside, so the next request runs the check again"}
	}
	data := event{Execution: execution, Key: result.Key, Check: result.Check, Head: result.Head, State: result.State, Reason: "set aside by the owner"}
	if err := r.options.Replay(result.Run, "check.superseded", execution, data); err != nil {
		return Result{}, fmt.Errorf("record the rerun of %s: %w", execution, err)
	}
	if err := writeJSON(filepath.Join(r.executionDir(execution), supersededFile), map[string]any{"superseded_at": time.Now().UTC(), "by": "owner"}); err != nil {
		return Result{}, err
	}
	delete(r.final, result.Key)
	return result, nil
}

func (r *Runner) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stop()
}

func (r *Runner) Close() error {
	r.closeOnce.Do(func() {
		r.Stop()
		r.working.Wait()
		r.closeErr = errors.Join(r.blocked, r.pruneErr, r.lock.Close())
	})
	return r.closeErr
}

func (r *Runner) statusLocked(key string) Status {
	if current := r.current; current != nil && current.Request.Key() == key {
		return Status{State: StateRunning, Execution: current.execution}
	}
	if result, ok := r.final[key]; ok {
		return Status{State: result.State, Execution: result.Execution, Result: &result}
	}
	if fault, ok := r.faults[key]; ok {
		return Status{State: fault.State, Execution: fault.Execution, Result: &fault}
	}
	return Status{State: StateAbsent}
}

func (r *Runner) admissionLocked(request Request) (Status, error) {
	if r.ctx.Err() != nil {
		return Status{}, Refusal{Reason: "the broker is stopping"}
	}
	status := r.statusLocked(request.Key())
	switch {
	case status.Result != nil && !status.Result.Final():
		delete(r.faults, request.Key())
		return status, nil
	case status.State != StateAbsent:
		return status, nil
	case r.blocked != nil:
		return Status{}, Refusal{Reason: "checks need recovery: " + r.blocked.Error() + "; restart the broker to recover them"}
	case r.current != nil:
		return Status{State: StateBusy}, nil
	}
	return status, nil
}

func (r *Runner) serve(current *job) {
	defer r.working.Done()
	var err error
	if r.ctx.Err() != nil {
		err = r.abandon(current, "the broker stopped before the check started")
	} else {
		err = r.run(current)
	}
	r.release(current.Result, err)
	if err == nil {
		r.prune()
	}
}

func (r *Runner) release(result *Result, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = errors.Join(r.blocked, err)
	r.current = nil
	if err != nil || result == nil {
		return
	}
	if result.Final() {
		r.final[result.Key] = *result
	} else {
		r.faults[result.Key] = *result
	}
}

func (r *Runner) prune() {
	if r.options.Prune == nil {
		return
	}
	err := r.options.Prune()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneErr = err
}

func (r *Runner) discard(paths ...string) error {
	var existing []string
	for _, path := range paths {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		existing = append(existing, path)
	}
	if len(existing) == 0 {
		return nil
	}
	bounded, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	_, err := podmanOutput(bounded, append([]string{"unshare", "rm", "-rf", "--"}, existing...)...)
	return err
}

func randomHex() (string, error) {
	random := make([]byte, 8)
	_, err := rand.Read(random)
	return hex.EncodeToString(random), err
}
