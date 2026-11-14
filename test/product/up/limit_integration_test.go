//go:build integration

package up_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	limitPrompt   = "WORK_PAST_THE_USAGE_LIMIT"
	limitBodyText = "LIMIT-REFUSAL-BODY-TEXT"
)

func (o *operator) limitUntil(reset time.Time, stated string) {
	o.model.mu.Lock()
	defer o.model.mu.Unlock()
	o.model.refuse = func(body []byte) (string, bool) {
		return stated, bytes.Contains(body, []byte(limitPrompt)) && time.Now().Before(reset)
	}
}

func (o *operator) limitFromFirstRequest(window time.Duration) func() time.Time {
	var once sync.Once
	var reset time.Time
	o.model.mu.Lock()
	defer o.model.mu.Unlock()
	o.model.refuse = func(body []byte) (string, bool) {
		if !bytes.Contains(body, []byte(limitPrompt)) {
			return "", false
		}
		once.Do(func() { reset = time.Unix(time.Now().Add(window).Unix(), 0) })
		return strconv.FormatInt(reset.Unix(), 10), time.Now().Before(reset)
	}
	return func() time.Time {
		once.Do(func() {})
		return reset
	}
}

func (o *operator) containerID() string {
	o.t.Helper()
	names := o.containers()
	if len(names) != 1 {
		o.t.Fatalf("task containers = %v", names)
	}
	id, err := exec.Command("podman", "inspect", "--format", "{{.Id}}", names[0]).Output()
	if err != nil {
		o.t.Fatal(err)
	}
	return strings.TrimSpace(string(id))
}

func (o *operator) runFile() string {
	o.t.Helper()
	return o.latestRunFile("run.jsonl")
}

func (o *operator) latestRunFile(name string) string {
	o.t.Helper()
	latest, changed := "", time.Time{}
	for _, run := range runDirs(o.t, o.evidence) {
		if info, err := os.Stat(filepath.Join(o.evidence, "runs", run, "run.jsonl")); err == nil && info.ModTime().After(changed) {
			latest, changed = run, info.ModTime()
		}
	}
	data, err := os.ReadFile(filepath.Join(o.evidence, "runs", latest, name))
	if err != nil {
		o.t.Fatal(err)
	}
	return string(data)
}

func TestWorkContinuesInTheSameSessionAfterAUsageLimitResets(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	stated := o.limitFromFirstRequest(8 * time.Second)
	out, err := o.run("up", "--task", "check", "--", "claude", "-p", limitPrompt, "--output-format", "text")
	recorded, reset := o.runFile(), stated()
	if err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("the work did not continue after the limit reset: %v %q", err, out)
	}
	if reset.IsZero() || time.Now().Before(reset) {
		t.Fatal("the work finished before the limit reset")
	}
	for _, want := range []string{`"run.usage_limit"`, `"reset_at":"` + reset.UTC().Format("2006-01-02T15:04:05Z") + `"`, `"run.usage_limit_cleared"`} {
		if !strings.Contains(recorded, want) {
			t.Fatalf("the run does not record %s", want)
		}
	}
	if strings.Contains(recorded, limitBodyText) {
		t.Fatal("the run file holds the refusal's body")
	}
	if strings.Contains(recorded, `"run.resumed"`) {
		t.Fatal("ai up intervened although the CLI waited for the reset by itself")
	}
	container := o.containerID()

	o.model.finalRefusals = true
	stated = o.limitFromFirstRequest(8 * time.Second)
	before := len(o.model.requests())
	out, err = o.run("up", "--task", "check", "--", "claude", "-p", limitPrompt, "--output-format", "text")
	recorded, reset = o.runFile(), stated()
	if err != nil || !strings.Contains(out, modelAnswer) || reset.IsZero() || time.Now().Before(reset) {
		t.Fatalf("a command the limit ended was not resumed after the reset: %v %q", err, out)
	}
	for _, want := range []string{`"run.limit_wait"`, `"run.resumed"`, `"--continue"`} {
		if !strings.Contains(recorded, want) {
			t.Fatalf("the run does not record %s", want)
		}
	}
	if len(runDirs(t, o.evidence)) != 1 || o.containerID() != container {
		t.Fatal("resuming started another run or another container")
	}
	requests := o.model.requests()[before:]
	if resumed := requests[len(requests)-1]; bytes.Count(resumed, []byte(limitPrompt)) < 2 {
		t.Fatal("the resumed request does not carry the earlier turn of the same session")
	}
}

func TestResumeAfterALimitStaysWithinItsBounds(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	o.model.finalRefusals = true
	limited := []string{"up", "--task", "check", "--", "claude", "-p", limitPrompt, "--output-format", "text"}
	later := time.Now().Add(time.Hour)

	if _, err := o.run("up", "--task", "check", "--", "claude", "--no-such-option"); err == nil || strings.Contains(o.runFile(), `"run.limit_wait"`) {
		t.Fatalf("a failure with no limit in force was resumed or did not fail: %v", err)
	}
	o.limitUntil(later, "")
	if _, err := o.run(limited...); err == nil || !strings.Contains(o.runFile(), "no reset time") || strings.Contains(o.runFile(), `"run.limit_wait"`) {
		t.Fatalf("a limit without a reset time was waited for or not recorded as skipped: %v", err)
	}
	o.limitUntil(later, strconv.FormatInt(time.Now().Add(9*24*time.Hour).Unix(), 10))
	if _, err := o.run(limited...); err == nil || !strings.Contains(o.runFile(), "more than") || strings.Contains(o.runFile(), `"run.limit_wait"`) {
		t.Fatalf("a reset more than eight days away was waited for or not recorded as skipped: %v", err)
	}

	o.limitUntil(later, strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
	waiting := exec.Command(o.ai, limited...)
	waiting.Dir, waiting.Env = o.checkout, o.env
	if err := waiting.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(o.runFile(), `"run.limit_wait"`) {
		if time.Now().After(deadline) {
			_ = waiting.Process.Kill()
			t.Fatal("ai up never started waiting for the reset")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := waiting.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := waiting.Wait(); err == nil || !strings.Contains(o.runFile(), `"run.limit_wait_cancelled"`) || strings.Contains(o.runFile(), `"run.resumed"`) {
		t.Fatalf("an interrupted wait was not recorded, or the command was resumed anyway: %v", err)
	}

	o.model.mu.Lock()
	o.model.refuse = func(body []byte) (string, bool) {
		return strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10), bytes.Contains(body, []byte(limitPrompt))
	}
	o.model.mu.Unlock()
	if _, err := o.run(limited...); err == nil {
		t.Fatal("a command that keeps hitting the limit ended without a failure")
	}
	recorded := o.runFile()
	if resumes := strings.Count(recorded, `"run.resumed"`); resumes != 5 || !strings.Contains(recorded, "already resumed 5 times") {
		t.Fatalf("the command was resumed %d times instead of stopping after five", resumes)
	}
}
