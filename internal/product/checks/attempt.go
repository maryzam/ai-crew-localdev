package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

type attempt struct {
	Request Request `json:"request"`
	Result  *Result `json:"result,omitempty"`
}

type job struct {
	attempt
	execution string
	dir       string
}

func (r *Runner) create(request Request) (*job, error) {
	execution, err := randomHex()
	if err != nil {
		return nil, err
	}
	j := &job{attempt: attempt{Request: request}, execution: execution, dir: r.executionDir(execution)}
	if err := os.Mkdir(j.dir, 0o700); err != nil {
		return nil, err
	}
	if err := errors.Join(j.save(), securefile.SyncDirectory(filepath.Dir(j.dir))); err != nil {
		return nil, errors.Join(err, os.RemoveAll(j.dir))
	}
	return j, nil
}

func (j *job) save() error {
	return writeJSON(filepath.Join(j.dir, attemptFile), j.attempt)
}

func (j *job) event() event {
	return event{Execution: j.execution, Key: j.Request.Key(), Check: j.Request.Check, Head: j.Request.Head}
}

func (j *job) result(state, reason string) *Result {
	request := j.Request
	return &Result{Execution: j.execution, Key: request.Key(), Repository: request.Repository, Check: request.Check, DefinitionSHA256: request.Definition.Digest(), Definition: request.Definition,
		Head: request.Head, Run: request.Run, State: state, Reason: reason}
}

func (r *Runner) run(j *job) error {
	result := j.result("", "")
	result.Started = time.Now().UTC()
	exit, outcome, pending := r.execute(j, result)
	if pending != nil {
		return pending
	}
	if r.ctx.Err() != nil {
		return r.abandon(j, "the broker stopped while the check was active")
	}
	return r.finish(j, result, exit, outcome)
}

func (r *Runner) execute(j *job, result *Result) (int, error, error) {
	if err := os.Mkdir(filepath.Join(j.dir, srcDir), 0o700); err != nil {
		return 0, err, nil
	}
	if err := r.options.Source.CopySource(r.ctx, j.Request.Repository, j.Request.Head, filepath.Join(j.dir, sourceTree)); err != nil {
		return 0, fmt.Errorf("copy the source of %s: %w", j.Request.Head, err), nil
	}
	if err := r.options.Record(j.Request.Run, "check.started", j.event()); err != nil {
		return 0, fmt.Errorf("the host could not record the check's start, so it did not run: %w", err), nil
	}
	captured, err := openLog(filepath.Join(j.dir, logFile))
	if err != nil {
		return 0, err, nil
	}
	exit, outcome, pending := r.container(j, captured)
	result.LogTruncated = captured.truncated
	return exit, errors.Join(outcome, captured.close(filepath.Join(j.dir, tailFile))), pending
}

func (r *Runner) finish(j *job, result *Result, exit int, outcome error) error {
	summary, err := r.readSummary(j)
	outcome = errors.Join(outcome, err)
	if err := r.cleanWorkspace(j); err != nil {
		return err
	}
	result.Summary, result.ExitCode, result.Finished = summary, exit, time.Now().UTC()
	var timedOut checkTimeout
	switch {
	case errors.As(outcome, &timedOut):
		result.State, result.Reason = StateTimeout, outcome.Error()
	case outcome != nil:
		result.State, result.Reason = StateError, outcome.Error()
	case exit != 0:
		result.State = StateFailed
	default:
		result.State = StatePassed
	}
	j.Result = result
	if err := j.save(); err != nil {
		return err
	}
	return r.finalize(j)
}

func (r *Runner) abandon(j *job, reason string) error {
	if err := r.cleanWorkspace(j); err != nil {
		return err
	}
	j.Result = j.result(StateAbandoned, reason)
	j.Result.Finished = time.Now().UTC()
	if err := j.save(); err != nil {
		return err
	}
	return r.finalize(j)
}

func (r *Runner) finalize(j *job) error {
	result := j.Result
	name := "check.finished"
	if result.State == StateAbandoned {
		name = "check.abandoned"
	}
	data := j.event()
	data.State, data.ExitCode, data.Reason = result.State, result.ExitCode, result.Reason
	if err := r.options.Replay(j.Request.Run, name, j.execution, data); err != nil {
		return fmt.Errorf("record %s for check %s: %w", name, j.execution, err)
	}
	return errors.Join(writeJSON(filepath.Join(j.dir, resultFile), result), securefile.SyncDirectory(j.dir))
}

func (r *Runner) cleanWorkspace(j *job) error {
	return r.discard(filepath.Join(j.dir, srcDir), filepath.Join(j.dir, rawDir))
}

func (r *Runner) recover() error {
	ctx, cancel := context.WithTimeout(r.ctx, podmanBudget)
	defer cancel()
	if err := r.removeLeftovers(ctx); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(r.options.Dir, executionsDir))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || !executionShape.MatchString(entry.Name()) {
			return fmt.Errorf("unexpected entry in the check executions directory: %s", entry.Name())
		}
		if err := r.recoverExecution(&job{execution: entry.Name(), dir: r.executionDir(entry.Name())}); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) recoverExecution(j *job) error {
	var published Result
	switch err := readJSON(filepath.Join(j.dir, resultFile), &published); {
	case err == nil:
		return r.index(j, published)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	switch err := readJSON(filepath.Join(j.dir, attemptFile), &j.attempt); {
	case errors.Is(err, os.ErrNotExist):
		return errors.Join(r.cleanWorkspace(j), os.RemoveAll(j.dir))
	case err != nil:
		return err
	}
	if err := j.Request.validate(); err != nil {
		return err
	}
	if j.Result == nil {
		if err := r.abandon(j, "the broker stopped before the check finished"); err != nil {
			return err
		}
	} else if err := r.finalize(j); err != nil {
		return err
	}
	if !j.Result.Final() {
		r.faults[j.Result.Key] = *j.Result
	}
	return r.index(j, *j.Result)
}

func (r *Runner) index(j *job, result Result) error {
	if result.Execution != j.execution || !executionShape.MatchString(result.Execution) {
		return fmt.Errorf("result does not match check execution %s", j.execution)
	}
	if _, err := os.Lstat(filepath.Join(j.dir, supersededFile)); err == nil || !result.Final() {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if indexed, ok := r.final[result.Key]; ok && indexed.Finished.After(result.Finished) {
		return nil
	}
	r.final[result.Key] = result
	return nil
}
