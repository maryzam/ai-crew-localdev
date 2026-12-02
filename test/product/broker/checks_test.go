package broker_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
)

var verify = checks.Definition{Image: "sha256:" + strings.Repeat("a", 64), Command: []string{"scripts/check"}, MemoryMiB: 512, Pids: 64, CPUs: 1, TimeoutSeconds: 60}

func checkRun(t *testing.T, h *host, run, prefix string) *http.Client {
	t.Helper()
	runSpec := spec(run)
	runSpec.Branch = prefix
	runSpec.Checks = checks.Set{"verify": verify}
	registration, err := h.client.Create(context.Background(), runSpec)
	if err != nil {
		t.Fatal(err)
	}
	return runClient(registration)
}

func askCheck(t *testing.T, client *http.Client, method, path string) (int, string, map[string]any) {
	t.Helper()
	request, _ := http.NewRequest(method, "http://run"+path, nil)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	var reply map[string]any
	if len(body) > broker.CheckReplyLimit || json.Unmarshal(body, &reply) != nil {
		t.Fatalf("%s %s replied with %d bytes that are not bounded JSON: %.200s", method, path, len(body), body)
	}
	return response.StatusCode, string(body), reply
}

func TestAnyRunReadsStoredResultsButOnlyHeadsUnderItsPrefixStartChecks(t *testing.T) {
	base := t.TempDir()
	remote := filepath.Join(base, "remote", "example", "demo.git")
	checkout := filepath.Join(base, "checkout")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	git(t, base, "init", "--quiet", "--initial-branch=main", checkout)
	git(t, checkout, "commit", "--quiet", "--allow-empty", "--message", "work")
	git(t, checkout, "push", "--quiet", remote, "HEAD:refs/heads/ai/run-a/work")
	head := git(t, checkout, "rev-parse", "HEAD")
	git(t, checkout, "commit", "--quiet", "--allow-empty", "--message", "more work")
	git(t, checkout, "push", "--quiet", remote, "HEAD:refs/heads/ai/run-a/more")
	unrequested := git(t, checkout, "rev-parse", "HEAD")
	t.Setenv("AI_CREW_GITHUB_REMOTE", "file://"+filepath.Join(base, "remote"))
	h, _ := githubHost(t)
	owner, other := checkRun(t, h, "run-a", "ai/run-a/"), checkRun(t, h, "run-b", "ai/run-b/")
	target := "/checks/verify?head=" + head

	status, body, requested := askCheck(t, owner, http.MethodPost, target)
	if status != http.StatusOK {
		t.Fatalf("the owning run could not request the check: %d %s", status, body)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, body, reply := askCheck(t, owner, http.MethodGet, target)
		if status == http.StatusOK && reply["state"] != "queued" && reply["state"] != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the check never reached a stored result: %d %s", status, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	git(t, remote, "update-ref", "-d", "refs/heads/ai/run-a/work")
	for _, reader := range []*http.Client{owner, other} {
		for _, ask := range [][2]string{{http.MethodPost, target}, {http.MethodGet, target}, {http.MethodGet, "/checks/verify/excerpt?file=log&head=" + head}} {
			if status, body, reply := askCheck(t, reader, ask[0], ask[1]); status != http.StatusOK || reply["execution"] != requested["execution"] {
				t.Fatalf("%s %s did not return the stored result of execution %v: %d %s", ask[0], ask[1], requested["execution"], status, body)
			}
		}
	}
	if status, body, _ := askCheck(t, other, http.MethodPost, "/checks/verify?head="+unrequested); status != http.StatusConflict || !strings.Contains(body, "check refused") {
		t.Fatalf("a run started a check of a head outside its prefix: %d %s", status, body)
	}

	long := strings.Repeat("x", 20000)
	escaped := url.QueryEscape(strings.Repeat("<\x01", 2000))
	for _, path := range []string{"/checks/" + long + "?head=" + head, "/checks/verify?head=" + long, "/checks/verify/excerpt?head=" + head + "&file=" + url.QueryEscape(long), "/checks/" + escaped + "?head=" + escaped + "&base=" + escaped, "/checks/verify/excerpt?head=" + head + "&file=" + escaped} {
		if status, _, _ := askCheck(t, owner, http.MethodGet, path); status == http.StatusOK {
			t.Fatalf("an oversized invalid request succeeded: %.80s", path)
		}
	}
}

func TestCheckRequestsShareMirrorRefreshesAndSkipThemWhenTheyStartNoWork(t *testing.T) {
	base := t.TempDir()
	remote := filepath.Join(base, "remote", "example", "demo.git")
	checkout := filepath.Join(base, "checkout")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	git(t, base, "init", "--quiet", "--initial-branch=main", checkout)
	var heads []string
	for step := range 10 {
		git(t, checkout, "commit", "--quiet", "--allow-empty", "--message", "step "+strconv.Itoa(step))
		heads = append(heads, git(t, checkout, "rev-parse", "HEAD"))
	}
	git(t, checkout, "push", "--quiet", remote, "HEAD:refs/heads/ai/run-a/work")
	t.Setenv("AI_CREW_GITHUB_REMOTE", "file://"+filepath.Join(base, "remote"))
	h, _ := githubHost(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fetches := filepath.Join(base, "fetches")
	wrapper := "#!/bin/sh\ncase \"$*\" in *--prune*) echo fetch >>\"" + fetches + "\"; sleep 1 ;; esac\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(h.podman, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	counted := func() int {
		data, _ := os.ReadFile(fetches)
		return strings.Count(string(data), "fetch")
	}
	hold := filepath.Join(filepath.Dir(h.podman), "hold-checks")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owner := checkRun(t, h, "run-a", "ai/run-a/")
	target := func(head string) string { return "/checks/verify?head=" + head }

	status, body, first := askCheck(t, owner, http.MethodPost, target(heads[0]))
	execution, _ := first["execution"].(string)
	if status != http.StatusOK || len(execution) != 16 {
		t.Fatalf("the first request did not return its execution: %d %s", status, body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, _, reply := askCheck(t, owner, http.MethodGet, target(heads[0])); reply["state"] != "running"; _, _, reply = askCheck(t, owner, http.MethodGet, target(heads[0])) {
		if time.Now().After(deadline) {
			t.Fatalf("the first check never started: %v", reply)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var waiting sync.WaitGroup
	for _, head := range heads[1:9] {
		waiting.Go(func() {
			if status, body, reply := askCheck(t, owner, http.MethodPost, target(head)); status != http.StatusOK || reply["state"] != "queued" {
				t.Errorf("a concurrent request was not queued: %d %s", status, body)
			}
		})
	}
	waiting.Wait()
	if counted() > 3 {
		t.Fatalf("nine requests made %d mirror fetches; waiting requests did not share one", counted())
	}
	before := counted()
	if status, body, reply := askCheck(t, owner, http.MethodPost, target(heads[0])); status != http.StatusOK || reply["state"] != "running" || reply["execution"] != execution {
		t.Fatalf("a repeated request did not join the running check: %d %s", status, body)
	}
	for head, refusal := range map[string]string{heads[0]: "still running", heads[9]: "no stored result"} {
		if _, err := h.client.RerunCheck(context.Background(), broker.CheckRerun{Repository: "example/demo", Check: "verify", Definition: verify, Head: head}); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("an owner rerun of %s was not refused with %q: %v", head, refusal, err)
		}
	}
	if status, body, _ := askCheck(t, owner, http.MethodPost, target(heads[9])); status != http.StatusConflict || !strings.Contains(body, "already wait") {
		t.Fatalf("a request for a full queue was not refused: %d %s", status, body)
	}
	if counted() != before {
		t.Fatalf("a repeated request or a full-queue refusal refreshed the mirror %d times", counted()-before)
	}

	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for _, _, reply := askCheck(t, owner, http.MethodGet, target(heads[8])); reply["state"] != "passed"; _, _, reply = askCheck(t, owner, http.MethodGet, target(heads[8])) {
		if time.Now().After(deadline) {
			t.Fatalf("the queued checks never finished: %v", reply)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status, body, reply := askCheck(t, owner, http.MethodPost, target(heads[0])); status != http.StatusOK || reply["state"] != "passed" || reply["execution"] != execution || counted() != before {
		t.Fatalf("reusing a stored result fetched the mirror or did not cite the same execution: %d %s, fetches %d", status, body, counted()-before)
	}
}

func TestABrokerWhoseCheckRecoveryFailsStillServesRunsAndRefusesOnlyChecks(t *testing.T) {
	h := startHost(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), "ps-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart(syscall.SIGTERM, false)
	client := checkRun(t, h, "run-a", "ai/run-a/")
	if status, body := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{"messages":[]}`); status != http.StatusOK {
		t.Fatalf("a failed check recovery stopped the model route: %d %s", status, body)
	}
	if status, body, _ := askCheck(t, client, http.MethodPost, "/checks/verify?head="+strings.Repeat("a", 40)); status != http.StatusConflict || !strings.Contains(body, "need recovery") {
		t.Fatalf("a check request was not refused while recovery failed: %d %s", status, body)
	}
}
