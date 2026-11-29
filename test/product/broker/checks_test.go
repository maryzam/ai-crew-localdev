package broker_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
