//go:build integration

package up_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
)

const checkScript = `printf '%s%s\n' RAW-LOG- HEAD-MARKER
i=0
while [ $i -lt 3000 ]; do echo "filler line $i of the check log"; i=$((i+1)); done
printf '%s%s\n' LOG-TAIL- MARKER
echo "3 tests passed" > "$AI_CREW_CHECK_OUT/summary"
`

type checkReply struct {
	State     string   `json:"state"`
	Execution string   `json:"execution"`
	Outputs   []string `json:"outputs"`
	Excerpt   string   `json:"excerpt"`
	Truncated bool     `json:"truncated"`
}

func (o *operator) inTask(command string) (string, error) {
	return o.run("up", "--task", "check", "--", "sh", "-c", command)
}

func (o *operator) check(args string) (checkReply, string) {
	o.t.Helper()
	out, err := o.inTask("ai check " + args)
	if err != nil {
		o.t.Fatalf("ai check %s: %v\n%s", args, err, out)
	}
	if len(out) > 4096 {
		o.t.Fatalf("ai check %s replied with %d bytes, beyond the 4 KiB reply budget", args, len(out))
	}
	var reply checkReply
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		o.t.Fatalf("ai check %s replied with unreadable JSON: %v\n%s", args, err, out)
	}
	return reply, out
}

func (o *operator) auditCount(run, event string) int {
	o.t.Helper()
	audit, err := os.ReadFile(filepath.Join(o.evidence, "runs", run, "audit.jsonl"))
	if err != nil {
		o.t.Fatal(err)
	}
	return strings.Count(string(audit), `"event":"`+event+`"`)
}

func TestTaskContainerRunsChecksThroughTheHostAndSeesOnlyBoundedReplies(t *testing.T) {
	image := baseImage(t)
	o := newOperator(t)
	base := filepath.Dir(o.data)
	remote := filepath.Join(base, "remote", "example", "demo.git")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	hostGit(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	for path, content := range map[string]string{"README": "demo\n", filepath.Join("scripts", "check"): checkScript, filepath.Join(".ai-crew", "checks.json"): `{"checks":{"verify":{"image":"` + image + `","command":["sh","scripts/check"],"timeout_seconds":120}}}`} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(o.checkout, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(o.checkout, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hostGit(t, o.checkout, "add", "README")
	hostGit(t, o.checkout, "commit", "--quiet", "--message", "base")
	hostGit(t, o.checkout, "push", "--quiet", remote, "HEAD:refs/heads/main")
	hostGit(t, o.checkout, "remote", "add", "origin", "git@github.com:example/demo.git")
	main := hostGit(t, remote, "rev-parse", "refs/heads/main")
	if out, err := o.run("init", "--repository", "example/demo", "--checks"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	claude, _ := agents.Default().Find("claude")
	o.support("claude@" + claude.Version + "\n")

	out, err := o.inTask("git config user.name agent && git config user.email agent@example.invalid && git switch --quiet --create ai/check/feature && git add scripts && git commit --quiet --message check && git push --quiet origin HEAD 2>&1 && git rev-parse HEAD")
	if err != nil {
		t.Fatalf("push the work to check: %v\n%s", err, out)
	}
	fields := strings.Fields(out)
	pushed := fields[len(fields)-1]
	run := newest(nil, runDirs(t, o.evidence))
	unpushed, err := o.inTask("git commit --quiet --allow-empty --message later && git rev-parse HEAD")
	if err != nil {
		t.Fatal(err)
	}
	unpushed = strings.TrimSpace(unpushed)
	target := "verify " + pushed + " --base " + main

	for range 3 {
		if reply, raw := o.check("status " + target); reply.State != "absent" {
			t.Fatalf("an unrequested check does not read as absent: %s", raw)
		}
	}
	if o.auditCount(run, "check.queued") != 0 {
		t.Fatal("status reads queued a check")
	}
	for _, stale := range []string{"run verify " + unpushed, "run verify " + pushed + " --base " + unpushed, "run verify " + pushed[:12]} {
		if out, err := o.inTask("ai check " + stale); err == nil || !strings.Contains(err.Error(), "check refused") {
			t.Fatalf("ai check %s was not refused: %v\n%s", stale, err, out)
		}
	}
	requested, raw := o.check("run " + target)
	if requested.State != "queued" && requested.State != "running" && requested.State != "passed" || len(requested.Execution) != 16 {
		t.Fatalf("the check request did not start the check with an execution ID: %s", raw)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for reply, raw := o.check("status " + target); reply.State != "passed"; reply, raw = o.check("status " + target) {
		if time.Now().After(deadline) || (reply.State != "queued" && reply.State != "running") {
			t.Fatalf("the check did not pass: %s", raw)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if reply, raw := o.check("run " + target); reply.State != "passed" || len(reply.Outputs) != 1 || reply.Execution != requested.Execution {
		t.Fatalf("a repeated request did not return the stored result of the requested execution: %s", raw)
	}
	if audit, err := os.ReadFile(filepath.Join(o.evidence, "runs", run, "audit.jsonl")); err != nil || strings.Count(string(audit), `"execution":"`+requested.Execution+`"`) != 3 {
		t.Fatalf("the audit does not name the execution in its queued, started and finished events: %v", err)
	}
	if o.auditCount(run, "check.started") != 1 || o.auditCount(run, "check.refused") != 3 {
		t.Fatalf("the audit does not hold exactly one started check and three refusals: started %d, refused %d", o.auditCount(run, "check.started"), o.auditCount(run, "check.refused"))
	}

	if reply, raw := o.check("excerpt verify log " + pushed + " --base " + main); !reply.Truncated || !strings.Contains(reply.Excerpt, "LOG-TAIL-MARKER") || strings.Contains(raw, "RAW-LOG-HEAD-MARKER") {
		t.Fatalf("the log excerpt is not the bounded tail: %s", raw)
	}
	if reply, raw := o.check("excerpt verify summary " + pushed + " --base " + main); reply.Excerpt != "3 tests passed\n" {
		t.Fatalf("the named output is not readable: %s", raw)
	}
	if out, err := o.inTask("ai check excerpt verify ../result.json " + pushed + " --base " + main); err == nil {
		t.Fatalf("a path outside the outputs was readable: %s", out)
	}
	logs, _ := filepath.Glob(filepath.Join(o.evidence, "checks", "example", "demo", "*", "log"))
	if len(logs) != 1 {
		t.Fatalf("the host holds %d raw logs", len(logs))
	}
	if raw, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(raw), "RAW-LOG-HEAD-MARKER") {
		t.Fatalf("the raw log on the host lacks the check's first line: %v", err)
	}
	inside, err := o.inTask("test -e " + logs[0] + " || test -e " + o.evidence + " || echo evidence-hidden; grep -rls RAW-LOG-HEAD-MARKER /workspaces /agent-home /run /tmp /var /root 2>/dev/null; true")
	if err != nil || strings.TrimSpace(inside) != "evidence-hidden" {
		t.Fatalf("the task container can reach the raw log: %v\n%s", err, inside)
	}

	if out, err := o.run("check", "rerun", "verify", pushed, "--base", main); err != nil || !strings.Contains(out, "next request runs check verify again") {
		t.Fatalf("the owner could not set the result aside: %v\n%s", err, out)
	}
	if reply, raw := o.check("status " + target); reply.State != "absent" {
		t.Fatalf("a set-aside result still answers status: %s", raw)
	}
	if reply, raw := o.check("run " + target); reply.Execution == "" || reply.Execution == requested.Execution {
		t.Fatalf("a request after the owner's rerun did not start a new execution: %s", raw)
	}
	if o.auditCount(run, "check.queued") != 2 {
		t.Fatal("a request after the owner's rerun did not queue the check again")
	}
}
