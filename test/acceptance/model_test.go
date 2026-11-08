//go:build acceptance

package acceptance

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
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
	for _, live := range liveCases {
		t.Run(live.agent, func(t *testing.T) {
			if _, err := login.Current(agents.Default(), live.agent); err != nil {
				t.Skipf("not run: no %s host login (%v); run 'ai login %s'", live.agent, err, live.agent)
			}
			checkout := t.TempDir()
			run := func(args ...string) (string, error) {
				cmd := exec.Command(ai, args...)
				cmd.Dir = checkout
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
		})
	}
}

func TestLiveProofsNotBuiltYet(t *testing.T) {
	for _, proof := range []string{
		"a CLI version bump is adopted only after the model-proxy check passes",
		"host-side refresh keeps Codex working across token expiry",
		"GitHub reads work, direct writes fail, the gateway performs only recorded append-only writes",
		"the gateway credential lacks workflow permission",
		"AWS access uses the configured role, short lifetime, and run ID source identity",
		"bypassing a wrapper or helper cannot increase provider access",
		"captured provider traffic carries the headers that match telemetry",
	} {
		t.Run(strings.ReplaceAll(proof, " ", "_"), func(t *testing.T) {
			t.Skip("not run: " + proof + " is not built yet")
		})
	}
}

func buildAI(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ai")
	if out, err := exec.Command("go", "build", "-o", path, "../../cmd/ai").CombinedOutput(); err != nil {
		t.Fatalf("build ai: %v\n%s", err, out)
	}
	return path
}

func removeContainers(checkout string) {
	resolved, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		resolved = checkout
	}
	out, _ := exec.Command("podman", "ps", "--all", "--filter", "label=ai-crew.checkout="+resolved, "--format", "{{.Names}}").Output()
	for _, name := range strings.Fields(string(out)) {
		_ = exec.Command("podman", "rm", "--force", "--time", "0", name).Run()
	}
	_ = os.RemoveAll(checkout)
}
