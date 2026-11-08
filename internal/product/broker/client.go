package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
)

const (
	startBudget   = 5 * time.Second
	requestBudget = 30 * time.Second
	logLimit      = 0o600
)

type Client struct {
	socket string
	http   *http.Client
}

func Dial() (*Client, error) {
	runtimeDir, err := paths.Runtime()
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(runtimeDir, ControlSocketName)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &Client{socket: socket, http: &http.Client{Transport: transport, Timeout: requestBudget}}, nil
}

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
	if err := os.MkdirAll(filepath.Join(data, "broker"), 0o700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(data, "broker", "broker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, logLimit)
	if err != nil {
		return fmt.Errorf("open broker log: %w", err)
	}
	defer func() { _ = log.Close() }()
	command := exec.Command(executable, "broker")
	command.Stdout, command.Stderr = log, log
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return fmt.Errorf("start broker: %w", err)
	}
	return command.Process.Release()
}

func (c *Client) Register(ctx context.Context, spec RunSpec) (Registration, error) {
	var registration Registration
	err := c.call(ctx, http.MethodPost, "/runs", spec, &registration)
	return registration, err
}

func (c *Client) BindContainer(ctx context.Context, run, container string) error {
	return c.call(ctx, http.MethodPost, "/runs/"+run+"/container", map[string]string{"container": container}, nil)
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://broker"+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("broker unreachable: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(response.Body, specLimit))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return errors.New("broker refused: " + string(bytes.TrimSpace(payload)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(payload, out)
}
