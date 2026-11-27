package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

func TestNamedCheckRequiresOwnerApprovalForExactIdentity(t *testing.T) {
	root := t.TempDir()
	access := checkAccess{daemon: &Daemon{configDir: root}, spec: RunSpec{Repository: "owner/okbro"}}
	check := checkApproval{Repository: "owner/okbro", Name: "jxl", SHA: strings.Repeat("a", 40)}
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
		{"jxl", check.SHA, true},
		{"jxl", strings.Repeat("b", 40), false},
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
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	access.spec.Repository = "owner/okbro"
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
	id := "check-1128-060655-1277382"
	a := checkApproval{Checkout: root, Artifacts: root, Runner: filepath.Join(root, "runner"), SHA: sha, Name: "jxl"}
	writeRunner := func(head string, dirty bool) {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{"job": "check", "head": head, "dirty": dirty, "run_id": id, "selection": "jxl", "state": "complete", "summary": root})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.Runner, []byte("#!/bin/sh\nprintf '%s\\n' '"+string(encoded)+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	writeRunner(strings.Repeat("b", 40), false)
	if _, err := a.read(ctx, id, "test"); err == nil {
		t.Fatal("read accepted evidence for a stale SHA")
	}
	writeRunner(sha, true)
	if _, err := a.read(ctx, id, "test"); err == nil {
		t.Fatal("read accepted evidence for a dirty checkout")
	}
	writeRunner(sha, false)
	reply, err := a.read(ctx, id, "test")
	if err != nil || reply.Summary != "[host path]" || reply.Diagnostic != "test" {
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
	a := checkApproval{Checkout: checkout, Name: "jxl", SHA: strings.Repeat("a", 40), Runner: filepath.Join(root, "runner")}
	id := "check-1128-060655-1277382"
	encoded, err := json.Marshal(map[string]any{
		"job": "check", "head": sha, "dirty": false, "run_id": id, "selection": "jxl", "state": "running",
	})
	if err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = check ]; then [ \"$5\" = --expected-head ] && [ \"$6\" = '%s' ] || exit 3; fi\n", sha)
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

func TestNamedCheckArtifactApprovalMatchesTheDockerRunner(t *testing.T) {
	root := t.TempDir()
	artifacts := filepath.Join(root, "runs", "okbro-check")
	if err := os.MkdirAll(artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	runnerDir := t.TempDir()
	mounts, err := json.Marshal([]map[string]any{
		{"Source": root, "Destination": "/home/appimage/persistent", "RW": true},
		{"Source": runnerDir, "Destination": "/opt/check-runner", "RW": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protectedDockerPaths(mounts, artifacts, runnerDir); err != nil {
		t.Fatal(err)
	}
	if _, err := protectedDockerPaths(mounts, root, runnerDir); err == nil {
		t.Fatal("accepted artifact approval for the wrong path")
	}
	if _, err := protectedDockerPaths(mounts, artifacts, artifacts); err == nil {
		t.Fatal("accepted runner tools exposed through a writable parent mount")
	}
	nested, err := json.Marshal([]map[string]any{
		{"Source": root, "Destination": "/home/appimage/persistent", "RW": true},
		{"Source": runnerDir, "Destination": "/opt/check-runner", "RW": false},
		{"Source": t.TempDir(), "Destination": "/home/appimage/persistent/runs", "RW": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protectedDockerPaths(nested, artifacts, runnerDir); err == nil {
		t.Fatal("accepted a nested mount hiding the artifact root")
	}
}

func TestNamedCheckRequiresPrivatePinnedRunnerOutsideCheckout(t *testing.T) {
	checkout := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = checkout
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	runnerDir, persistent := t.TempDir(), t.TempDir()
	if err := os.Chmod(runnerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(persistent, "runs", "okbro-check")
	if err := os.MkdirAll(artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(runnerDir, "okbro-check")
	source := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(runner, source, 0o700); err != nil {
		t.Fatal(err)
	}
	mounts, err := json.Marshal([]map[string]any{
		{"Source": persistent, "Destination": "/home/appimage/persistent", "RW": true},
		{"Source": runnerDir, "Destination": "/opt/check-runner", "RW": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	approval := checkApproval{Checkout: checkout, Artifacts: artifacts, Runner: runner, RunnerSHA: fmt.Sprintf("%x", sha256.Sum256(source))}
	ctx := context.Background()
	if _, err := approval.protectedPaths(ctx, mounts); err != nil {
		t.Fatalf("approved private runner refused: %v", err)
	}
	digest := approval.RunnerSHA
	approval.RunnerSHA = strings.Repeat("0", 64)
	if _, err := approval.protectedPaths(ctx, mounts); err == nil {
		t.Fatal("runner with a stale digest was accepted")
	}
	approval.RunnerSHA = digest
	approval.Runner = filepath.Join(checkout, "okbro-check")
	if err := os.WriteFile(approval.Runner, source, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := approval.protectedPaths(ctx, mounts); err == nil {
		t.Fatal("runner inside the build candidate checkout was accepted")
	}
}
