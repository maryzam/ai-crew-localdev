//go:build integration

package up_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCacheSetupCancellationNeverStartsTheTaskCommand(t *testing.T) {
	for name, cleanupFails := range map[string]bool{"removed": false, "cleanup failure is visible": true} {
		t.Run(name, func(t *testing.T) {
			o := newOperator(t)
			if _, err := o.run("init", "--cache", "/cache/deps"); err != nil {
				t.Fatal(err)
			}
			o.support("claude@2.1.302\n")
			started := filepath.Join(o.checkout, "cache-setup")
			cleaned := filepath.Join(o.checkout, "cache-cleanup")
			o.env = append(o.env, "AI_CREW_TEST_CACHE_STARTED="+started, "AI_CREW_TEST_CACHE_CLEANED="+cleaned, "AI_CREW_TEST_CACHE_CLEANUP_FAILS="+strconv.FormatBool(cleanupFails))
			wrapper := filepath.Join(filepath.Dir(o.ai), "podman")
			original, err := os.ReadFile(wrapper)
			if err != nil {
				t.Fatal(err)
			}
			intercept := `if [ "$3" = exec ] && [ "$7" = chown ]; then
: > "$AI_CREW_TEST_CACHE_STARTED"
exec sleep 60
fi
if [ "$3" = rm ]; then
: > "$AI_CREW_TEST_CACHE_CLEANED"
[ "$AI_CREW_TEST_CACHE_CLEANUP_FAILS" = true ] && exit 125
fi
`
			if err := os.WriteFile(wrapper, []byte(strings.Replace(string(original), "#!/bin/sh\n", "#!/bin/sh\n"+intercept, 1)), 0o755); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(o.ai, "up", "--task", "check", "--", "sh", "-c", "echo ran >command-ran")
			command.Dir, command.Env = o.checkout, o.env
			var output bytes.Buffer
			command.Stdout, command.Stderr = &output, &output
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Minute)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = command.Process.Kill()
					_ = command.Wait()
					t.Fatalf("cache setup never started: %s", output.String())
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !cleanupFails {
				if _, err := o.run("up", "--task", "check", "--", "sh", "-c", "echo ran >command-ran"); err == nil || !strings.Contains(err.Error(), "still initializing") {
					t.Fatalf("a second launcher adopted an unready container: %v", err)
				}
			}
			if err := command.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := command.Wait(); err == nil {
				t.Fatal("cancelled cache setup succeeded")
			}
			if _, err := os.Stat(cleaned); err != nil {
				t.Fatalf("cancellation prevented container cleanup: %v", err)
			}
			if !strings.Contains(o.runFile(), `"run.cache_setup_failed"`) {
				t.Fatal("the run did not record its failed cache setup")
			}
			if _, err := os.Stat(filepath.Join(o.checkout, "command-ran")); !os.IsNotExist(err) {
				t.Fatal("the task command ran before cache setup completed")
			}
			if cleanupFails {
				if !strings.Contains(output.String(), "remove unready task container") {
					t.Fatalf("container removal failure was hidden: %s", output.String())
				}
			} else if names := o.containers(); len(names) != 0 {
				t.Fatalf("an unready container survived cancellation: %v", names)
			}
			if err := os.WriteFile(wrapper, original, 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := o.run("up", "--task", "check", "--", "sh", "-c", "echo ready >/cache/deps/marker"); err != nil {
				t.Fatalf("retry did not prepare a writable cache before running the command: %v %s", err, out)
			}
		})
	}
}

func TestCacheVolumesFollowTheirPathsWhenDeclarationsAreReordered(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init", "--cache", "/cache/deps", "--cache", "/cache/build"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	if out, err := o.run("up", "--task", "check", "--", "sh", "-c", "set -e; echo deps >/cache/deps/marker; echo build >/cache/build/marker"); err != nil {
		t.Fatalf("write declared caches: %v %s", err, out)
	}
	o.stopBroker()
	for _, name := range o.containers() {
		if out, err := exec.Command("podman", "stop", "--time", "0", name).CombinedOutput(); err != nil {
			t.Fatalf("stop task: %v %s", err, out)
		}
	}
	if _, err := o.run("init", "--cache", "/cache/build", "--cache", "/cache/deps"); err != nil {
		t.Fatal(err)
	}
	out, err := o.run("up", "--task", "check", "--", "cat", "/cache/deps/marker", "/cache/build/marker")
	if err != nil || strings.TrimSpace(out) != "deps\nbuild" {
		t.Fatalf("cache data changed paths across replacement: %v %q", err, out)
	}
}
