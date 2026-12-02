package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	labelNamespace  = "ai-crew.check"
	labelRun        = "ai-crew.check-run"
	labelExecution  = "ai-crew.check-execution"
	hooksDir        = ".hooks"
	trashDir        = ".trash"
	podmanBudget    = time.Minute
	reapBudget      = 10 * time.Second
	containerPrefix = "ai-crew-check-"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

func podmanCommand(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "podman", append([]string{"--remote=false", "--default-mounts-file=/dev/null"}, args...)...)
	command.Env = slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		switch name {
		case "CONTAINERS_CONF", "CONTAINERS_CONF_OVERRIDE", "PODMAN_USERNS", "CONTAINER_HOST", "CONTAINER_CONNECTION":
			return true
		}
		return strings.HasSuffix(strings.ToLower(name), "_proxy")
	})
	command.Env = append(command.Env, "CONTAINERS_CONF=/dev/null")
	command.WaitDelay = reapBudget
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if args[0] == "unshare" {
		command.SysProcAttr.Setpgid = true
		command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	}
	return command
}

func podmanOutput(ctx context.Context, args ...string) (string, error) {
	out, err := podmanCommand(ctx, args...).Output()
	var failure *exec.ExitError
	if errors.As(err, &failure) {
		err = fmt.Errorf("podman %s: %w: %s", args[0], err, strings.TrimSpace(string(failure.Stderr)))
	}
	return strings.TrimSpace(string(out)), err
}

func (r *Runner) container(j *job, caches []CacheUse, log io.Writer, writers map[string]string) (int, error, error) {
	source, output := filepath.Join(j.work, sourceTree), filepath.Join(j.work, rawOutDir)
	if err := errors.Join(os.Mkdir(filepath.Join(j.work, rawDir), 0o700), os.Mkdir(output, 0o700)); err != nil {
		return 0, err, nil
	}
	name := containerPrefix + j.execution
	ctx, cancel := context.WithTimeout(r.ctx, podmanBudget)
	defer cancel()
	_, outcome := podmanOutput(ctx, "unshare", "chown", "-hR", "1:1", "--", source, output)
	if outcome == nil {
		_, outcome = podmanOutput(ctx, r.createArgs(j, caches, name, source, output)...)
	}
	exit := 0
	if outcome == nil {
		exit, outcome = r.start(j, name, caches, log, writers)
	}
	cleanup, cancelCleanup := context.WithTimeout(context.Background(), podmanBudget)
	defer cancelCleanup()
	return exit, outcome, removeContainer(cleanup, name)
}

func (r *Runner) createArgs(j *job, caches []CacheUse, name, source, output string) []string {
	definition, network := j.Request.Definition, "none"
	if definition.Network {
		network = "pasta:--no-map-gw"
	}
	entrypoint, _ := json.Marshal(definition.Command)
	memory := strconv.Itoa(definition.MemoryMiB) + "m"
	args := []string{"create", "--pull=never", "--log-driver=none", "--name", name,
		"--label", labelNamespace + "=" + r.options.Namespace, "--label", labelRun + "=" + j.Request.Run, "--label", labelExecution + "=" + j.execution,
		"--label", "ai-crew.check-key=" + j.Request.Key(), "--label", "ai-crew.check-name=" + j.Request.Check, "--label", "ai-crew.check-head=" + j.Request.Head,
		"--network", network, "--http-proxy=false", "--user", "0:0", "--userns=nomap", "--pid=private", "--ipc=private", "--uts=private",
		"--cap-drop", "all", "--security-opt", "no-new-privileges", "--hooks-dir", filepath.Join(r.options.Store.Dir, hooksDir), "--image-volume=ignore", "--no-healthcheck",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", strconv.Itoa(definition.Pids), "--cpus", strconv.Itoa(definition.CPUs), "--timeout", strconv.Itoa(definition.TimeoutSeconds + 1),
		"--env", "AI_CREW_CHECK=" + j.Request.Check, "--env", "AI_CREW_CHECK_HEAD=" + j.Request.Head, "--env", "AI_CREW_CHECK_BASE=" + j.Request.Base, "--env", "AI_CREW_CHECK_OUT=/out",
		"--volume", source + ":/src:Z", "--volume", output + ":/out:Z"}
	for _, use := range caches {
		args = append(args, "--volume", use.Volume+":"+use.Path)
	}
	return append(args, "--workdir", "/src", "--entrypoint", string(entrypoint), strings.TrimPrefix(definition.Image, "sha256:"))
}

func (r *Runner) start(j *job, name string, caches []CacheUse, log io.Writer, writers map[string]string) (int, error) {
	if err := r.cacheWriters(j, caches, writers, "unknown:"+j.execution); err != nil {
		return 0, err
	}
	timeout := time.Duration(j.Request.Definition.TimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	command := podmanCommand(ctx, "start", "--attach", "--sig-proxy=false", name)
	command.Stdout, command.Stderr = log, log
	err := command.Run()
	var failure *exec.ExitError
	if killed := errors.As(err, &failure) && failure.ExitCode() < 0; killed && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 0, checkTimeout{budget: timeout}
	}
	exit := 0
	if err != nil {
		if !errors.As(err, &failure) || failure.ExitCode() < 0 {
			return 0, fmt.Errorf("podman could not run the check: %w", err)
		}
		inspect, cancelInspect := context.WithTimeout(context.Background(), podmanBudget)
		defer cancelInspect()
		state, inspectErr := podmanOutput(inspect, "inspect", "--type=container", "--format", "{{.State.Status}} {{.State.ExitCode}} {{.State.Error}}", name)
		code, exited := strings.CutPrefix(state, "exited ")
		var parseErr error
		if exit, parseErr = strconv.Atoi(code); !exited || parseErr != nil || inspectErr != nil {
			return 0, errors.Join(fmt.Errorf("podman could not run the check: %w", err), inspectErr)
		}
	}
	return exit, r.cacheWriters(j, caches, writers, j.execution)
}

func (r *Runner) cacheWriters(j *job, caches []CacheUse, writers map[string]string, value string) error {
	if len(caches) == 0 {
		return nil
	}
	for _, cache := range caches {
		writers[cache.Volume] = value
	}
	return r.options.Store.recordWriters(strings.ToLower(j.Request.Repository), writers)
}

func removeContainer(ctx context.Context, name string) error {
	if _, err := podmanOutput(ctx, "rm", "--force", "--time", "0", "--ignore", name); err != nil {
		return fmt.Errorf("remove check container %s: %w", name, err)
	}
	return nil
}

func (r *Runner) leftovers(ctx context.Context) (string, error) {
	return podmanOutput(ctx, "ps", "--all", "--filter", "label="+labelNamespace+"="+r.options.Namespace, "--format", "{{.ID}} {{index .Labels \""+labelExecution+"\"}} {{index .Labels \""+labelRun+"\"}} {{index .Labels \"ai-crew.check-key\"}} {{index .Labels \"ai-crew.check-name\"}} {{index .Labels \"ai-crew.check-head\"}}")
}
