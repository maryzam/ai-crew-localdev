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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/podman"
	"golang.org/x/sys/unix"
)

const (
	labelNamespace  = "ai-crew.check"
	hooksDir        = ".hooks"
	podmanBudget    = time.Minute
	reapBudget      = 10 * time.Second
	containerPrefix = "ai-crew-check-"
	memory          = "4096m"
	cpus            = "2"
	pids            = "4096"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

func podmanCommand(ctx context.Context, args ...string) *exec.Cmd {
	command := podman.Container(ctx, args...)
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

func (r *Runner) container(j *job, log io.Writer) (int, error, error) {
	source, output := filepath.Join(j.dir, sourceTree), filepath.Join(j.dir, rawOutDir)
	if err := errors.Join(os.Mkdir(filepath.Join(j.dir, rawDir), 0o700), os.Mkdir(output, 0o700)); err != nil {
		return 0, err, nil
	}
	name := containerPrefix + j.execution
	ctx, cancel := context.WithTimeout(r.ctx, podmanBudget)
	defer cancel()
	_, outcome := podmanOutput(ctx, "unshare", "chown", "-hR", "1:1", "--", source, output)
	if outcome == nil {
		_, outcome = podmanOutput(ctx, r.createArgs(j, name, source, output)...)
	}
	exit := 0
	if outcome == nil {
		exit, outcome = r.start(j, name, log)
	}
	cleanup, cancelCleanup := context.WithTimeout(context.Background(), podmanBudget)
	defer cancelCleanup()
	return exit, outcome, removeContainer(cleanup, name)
}

func (r *Runner) createArgs(j *job, name, source, output string) []string {
	definition, network := j.Request.Definition, "none"
	if definition.Network {
		network = "pasta:--no-map-gw"
	}
	entrypoint, _ := json.Marshal(definition.Command)
	return podman.Isolated("create", "--pull=never", "--log-driver=none", "--name", name,
		"--label", labelNamespace+"="+r.options.Namespace,
		"--network", network, "--user", "0:0", "--userns=nomap", "--pid=private", "--ipc=private", "--uts=private",
		"--cap-drop", "all", "--security-opt", "no-new-privileges", "--hooks-dir", filepath.Join(r.options.Dir, hooksDir), "--image-volume=ignore", "--no-healthcheck",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", pids, "--cpus", cpus, "--timeout", strconv.Itoa(definition.TimeoutSeconds+1),
		"--read-only", "--read-only-tmpfs=false", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
		"--env", "AI_CREW_CHECK="+j.Request.Check, "--env", "AI_CREW_CHECK_HEAD="+j.Request.Head, "--env", "AI_CREW_CHECK_SUMMARY=/out/"+summaryFile,
		"--volume", source+":/src:Z", "--volume", output+":/out:Z",
		"--workdir", "/src", "--entrypoint", string(entrypoint), strings.TrimPrefix(definition.Image, "sha256:"))
}

func (r *Runner) start(j *job, name string, log io.Writer) (int, error) {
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
	return exit, nil
}

func (r *Runner) readSummary(j *job) (string, error) {
	output := filepath.Join(j.dir, rawOutDir)
	if _, err := os.Lstat(output); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	if _, err := podmanOutput(ctx, "unshare", "chown", "-hR", "0:0", "--", output); err != nil {
		return "", err
	}
	fd, err := unix.Open(filepath.Join(output, summaryFile), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil
	}
	file := os.NewFile(uintptr(fd), summaryFile)
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(file, SummaryLimit))
	return strings.ToValidUTF8(string(data), "�"), err
}

func removeContainer(ctx context.Context, name string) error {
	if _, err := podmanOutput(ctx, "rm", "--force", "--time", "0", "--ignore", name); err != nil {
		return fmt.Errorf("remove check container %s: %w", name, err)
	}
	return nil
}

func (r *Runner) removeLeftovers(ctx context.Context) error {
	listed, err := podmanOutput(ctx, "ps", "--all", "--filter", "label="+labelNamespace+"="+r.options.Namespace, "--format", "{{.ID}}")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(listed) {
		if !containerID.MatchString(id) {
			return fmt.Errorf("podman returned an invalid check container ID: %q", id)
		}
		if err := removeContainer(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
