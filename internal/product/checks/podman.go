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
	if err := os.Mkdir(output, 0o700); err != nil {
		return 0, err, nil
	}
	name := containerPrefix + j.execution
	j.Container = name
	if err := j.save(); err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, podmanBudget)
	defer cancel()
	if _, err := podmanOutput(ctx, "unshare", "chown", "-hR", "1:1", "--", source, output); err != nil {
		return 0, err, nil
	}
	id, outcome := podmanOutput(ctx, r.createArgs(j, caches, name, source, output)...)
	if outcome == nil && !containerID.MatchString(id) {
		outcome = errors.New("podman create returned an invalid container ID")
	}
	var pending error
	if outcome == nil {
		j.Container = id
		pending = j.save()
		if pending == nil {
			outcome = r.verifyContainer(ctx, j, caches, source, output)
		}
	}
	exit := 0
	if outcome == nil && pending == nil {
		exit, outcome = r.start(j, caches, log, writers)
	}
	cleanup, cancelCleanup := context.WithTimeout(context.Background(), podmanBudget)
	defer cancelCleanup()
	pending = errors.Join(pending, removeContainer(cleanup, j.Container))
	j.Container = ""
	return exit, outcome, pending
}

func (r *Runner) createArgs(j *job, caches []CacheUse, name, source, output string) []string {
	definition := j.Request.Definition
	entrypoint, _ := json.Marshal(definition.Command)
	memory := strconv.Itoa(definition.MemoryMiB) + "m"
	args := []string{"create", "--pull=never", "--log-driver=none", "--name", name,
		"--label", labelNamespace + "=" + r.options.Namespace, "--label", labelRun + "=" + j.Request.Run, "--label", labelExecution + "=" + j.execution,
		"--label", "ai-crew.check-key=" + j.Request.Key(), "--label", "ai-crew.check-name=" + j.Request.Check, "--label", "ai-crew.check-head=" + j.Request.Head,
		"--network", checkNetwork(definition), "--http-proxy=false", "--user", "0:0", "--userns=nomap", "--pid=private", "--ipc=private", "--uts=private",
		"--cap-drop", "all", "--security-opt", "no-new-privileges", "--hooks-dir", filepath.Join(r.options.Store.Dir, hooksDir), "--image-volume=ignore", "--no-healthcheck",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", strconv.Itoa(definition.Pids), "--cpus", strconv.Itoa(definition.CPUs), "--timeout", strconv.Itoa(definition.TimeoutSeconds + 1),
		"--env", "AI_CREW_CHECK=" + j.Request.Check, "--env", "AI_CREW_CHECK_HEAD=" + j.Request.Head, "--env", "AI_CREW_CHECK_BASE=" + j.Request.Base, "--env", "AI_CREW_CHECK_OUT=/out",
		"--volume", source + ":/src:Z", "--volume", output + ":/out:Z"}
	for _, use := range caches {
		args = append(args, "--volume", use.Volume+":"+use.Path+":U")
	}
	return append(args, "--workdir", "/src", "--entrypoint", string(entrypoint), strings.TrimPrefix(definition.Image, "sha256:"))
}

func checkNetwork(definition Definition) string {
	if definition.Network {
		return "pasta:--no-map-gw"
	}
	return "none"
}

func (r *Runner) verifyContainer(ctx context.Context, j *job, caches []CacheUse, source, output string) error {
	raw, err := podmanOutput(ctx, "inspect", "--type=container", "--format", "{{json .}}", j.Container)
	if err != nil {
		return err
	}
	var spec struct {
		HostConfig struct {
			Privileged  bool
			Devices     []json.RawMessage
			PidMode     string
			IpcMode     string
			UTSMode     string
			NetworkMode string
		}
		Mounts []struct {
			Type, Source, Destination, Name string
		}
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return fmt.Errorf("read check container isolation: %w", err)
	}
	host := spec.HostConfig
	network, _, _ := strings.Cut(checkNetwork(j.Request.Definition), ":")
	observed, _, _ := strings.Cut(host.NetworkMode, ":")
	if host.Privileged || len(host.Devices) != 0 || host.PidMode != "private" || host.IpcMode != "private" || host.UTSMode != "private" || observed != network {
		return errors.New("the check container has unexpected namespace or device settings")
	}
	binds, volumes := map[string]string{"/src": source, "/out": output}, map[string]string{}
	for _, cache := range caches {
		volumes[cache.Path] = cache.Volume
	}
	for _, mount := range spec.Mounts {
		switch {
		case mount.Type == "bind" && binds[mount.Destination] == mount.Source && mount.Source != "":
			delete(binds, mount.Destination)
		case mount.Type == "volume" && volumes[mount.Destination] == mount.Name && mount.Name != "":
			delete(volumes, mount.Destination)
		default:
			return fmt.Errorf("the check container has an unexpected mount at %s", mount.Destination)
		}
	}
	if len(binds)+len(volumes) != 0 {
		return errors.New("the check container is missing expected mounts")
	}
	return nil
}

func (r *Runner) start(j *job, caches []CacheUse, log io.Writer, writers map[string]string) (int, error) {
	if err := r.cacheWriters(j, caches, writers, "unknown:"+j.execution); err != nil {
		return 0, err
	}
	timeout := time.Duration(j.Request.Definition.TimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	command := podmanCommand(ctx, "start", "--attach", "--sig-proxy=false", j.Container)
	command.Stdout, command.Stderr = log, log
	err := command.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 0, fmt.Errorf(timeoutReason+"%s budget and was stopped", timeout)
	}
	var failure *exec.ExitError
	exit := 0
	if err != nil {
		if !errors.As(err, &failure) || failure.ExitCode() < 0 {
			return 0, fmt.Errorf("podman could not run the check: %w", err)
		}
		state, inspectErr := podmanOutput(ctx, "inspect", "--type=container", "--format", "{{.State.Status}} {{.State.ExitCode}} {{.State.Error}}", j.Container)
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
	if _, err := podmanOutput(ctx, "container", "exists", name); err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) && failure.ExitCode() == 1 {
			return nil
		}
		return fmt.Errorf("verify removal of check container %s: %w", name, err)
	}
	return fmt.Errorf("check container %s still exists after removal", name)
}

func (r *Runner) leftovers(ctx context.Context) (string, error) {
	return podmanOutput(ctx, "ps", "--all", "--filter", "label="+labelNamespace+"="+r.options.Namespace, "--format", "{{.ID}} {{index .Labels \""+labelExecution+"\"}} {{index .Labels \""+labelRun+"\"}} {{index .Labels \"ai-crew.check-key\"}} {{index .Labels \"ai-crew.check-name\"}} {{index .Labels \"ai-crew.check-head\"}}")
}

func (r *Runner) removeTrees(paths ...string) error {
	var present []string
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			present = append(present, path)
		}
	}
	if len(present) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	_, err := podmanOutput(ctx, append([]string{"unshare", "rm", "-rf", "--"}, present...)...)
	return err
}
