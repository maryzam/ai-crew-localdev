package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

type checking struct {
	*publishing
	socket string
}

func startChecking(t *testing.T) *checking {
	t.Helper()
	p := startPublishing(t)
	definition := checks.Definition{Image: "sha256:" + strings.Repeat("a", 64), Command: []string{"sh", "check"}, TimeoutSeconds: 60}
	runSpec := spec("run-c")
	runSpec.Checks = checks.Set{"verify": definition, "lint": definition}
	registration, err := p.host.client.Create(context.Background(), runSpec)
	if err != nil {
		t.Fatal(err)
	}
	p.client = runClient(registration)
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/work")
	t.Chdir(p.checkout)
	return &checking{publishing: p, socket: filepath.Join(registration.SocketDir, broker.RunSocketName)}
}

func (c *checking) commitCheck(script string) string {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.checkout, "check"), []byte(script), 0o600); err != nil {
		c.t.Fatal(err)
	}
	git(c.t, c.checkout, "add", "check")
	git(c.t, c.checkout, "commit", "--quiet", "--message", "check")
	return git(c.t, c.checkout, "rev-parse", "HEAD")
}

func (c *checking) pushCheck(script string) string {
	c.t.Helper()
	head := c.commitCheck(script)
	if status, body := c.push("ai/check/work", c.bundle("ai/check/work", "--not", "origin/main")); status != http.StatusOK {
		c.t.Fatalf("the check commit was not pushed through the host: %d %s", status, body)
	}
	return head
}

func (c *checking) agent(name string, head ...string) (int, map[string]any, string) {
	c.t.Helper()
	var out, said bytes.Buffer
	code := shim.Shim{Socket: c.socket, Out: &out, Err: &said}.Check(context.Background(), name, append(head, "HEAD")[0])
	var reply map[string]any
	if out.Len() > broker.CheckReplyLimit || strings.Count(out.String(), "\n") != 1 || json.Unmarshal(out.Bytes(), &reply) != nil {
		c.t.Fatalf("ai check run did not print one JSON line within %d bytes: %d bytes %.300q, stderr %q", broker.CheckReplyLimit, out.Len(), out.String(), said.String())
	}
	return code, reply, out.String()
}

func (c *checking) await(name string) (int, map[string]any) {
	c.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if code, reply, _ := c.agent(name); code != 75 || time.Now().After(deadline) {
			return code, reply
		}
	}
}

func (c *checking) checkEvents() string {
	c.t.Helper()
	var names []string
	for _, name := range strings.Split(eventNames(events(c.t, filepath.Join(c.host.evidence, "runs", "run-c", evidence.AuditFile))), ",") {
		if strings.HasPrefix(name, "check.") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ",")
}

func TestAnAgentRunsACheckOfAPushedCommitAndPollsItsFinalResult(t *testing.T) {
	c := startChecking(t)
	head := c.pushCheck("printf 'all 3 passed' >\"$AI_CREW_CHECK_SUMMARY\"\necho checked\n")
	hold := filepath.Join(filepath.Dir(c.host.podman), "hold-checks")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, started, _ := c.agent("verify")
	if code != 75 || started["state"] != "running" || started["head"] != head || started["execution"] == nil {
		t.Fatalf("the check did not start for the checkout's HEAD: exit %d %v", code, started)
	}
	if code, busy, _ := c.agent("lint"); code != 75 || busy["state"] != "busy" || !strings.Contains(busy["reason"].(string), "later") {
		t.Fatalf("a second check was not told to retry later while the host slot was taken: exit %d %v", code, busy)
	}
	if code, joined, _ := c.agent("verify", head); code != 75 || joined["execution"] != started["execution"] {
		t.Fatalf("polling a running check did not join it: exit %d %v", code, joined)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if code, passed := c.await("verify"); code != 0 || passed["state"] != "passed" || passed["summary"] != "all 3 passed" || passed["execution"] != started["execution"] || passed["log"] != nil {
		t.Fatalf("the passed check did not reply with its summary: exit %d %v", code, passed)
	}
	if code, again, _ := c.agent("verify"); code != 0 || again["execution"] != started["execution"] {
		t.Fatalf("repeating the command did not return the stored result: exit %d %v", code, again)
	}
	if names := c.checkEvents(); names != "check.queued,check.started,check.finished" {
		t.Fatalf("joins and stored results were audited, or the check was admitted twice: %s", names)
	}

	execution := started["execution"].(string)
	out, err := exec.Command(aiBinary, "check", "rerun", execution).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "check verify of "+head+", which ended passed") {
		t.Fatalf("the owner could not set the result aside: %v %s", err, out)
	}
	if names := c.checkEvents(); !strings.HasSuffix(names, "check.finished,check.superseded") {
		t.Fatalf("the rerun was not recorded in the producing run: %s", names)
	}
	if code, rerun, _ := c.agent("verify"); code != 75 || rerun["state"] != "running" || rerun["execution"] == started["execution"] {
		t.Fatalf("the next request after a rerun did not run the check again: exit %d %v", code, rerun)
	}
	if code, passed := c.await("verify"); code != 0 || passed["execution"] == started["execution"] {
		t.Fatalf("the rerun did not produce a new result: exit %d %v", code, passed)
	}
	if out, err := exec.Command(aiBinary, "check", "rerun", "0123456789abcdef").CombinedOutput(); err == nil || !strings.Contains(string(out), "no stored result") {
		t.Fatalf("an unknown execution was not refused: %v %s", err, out)
	}
}

func TestAFailedCheckRepliesWithTheEndOfItsLogWithinFourKiB(t *testing.T) {
	c := startChecking(t)
	c.pushCheck("head -c 1024 /dev/zero | tr '\\0' '\\001' >\"$AI_CREW_CHECK_SUMMARY\"\n" +
		"i=0; while [ $i -lt 3000 ]; do printf 'line %d <&> \"quoted\"\\t\\001\\n' $i; i=$((i+1)); done\necho the last line\nexit 3\n")
	c.agent("verify")
	code, failed := c.await("verify")
	log, _ := failed["log"].(string)
	summary, _ := failed["summary"].(string)
	if code != 1 || failed["state"] != "failed" || failed["exit_code"] != float64(3) || failed["truncated"] != true {
		t.Fatalf("the failed check did not reply as failed and truncated: exit %d %v", code, failed)
	}
	if !strings.HasSuffix(log, "the last line\n") || len(log) < 1024 || summary == "" || strings.Trim(summary, "\x01") != "" {
		t.Fatalf("the reply did not keep the end of the log and the start of the summary: log %d bytes, summary %q", len(log), summary)
	}
}

func TestChecksOfUnapprovedNamesAndHeadsNotPushedThroughTheHostAreRefused(t *testing.T) {
	c := startChecking(t)
	c.pushCheck("echo pushed\n")
	if code, refused, _ := c.agent("deploy"); code != 1 || refused["state"] != "refused" || !strings.Contains(refused["reason"].(string), "ai init --checks") {
		t.Fatalf("an unapproved check was not refused with the approval hint: exit %d %v", code, refused)
	}
	local := c.commitCheck("echo never pushed\n")
	if code, refused, _ := c.agent("verify"); code != 1 || refused["head"] != local || !strings.Contains(refused["reason"].(string), "push it through the host") {
		t.Fatalf("a head not pushed through the host was not refused: exit %d %v", code, refused)
	}
	if executions, _ := os.ReadDir(filepath.Join(c.host.evidence, "checks", "executions")); len(executions) != 0 {
		t.Fatalf("a refused request admitted a check: %v", executions)
	}
	if names := c.checkEvents(); names != "" {
		t.Fatalf("a refused request wrote audit records: %s", names)
	}
}

func TestABrokerWhoseCheckStoreCannotOpenStillServesRuns(t *testing.T) {
	h := startHost(t)
	h.stop()
	store := filepath.Join(h.evidence, "checks")
	if err := errors.Join(os.RemoveAll(store), os.WriteFile(store, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	h.start()
	runSpec := spec("run-c")
	runSpec.Checks = checks.Set{"verify": {Image: "sha256:" + strings.Repeat("a", 64), Command: []string{"sh", "check"}, TimeoutSeconds: 60}}
	registration, err := h.client.Create(context.Background(), runSpec)
	if err != nil {
		t.Fatal(err)
	}
	client := runClient(registration)
	if status, body := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{"messages":[]}`); status != http.StatusOK {
		t.Fatalf("the run's model route stopped with the check store: %d %s", status, body)
	}
	if status, body := post(t, client, "/checks/verify?head="+strings.Repeat("a", 40), "", "", ""); status != http.StatusServiceUnavailable || !strings.Contains(body, "checks are unavailable on this host") || !strings.Contains(body, store) {
		t.Fatalf("the check route did not say why checks are unavailable: %d %s", status, body)
	}
	if out, err := exec.Command(aiBinary, "check", "rerun", "0123456789abcdef").CombinedOutput(); err == nil || !strings.Contains(string(out), "checks are unavailable") {
		t.Fatalf("a rerun without a check store did not fail with the reason: %v %s", err, out)
	}
}
