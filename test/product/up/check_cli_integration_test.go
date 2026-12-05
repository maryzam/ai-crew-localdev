//go:build integration

package up_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
)

func TestAnAgentChecksACommitItPushedThroughTheHost(t *testing.T) {
	image := baseImage(t)
	scratch := checkScratch(t)
	o := newOperator(t)
	o.env = append(o.env, "AI_CREW_CHECK_SCRATCH="+scratch)
	base := filepath.Dir(o.data)
	remote := filepath.Join(base, "remote", "example", "demo.git")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	hostGit(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	files := map[string]string{
		"README":               "demo\n",
		"check":                "set -e\ntest -f README\nprintf 'README present' >\"$AI_CREW_CHECK_SUMMARY\"\nprintf 'artifact' >\"$AI_CREW_CHECK_OUT/proof.txt\"\n",
		".ai-crew/checks.json": `{"checks":{"verify":{"image":"localhost/ai-crew-task-base","command":["sh","check"],"timeout_seconds":120}}}`,
		".git/info/exclude":    ".ai-crew/\n",
	}
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(o.checkout, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(o.checkout, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hostGit(t, o.checkout, "add", "README", "check")
	hostGit(t, o.checkout, "commit", "--quiet", "--message", "base")
	hostGit(t, o.checkout, "push", "--quiet", remote, "HEAD:refs/heads/main")
	hostGit(t, o.checkout, "remote", "add", "origin", "git@github.com:example/demo.git")
	hostGit(t, o.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	hostGit(t, o.checkout, "commit", "--quiet", "--allow-empty", "--message", "work")
	head := hostGit(t, o.checkout, "rev-parse", "HEAD")
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	if out, err := o.run("init", "--checks"); err != nil {
		t.Fatalf("ai init --checks: %v\n%s", err, out)
	}
	claude, _ := agents.Default().Find("claude")
	o.support("claude@" + claude.Version + "\n")

	poll := "git push --quiet origin HEAD || exit 9; for attempt in $(seq 120); do ai check run verify; code=$?; [ $code = 75 ] || exit $code; sleep 1; done"
	out, err := o.run("up", "--task", "check", "--", "sh", "-c", poll)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var first, last map[string]any
	if err != nil || json.Unmarshal([]byte(lines[0]), &first) != nil || json.Unmarshal([]byte(lines[len(lines)-1]), &last) != nil {
		t.Fatalf("ai check run did not pass: %v\n%s", err, out)
	}
	if first["state"] != "running" || last["state"] != "passed" || last["head"] != head || last["summary"] != "README present" || last["execution"] != first["execution"] {
		t.Fatalf("the agent did not poll one execution of its pushed head to a pass with its summary:\n%s", out)
	}
	request := checks.Request{
		Repository: "example/demo", Check: "verify", Head: head,
		Definition: checks.Definition{
			Image: image, Command: []string{"sh", "check"}, TimeoutSeconds: 120,
			MemoryMiB: checks.DefaultMemoryMiB, CPUs: checks.DefaultCPUs, Pids: checks.DefaultPids,
		},
	}
	store := checks.Store{Dir: filepath.Join(o.evidence, "checks")}
	result, ok, err := store.Result(request.Repository, request.Key())
	if err != nil || !ok || result.Execution != last["execution"] || result.State != checks.StatePassed || result.Disk == nil ||
		result.SourceBytes <= 0 || result.OutputBytes != int64(len("README present")+len("artifact")) {
		t.Fatalf("the output did not link to the durable check result: %+v, found %t, error %v", result, ok, err)
	}
	artifact, err := os.ReadFile(filepath.Join(store.Dir, request.Repository, request.Key(), "out", "proof.txt"))
	if err != nil || string(artifact) != "artifact" {
		t.Fatalf("the check's named output was not retained: %q, %v", artifact, err)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("the completed check retained scratch files: %v, %v", entries, err)
	}
}
