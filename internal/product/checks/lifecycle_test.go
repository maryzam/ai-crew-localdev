package checks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lifecycleRunner(t *testing.T, record Recorder, replay func(string, string, string, any) error) *Runner {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\ncase \"$3\" in ps) exit 0 ;; unshare) shift 3; exec \"$@\" ;; *) exit 125 ;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	r, err := NewRunner(Options{Store: Store{Dir: filepath.Join(t.TempDir(), "checks")}, Namespace: "lifecycle-test", Charge: record, Record: record, Replay: replay})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func lifecycleRequest(name string) Request {
	return Request{
		Repository: "example/review", Check: name, Head: strings.Repeat("a", 40), Run: "run-a",
		Definition: Definition{Image: "sha256:" + strings.Repeat("b", 64), Command: []string{"true"}, MemoryMiB: 64, Pids: 8, CPUs: 1, TimeoutSeconds: 10},
	}
}

func TestCloseJoinsPreparationAndCancelsWaitingWork(t *testing.T) {
	record := func(string, string, any) error { return nil }
	runner := lifecycleRunner(t, record, func(run, event, _ string, data any) error { return record(run, event, data) })
	started, canceled, release, waitingStarted := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	first, err := runner.Request(lifecycleRequest("first"), func(ctx context.Context, dest string) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return os.Mkdir(dest, 0o700)
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	second, err := runner.Request(lifecycleRequest("second"), func(context.Context, string) error {
		close(waitingStarted)
		return nil
	})
	if err != nil || second.State != StateQueued || second.Position != 1 {
		t.Fatalf("second request = %+v, %v", second, err)
	}
	closed := make(chan error, 1)
	go func() { closed <- runner.Close() }()
	<-canceled
	secondRunner, reopen := NewRunner(runner.options)
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if reopen == nil {
		_ = secondRunner.Close()
		t.Fatal("recovery opened a store with active preparation")
	}
	select {
	case <-waitingStarted:
		t.Fatal("shutdown began a waiting materializer")
	default:
	}
	for _, execution := range []string{first.Execution, second.Execution} {
		if _, err := os.Stat(filepath.Join(runner.options.Store.Dir, unfinished, execution, attemptFile)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAttemptReplaysTerminalAuditBeforePublishing(t *testing.T) {
	for _, wantAuditFailure := range []bool{true, false} {
		name := "publication failed after audit"
		if wantAuditFailure {
			name = "audit failed before publication"
		}
		t.Run(name, func(t *testing.T) {
			terminalWrites := 0
			auditFailed := errors.New("terminal audit unavailable")
			record := func(_, name string, _ any) error {
				if name == "check.finished" {
					if wantAuditFailure {
						return auditFailed
					}
					terminalWrites++
				}
				return nil
			}
			replays := 0
			runner := lifecycleRunner(t, record, func(_, event, id string, _ any) error {
				if event != "check.finished" || id != "execution" {
					t.Errorf("replayed %q for %q", event, id)
				}
				replays++
				if terminalWrites == 0 {
					terminalWrites++
				}
				return nil
			})
			request := lifecycleRequest("check")
			execution := "execution"
			work := filepath.Join(runner.options.Store.Dir, workDir, execution)
			final := runner.options.Store.resultDir(request.Repository, request.Key())
			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}
			if !wantAuditFailure {
				if err := os.MkdirAll(filepath.Join(final, "blocker"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			result := &Result{Execution: execution, Key: request.Key(), Repository: request.Repository, State: StatePassed}
			current := &job{attempt: attempt{Request: request, Result: result}, execution: execution, work: work}
			if err := current.save(); err != nil {
				t.Fatal(err)
			}
			if err := runner.finalize(current, false); err == nil || (wantAuditFailure && !errors.Is(err, auditFailed)) {
				t.Fatalf("expected finalization failure, got %v", err)
			}
			if status, err := runner.Status(request); err != nil || status.State != StateAbsent {
				t.Fatalf("failed finalization published a result: %+v, %v", status, err)
			}
			if err := runner.Close(); err != nil {
				t.Fatal(err)
			}
			if !wantAuditFailure {
				if err := os.Remove(filepath.Join(final, "blocker")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(final); err != nil {
					t.Fatal(err)
				}
			}
			restarted, err := NewRunner(runner.options)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = restarted.Close() }()
			if status, err := restarted.Status(request); err != nil || status.State != StatePassed || status.Execution != execution || replays != 1 || terminalWrites != 1 {
				t.Fatalf("recovery got %+v, %v, %d replays and %d writes", status, err, replays, terminalWrites)
			}
		})
	}
}

func TestPodmanCleanupCancellationStopsItsChild(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "podman")
	worker := "#!/bin/sh\n(sleep 1; : >\"$CHECK_CHILD_WROTE\") &\n: >\"$CHECK_CHILD_STARTED\"\nwait\n"
	if err := os.WriteFile(bin, []byte(worker), 0o700); err != nil {
		t.Fatal(err)
	}
	started, written := filepath.Join(dir, "started"), filepath.Join(dir, "written")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("CHECK_CHILD_STARTED", started)
	t.Setenv("CHECK_CHILD_WROTE", written)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := podmanCommand(ctx, "unshare")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if ctx.Err() != nil {
			_ = command.Wait()
			t.Fatal("cleanup helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := command.Wait(); err == nil {
		t.Fatal("canceled cleanup reported success")
	}
	time.Sleep(time.Second)
	if _, err := os.Stat(written); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup child kept writing after cancellation: %v", err)
	}
}

func TestOrphanRecoveryRecordsCheckIdentity(t *testing.T) {
	request := lifecycleRequest("orphan")
	record := func(string, string, any) error { return nil }
	recorded := 0
	runner := lifecycleRunner(t, record, func(run, name, execution string, payload any) error {
		got := payload.(event)
		if run != request.Run || name != "check.abandoned" || execution != "execution" || got.Key != request.Key() || got.Check != request.Check || got.Head != request.Head {
			t.Fatalf("orphan recovery lost check identity: %q %q %q %+v", run, name, execution, got)
		}
		recorded++
		return nil
	})
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	bin, err := exec.LookPath("podman")
	if err != nil {
		t.Fatal(err)
	}
	labels := strings.Join([]string{"abcdef123456", "execution", request.Run, request.Key(), request.Check, request.Head}, " ")
	script := "#!/bin/sh\ncase \"$3\" in ps) echo '" + labels + "' ;; rm) exit 0 ;; container) exit 1 ;; esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewRunner(runner.options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	if recorded != 1 {
		t.Fatalf("recovery emitted %d abandonment records", recorded)
	}
}

func TestExcerptLimitsRejectNegativeAndCapLargeReads(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	dir := store.resultDir("example/review", "key")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tailFile), []byte(strings.Repeat("x", TailLimit+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Excerpt("example/review", "key", LogFile, -1); err == nil {
		t.Fatal("accepted a negative excerpt limit")
	}
	text, truncated, err := store.Excerpt("example/review", "key", LogFile, TailLimit*2)
	if err != nil || !truncated || len(text) != TailLimit {
		t.Fatalf("excerpt returned %d bytes, truncated=%t, err=%v", len(text), truncated, err)
	}
}
