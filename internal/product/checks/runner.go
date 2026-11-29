package checks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	DefaultQueue    = 8
	LogLimit        = 32 << 20
	TailLimit       = 64 << 10
	OutputLimit     = 16 << 20
	OutputFiles     = 64
	labelNamespace  = "ai-crew.check"
	labelRun        = "ai-crew.check-run"
	labelInstance   = "ai-crew.check-instance"
	labelExecution  = "ai-crew.check-execution"
	podmanBudget    = time.Minute
	reapBudget      = 10 * time.Second
	podmanFailure   = 125
	containerPrefix = "ai-crew-check-"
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
}

type Runner struct {
	options  Options
	instance string
	lock     *os.File
	ctx      context.Context
	stop     context.CancelFunc
	working  sync.WaitGroup
	cleaned  sync.Once
	leftover error
	mu       sync.Mutex
	lanes    map[string]*lane
}

type lane struct {
	preparing []*job
	queue     []*job
	running   *job
	stuck     string
}

type job struct {
	request   Request
	execution string
	key       string
	work      string
	stuck     string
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
	if options.Queue <= 0 {
		options.Queue = DefaultQueue
	}
	for _, dir := range []string{options.Store.Dir, filepath.Join(options.Store.Dir, workDir), filepath.Join(options.Store.Dir, unfinished)} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	instance := make([]byte, 8)
	if _, err := rand.Read(instance); err != nil {
		return nil, err
	}
	lock, err := securefile.LockDirectory(options.Store.Dir, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return nil, fmt.Errorf("another broker is using the check store %s", options.Store.Dir)
	}
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &Runner{options: options, instance: hex.EncodeToString(instance), lock: lock, ctx: ctx, stop: stop, lanes: map[string]*lane{}}
	if err := r.keepUnfinished(); err != nil {
		stop()
		_ = lock.Close()
		return nil, err
	}
	return r, nil
}

func (r *Runner) keepUnfinished() error {
	leftovers, err := filepath.Glob(filepath.Join(r.options.Store.Dir, workDir, "*"))
	for _, leftover := range leftovers {
		var request Request
		if data, readErr := securefile.ReadOwnerOnly(filepath.Join(leftover, requestFile), recordLimit); readErr == nil {
			_ = json.Unmarshal(data, &request)
		}
		_ = removeTree(filepath.Join(leftover, srcDir))
		if err = os.Rename(leftover, filepath.Join(r.options.Store.Dir, unfinished, filepath.Base(leftover))); err != nil {
			return fmt.Errorf("keep the unfinished check %s: %w", leftover, err)
		}
		if request.Run != "" {
			_ = r.options.Record(request.Run, "check.abandoned", event{Execution: filepath.Base(leftover), Key: request.Key(), Check: request.Check, Head: request.Head, Base: request.Base, Reason: "the broker stopped before the check finished; its work is kept under " + unfinished})
		}
	}
	return err
}

func (r *Runner) Status(request Request) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	return r.status(request.Repository, request.Key())
}

func (r *Runner) Request(request Request, materialize func(dest string) error) (Status, error) {
	if err := request.validate(); err != nil {
		return Status{}, err
	}
	key := request.Key()
	r.mu.Lock()
	status, err := r.admissionLocked(request.Repository, key)
	if err != nil || status.State != StateAbsent {
		r.mu.Unlock()
		return status, err
	}
	execution := make([]byte, 8)
	if _, err := rand.Read(execution); err != nil {
		r.mu.Unlock()
		return Status{}, err
	}
	reserved := &job{request: request, execution: hex.EncodeToString(execution), key: key}
	queue := r.lane(request.Repository)
	queue.preparing = append(queue.preparing, reserved)
	r.mu.Unlock()
	err = r.prepare(reserved, materialize)
	r.mu.Lock()
	defer r.mu.Unlock()
	queue.preparing = slices.DeleteFunc(queue.preparing, func(waiting *job) bool { return waiting == reserved })
	if err == nil && r.ctx.Err() != nil {
		err = Refusal{Reason: "the broker is stopping"}
	}
	if err == nil {
		err = r.options.Charge(request.Run, "check.queued", event{Execution: reserved.execution, Key: key, Check: request.Check, Head: request.Head, Base: request.Base})
	}
	if err != nil {
		return Status{}, errors.Join(err, removeTree(reserved.work))
	}
	queue.queue = append(queue.queue, reserved)
	if queue.running == nil && queue.stuck == "" {
		r.next(request.Repository)
	}
	return r.statusLocked(request.Repository, key)
}

func (r *Runner) prepare(reserved *job, materialize func(dest string) error) error {
	work := filepath.Join(r.options.Store.Dir, workDir, reserved.execution)
	if err := os.Mkdir(work, 0o700); err != nil {
		return err
	}
	reserved.work = work
	recorded, err := json.Marshal(reserved.request)
	if err == nil {
		err = securefile.WriteOwnerOnly(filepath.Join(work, requestFile), recorded)
	}
	if err != nil {
		return err
	}
	return materialize(filepath.Join(work, srcDir))
}

func (r *Runner) Excerpt(request Request, name string, limit int64) (string, bool, error) {
	if err := request.validate(); err != nil {
		return "", false, err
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
	status, err := r.statusLocked(request.Repository, key)
	switch {
	case err != nil:
		return "", err
	case status.Result == nil && status.State != StateAbsent:
		return "", Refusal{Reason: "check " + request.Check + " is still " + status.State}
	case status.Result == nil:
		return "", Refusal{Reason: "there is no stored result for check " + request.Check + " at this head and base"}
	}
	return r.options.Store.supersede(request.Repository, key)
}

func (r *Runner) Close() {
	r.stop()
	r.mu.Lock()
	var abandoned []*job
	for _, queue := range r.lanes {
		abandoned = append(abandoned, queue.queue...)
		queue.queue = nil
	}
	r.mu.Unlock()
	for _, waiting := range abandoned {
		r.abandon(waiting, "the broker stopped before the check started")
	}
	r.working.Wait()
	_ = r.lock.Close()
}

func (r *Runner) status(repository, key string) (Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked(repository, key)
}

func (r *Runner) statusLocked(repository, key string) (Status, error) {
	if queue := r.lanes[repository]; queue != nil {
		if queue.running != nil && queue.running.key == key {
			return Status{State: StateRunning, Execution: queue.running.execution}, nil
		}
		for position, waiting := range append(slices.Clone(queue.queue), queue.preparing...) {
			if waiting.key == key {
				return Status{State: StateQueued, Position: position + 1, Execution: waiting.execution}, nil
			}
		}
	}
	result, found, err := r.options.Store.Result(repository, key)
	if err != nil || !found {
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
	return r.admissionLocked(request.Repository, request.Key())
}

func (r *Runner) admissionLocked(repository, key string) (Status, error) {
	status, err := r.statusLocked(repository, key)
	if err == nil && status.State == StateAbsent {
		err = r.roomLocked(repository)
	}
	return status, err
}

func (r *Runner) roomLocked(repository string) error {
	if r.ctx.Err() != nil {
		return Refusal{Reason: "the broker is stopping"}
	}
	queue := r.lanes[repository]
	switch {
	case queue == nil:
	case queue.stuck != "":
		return Refusal{Reason: "checks of " + repository + " are stopped: " + queue.stuck + "; the owner must remove the ai-crew-check container with podman and restart the broker"}
	case len(queue.queue)+len(queue.preparing) >= r.options.Queue:
		return Refusal{Reason: fmt.Sprintf("%d checks already wait for %s; ask again after one finishes", len(queue.queue)+len(queue.preparing), repository)}
	}
	return nil
}

func (r *Runner) lane(repository string) *lane {
	queue := r.lanes[repository]
	if queue == nil {
		queue = &lane{}
		r.lanes[repository] = queue
	}
	return queue
}

func (r *Runner) next(repository string) {
	queue := r.lanes[repository]
	if len(queue.queue) == 0 || r.ctx.Err() != nil {
		return
	}
	queue.running, queue.queue = queue.queue[0], queue.queue[1:]
	r.working.Add(1)
	go r.execute(queue.running)
}

func (r *Runner) execute(current *job) {
	defer r.working.Done()
	result, finished := r.run(current)
	if finished {
		r.record(current, "check.finished", result.State, result.ExitCode, result.Reason)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.lanes[current.request.Repository]
	queue.running = nil
	if queue.stuck = current.stuck; queue.stuck == "" {
		r.next(current.request.Repository)
	}
}

func (r *Runner) run(current *job) (Result, bool) {
	request := current.request
	result := Result{Execution: current.execution, Key: current.key, Repository: request.Repository, Check: request.Check, DefinitionSHA256: request.Definition.Digest(), Definition: request.Definition,
		Head: request.Head, Base: request.Base, Run: request.Run, Started: time.Now().UTC()}
	writers, err := r.options.Store.lastWriters(request.Repository)
	if err != nil {
		return r.conclude(current, result, StateError, 0, "the host could not prepare the check: "+err.Error())
	}
	for _, path := range request.Definition.Caches {
		volume := r.cacheVolume(request.Repository, path)
		result.Caches = append(result.Caches, CacheUse{Path: path, Volume: volume, LastWriter: writers[volume]})
	}
	r.cleaned.Do(func() { r.leftover = r.removeLeftovers() })
	if r.leftover != nil {
		return r.conclude(current, result, StateError, 0, "the host could not remove check containers left by an earlier broker: "+r.leftover.Error())
	}
	if err := r.options.Record(request.Run, "check.started", event{Execution: current.execution, Key: current.key, Check: request.Check, Head: request.Head, Base: request.Base}); err != nil {
		return r.conclude(current, result, StateError, 0, "the host could not record the check's start, so it did not run: "+err.Error())
	}
	captured, err := openLog(filepath.Join(current.work, LogFile))
	if err != nil {
		return r.conclude(current, result, StateError, 0, err.Error())
	}
	exitCode, cause := r.container(current, result.Caches, captured)
	result.LogBytes, result.LogTruncated = captured.written, captured.truncated
	if err := captured.close(filepath.Join(current.work, tailFile)); err != nil && cause == nil {
		cause = err
	}
	if r.ctx.Err() != nil {
		r.abandon(current, "the broker stopped while the check ran")
		return result, false
	}
	for _, use := range result.Caches {
		writers[use.Volume] = current.key
	}
	if len(result.Caches) > 0 {
		if err := r.options.Store.recordWriters(request.Repository, writers); err != nil && cause == nil {
			cause = err
		}
	}
	switch {
	case cause != nil:
		return r.conclude(current, result, StateError, exitCode, cause.Error())
	case exitCode == 0:
		return r.conclude(current, result, StatePassed, 0, "")
	default:
		return r.conclude(current, result, StateFailed, exitCode, "")
	}
}

func (r *Runner) conclude(current *job, result Result, state string, exitCode int, reason string) (Result, bool) {
	result.State, result.ExitCode, result.Reason, result.Finished = state, exitCode, reason, time.Now().UTC()
	result.SourceBytes = treeBytes(filepath.Join(current.work, srcDir))
	result.Outputs, result.OutputBytes = keepOutputs(filepath.Join(current.work, outDir))
	if err := removeTree(filepath.Join(current.work, srcDir)); err != nil {
		result.State, result.Reason = StateError, "the host could not remove the source tree: "+err.Error()
	}
	if err := r.options.Store.finish(current.work, result); err != nil {
		result.State, result.Reason = StateError, "the host could not store the result: "+err.Error()
	}
	return result, true
}

func (r *Runner) container(current *job, caches []CacheUse, captured *capturedLog) (int, error) {
	definition := current.request.Definition
	if err := os.Mkdir(filepath.Join(current.work, outDir), 0o700); err != nil {
		return 0, err
	}
	entrypoint, _ := json.Marshal(definition.Command)
	network := "none"
	if definition.Network {
		network = "pasta:--no-map-gw"
	}
	memory, name := strconv.Itoa(definition.MemoryMiB)+"m", containerPrefix+current.key[:24]
	args := []string{"run", "--rm", "--pull=never", "--log-driver=none", "--name", name,
		"--label", labelNamespace + "=" + r.options.Namespace, "--label", labelRun + "=" + current.request.Run, "--label", labelInstance + "=" + r.instance, "--label", labelExecution + "=" + current.execution,
		"--network", network, "--http-proxy=false", "--user", "0:0", "--cap-drop", "all", "--security-opt", "no-new-privileges",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", strconv.Itoa(definition.Pids), "--cpus", strconv.Itoa(definition.CPUs),
		"--env", "AI_CREW_CHECK=" + current.request.Check, "--env", "AI_CREW_CHECK_HEAD=" + current.request.Head,
		"--env", "AI_CREW_CHECK_BASE=" + current.request.Base, "--env", "AI_CREW_CHECK_OUT=/out",
		"--volume", filepath.Join(current.work, srcDir) + ":/src:Z", "--volume", filepath.Join(current.work, outDir) + ":/out:Z"}
	for _, use := range caches {
		args = append(args, "--volume", use.Volume+":"+use.Path)
	}
	args = append(args, "--workdir", "/src", "--entrypoint", string(entrypoint), strings.TrimPrefix(definition.Image, "sha256:"))
	launched, kill := context.WithCancel(context.Background())
	defer kill()
	command := exec.CommandContext(launched, "podman", args...)
	command.Env = slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return strings.HasSuffix(strings.ToLower(name), "_proxy")
	})
	command.Stdout, command.Stderr = captured, captured
	command.WaitDelay = reapBudget
	if err := command.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	timeout := time.Duration(definition.TimeoutSeconds) * time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var cause, err error
	select {
	case err = <-done:
	case <-timer.C:
		cause = fmt.Errorf("the check ran longer than its %s budget and was stopped", timeout)
	case <-r.ctx.Done():
		cause = errors.New("the broker stopped")
	}
	if cause != nil {
		removed := podman("rm", "--force", "--time", "0", "--ignore", name)
		kill()
		<-done
		if removed != nil {
			current.stuck = "container " + name + " could not be removed after " + cause.Error()
		}
		return 0, errors.Join(cause, removed)
	}
	if removed := podman("rm", "--force", "--time", "0", "--ignore", name); removed != nil {
		current.stuck = "container " + name + " could not be removed after it exited"
		return 0, removed
	}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == podmanFailure:
		return podmanFailure, errors.New("podman could not run the check; its log says why")
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	default:
		return 0, err
	}
}

func (r *Runner) record(current *job, name, state string, exitCode int, reason string) {
	_ = r.options.Record(current.request.Run, name, event{Execution: current.execution, Key: current.key, Check: current.request.Check, Head: current.request.Head, Base: current.request.Base, State: state, ExitCode: exitCode, Reason: reason})
}

func (r *Runner) abandon(current *job, reason string) {
	r.record(current, "check.abandoned", "", 0, reason)
	_ = removeTree(filepath.Join(current.work, srcDir))
	_ = os.Rename(current.work, filepath.Join(r.options.Store.Dir, unfinished, filepath.Base(current.work)))
}

func (r *Runner) cacheVolume(repository, path string) string {
	owner, place := sha256.Sum256([]byte(repository)), sha256.Sum256([]byte(path))
	return r.options.Namespace + "-check-" + hex.EncodeToString(owner[:4]) + "-" + hex.EncodeToString(place[:4])
}

func (r *Runner) removeLeftovers() error {
	var listed bytes.Buffer
	bounded, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	command := exec.CommandContext(bounded, "podman", "ps", "--all", "--filter", "label="+labelNamespace+"="+r.options.Namespace, "--format", "{{.ID}} {{index .Labels \""+labelInstance+"\"}} {{index .Labels \""+labelExecution+"\"}} {{index .Labels \""+labelRun+"\"}}")
	command.Stdout = &listed
	if err := command.Run(); err != nil {
		return fmt.Errorf("list leftover check containers: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(listed.String()), "\n") {
		fields := strings.SplitN(line, " ", 4)
		if len(fields) != 4 || fields[1] == r.instance {
			continue
		}
		id, execution, run := fields[0], fields[2], fields[3]
		if err := podman("rm", "--force", "--time", "0", "--ignore", id); err != nil {
			return err
		}
		_ = r.options.Record(run, "check.abandoned", event{Execution: execution, Reason: "the broker restarted while the check ran"})
	}
	return nil
}

func podman(args ...string) error {
	bounded, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	if out, err := exec.CommandContext(bounded, "podman", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("podman %s: %w: %s", args[0], err, bytes.TrimSpace(out))
	}
	return nil
}

func removeTree(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	return podman("unshare", "rm", "-rf", "--", path)
}

func treeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func keepOutputs(dir string) ([]string, int64) {
	entries, _ := os.ReadDir(dir)
	var kept []string
	var total int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && entry.Type().IsRegular() && outputShape.MatchString(entry.Name()) && len(kept) < OutputFiles && total+info.Size() <= OutputLimit {
			kept, total = append(kept, entry.Name()), total+info.Size()
			continue
		}
		_ = removeTree(filepath.Join(dir, entry.Name()))
	}
	return kept, total
}

type capturedLog struct {
	file      *os.File
	written   int64
	truncated bool
	tail      []byte
}

func openLog(path string) (*capturedLog, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	return &capturedLog{file: file}, err
}

func (l *capturedLog) Write(data []byte) (int, error) {
	room := max(LogLimit-l.written, 0)
	kept := data[:min(int64(len(data)), room)]
	if _, err := l.file.Write(kept); err != nil {
		return 0, err
	}
	l.written += int64(len(kept))
	l.truncated = l.truncated || len(kept) < len(data)
	l.tail = append(l.tail, data...)
	if len(l.tail) > 2*TailLimit {
		l.tail = append([]byte(nil), l.tail[len(l.tail)-TailLimit:]...)
	}
	return len(data), nil
}

func (l *capturedLog) close(tailPath string) error {
	tail := l.tail[max(len(l.tail)-TailLimit, 0):]
	return errors.Join(l.file.Sync(), l.file.Close(), securefile.WriteOwnerOnly(tailPath, tail))
}
