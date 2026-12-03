package shim

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

const (
	RealGH        = "/usr/bin/gh"
	requestBudget = 60 * time.Second
	replyLimit    = 64 << 20
	readOnlyHint  = "if that was a write, it cannot succeed here: the GitHub token in this container is read-only. The host performs only git push to this run's branch prefix, gh pr create, gh pr edit, and gh pr comment"
)

type Shim struct {
	Socket string
	GH     string
	GitDir string
	In     io.Reader
	Out    io.Writer
	Err    io.Writer
}

func Default() Shim {
	return Shim{Socket: telemetry.ContainerRunSocket, GH: RealGH, In: os.Stdin, Out: os.Stdout, Err: os.Stderr}
}

func (s Shim) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return s.fail(errors.New("shim needs a command"))
	}
	switch args[0] {
	case "git-credential":
		return s.gitCredential(ctx, args[1:])
	case "gh":
		return s.gh(ctx, args[1:])
	case "git-remote":
		return s.gitRemote(ctx, args[1:])
	case "aws-credentials":
		return s.awsCredentials(ctx)
	case "hook":
		return s.hook(ctx, args[1:])
	}
	return s.fail(fmt.Errorf("unknown shim command %q", args[0]))
}

func (s Shim) fail(err error) int {
	_, _ = fmt.Fprintf(s.Err, "ai: %v\n", err)
	return 1
}

func (s Shim) gitCredential(ctx context.Context, args []string) int {
	if len(args) != 1 || args[0] != "get" {
		return 0
	}
	asked := map[string]string{}
	lines := bufio.NewScanner(io.LimitReader(s.In, replyLimit))
	for lines.Scan() {
		if key, value, ok := strings.Cut(lines.Text(), "="); ok {
			asked[key] = value
		}
	}
	if asked["protocol"] != "https" || asked["host"] != "github.com" {
		return 0
	}
	token, err := s.githubToken(ctx)
	if err != nil {
		return s.fail(err)
	}
	_, _ = fmt.Fprintf(s.Out, "username=x-access-token\npassword=%s\n", token)
	return 0
}

func (s Shim) gh(ctx context.Context, args []string) int {
	if action, hosted := hostPullAction(args); hosted {
		return s.hostPull(ctx, action, args[2:])
	}
	token, err := s.githubToken(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(s.Err, "ai: gh did not run: %v\n", err)
		return 1
	}
	command := exec.CommandContext(ctx, s.GH, args...)
	command.Stdin, command.Stdout, command.Stderr = s.In, s.Out, s.Err
	command.Env = append(os.Environ(), "GH_TOKEN="+token, "GH_PROMPT_DISABLED=1")
	err = command.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		_, _ = fmt.Fprintf(s.Err, "ai: gh exited with status %d; %s\n", exit.ExitCode(), readOnlyHint)
		return exit.ExitCode()
	}
	_, _ = fmt.Fprintf(s.Err, "ai: gh did not run: %v\n", err)
	return 1
}

func (s Shim) githubToken(ctx context.Context) (string, error) {
	var reply struct {
		Token string `json:"token"`
	}
	if err := s.call(ctx, http.MethodPost, "/github/token", nil, requestBudget, &reply); err != nil {
		return "", err
	}
	if reply.Token == "" {
		return "", errors.New("the broker returned no GitHub token")
	}
	return reply.Token, nil
}

func (s Shim) call(ctx context.Context, method, path string, payload io.Reader, budget time.Duration, out any) error {
	return s.exchange(ctx, method, path, "", payload, budget, out)
}

func (s Shim) exchange(ctx context.Context, method, path, contentType string, payload io.Reader, budget time.Duration, out any) error {
	status, answer, err := s.do(ctx, method, path, contentType, payload, budget)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errors.New(strings.TrimSpace(string(answer)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer, out)
}

func (s Shim) do(ctx context.Context, method, path, contentType string, payload io.Reader, budget time.Duration) (int, []byte, error) {
	client := &http.Client{Timeout: budget, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.Socket)
	}}}
	request, err := http.NewRequestWithContext(ctx, method, "http://run"+path, payload)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("the host broker is unreachable: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, replyLimit+1))
	if err == nil && len(answer) > replyLimit {
		err = fmt.Errorf("the host broker's reply is larger than %d MiB", replyLimit>>20)
	}
	return response.StatusCode, answer, err
}
