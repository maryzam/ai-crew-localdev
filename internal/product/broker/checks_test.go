package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

func TestNamedCheckRequiresOwnerApprovalForExactIdentity(t *testing.T) {
	root := t.TempDir()
	access := checkAccess{daemon: &Daemon{configDir: root}, spec: RunSpec{Repository: "example/project"}}
	check := checkApproval{Repository: "example/project", Name: "unit", SHA: strings.Repeat("a", 40)}
	raw, err := json.Marshal([]checkApproval{check})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "checks.json")
	if err := securefile.WriteOwnerOnly(path, raw); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, sha string
		ok        bool
	}{
		{"unit", check.SHA, true},
		{"unit", strings.Repeat("b", 40), false},
		{"refresh", check.SHA, false},
	} {
		_, err := access.approval(tt.name, tt.sha)
		if (err == nil) != tt.ok {
			t.Fatalf("approval for %s/%s returned %v", tt.name, tt.sha, err)
		}
	}
	access.spec.Repository = "someone/else"
	if _, err := access.approval(check.Name, check.SHA); err == nil {
		t.Fatal("approval accepted a different repository")
	}
	access.spec.Repository = "example/project"
	for _, invalid := range []string{
		`[{"repository":"example/project","name":"unit","sha":"` + check.SHA + `","artifacts":"/x"}]`,
		`[{"repository":"example/project","name":"../unit","sha":"` + check.SHA + `"}]`,
		`[{"repository":"","name":"unit","sha":"` + check.SHA + `"}]`,
	} {
		if err := securefile.WriteOwnerOnly(path, []byte(invalid)); err != nil {
			t.Fatal(err)
		}
		if _, err := access.approval(check.Name, check.SHA); err == nil {
			t.Fatalf("approval accepted invalid configuration %s", invalid)
		}
	}
	if err := securefile.WriteOwnerOnly(path, raw); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	access.spec.Repository = "example/project"
	if _, err := access.approval(check.Name, check.SHA); err == nil {
		t.Fatal("approval accepted a non-private file")
	}
}

func TestNamedCheckMountsMustExcludeHostArtifacts(t *testing.T) {
	root := t.TempDir()
	artifacts := filepath.Join(root, "artifacts")
	task := filepath.Join(root, "task")
	for _, dir := range []string{artifacts, task} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	linked := filepath.Join(task, "linked")
	if err := os.Symlink(artifacts, linked); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		path string
		ok   bool
	}{
		{task, true}, {root, false}, {artifacts, false}, {linked, false},
	} {
		raw, err := json.Marshal([]map[string]string{{"Source": tt.path}})
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyCheckMounts(raw, []string{artifacts}); (err == nil) != tt.ok {
			t.Fatalf("mount %s returned %v", tt.path, err)
		}
	}
}

func TestNamedCheckReadRequiresMatchingEvidenceAndCapsReply(t *testing.T) {
	root := t.TempDir()
	sha := strings.Repeat("a", 40)
	id := "run-7"
	a := checkApproval{Checkout: root, ProtectedPaths: []string{root + "/artifacts"}, Runner: filepath.Join(root, "runner"), SHA: sha, Name: "unit"}
	writeRunner := func(evidence map[string]any) {
		t.Helper()
		reply := map[string]any{"name": "unit", "head": sha, "clean": true, "run_id": id, "state": "passed", "summary": root + "/artifacts/log", "tests": map[string]string{"log": root + "/x"}}
		for key, value := range evidence {
			reply[key] = value
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf("#!/bin/sh\n[ \"$*\" = 'excerpt unit %s %s test' ] || exit 3\nprintf '%%s\\n' '%s'\n", sha, id, encoded)
		if err := os.WriteFile(a.Runner, []byte(source), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	for _, evidence := range []map[string]any{
		{"head": strings.Repeat("b", 40)},
		{"clean": false},
		{"clean": nil},
		{"name": "other"},
		{"run_id": "run-8"},
		{"state": "complete"},
	} {
		writeRunner(evidence)
		if _, err := a.read(ctx, id, "test"); err == nil {
			t.Fatalf("read accepted mismatched evidence %v", evidence)
		}
	}
	writeRunner(nil)
	if _, err := a.read(ctx, id, ""); err == nil {
		t.Fatal("status read accepted runner arguments meant for an excerpt")
	}
	reply, err := a.read(ctx, id, "test")
	if err != nil || reply.Summary != "[host path]/log" || string(reply.Tests) != `{"log":"[host path]/x"}` || reply.Diagnostic != "test" {
		t.Fatalf("matching evidence was not scoped: %#v, %v", reply, err)
	}
	reply.Summary = strings.Repeat("ä", checkReplyLimit)
	reply.Tests = json.RawMessage(`{"counts":{"passed":1}}`)
	encoded := encodeCheckReply(reply)
	if len(encoded) > checkReplyLimit || !json.Valid(encoded) {
		t.Fatalf("expected valid bounded JSON, got %d bytes", len(encoded))
	}
	if !strings.Contains(string(encoded), id) || !strings.Contains(string(encoded), `"truncated":true`) {
		t.Fatal("bounded evidence lost its run identifier or truncation flag")
	}
}

func TestNamedCheckDoesNotStartUnlessApprovedCheckoutIsClean(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	if err := os.Mkdir(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = checkout
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v failed with %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("-c", "user.name=Check Fixture", "-c", "user.email=check@example.invalid", "commit", "--allow-empty", "--no-gpg-sign", "-q", "-m", "fixture")
	sha := git("rev-parse", "HEAD")
	a := checkApproval{Checkout: checkout, Name: "unit", SHA: strings.Repeat("a", 40), Runner: filepath.Join(root, "runner")}
	id := "run-7"
	encoded, err := json.Marshal(map[string]any{
		"name": "unit", "head": sha, "clean": true, "run_id": id, "state": "running",
	})
	if err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in 'start unit %[1]s'|'status unit %[1]s %[2]s') ;; *) exit 3 ;; esac\n", sha, id)
	source += "printf '%s\\n' '" + string(encoded) + "'\n"
	if err := os.WriteFile(a.Runner, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := a.start(ctx); err == nil || err.Error() != "approved revision is unavailable" {
		t.Fatalf("stale checkout returned %v", err)
	}
	a.SHA = sha
	untracked := filepath.Join(checkout, "untracked")
	if err := os.WriteFile(untracked, []byte("dirty"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.start(ctx); err == nil || err.Error() != "approved checkout must be clean" {
		t.Fatalf("dirty checkout returned %v", err)
	}
	if err := os.Remove(untracked); err != nil {
		t.Fatal(err)
	}
	reply, err := a.start(ctx)
	if err != nil || reply.RunID != id || reply.Head != sha {
		t.Fatalf("approved check returned %#v, %v", reply, err)
	}

	var launches checkLaunches
	var started atomic.Int32
	var requests sync.WaitGroup
	for range 4 {
		requests.Go(func() {
			reply, err := launches.request(ctx, a, func() error {
				started.Add(1)
				return nil
			})
			if err != nil || reply.RunID != id {
				t.Errorf("check authorization returned %#v, %v", reply, err)
			}
		})
	}
	requests.Wait()
	if started.Load() != 1 {
		t.Fatalf("started %d checks while the first was in flight", started.Load())
	}
}

func TestNamedCheckRequiresPrivatePinnedRunnerOutsideCheckout(t *testing.T) {
	checkout := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = checkout
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	runnerDir, artifacts := t.TempDir(), t.TempDir()
	if err := os.Chmod(runnerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(runnerDir, "project-check")
	source := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(runner, source, 0o700); err != nil {
		t.Fatal(err)
	}
	approval := checkApproval{Checkout: checkout, ProtectedPaths: []string{artifacts}, Runner: runner, RunnerSHA: fmt.Sprintf("%x", sha256.Sum256(source))}
	ctx := context.Background()
	protected, err := approval.protectedPaths(ctx)
	if err != nil {
		t.Fatalf("approved private runner refused: %v", err)
	}
	for _, path := range []string{checkout, runnerDir, artifacts, filepath.Join(checkout, ".git")} {
		if !slices.Contains(protected, path) {
			t.Fatalf("protected paths %v omit %s", protected, path)
		}
	}
	approval.ProtectedPaths = []string{artifacts + "/../" + filepath.Base(artifacts)}
	if _, err := approval.protectedPaths(ctx); err == nil {
		t.Fatal("non-canonical protected path was accepted")
	}
	approval.ProtectedPaths = []string{artifacts}
	digest := approval.RunnerSHA
	approval.RunnerSHA = strings.Repeat("0", 64)
	if _, err := approval.protectedPaths(ctx); err == nil {
		t.Fatal("runner with a stale digest was accepted")
	}
	approval.RunnerSHA = digest
	if err := os.Chmod(runnerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := approval.protectedPaths(ctx); err == nil {
		t.Fatal("runner in a shared directory was accepted")
	}
	approval.Runner = filepath.Join(checkout, "project-check")
	if err := os.WriteFile(approval.Runner, source, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := approval.protectedPaths(ctx); err == nil {
		t.Fatal("runner inside the build candidate checkout was accepted")
	}
}
