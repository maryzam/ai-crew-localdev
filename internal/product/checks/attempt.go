package checks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const attemptFile = "attempt.json"

type attempt struct {
	Request   Request `json:"request"`
	Container string  `json:"container,omitempty"`
	Result    *Result `json:"result,omitempty"`
	Abandoned string  `json:"abandoned,omitempty"`
}

func (j *job) save() error {
	return writeJSON(filepath.Join(j.work, attemptFile), j.attempt)
}

func (j *job) event() event {
	return event{Execution: j.execution, Key: j.Request.Key(), Check: j.Request.Check, Head: j.Request.Head, Base: j.Request.Base}
}

func (r *Runner) run(j *job) error {
	request := j.Request
	result := &Result{Execution: j.execution, Key: request.Key(), Repository: request.Repository, Check: request.Check, DefinitionSHA256: request.Definition.Digest(), Definition: request.Definition,
		Head: request.Head, Base: request.Base, Run: request.Run, Started: time.Now().UTC()}
	if err := os.Mkdir(filepath.Join(j.work, srcDir), 0o700); err != nil {
		return r.finish(j, result, 0, err)
	}
	prepare, cancel := context.WithTimeout(r.ctx, prepareBudget)
	err := j.materialize(prepare, filepath.Join(j.work, sourceTree))
	if err == nil {
		result.SourceBytes, err = measureSource(prepare, j.work)
	}
	cancel()
	if r.ctx.Err() != nil {
		return r.abandon(j, "the broker stopped during source preparation", false)
	}
	if err != nil {
		return r.finish(j, result, 0, fmt.Errorf("prepare source: %w", err))
	}
	exit, outcome, pending := r.execute(j, result)
	if pending != nil {
		return pending
	}
	if r.ctx.Err() != nil {
		return r.abandon(j, "the broker stopped while the check was active", false)
	}
	return r.finish(j, result, exit, outcome)
}

func (r *Runner) execute(j *job, result *Result) (int, error, error) {
	writers, err := r.options.Store.lastWriters(strings.ToLower(j.Request.Repository))
	if err != nil {
		return 0, err, nil
	}
	for _, path := range j.Request.Definition.Caches {
		volume := r.cacheVolume(j.Request.Repository, path)
		writer := writers[volume]
		use := CacheUse{Path: path, Volume: volume, LastWriter: writer}
		if unknown, found := strings.CutPrefix(writer, "unknown:"); found {
			use.LastWriter, use.UnknownWriter = "", unknown
		}
		result.Caches = append(result.Caches, use)
	}
	if err := r.options.Record(j.Request.Run, "check.started", j.event()); err != nil {
		return 0, fmt.Errorf("the host could not record the check's start, so it did not run: %w", err), nil
	}
	captured, err := openLog(filepath.Join(j.work, LogFile))
	if err != nil {
		return 0, err, nil
	}
	exit, outcome, pending := r.container(j, result.Caches, captured, writers)
	result.LogBytes, result.LogTruncated = captured.written, captured.truncated
	return exit, errors.Join(outcome, captured.close(filepath.Join(j.work, tailFile))), pending
}

func (r *Runner) finish(j *job, result *Result, exit int, outcome error) error {
	var err error
	result.Outputs, result.OutputBytes, err = collectOutputs(j.work)
	outcome = errors.Join(outcome, err)
	if err := r.cleanWorkspace(j); err != nil {
		return err
	}
	result.ExitCode, result.Finished = exit, time.Now().UTC()
	switch {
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
	return r.finalize(j, false)
}

func (r *Runner) abandon(j *job, reason string, replay bool) error {
	if err := r.cleanWorkspace(j); err != nil {
		return err
	}
	j.Abandoned = reason
	if err := j.save(); err != nil {
		return err
	}
	return r.finalize(j, replay)
}

func (r *Runner) finalize(j *job, replay bool) error {
	name, data := "check.abandoned", j.event()
	data.Reason = j.Abandoned
	if result := j.Result; result != nil {
		name, data.State, data.ExitCode, data.Reason = "check.finished", result.State, result.ExitCode, result.Reason
		if err := writeJSON(filepath.Join(j.work, resultFile), result); err != nil {
			return err
		}
	}
	var err error
	if replay {
		err = r.options.Replay(j.Request.Run, name, j.execution, data)
	} else {
		err = r.options.Record(j.Request.Run, name, data)
	}
	if err != nil {
		return fmt.Errorf("record %s for check %s: %w", name, j.execution, err)
	}
	destination := filepath.Join(r.options.Store.Dir, unfinished, j.execution)
	if result := j.Result; result != nil {
		if err := r.options.Store.ensureRepository(result.Repository); err != nil {
			return err
		}
		destination = r.options.Store.resultDir(result.Repository, result.Key)
	}
	if err := moveAttempt(j.work, destination); err != nil || replay {
		return err
	}
	return r.prune()
}

func (r *Runner) cleanWorkspace(j *job) error {
	return r.removeTrees(filepath.Join(j.work, srcDir), filepath.Join(j.work, rawOutDir))
}

func (r *Runner) cacheVolume(repository, path string) string {
	key := sha256.Sum256([]byte(strings.ToLower(repository) + "\x00" + path))
	return r.options.Namespace + "-check-" + hex.EncodeToString(key[:16])
}

func (r *Runner) recover() error {
	ctx, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	entries, err := os.ReadDir(filepath.Join(r.options.Store.Dir, workDir))
	if err != nil {
		return err
	}
	if err := r.removeLeftovers(ctx, entries); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		execution := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(execution, ".") {
			return fmt.Errorf("unexpected entry in the check work directory: %s", execution)
		}
		j := &job{execution: execution, work: filepath.Join(r.options.Store.Dir, workDir, execution)}
		if err := j.load(); err != nil {
			return err
		}
		switch {
		case j.Request.Run == "":
			err = r.cleanWorkspace(j)
			if err == nil {
				err = moveAttempt(j.work, filepath.Join(r.options.Store.Dir, unfinished, execution))
			}
		case j.Result != nil || j.Abandoned != "":
			err = r.finalize(j, true)
		default:
			err = r.abandon(j, "the broker stopped before the check finished", true)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) removeLeftovers(ctx context.Context, entries []os.DirEntry) error {
	listed, err := r.leftovers(ctx)
	if err != nil {
		return err
	}
	work := make(map[string]bool, len(entries))
	for _, entry := range entries {
		work[entry.Name()] = true
	}
	for _, line := range strings.Split(listed, "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 6)
		if len(fields) < 3 || !containerID.MatchString(fields[0]) {
			return fmt.Errorf("podman returned invalid check container identity: %q", line)
		}
		id, execution, run := fields[0], fields[1], fields[2]
		if !work[execution] && run != "" {
			if execution == "" {
				execution = id
			}
			data := event{Execution: execution, Reason: "the broker restarted while the check ran"}
			if len(fields) == 6 {
				data.Key, data.Check, data.Head = fields[3], fields[4], fields[5]
			}
			if err := r.options.Replay(run, "check.abandoned", execution, data); err != nil {
				return err
			}
		}
		if err := removeContainer(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (j *job) load() error {
	err := readJSON(filepath.Join(j.work, attemptFile), &j.attempt)
	if errors.Is(err, os.ErrNotExist) {
		err = readJSON(filepath.Join(j.work, requestFile), &j.Request)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if err := j.Request.validate(); err != nil {
		return err
	}
	if j.Container != "" && j.Container != containerPrefix+j.execution && !containerID.MatchString(j.Container) {
		return fmt.Errorf("invalid container identity for check %s", j.execution)
	}
	if result := j.Result; result != nil && (result.Repository != j.Request.Repository || result.Key != j.Request.Key() || result.Execution != j.execution) {
		return fmt.Errorf("result does not match check attempt %s", j.execution)
	}
	return nil
}
