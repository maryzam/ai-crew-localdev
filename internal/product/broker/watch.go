package broker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/podman"
)

const watchDetailLimit = 512

type containerWatch struct {
	stop  func()
	ended <-chan watchEnd
}

type watchEnd struct {
	died   bool
	detail string
}

func (d *Daemon) watchContainer(bound containerBinding) (*containerWatch, error) {
	if err := d.requireEventLog(); err != nil {
		return nil, err
	}
	started, err := strconv.ParseInt(bound.Started, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("container %s has no usable start time: %w", bound.Container, err)
	}
	since := fmt.Sprintf("%d.%09d", started/int64(time.Second), started%int64(time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	events := podman.Container(ctx, "events", "--since", since, "--filter", "container="+bound.ID, "--filter", "event=died", "--filter", "event=remove", "--format", "{{.Status}}")
	events.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	var stderr bytes.Buffer
	events.Stderr = &stderr
	out, err := events.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	launched := make(chan error, 1)
	ended := make(chan watchEnd, 1)
	go func() {
		runtime.LockOSThread()
		if err := events.Start(); err != nil {
			launched <- err
			return
		}
		launched <- nil
		line, _ := bufio.NewReader(out).ReadString('\n')
		status := strings.TrimSpace(line)
		cancel()
		waited := events.Wait()
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > watchDetailLimit {
			detail = detail[len(detail)-watchDetailLimit:]
		}
		ended <- watchEnd{died: status == "died" || status == "remove", detail: strings.TrimSpace(fmt.Sprint(waited) + " " + detail)}
	}()
	if err := <-launched; err != nil {
		cancel()
		return nil, fmt.Errorf("watch container %s: %w", bound.Container, err)
	}
	return &containerWatch{stop: cancel, ended: ended}, nil
}

func (d *Daemon) requireEventLog() error {
	if d.eventLog.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), inspectBudget)
	defer cancel()
	out, err := podman.Container(ctx, "info", "--format", "{{.Host.EventLogger}}").Output()
	if logger := strings.TrimSpace(string(out)); err != nil || (logger != "journald" && logger != "file") {
		return fmt.Errorf("podman must record container events (events_logger journald or file, found %q): %v", logger, err)
	}
	d.eventLog.Store(true)
	return nil
}

func inspectContainer(container string) (containerBinding, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), inspectBudget)
	defer cancel()
	var stderr bytes.Buffer
	inspect := podman.Container(ctx, "container", "inspect", "--format", "{{.Id}} {{.State.Running}} {{.State.StartedAt.UnixNano}}", "--", container)
	inspect.Stderr = &stderr
	out, err := inspect.Output()
	if err != nil && strings.Contains(stderr.String(), "no such container") {
		return containerBinding{}, false, nil
	}
	fields := strings.Fields(string(out))
	if err != nil || len(fields) != 3 {
		return containerBinding{}, false, fmt.Errorf("inspect container %s: %v %s", container, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return containerBinding{Container: container, ID: fields[0], Started: fields[2]}, fields[1] == "true", nil
}
