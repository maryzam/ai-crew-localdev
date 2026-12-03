package broker_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
)

type checkSources struct {
	t        *testing.T
	base     string
	remote   string
	checkout string
	gateway  *gateway.Gateway
}

func startCheckSources(t *testing.T) *checkSources {
	t.Helper()
	base := t.TempDir()
	s := &checkSources{t: t, base: base, remote: filepath.Join(base, "remote", "example", "demo.git"), checkout: filepath.Join(base, "checkout")}
	if err := os.MkdirAll(filepath.Dir(s.remote), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, base, "init", "--quiet", "--bare", "--initial-branch=main", s.remote)
	git(t, base, "init", "--quiet", "--initial-branch=main", s.checkout)
	git(t, s.checkout, "remote", "add", "origin", s.remote)
	var err error
	if s.gateway, err = gateway.New(gateway.Options{Dir: filepath.Join(base, "gateway"), Remote: &url.URL{Scheme: "file", Path: filepath.Join(base, "remote")}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *checkSources) commit(content string) string {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.checkout, "work.txt"), []byte(content+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
	git(s.t, s.checkout, "add", "work.txt")
	git(s.t, s.checkout, "commit", "--quiet", "--message", content)
	return git(s.t, s.checkout, "rev-parse", "HEAD")
}

func (s *checkSources) pushThroughHost(branch, prefix string) gateway.Decision {
	s.t.Helper()
	bundle := filepath.Join(s.t.TempDir(), "push.bundle")
	git(s.t, s.checkout, "bundle", "create", "--quiet", bundle, "HEAD", "--not", "--remotes=origin")
	data, err := os.ReadFile(bundle)
	if err != nil {
		s.t.Fatal(err)
	}
	decision, err := s.gateway.Push(context.Background(), gateway.Push{Repository: "example/demo", Prefix: prefix, Branch: branch, Bundle: bytes.NewReader(data), Authorize: func(gateway.Decision) (string, error) { return "", nil }})
	if err != nil {
		s.t.Fatalf("push %s through the host: %v", branch, err)
	}
	git(s.t, s.checkout, "fetch", "--quiet", "origin")
	return decision
}

func (s *checkSources) eligible(prefix, head string) error {
	return s.gateway.Eligible(context.Background(), "example/demo", prefix, head)
}

func TestACommitPushedThroughTheHostIsEligibleAndCopiedWithoutTheNetwork(t *testing.T) {
	s := startCheckSources(t)
	main := s.commit("base")
	git(t, s.checkout, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	git(t, s.checkout, "fetch", "--quiet", "origin")
	git(t, s.checkout, "switch", "--quiet", "--create", "other")
	otherRun := s.commit("another run's work")
	s.pushThroughHost("ai/run-b/work", "ai/run-b/")
	git(t, s.checkout, "switch", "--quiet", "--create", "work", main)
	first := s.commit("first")
	head := s.commit("second")
	if decision := s.pushThroughHost("ai/run-a/work", "ai/run-a/"); decision.New != head || decision.Unmirrored {
		t.Fatalf("the push was not published and mirrored: %+v", decision)
	}
	unpushed := s.commit("never pushed")

	if err := os.Rename(filepath.Join(s.base, "remote"), filepath.Join(s.base, "unreachable")); err != nil {
		t.Fatal(err)
	}
	for _, accepted := range []string{head, first} {
		if err := s.eligible("ai/run-a/", accepted); err != nil {
			t.Fatalf("%s, pushed through the host, was not eligible with GitHub unreachable: %v", accepted, err)
		}
	}
	dest := filepath.Join(t.TempDir(), "tree")
	if err := s.gateway.CopySource(context.Background(), "example/demo", head, dest); err != nil {
		t.Fatalf("copy the eligible head with GitHub unreachable: %v", err)
	}
	content, _ := os.ReadFile(filepath.Join(dest, "work.txt"))
	if git(t, dest, "rev-parse", "HEAD") != head || string(content) != "second\n" || git(t, dest, "status", "--porcelain") != "" {
		t.Fatalf("the source tree is not head's clean tree: work.txt %q", content)
	}
	if history := git(t, dest, "rev-list", "--all"); history != head {
		t.Fatalf("the source holds more than the head commit: %q", history)
	}
	for _, foreign := range []string{first, main, otherRun, unpushed} {
		if gitSucceeds(dest, "cat-file", "-e", foreign) {
			t.Fatalf("the source tree holds commit %s beside the head", foreign)
		}
	}
	siblings, err := os.ReadDir(filepath.Dir(dest))
	if err != nil || len(siblings) != 1 {
		t.Fatalf("the copy left staging files beside the source: %v, %v", siblings, err)
	}

	for name, refused := range map[string][2]string{
		"an unpushed commit":     {"ai/run-a/", unpushed},
		"another run's commit":   {"ai/run-a/", otherRun},
		"a head under no prefix": {"", head},
		"an abbreviated head":    {"ai/run-a/", head[:12]},
	} {
		var refusal gateway.Refusal
		if err := s.eligible(refused[0], refused[1]); !errors.As(err, &refusal) {
			t.Fatalf("%s was not refused: %v", name, err)
		}
	}
	occupied := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(occupied, 0o700); err != nil || os.WriteFile(filepath.Join(occupied, "kept"), nil, 0o600) != nil {
		t.Fatal(err)
	}
	if err := s.gateway.CopySource(context.Background(), "example/demo", head, occupied); err == nil {
		t.Fatal("a copy onto an occupied destination succeeded")
	}
	if entries, _ := os.ReadDir(occupied); len(entries) != 1 {
		t.Fatalf("a failed copy changed the destination: %d entries", len(entries))
	}
}

func TestACommitPushedOutsideTheHostIsEligibleOnlyAfterTheMirrorRefreshes(t *testing.T) {
	s := startCheckSources(t)
	s.commit("base")
	git(t, s.checkout, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	direct := s.commit("pushed straight to GitHub")
	git(t, s.checkout, "push", "--quiet", "origin", "HEAD:refs/heads/ai/run-a/direct")
	if err := s.eligible("ai/run-a/", direct); err == nil || !strings.Contains(err.Error(), "push it through the host") {
		t.Fatalf("a commit the host never saw was eligible: %v", err)
	}
	if _, err := s.gateway.Heads(context.Background(), "example/demo", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.eligible("ai/run-a/", direct); err != nil {
		t.Fatalf("a commit under the prefix stayed ineligible after the mirror refreshed: %v", err)
	}
	git(t, s.remote, "update-ref", "-d", "refs/heads/ai/run-a/direct")
	if _, err := s.gateway.Heads(context.Background(), "example/demo", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.eligible("ai/run-a/", direct); err == nil {
		t.Fatal("a commit whose branch was deleted stayed eligible after the mirror refreshed")
	}
}

func gitSucceeds(dir string, args ...string) bool {
	return exec.Command("git", append([]string{"-C", dir}, args...)...).Run() == nil
}
