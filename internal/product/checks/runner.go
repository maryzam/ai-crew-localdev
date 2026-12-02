package checks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	DefaultQueue  = 8
	LogLimit      = 32 << 20
	TailLimit     = 64 << 10
	OutputLimit   = 16 << 20
	OutputFiles   = 64
	prepareBudget = 18 * time.Minute
)

type Refusal struct{ Reason string }

func (r Refusal) Error() string { return r.Reason }

type Recorder func(run, event string, data any) error

type Options struct {
	Store     Store
	Namespace string
	Queue     int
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
	mu        sync.Mutex
	lanes     map[string]*lane
}

type lane struct {
	queue   []*job
	running *job
	stuck   error
}

type job struct {
	attempt
	execution   string
	work        string
	materialize func(context.Context, string) error
}

type event struct {
	Execution string `json:"execution,omitempty"`
	Key       string `json:"key"`
	Check     string `json:"check"`
	Head      string `json:"head"`
	Base      string `json:"base,omitempty"`
	State     string `json:"state,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func NewRunner(options Options) (*Runner, error) {
	if strings.ContainsAny(options.Store.Dir, ":,") {
		return nil, fmt.Errorf("check store %s must not contain ':' or ','", options.Store.Dir)
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("check containers require rootless Podman")
	}
	if options.Namespace == "" || options.Charge == nil || options.Record == nil || options.Replay == nil {
		return nil, errors.New("check runner requires a namespace and audit recorders")
	}
	if options.Queue <= 0 {
		options.Queue = DefaultQueue
	}
	for _, dir := range []string{options.Store.Dir, filepath.Join(options.Store.Dir, workDir), filepath.Join(options.Store.Dir, unfinished), filepath.Join(options.Store.Dir, hooksDir)} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	lock, err := securefile.LockDirectory(options.Store.Dir, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return nil, fmt.Errorf("another broker is using the check store %s", options.Store.Dir)
	}
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &Runner{options: options, lock: lock, ctx: ctx, stop: stop, lanes: map[string]*lane{}}
	if err := errors.Join(securefile.SyncDirectory(options.Store.Dir), securefile.SyncDirectory(filepath.Dir(options.Store.Dir)), r.recover()); err != nil {
		stop()
		return nil, errors.Join(fmt.Errorf("recover checks: %w", err), lock.Close())
	}
	if err := r.prune(); err != nil {
		stop()
		return nil, errors.Join(err, lock.Close())
	}
	return r, nil
}

func (r *Runner) Status(request Request) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked(request.Repository, request.Key())
}

func (r *Runner) Request(request Request, materialize func(context.Context, string) error) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	status, err := r.admissionLocked(request)
	if err != nil || status.State != StateAbsent && (status.Result == nil || !status.Result.retryable()) {
		return status, err
	}
	execution := make([]byte, 8)
	if _, err := rand.Read(execution); err != nil {
		return Status{}, err
	}
	current := &job{attempt: attempt{Request: request}, execution: hex.EncodeToString(execution), materialize: materialize}
	current.work = filepath.Join(r.options.Store.Dir, workDir, current.execution)
	if err := os.Mkdir(current.work, 0o700); err != nil {
		return Status{}, err
	}
	if err := current.save(); err != nil {
		return Status{}, err
	}
	if err := securefile.SyncDirectory(filepath.Dir(current.work)); err != nil {
		return Status{}, err
	}
	queue := r.lanes[strings.ToLower(request.Repository)]
	if queue == nil {
		queue = &lane{}
		r.lanes[strings.ToLower(request.Repository)] = queue
	}
	if err := r.options.Charge(request.Run, "check.queued", current.event()); err != nil {
		var refused Refusal
		if errors.As(err, &refused) {
			return Status{}, errors.Join(err, os.RemoveAll(current.work), securefile.SyncDirectory(filepath.Dir(current.work)))
		}
		queue.stuck = err
		return Status{}, err
	}
	if status.Result != nil {
		if _, err := r.options.Store.supersede(request.Repository, request.Key(), "retry"); err != nil {
			queue.stuck = err
			return Status{}, err
		}
	}
	queue.queue = append(queue.queue, current)
	if queue.running == nil {
		queue.advance()
		r.working.Add(1)
		go r.serve(queue)
	}
	return r.statusLocked(request.Repository, request.Key())
}

func (r *Runner) Excerpt(request Request, name string, limit int64) (string, bool, error) {
	if err := request.validate(); err != nil {
		return "", false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	status, err := r.statusLocked(request.Repository, request.Key())
	if err != nil || status.Result == nil || (name != LogFile && !slices.Contains(status.Result.Outputs, name)) {
		return "", false, errors.Join(err, os.ErrNotExist)
	}
	return r.options.Store.Excerpt(request.Repository, request.Key(), name, limit)
}

func (r *Runner) Supersede(request Request) (string, error) {
	if err := request.validate(); err != nil {
		return "", err
	}
	key := request.Key()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return "", Refusal{Reason: "the broker is stopping"}
	}
	status, err := r.statusLocked(request.Repository, key)
	switch {
	case err != nil:
		return "", err
	case status.Result == nil && status.State != StateAbsent:
		return "", Refusal{Reason: "check " + request.Check + " is still " + status.State}
	case status.Result == nil:
		return "", Refusal{Reason: "there is no stored result for check " + request.Check + " at this head and base"}
	}
	return r.options.Store.supersede(request.Repository, key, "owner")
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
		for _, queue := range r.lanes {
			r.closeErr = errors.Join(r.closeErr, queue.stuck)
		}
		r.closeErr = errors.Join(r.closeErr, r.lock.Close())
	})
	return r.closeErr
}

func (r *Runner) statusLocked(repository, key string) (Status, error) {
	if queue := r.lanes[strings.ToLower(repository)]; queue != nil {
		if queue.running != nil && queue.running.Request.Key() == key {
			return Status{State: StateRunning, Execution: queue.running.execution}, nil
		}
		for position, waiting := range queue.queue {
			if waiting.Request.Key() == key {
				return Status{State: StateQueued, Position: position + 1, Execution: waiting.execution}, nil
			}
		}
		if queue.stuck != nil {
			return Status{}, Refusal{Reason: "checks of " + repository + " need recovery: " + queue.stuck.Error()}
		}
	}
	result, found, err := r.options.Store.Result(repository, key)
	if !found {
		return Status{State: StateAbsent}, err
	}
	return Status{State: result.State, Execution: result.Execution, Result: &result}, nil
}

func (r *Runner) Admission(request Request) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.admissionLocked(request)
}

func (r *Runner) admissionLocked(request Request) (Status, error) {
	if r.ctx.Err() != nil {
		return Status{}, Refusal{Reason: "the broker is stopping"}
	}
	status, err := r.statusLocked(request.Repository, request.Key())
	if err != nil || (status.State != StateAbsent && (status.Result == nil || !status.Result.retryable())) {
		return status, err
	}
	if queue := r.lanes[strings.ToLower(request.Repository)]; queue != nil && len(queue.queue) >= r.options.Queue {
		return Status{}, Refusal{Reason: fmt.Sprintf("%d checks already wait for %s; ask again after one finishes", len(queue.queue), request.Repository)}
	}
	return status, nil
}

func (q *lane) advance() {
	q.running = nil
	if len(q.queue) != 0 {
		q.running, q.queue[0], q.queue = q.queue[0], nil, q.queue[1:]
	}
}

func (r *Runner) serve(queue *lane) {
	defer r.working.Done()
	for {
		r.mu.Lock()
		current, blocked := queue.running, queue.stuck != nil
		r.mu.Unlock()
		var err error
		switch {
		case r.ctx.Err() != nil:
			err = r.abandon(current, "the broker stopped before the check started", false)
		case blocked:
			err = r.abandon(current, "the preceding check needs recovery", false)
		default:
			err = r.run(current)
		}
		r.mu.Lock()
		if err != nil {
			queue.stuck = errors.Join(queue.stuck, err)
		}
		queue.advance()
		more := queue.running != nil
		r.mu.Unlock()
		if !more {
			return
		}
	}
}

func (r *Runner) prune() error {
	if r.options.Prune == nil {
		return nil
	}
	return r.options.Prune()
}
