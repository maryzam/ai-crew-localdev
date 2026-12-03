package broker_test

import (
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
	remote   string
	checkout string
	gateway  *gateway.Gateway
}

func startCheckSources(t *testing.T) *checkSources {
	t.Helper()
	base := t.TempDir()
	s := &checkSources{t: t, remote: filepath.Join(base, "remote", "example", "demo.git"), checkout: filepath.Join(base, "checkout")}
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

func (s *checkSources) commit(branch, content string) string {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.checkout, "work.txt"), []byte(content+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
	git(s.t, s.checkout, "add", "work.txt")
	git(s.t, s.checkout, "commit", "--quiet", "--message", content)
	if branch != "" {
		git(s.t, s.checkout, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch)
	}
	return git(s.t, s.checkout, "rev-parse", "HEAD")
}

func (s *checkSources) materialize(head, base string) (string, error) {
	dest := filepath.Join(s.t.TempDir(), "src")
	return dest, s.gateway.Materialize(context.Background(), gateway.Source{Repository: "example/demo", Prefix: "ai/run-a/", Head: head, Base: base, Dest: dest})
}

func TestCheckSourceHoldsOnlyAPushedCommitUnderTheRunsPrefix(t *testing.T) {
	s := startCheckSources(t)
	main := s.commit("main", "base")
	first := s.commit("", "first")
	head := s.commit("ai/run-a/work", "second")
	unpushed := s.commit("", "never pushed")
	git(t, s.checkout, "switch", "--quiet", "--create", "other", main)
	otherRun := s.commit("ai/run-b/work", "another run's work")
	outside := s.commit("archive/old", "outside any run")
	git(t, s.checkout, "switch", "--quiet", "--create", "temporary", head)
	removed := s.commit("ai/run-a/temporary", "pushed, then deleted")

	dest, err := s.materialize(head, main)
	if err != nil {
		t.Fatalf("a pushed head under the run's prefix was refused: %v", err)
	}
	siblings, err := os.ReadDir(filepath.Dir(dest))
	if err != nil || len(siblings) != 1 || siblings[0].Name() != filepath.Base(dest) {
		t.Fatalf("check source left its fetch or staging files behind: %v, %v", siblings, err)
	}
	content, _ := os.ReadFile(filepath.Join(dest, "work.txt"))
	if git(t, dest, "rev-parse", "HEAD") != head || string(content) != "second\n" || git(t, dest, "status", "--porcelain") != "" {
		t.Fatalf("the source tree is not head's clean tree: HEAD %s, work.txt %q", git(t, dest, "rev-parse", "HEAD"), content)
	}
	if refs := git(t, dest, "for-each-ref", "--format=%(refname) %(objectname)"); refs != gateway.BaseRef+" "+main+"\n"+gateway.CheckRef+" "+head {
		t.Fatalf("the source tree names refs beyond head and base: %q", refs)
	}
	for _, foreign := range []string{otherRun, outside, removed, unpushed} {
		if strings.Contains(git(t, dest, "rev-list", "--all"), foreign) || gitSucceeds(dest, "cat-file", "-e", foreign) {
			t.Fatalf("the source tree holds commit %s, which is not in head's history", foreign)
		}
	}
	if _, err := s.materialize(first, ""); err != nil {
		t.Fatalf("an ancestor of a pushed head was refused: %v", err)
	}
	if _, err := s.materialize(removed, head); err != nil {
		t.Fatalf("a pushed head was refused before its branch was deleted: %v", err)
	}
	eligible := func(head, prefix string, refresh bool) error {
		return s.gateway.Eligible(context.Background(), gateway.Source{Repository: "example/demo", Prefix: prefix, Head: head}, refresh)
	}
	if err := eligible(removed, "ai/run-a/", false); err == nil {
		t.Fatal("materializing check source updated the shared gateway mirror")
	}
	if err := eligible(removed, "ai/run-a/", true); err != nil {
		t.Fatalf("a pushed head is not eligible from the mirror: %v", err)
	}
	if err := eligible(head, "ai/run-b/", false); err == nil {
		t.Fatal("another run's prefix made a head eligible")
	}
	git(t, s.remote, "update-ref", "-d", "refs/heads/ai/run-a/temporary")
	if eligible(removed, "ai/run-a/", true) == nil || eligible(removed, "ai/run-a/", false) == nil {
		t.Fatal("a head whose branch was deleted stayed eligible after the mirror was refreshed")
	}
	unfetched, err := gateway.New(gateway.Options{Dir: filepath.Join(t.TempDir(), "gateway"), Remote: &url.URL{Scheme: "file", Path: filepath.Dir(filepath.Dir(s.remote))}})
	if err != nil {
		t.Fatal(err)
	}
	if unfetched.Eligible(context.Background(), gateway.Source{Repository: "example/demo", Prefix: "ai/run-a/", Head: head}, false) == nil {
		t.Fatal("a head was eligible from a mirror the host never fetched")
	}

	occupied := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(occupied, 0o700); err != nil || os.WriteFile(filepath.Join(occupied, "kept"), nil, 0o600) != nil {
		t.Fatal(err)
	}
	if err := s.gateway.Materialize(context.Background(), gateway.Source{Repository: "example/demo", Prefix: "ai/run-a/", Head: head, Dest: occupied}); err == nil {
		t.Fatal("a copy onto an occupied destination succeeded")
	}
	entries, _ := os.ReadDir(occupied)
	siblings, _ = os.ReadDir(filepath.Dir(occupied))
	if len(entries) != 1 || len(siblings) != 1 {
		t.Fatalf("a copy that failed after it started left %d entries in the destination and %d beside it", len(entries), len(siblings))
	}

	for name, request := range map[string][2]string{
		"an unpushed commit":                {unpushed, ""},
		"another run's commit":              {otherRun, ""},
		"a commit outside every run":        {outside, ""},
		"a commit whose branch was deleted": {removed, ""},
		"a base that is not an ancestor":    {head, otherRun},
		"an abbreviated head":               {head[:12], ""},
		"an abbreviated base":               {head, main[:12]},
	} {
		dest, err := s.materialize(request[0], request[1])
		var refusal gateway.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s was not refused: %v", name, err)
		}
		if _, statErr := os.Stat(dest); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s left a source tree behind: %v", name, statErr)
		}
	}
}

func gitSucceeds(dir string, args ...string) bool {
	return exec.Command("git", append([]string{"-C", dir}, args...)...).Run() == nil
}
