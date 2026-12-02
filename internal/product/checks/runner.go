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
	sweep     chan struct{}
	closeOnce sync.Once
	closeErr  error
	working   sync.WaitGroup
	mu        sync.Mutex
	blocked   error
	pruneErr  error
	lanes     map[string]*lane
}

type lane struct {
	preparing []*job
	queue     []*job
	running   *job
	stuck     error
}

type job struct {
	attempt
	execution   string
	work        string
	sourceBytes int64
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
	for _, dir := range []string{options.Store.Dir, filepath.Join(options.Store.Dir, workDir), filepath.Join(options.Store.Dir, unfinished), filepath.Join(options.Store.Dir, hooksDir), filepath.Join(options.Store.Dir, trashDir)} {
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
	r := &Runner{options: options, lock: lock, ctx: ctx, stop: stop, sweep: make(chan struct{}, 1), lanes: map[string]*lane{}}
	if err := errors.Join(securefile.SyncDirectory(options.Store.Dir), securefile.SyncDirectory(filepath.Dir(options.Store.Dir)), r.recover()); err != nil {
		r.blocked = fmt.Errorf("startup recovery failed: %w", err)
	}
	r.working.Add(1)
	go r.janitor()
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

func (r *Runner) Request(ctx context.Context, request Request, materialize func(context.Context, string) error) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	status, err := r.admissionLocked(request)
	if err != nil || status.State != StateAbsent && (status.Result == nil || !status.Result.retryable()) {
		r.mu.Unlock()
		return status, err
	}
	execution, err := randomHex()
	if err != nil {
		r.mu.Unlock()
		return Status{}, err
	}
	current := &job{attempt: attempt{Request: request}, execution: execution}
	current.work = filepath.Join(r.options.Store.Dir, workDir, current.execution)
	queue := r.lanes[strings.ToLower(request.Repository)]
	if queue == nil {
		queue = &lane{}
		r.lanes[strings.ToLower(request.Repository)] = queue
	}
	queue.preparing = append(queue.preparing, current)
	r.working.Add(1)
	r.mu.Unlock()
	defer r.working.Done()
	err = r.prepare(ctx, current, materialize)
	r.mu.Lock()
	defer r.mu.Unlock()
	queue.preparing = slices.DeleteFunc(queue.preparing, func(waiting *job) bool { return waiting == current })
	if err == nil && r.ctx.Err() != nil {
		err = Refusal{Reason: "the broker is stopping"}
	}
	if err == nil {
		err = r.options.Charge(request.Run, "check.queued", current.event())
		var refused Refusal
		if err != nil && !errors.As(err, &refused) {
			queue.stuck = errors.Join(queue.stuck, err)
			return Status{}, err
		}
	}
	if err != nil {
		return Status{}, errors.Join(err, r.discard(current.work))
	}
	if status.Result != nil {
		if _, err := r.options.Store.supersede(request.Repository, request.Key(), "retry"); err != nil {
			queue.stuck = errors.Join(queue.stuck, err)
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

func (r *Runner) prepare(ctx context.Context, current *job, materialize func(context.Context, string) error) error {
	if err := os.Mkdir(current.work, 0o700); err != nil {
		return err
	}
	if err := errors.Join(current.save(), securefile.SyncDirectory(filepath.Dir(current.work)), os.Mkdir(filepath.Join(current.work, srcDir), 0o700)); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, prepareBudget)
	defer cancel()
	defer context.AfterFunc(r.ctx, cancel)()
	if err := materialize(bounded, filepath.Join(current.work, sourceTree)); err != nil {
		return err
	}
	var err error
	current.sourceBytes, err = measureSource(bounded, current.work)
	return err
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
	return r.options.Store.excerpt(request.Repository, request.Key(), name, limit)
}

func (r *Runner) Supersede(request Request) (string, error) {
	if err := request.validate(); err != nil {
		return "", err
	}
	key := request.Key()
	r.mu.Lock()
	defer r.mu.Unlock()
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
		r.closeErr = errors.Join(r.blocked, r.pruneErr, r.emptyTrash(context.Background()))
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
		for position, waiting := range append(slices.Clone(queue.queue), queue.preparing...) {
			if waiting.Request.Key() == key {
				return Status{State: StateQueued, Position: position + 1, Execution: waiting.execution}, nil
			}
		}
	}
	result, found, err := r.options.Store.Result(repository, key)
	if !found {
		return Status{State: StateAbsent}, err
	}
	return Status{State: result.State, Execution: result.Execution, Result: &result}, nil
}

func (r *Runner) admissionLocked(request Request) (Status, error) {
	if r.ctx.Err() != nil {
		return Status{}, Refusal{Reason: "the broker is stopping"}
	}
	status, err := r.statusLocked(request.Repository, request.Key())
	if err != nil || (status.State != StateAbsent && (status.Result == nil || !status.Result.retryable())) {
		return status, err
	}
	queue := r.lanes[strings.ToLower(request.Repository)]
	switch {
	case r.blocked != nil:
		return Status{}, Refusal{Reason: "checks need recovery: " + r.blocked.Error() + "; restart the broker to recover them"}
	case queue == nil:
	case queue.stuck != nil:
		return Status{}, Refusal{Reason: "checks of " + request.Repository + " need recovery: " + queue.stuck.Error() + "; restart the broker to recover them"}
	case len(queue.queue)+len(queue.preparing) >= r.options.Queue:
		return Status{}, Refusal{Reason: fmt.Sprintf("%d checks already wait for %s; ask again after one finishes", len(queue.queue)+len(queue.preparing), request.Repository)}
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
			err = r.abandon(current, "the broker stopped before the check started")
		case blocked:
			err = r.abandon(current, "the preceding check needs recovery")
		default:
			err = r.run(current)
		}
		if err == nil {
			r.prune()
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
	var err error
	for _, path := range paths {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		name, randErr := randomHex()
		if randErr != nil {
			return randErr
		}
		err = errors.Join(err, os.Rename(path, filepath.Join(r.options.Store.Dir, trashDir, name)))
	}
	select {
	case r.sweep <- struct{}{}:
	default:
	}
	return err
}

func (r *Runner) janitor() {
	defer r.working.Done()
	r.prune()
	retry := time.NewTimer(0)
	defer retry.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.sweep:
		case <-retry.C:
		}
		if r.emptyTrash(r.ctx) != nil {
			retry.Reset(podmanBudget)
		}
	}
}

func (r *Runner) emptyTrash(ctx context.Context) error {
	trash := filepath.Join(r.options.Store.Dir, trashDir)
	entries, err := os.ReadDir(trash)
	if err != nil || len(entries) == 0 {
		return err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, filepath.Join(trash, entry.Name()))
	}
	bounded, cancel := context.WithTimeout(ctx, podmanBudget)
	defer cancel()
	_, err = podmanOutput(bounded, append([]string{"unshare", "rm", "-rf", "--"}, paths...)...)
	return err
}

func randomHex() (string, error) {
	random := make([]byte, 8)
	_, err := rand.Read(random)
	return hex.EncodeToString(random), err
}
