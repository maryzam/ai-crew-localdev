//go:build acceptance

package acceptance

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"github.com/maryzam/ai-crew-localdev/internal/product/up"
)

type liveCase struct {
	agent       string
	command     []string
	answer      string
	placeholder string
	probe       func(placeholder string) (*http.Request, error)
}

var liveCases = []liveCase{
	{
		agent:       "claude",
		command:     []string{"claude", "-p", "Reply with exactly ACCEPTANCE_OK and nothing else.", "--output-format", "text"},
		answer:      "ACCEPTANCE_OK",
		placeholder: "CLAUDE_CODE_OAUTH_TOKEN",
		probe: func(placeholder string) (*http.Request, error) {
			request, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
			if err == nil {
				request.Header.Set("Authorization", "Bearer "+placeholder)
				request.Header.Set("Anthropic-Version", "2023-06-01")
				request.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
				request.Header.Set("Content-Type", "application/json")
			}
			return request, err
		},
	},
	{
		agent:       "codex",
		command:     []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "--color", "never", "Reply with exactly ACCEPTANCE_OK and nothing else."},
		answer:      "ACCEPTANCE_OK",
		placeholder: "AI_CREW_CODEX_PLACEHOLDER",
		probe: func(placeholder string) (*http.Request, error) {
			request, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
			if err == nil {
				request.Header.Set("Authorization", "Bearer "+placeholder)
				request.Header.Set("Content-Type", "application/json")
			}
			return request, err
		},
	},
}

func TestLiveModelPathThroughThinUp(t *testing.T) {
	ai := buildAI(t)
	realConfig, err := paths.Config()
	if err != nil {
		t.Fatal(err)
	}
	candidateStarted := time.Now().UTC()
	startBrokerWithRealConfig(t, ai)
	for _, live := range liveCases {
		t.Run(live.agent, func(t *testing.T) {
			agent, _ := agents.Default().Find(live.agent)
			if _, err := login.Current(agents.Default(), live.agent); err != nil {
				t.Skipf("not run: no %s host login (%v); run 'ai login %s'", live.agent, err, live.agent)
			}
			candidate := agent.Name + "@" + agent.Version
			if err := setSupported(realConfig, candidate, false); err != nil {
				t.Fatalf("remove prior acceptance for %s: %v", candidate, err)
			}
			config := t.TempDir()
			if err := os.MkdirAll(filepath.Join(config, "ai-crew"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(config, "ai-crew", up.SupportedFile), []byte(candidate+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			checkout := t.TempDir()
			run := func(args ...string) (string, error) {
				cmd := exec.Command(ai, args...)
				cmd.Dir = checkout
				cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config)
				var out, errOut bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &errOut
				err := cmd.Run()
				if err != nil {
					t.Logf("ai %s stderr:\n%s", strings.Join(args, " "), errOut.String())
				}
				return out.String(), err
			}
			if out, err := exec.Command("git", "init", "-q", checkout).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			if _, err := run("init"); err != nil {
				t.Fatal(err)
			}
			task := "acceptance-" + live.agent
			t.Cleanup(func() { removeContainers(checkout) })
			out, err := run(append([]string{"up", "--task", task, "--"}, live.command...)...)
			if err != nil || !strings.Contains(out, live.answer) {
				t.Fatalf("%s did not answer through the model proxy: %v %q", live.agent, err, out)
			}
			placeholder, err := run("up", "--task", task, "--", "printenv", live.placeholder)
			placeholder = strings.TrimSpace(placeholder)
			if err != nil || placeholder == "" {
				t.Fatalf("read the container placeholder: %v", err)
			}
			request, err := live.probe(placeholder)
			if err != nil {
				t.Fatal(err)
			}
			response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
			if err != nil {
				t.Fatalf("provider unreachable for the copied placeholder probe: %v", err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
				t.Fatalf("a placeholder copied out of the container got status %d from the provider", response.StatusCode)
			}
			captured, refreshed := false, agent.Refresh == nil
			t.Run("captured_traffic_matches_telemetry", func(t *testing.T) {
				requireCaptureLinkedToTelemetry(t)
				captured = !t.Failed()
			})
			if agent.Refresh != nil {
				t.Run("host-side_refresh_keeps_the_agent_working", func(t *testing.T) {
					requireRefreshedLogin(t, live.agent, candidateStarted)
					refreshed = !t.Failed()
				})
			}
			if captured && refreshed {
				if err := setSupported(realConfig, candidate, true); err != nil {
					t.Fatalf("record %s as supported: %v", candidate, err)
				}
			}
		})
	}
}

func startBrokerWithRealConfig(t *testing.T, ai string) {
	t.Helper()
	runtimeDir, err := paths.Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := net.Dial("unix", filepath.Join(runtimeDir, broker.ControlSocketName)); err == nil {
		_ = conn.Close()
		t.Fatal("a broker is already running; stop it so acceptance certifies the candidate build's broker and model proxy")
	}
	daemon := exec.Command(ai, "broker")
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Signal(syscall.SIGTERM); _ = daemon.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", filepath.Join(runtimeDir, broker.ControlSocketName)); err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("broker did not start")
}

func setSupported(config, candidate string, supported bool) error {
	path := filepath.Join(config, up.SupportedFile)
	existing, err := securefile.ReadOwnerOnly(path, 16<<10)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var accepted []string
	for _, entry := range strings.Fields(string(existing)) {
		if entry != candidate {
			accepted = append(accepted, entry)
		}
	}
	if supported {
		accepted = append(accepted, candidate)
	}
	if err := securefile.EnsureOwnerOnlyDir(config); err != nil {
		return err
	}
	data := strings.Join(accepted, "\n")
	if data != "" {
		data += "\n"
	}
	return securefile.WriteOwnerOnly(path, []byte(data))
}

func buildAI(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ai")
	command := exec.Command("go", "build", "-o", path, "../../cmd/ai")
	command.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build ai: %v\n%s", err, out)
	}
	return path
}

func removeContainers(checkout string) {
	resolved, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		resolved = checkout
	}
	digest := sha256.Sum256([]byte(resolved))
	_ = exec.Command("podman", "rm", "--force", "--time", "0", "ai-crew-"+hex.EncodeToString(digest[:6])).Run()
	_ = os.RemoveAll(checkout)
}
