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
	"path/filepath"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
)

const (
	requestBudget = 30 * time.Second
)

var ErrRunEnded = errors.New("run has ended")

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

func (c *Client) Create(ctx context.Context, spec RunSpec) (Registration, error) {
	var registration Registration
	err := c.call(ctx, http.MethodPost, "/runs", spec, &registration)
	return registration, err
}

func (c *Client) Attach(ctx context.Context, spec RunSpec) (Registration, error) {
	var registration Registration
	err := c.call(ctx, http.MethodPost, "/runs/"+spec.Run+"/attach", spec, &registration)
	return registration, err
}

func (c *Client) BindContainer(ctx context.Context, run, container string) error {
	return c.call(ctx, http.MethodPost, "/runs/"+run+"/container", map[string]string{"container": container}, nil)
}

func (c *Client) RerunCheck(ctx context.Context, rerun CheckRerun) (string, error) {
	var moved struct {
		Superseded string `json:"superseded"`
	}
	err := c.call(ctx, http.MethodPost, "/checks/rerun", rerun, &moved)
	return moved.Superseded, err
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
	if response.StatusCode == http.StatusGone {
		return fmt.Errorf("%w: %s", ErrRunEnded, bytes.TrimSpace(payload))
	}
	if response.StatusCode != http.StatusOK {
		return errors.New("broker refused: " + string(bytes.TrimSpace(payload)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(payload, out)
}
