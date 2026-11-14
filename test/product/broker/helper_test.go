package broker_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

func (p *publishing) helper(remote, conversation string) (int, string) {
	p.t.Helper()
	var out, errOut bytes.Buffer
	socket := filepath.Join(p.host.runtime, "ai-crew", "runs", "run-a", broker.RunSocketName)
	code := shim.Shim{Socket: socket, GitDir: filepath.Join(p.checkout, ".git"), In: strings.NewReader(conversation), Out: &out, Err: &errOut}.Run(context.Background(), []string{"git-remote", "origin", remote})
	return code, out.String() + errOut.String()
}

func TestPushHelperPublishesInARepositoryWithThousandsOfBranches(t *testing.T) {
	p := startPublishing(t)
	base := git(t, p.checkout, "rev-parse", "main")
	var branches strings.Builder
	for serial := range 3000 {
		fmt.Fprintf(&branches, "create refs/heads/ai/check/earlier-%04d %s\ncreate refs/heads/archive/branch-%04d %s\n", serial, base, serial, base)
	}
	seed := exec.Command("git", "-C", p.remote, "update-ref", "--stdin")
	seed.Stdin = strings.NewReader(branches.String())
	if out, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("seed branches: %v\n%s", err, out)
	}
	git(t, p.checkout, "switch", "--quiet", "--create", "local-work", "main")
	commit := p.commit("work among many branches")
	if _, said := p.helper("aicrew://github.com/example/demo.git", "capabilities\nlist for-push\npush refs/heads/local-work:refs/heads/ai/check/work\n\n"); !strings.Contains(said, "ok refs/heads/ai/check/work") || strings.Count(said, "refs/heads/ai/check/earlier-") != 3000 || p.published("ai/check/work") != commit {
		t.Fatalf("a push failed in a repository with thousands of branches: remote has %q, helper said %d bytes ending %q", p.published("ai/check/work"), len(said), said[max(0, len(said)-300):])
	}
}

func TestPushHelperPublishesEachConcurrentPushAsItsOwnCommit(t *testing.T) {
	p := startPublishing(t)
	const ownRemote = "aicrew://github.com/example/demo.git"
	commits := map[string]string{}
	for _, name := range []string{"left", "middle", "right"} {
		git(t, p.checkout, "switch", "--quiet", "--create", "local-"+name, "main")
		commits[name] = p.commit("work on " + name)
	}
	var pushing sync.WaitGroup
	answers := map[string]string{}
	var mu sync.Mutex
	for name := range commits {
		pushing.Add(1)
		go func() {
			defer pushing.Done()
			_, said := p.helper(ownRemote, "capabilities\nlist for-push\npush refs/heads/local-"+name+":refs/heads/ai/check/"+name+"\n\n")
			mu.Lock()
			answers[name] = said
			mu.Unlock()
		}()
	}
	pushing.Wait()
	for name, commit := range commits {
		if !strings.Contains(answers[name], "ok refs/heads/ai/check/"+name) || p.published("ai/check/"+name) != commit {
			t.Fatalf("branch %s was not published as its own commit %s: remote has %q, helper said %q", name, commit, p.published("ai/check/"+name), answers[name])
		}
	}
	authorized := strings.Count(p.audit(), "github.push_authorized")

	if _, said := p.helper(ownRemote, "capabilities\noption dry-run true\nlist for-push\npush refs/heads/local-left:refs/heads/ai/check/rehearsal\n\n"); !strings.Contains(said, "ok refs/heads/ai/check/rehearsal") || p.published("ai/check/rehearsal") != "" {
		t.Fatalf("a dry run published something or was not accepted: %q", said)
	}
	if _, said := p.helper(ownRemote, "capabilities\nlist for-push\npush +refs/heads/local-left:refs/heads/ai/check/left\n\n"); !strings.Contains(said, "ok refs/heads/ai/check/left") {
		t.Fatalf("a forced push of the published commit was not accepted as nothing to do: %q", said)
	}
	for refspec, want := range map[string]string{
		":refs/heads/ai/check/left":                "not supported",
		"refs/heads/local-left:refs/heads/main":    "ai/check/",
		"refs/heads/local-left:refs/tags/v1":       "ai/check/",
		"refs/heads/main:refs/heads/ai/check/copy": "commit first",
	} {
		if _, said := p.helper(ownRemote, "capabilities\nlist for-push\npush "+refspec+"\n\n"); !strings.Contains(said, "error ") || !strings.Contains(said, want) {
			t.Fatalf("push %q was not refused with a hint containing %q: %q", refspec, want, said)
		}
	}
	if code, said := p.helper("aicrew://github.com/example/other.git", "capabilities\nlist for-push\n"); code == 0 || !strings.Contains(said, "example/demo") {
		t.Fatalf("a push to another repository was not refused by naming the run's repository: %d %q", code, said)
	}
	if after := strings.Count(p.audit(), "github.push_authorized"); after != authorized || p.published("ai/check/left") != commits["left"] {
		t.Fatalf("a rehearsed or refused push reached the host as a real push: %d authorizations, was %d", after, authorized)
	}
	if leftover := git(t, p.checkout, "for-each-ref", "refs/ai-crew"); leftover != "" {
		t.Fatalf("the helper left temporary refs behind: %s", leftover)
	}
}
