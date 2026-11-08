package broker

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const startBudget = 5 * time.Second

func (c *Client) Ensure(ctx context.Context) error {
	if c.alive() {
		return nil
	}
	if err := c.start(); err != nil {
		return err
	}
	deadline := time.Now().Add(startBudget)
	for time.Now().Before(deadline) {
		if c.alive() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("broker did not start within %s; see its log under the ai-crew data directory", startBudget)
}

func (c *Client) alive() bool {
	conn, err := net.DialTimeout("unix", c.socket, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (c *Client) start() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := paths.Data()
	if err != nil {
		return err
	}
	for _, dir := range []string{data, filepath.Join(data, "broker")} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return err
		}
	}
	log, err := os.OpenFile(filepath.Join(data, "broker", "broker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open broker log: %w", err)
	}
	defer func() { _ = log.Close() }()
	command := exec.Command(executable, "broker")
	command.Stdout, command.Stderr, command.Dir = log, log, data
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return fmt.Errorf("start broker: %w", err)
	}
	return command.Process.Release()
}
