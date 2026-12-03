package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	DefaultMemoryMiB  = 2048
	DefaultCPUSeconds = 120
	importFileMiB     = 1024
	importBudget      = 3 * time.Minute
	networkBudget     = 15 * time.Minute
	localBudget       = time.Minute
	reapBudget        = 5 * time.Second
	gitOutputLimit    = 64 << 10
	unlimited         = "unlimited"
	underLimits       = `ulimit -v "$0" && ulimit -t "$1" && ulimit -f "$2" && shift 2 && exec git "$@"`
)

type limits struct {
	memoryMiB  int
	cpuSeconds int
	fileMiB    int
	wall       time.Duration
}

func (l limits) arguments() []string {
	bounded := func(value, scale int) string {
		if value <= 0 {
			return unlimited
		}
		return strconv.Itoa(value * scale)
	}
	return []string{bounded(l.memoryMiB, 1<<10), bounded(l.cpuSeconds, 1), bounded(l.fileMiB, 2<<10)}
}

type git struct {
	limits      limits
	transport   string
	token       string
	tempDir     string
	outputLimit int
}

func (g git) run(ctx context.Context, dir string, args ...string) (string, error) {
	full := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "credential.helper=",
		"-c", "credential.interactive=never",
		"-c", "http.followRedirects=false",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=60",
		"-c", "protocol.allow=never",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "pack.threads=1",
		"-c", "core.packedGitWindowSize=32m",
		"-c", "core.packedGitLimit=256m",
		"-c", "core.deltaBaseCacheLimit=64m",
	}
	if g.transport != "" {
		full = append(full, "-c", "protocol."+g.transport+".allow=always")
	}
	full = append(append(full, "-C", dir), args...)
	bounded, cancel := context.WithTimeout(ctx, g.limits.wall)
	defer cancel()
	command := exec.CommandContext(bounded, "/bin/sh", append(append([]string{"-c", underLimits}, g.limits.arguments()...), full...)...)
	command.Env = g.environment()
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = reapBudget
	output := limitedBuffer{limit: max(g.outputLimit, gitOutputLimit)}
	command.Stdout, command.Stderr = &output, &output
	err := command.Start()
	if err == nil {
		leader := command.Process.Pid
		for unix.Waitid(unix.P_PID, leader, nil, unix.WEXITED|unix.WNOWAIT, nil) == unix.EINTR {
		}
		_ = syscall.Kill(-leader, syscall.SIGKILL)
		err = command.Wait()
	}
	text := strings.TrimSpace(output.String())
	if bounded.Err() != nil {
		return text, fmt.Errorf("git %s exceeded its time budget of %s", args[0], g.limits.wall)
	}
	if err != nil {
		return text, fmt.Errorf("git %s: %w: %s", args[0], err, text)
	}
	if output.cut {
		return "", fmt.Errorf("git %s printed more than %d bytes", args[0], output.limit)
	}
	return text, nil
}

func (g git) succeeds(ctx context.Context, dir string, args ...string) (bool, error) {
	_, err := g.run(ctx, dir, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

func (g git) environment() []string {
	values := []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=/bin/false",
		"SSH_ASKPASS=/bin/false",
		"GIT_SSH_COMMAND=false",
		"LANG=C",
		"LC_ALL=C",
	}
	for _, name := range []string{"PATH", "SSL_CERT_FILE"} {
		if value := os.Getenv(name); value != "" {
			values = append(values, name+"="+value)
		}
	}
	if temp := g.tempDir; temp != "" {
		values = append(values, "TMPDIR="+temp)
	} else if temp := os.Getenv("TMPDIR"); temp != "" {
		values = append(values, "TMPDIR="+temp)
	}
	if g.token != "" && g.transport == "https" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + g.token))
		values = append(values, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	return values
}

type limitedBuffer struct {
	buffer bytes.Buffer
	limit  int
	cut    bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	room := max(b.limit-b.buffer.Len(), 0)
	b.cut = b.cut || len(data) > room
	_, _ = b.buffer.Write(data[:min(room, len(data))])
	return len(data), nil
}

func (b *limitedBuffer) String() string { return b.buffer.String() }
