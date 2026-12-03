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
	Scratch   string
	Namespace string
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
	blocked   error
	pruneErr  error
	current   *job
}

type job struct {
	attempt
	execution   string
	work        string
	sourceBytes int64
	admitted    bool
}

type event struct {
	Execution string         `json:"execution,omitempty"`
	Key       string         `json:"key"`
	Check     string         `json:"check"`
	Head      string         `json:"head"`
	Base      string         `json:"base,omitempty"`
	State     string         `json:"state,omitempty"`
	Disk      *scratchBudget `json:"disk,omitempty"`
	ExitCode  int            `json:"exit_code,omitempty"`
	Reason    string         `json:"reason,omitempty"`
}

func NewRunner(options Options) (*Runner, error) {
	if strings.ContainsAny(options.Store.Dir, ":,") {
		return nil, fmt.Errorf("check store %s must not contain ':' or ','", options.Store.Dir)
	}
	if options.Scratch == "" {
		options.Scratch = filepath.Join(options.Store.Dir, ".scratch")
	}
	if !filepath.IsAbs(options.Scratch) || filepath.Clean(options.Scratch) != options.Scratch || strings.ContainsAny(options.Scratch, ":,") {
		return nil, errors.New("the check scratch path must be clean and absolute without ':' or ','")
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("check containers require rootless Podman")
	}
	if options.Namespace == "" || options.Charge == nil || options.Record == nil || options.Replay == nil {
		return nil, errors.New("check runner requires a namespace and audit recorders")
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
	r := &Runner{options: options, lock: lock, ctx: ctx, stop: stop}
	if err := errors.Join(securefile.SyncDirectory(options.Store.Dir), securefile.SyncDirectory(filepath.Dir(options.Store.Dir)), r.recover(), r.emptyTrash()); err != nil {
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
	disk, err := r.scratchCapacity()
	if err == nil {
		err = securefile.RequireFreeSpace(r.options.Store.Dir, securefile.MinEvidenceFreeBytes)
	}
	if err != nil {
		r.mu.Unlock()
		return Status{}, Refusal{Reason: err.Error()}
	}
	if len(request.Definition.Caches) != 0 {
		r.mu.Unlock()
		return Status{}, Refusal{Reason: persistentCachesDisabled + " and approve it again"}
	}
	execution, err := randomHex()
	if err != nil {
		r.mu.Unlock()
		return Status{}, err
	}
	current := &job{attempt: attempt{Request: request, Disk: &disk}, execution: execution}
	current.work = filepath.Join(r.options.Store.Dir, workDir, current.execution)
	r.current = current
	r.working.Add(1)
	r.mu.Unlock()
	defer r.working.Done()

	if err := r.prepare(ctx, current, materialize); err != nil {
		return Status{}, r.rejectPreparation(current, err)
	}
	r.mu.Lock()
	if err := errors.Join(ctx.Err(), r.ctx.Err()); err != nil {
		r.mu.Unlock()
		return Status{}, r.rejectPreparation(current, err)
	}
	if err := r.options.Charge(request.Run, "check.queued", current.event()); err != nil {
		var refused Refusal
		if errors.As(err, &refused) {
			r.mu.Unlock()
			return Status{}, r.rejectPreparation(current, err)
		}
		r.blocked, r.current = err, nil
		r.mu.Unlock()
		return Status{}, err
	}
	if status.Result != nil {
		if _, err := r.options.Store.supersede(request.Repository, request.Key(), "retry"); err != nil {
			r.blocked, r.current = err, nil
			r.mu.Unlock()
			return Status{}, err
		}
	}
	current.admitted = true
	r.working.Add(1)
	go r.serve(current)
	r.mu.Unlock()
	return Status{State: StateRunning, Execution: execution}, nil
}

func (r *Runner) rejectPreparation(current *job, cause error) error {
	cleanup := r.cleanWorkspace(current)
	if cleanup == nil {
		cleanup = os.RemoveAll(current.work)
	}
	r.release(cleanup)
	return errors.Join(cause, cleanup)
}

func (r *Runner) prepare(ctx context.Context, current *job, materialize func(context.Context, string) error) error {
	if err := os.Mkdir(current.work, 0o700); err != nil {
		return err
	}
	if err := errors.Join(current.save(), securefile.SyncDirectory(filepath.Dir(current.work))); err != nil {
		return err
	}
	scratch := r.scratchPath(current)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(scratch, srcDir), 0o700); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, prepareBudget)
	defer cancel()
	defer context.AfterFunc(r.ctx, cancel)()
	if err := materialize(bounded, filepath.Join(scratch, sourceTree)); err != nil {
		return err
	}
	var err error
	current.sourceBytes, err = measureSource(bounded, scratch)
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
		r.closeErr = errors.Join(r.blocked, r.pruneErr, r.lock.Close())
	})
	return r.closeErr
}

func (r *Runner) statusLocked(repository, key string) (Status, error) {
	if current := r.current; current != nil && current.Request.Key() == key {
		if current.admitted {
			return Status{State: StateRunning, Execution: current.execution}, nil
		}
		return Status{State: StatePreparing}, nil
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
	switch {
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
	r.release(err)
	if err == nil {
		r.prune()
	}
}

func (r *Runner) release(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = errors.Join(r.blocked, err)
	r.current = nil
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

func (r *Runner) emptyTrash() error {
	trash := filepath.Join(r.options.Store.Dir, trashDir)
	entries, err := os.ReadDir(trash)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, filepath.Join(trash, entry.Name()))
	}
	return r.discard(paths...)
}

func randomHex() (string, error) {
	random := make([]byte, 8)
	_, err := rand.Read(random)
	return hex.EncodeToString(random), err
}
