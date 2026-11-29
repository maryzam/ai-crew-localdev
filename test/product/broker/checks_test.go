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
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
)

func checkRun(t *testing.T, h *host, run, prefix string) *http.Client {
	t.Helper()
	runSpec := spec(run)
	runSpec.Branch = prefix
	runSpec.Checks = checks.Set{"verify": {Image: "sha256:" + strings.Repeat("a", 64), Command: []string{"scripts/check"}, MemoryMiB: 512, Pids: 64, CPUs: 1, TimeoutSeconds: 60}}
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

func TestCheckResultsAreReusedOnlyForHeadsUnderTheAskingRunsPrefix(t *testing.T) {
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
	t.Setenv("AI_CREW_GITHUB_REMOTE", "file://"+filepath.Join(base, "remote"))
	h, _ := githubHost(t)
	owner, other := checkRun(t, h, "run-a", "ai/run-a/"), checkRun(t, h, "run-b", "ai/run-b/")
	target := "/checks/verify?head=" + head

	if status, body, _ := askCheck(t, owner, http.MethodPost, target); status != http.StatusOK {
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
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		for _, path := range []string{target, "/checks/verify/excerpt?file=log&head=" + head} {
			if method == http.MethodPost && strings.Contains(path, "excerpt") {
				continue
			}
			if status, body, _ := askCheck(t, other, method, path); status != http.StatusConflict || !strings.Contains(body, "check refused") {
				t.Fatalf("another run read the result for a head outside its prefix with %s %s: %d %s", method, path, status, body)
			}
		}
	}

	git(t, remote, "update-ref", "-d", "refs/heads/ai/run-a/work")
	if status, body, _ := askCheck(t, owner, http.MethodPost, target); status != http.StatusConflict {
		t.Fatalf("a request reused the result after the head's branch was deleted: %d %s", status, body)
	}
	if status, body, _ := askCheck(t, owner, http.MethodGet, target); status != http.StatusConflict {
		t.Fatalf("status still presents the result after the mirror saw the branch deleted: %d %s", status, body)
	}

	long := strings.Repeat("x", 20000)
	for _, path := range []string{"/checks/" + long + "?head=" + head, "/checks/verify?head=" + long, "/checks/verify/excerpt?head=" + head + "&file=" + url.QueryEscape(long)} {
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
	if status, body, reply := askCheck(t, owner, http.MethodPost, target(heads[0])); status != http.StatusOK || reply["state"] != "passed" || reply["execution"] != execution || counted() != before+1 {
		t.Fatalf("reusing a stored result did not refresh the mirror once and cite the same execution: %d %s, fetches %d", status, body, counted()-before)
	}
}
