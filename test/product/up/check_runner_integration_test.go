//go:build integration

package up_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
)

const probeScript = `echo "== env"; env; echo "== mounts"; cat /proc/self/mountinfo; echo "== net"; ls /sys/class/net
echo "== memory $(cat /sys/fs/cgroup/memory.max)"; echo "== pids $(cat /sys/fs/cgroup/pids.max)"; grep CapEff /proc/self/status
for path in "$@"; do [ -e "$path" ] && echo "reachable $path"; done
echo "probe finished" > "$AI_CREW_CHECK_SUMMARY"
`

type checkHost struct {
	t          *testing.T
	runner     *checks.Runner
	store      string
	refuse     string
	image      string
	mu         sync.Mutex
	events     []string
	ineligible map[string]bool
	copyFails  bool
}

func baseImage(t *testing.T) string {
	t.Helper()
	if exec.Command("podman", "image", "exists", "localhost/ai-crew-task-base").Run() != nil {
		o := newOperator(t)
		if _, err := o.run("init"); err != nil {
			t.Fatal(err)
		}
		claude, _ := agents.Default().Find("claude")
		o.support("claude@" + claude.Version + "\n")
		if out, err := o.run("up", "--task", "check", "--", "true"); err != nil {
			t.Fatalf("build the task base image: %v\n%s", err, out)
		}
	}
	out, err := exec.Command("podman", "image", "inspect", "--format", "{{.Id}}", "localhost/ai-crew-task-base").Output()
	if err != nil {
		t.Fatal(err)
	}
	return "sha256:" + strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:")
}

func startCheckHost(t *testing.T) *checkHost {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	h := &checkHost{t: t, image: baseImage(t), store: filepath.Join(t.TempDir(), "checks"), ineligible: map[string]bool{}}
	h.open("ai-crew-proof-" + randomCommit(t)[:8])
	t.Cleanup(func() {
		if err := h.runner.Close(); err != nil {
			t.Error(err)
		}
	})
	return h
}

func (h *checkHost) record(run, event string, _ any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if event == h.refuse {
		return errors.New("the audit is full")
	}
	h.events = append(h.events, run+" "+event)
	return nil
}

func (h *checkHost) open(namespace string) {
	h.t.Helper()
	var err error
	replay := func(run, event, _ string, data any) error { return h.record(run, event, data) }
	if h.runner, err = checks.NewRunner(checks.Options{Dir: h.store, Namespace: namespace, Source: h, Charge: h.record, Record: h.record, Replay: replay}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *checkHost) Eligible(_ context.Context, _, _, head string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ineligible[head] {
		return checks.Refusal{Reason: head + " is not pushed through the host"}
	}
	return nil
}

func (h *checkHost) CopySource(_ context.Context, _, _, dest string) error {
	h.mu.Lock()
	fails := h.copyFails
	h.mu.Unlock()
	if fails {
		return errors.New("the mirror is unreadable")
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dest, "probe.sh"), []byte(probeScript), 0o755)
}

func randomCommit(t *testing.T) string {
	t.Helper()
	value := make([]byte, 20)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(value)
}

func (h *checkHost) request(repository, name string, definition checks.Definition) checks.Request {
	definition.Image = h.image
	if definition.TimeoutSeconds == 0 {
		definition.TimeoutSeconds = checks.DefaultTimeoutSeconds
	}
	return checks.Request{Repository: repository, Check: name, Definition: definition, Head: randomCommit(h.t), Run: "run-a", Prefix: "ai/run-a/"}
}

func (h *checkHost) start(request checks.Request) checks.Status {
	h.t.Helper()
	status, err := h.runner.Request(context.Background(), request)
	if err != nil {
		h.t.Fatalf("request %s: %v", request.Check, err)
	}
	return status
}

func (h *checkHost) await(execution string) checks.Result {
	h.t.Helper()
	path := filepath.Join(h.store, "executions", execution, "result.json")
	deadline := time.Now().Add(40 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			var result checks.Result
			if err := json.Unmarshal(data, &result); err != nil {
				h.t.Fatal(err)
			}
			return result
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("execution %s never published a result; events %v", execution, h.events)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (h *checkHost) run(request checks.Request) checks.Result {
	h.t.Helper()
	status := h.start(request)
	if status.State != checks.StateRunning || status.Execution == "" {
		h.t.Fatalf("request %s did not start an execution: %+v", request.Check, status)
	}
	result := h.await(status.Execution)
	deadline := time.Now().Add(10 * time.Second)
	for status, _ := h.runner.Status(request); status.State == checks.StateRunning; status, _ = h.runner.Status(request) {
		if time.Now().After(deadline) {
			h.t.Fatalf("the slot stayed busy after execution %s published", status.Execution)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return result
}

func (h *checkHost) tail(execution string) string {
	h.t.Helper()
	text, _, err := h.runner.Tail(execution, checks.TailLimit)
	if err != nil {
		h.t.Fatal(err)
	}
	return text
}

func (h *checkHost) count(event string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	found := 0
	for _, recorded := range h.events {
		if strings.HasSuffix(recorded, " "+event) {
			found++
		}
	}
	return found
}

func checkContainers(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("podman", "ps", "--all", "--quiet", "--filter", "name=ai-crew-check-").Output()
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(out)))
}

func TestAnAgentWrittenCheckReachesNoHostStateOrNetwork(t *testing.T) {
	home := t.TempDir()
	hostState := []string{filepath.Join(home, ".config", "ai-crew"), filepath.Join(home, ".local", "share", "ai-crew"), filepath.Join(home, "run", "ai-crew"), filepath.Join(home, ".ssh")}
	for _, dir := range hostState {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GH_TOKEN", hostSecret+"-gh")
	t.Setenv("AWS_SECRET_ACCESS_KEY", hostSecret+"-aws")
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(home, ".ssh", hostSecret+".sock"))
	t.Setenv("HTTPS_PROXY", "http://operator:"+hostSecret+"@proxy.invalid:3128")
	t.Setenv("http_proxy", "http://operator:"+hostSecret+"@proxy.invalid:3128")
	h := startCheckHost(t)
	override := filepath.Join(home, "podman.conf")
	if err := os.WriteFile(override, []byte("[containers]\nenv = [\"HOST_DEFAULT="+hostSecret+"\"]\nvolumes = [\""+home+":/host-home\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTAINERS_CONF_OVERRIDE", override)
	t.Setenv("CONTAINER_HOST", "unix://"+filepath.Join(home, "absent-podman.sock"))
	probe := append([]string{"sh", "probe.sh", "/host-home", "/run/ai-crew", "/run/podman/podman.sock", os.Getenv("XDG_RUNTIME_DIR") + "/podman/podman.sock"}, hostState...)
	result := h.run(h.request("example/demo", "probe", checks.Definition{Command: probe, TimeoutSeconds: 120}))
	text := h.tail(result.Execution)
	if result.State != checks.StatePassed || result.Summary != "probe finished\n" {
		t.Fatalf("the probe check did not pass with its summary: %+v, log %q", result, text)
	}
	for _, leaked := range append([]string{hostSecret, "reachable ", "GH_TOKEN", "AWS_", "SSH_AUTH_SOCK", "XDG_", "proxy.invalid"}, hostState...) {
		if strings.Contains(text, leaked) {
			t.Fatalf("the check could reach %q:\n%s", leaked, text)
		}
	}
	network := text[strings.Index(text, "== net\n")+len("== net\n"):]
	for _, want := range []string{"lo\n== memory 4294967296", "== pids 4096", "CapEff:\t0000000000000000"} {
		if !strings.Contains(network, want) {
			t.Fatalf("the check ran with network, limits or capabilities beyond its sandbox (want %q):\n%s", want, text)
		}
	}
}

func TestCheckHasReadOnlyRootBoundedTempAndABoundedSummary(t *testing.T) {
	h := startCheckHost(t)
	command := `if (echo writable >/etc/check-write) 2>/dev/null; then exit 90; fi
if dd if=/dev/zero of=/tmp/full bs=1M count=257 2>/out/write-error; then exit 91; fi
grep -q 'No space left on device' /out/write-error || exit 92
{ echo 'temporary write refused'; head -c 4096 /dev/zero | tr '\0' x; } > "$AI_CREW_CHECK_SUMMARY"; exit 23`
	result := h.run(h.request("example/repo", "verify", checks.Definition{Command: []string{"sh", "-c", command}}))
	if result.State != checks.StateFailed || result.ExitCode != 23 || h.count("check.finished") != 1 {
		t.Fatalf("the bounded check failed to record its outcome: %+v, %v", result, h.events)
	}
	if len(result.Summary) != checks.SummaryLimit || !strings.HasPrefix(result.Summary, "temporary write refused\n") {
		t.Fatalf("the summary is not the first %d bytes the check wrote: %d bytes %.40q", checks.SummaryLimit, len(result.Summary), result.Summary)
	}
	linked := h.run(h.request("example/repo", "linked", checks.Definition{Command: []string{"sh", "-c", `ln -s /etc/passwd "$AI_CREW_CHECK_SUMMARY"`}}))
	if linked.State != checks.StatePassed || linked.Summary != "" {
		t.Fatalf("a symlinked summary was followed: %+v", linked)
	}
}

func TestNetworkEnabledChecksUsePasta(t *testing.T) {
	if _, err := exec.LookPath("pasta"); err != nil {
		t.Skip("pasta not available")
	}
	h := startCheckHost(t)
	result := h.run(h.request("example/network", "network", checks.Definition{Network: true, Command: []string{"sh", "-c", `ls /sys/class/net > "$AI_CREW_CHECK_SUMMARY"`}}))
	if result.State != checks.StatePassed || strings.TrimSpace(result.Summary) == "lo" {
		t.Fatalf("the approved network did not start: %+v", result)
	}
}

func TestStatusReadsStartNoChecksAndResultsAreFinal(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "slow", checks.Definition{Command: []string{"sh", "-c", "sleep 2; echo slow finished"}})
	for range 20 {
		if status, err := h.runner.Status(request); err != nil || status.State != checks.StateAbsent {
			t.Fatalf("an unrequested check reads as %q: %v", status.State, err)
		}
	}
	if checkContainers(t) != 0 || h.count("check.queued")+h.count("check.started") != 0 {
		t.Fatalf("status reads started a check: %d containers, events %v", checkContainers(t), h.events)
	}
	started := h.start(request)
	for range 20 {
		if status := h.start(request); status.State != checks.StateRunning || status.Execution != started.Execution {
			t.Fatalf("a repeated request did not join the running check: %+v", status)
		}
	}
	first := h.await(started.Execution)
	deadline := time.Now().Add(10 * time.Second)
	for status := h.start(request); status.Result == nil; status = h.start(request) {
		if status.State != checks.StateRunning || time.Now().After(deadline) {
			t.Fatalf("a request after the result started another run: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for range 20 {
		if status := h.start(request); status.Result == nil || status.Execution != first.Execution {
			t.Fatalf("a request after the result started another run: %+v", status)
		}
	}
	if h.count("check.queued") != 1 || h.count("check.started") != 1 || h.count("check.finished") != 1 || checkContainers(t) != 0 {
		t.Fatalf("one key ran more than once or left a container: %v", h.events)
	}
}

func TestAnIneligibleHeadIsRefusedBeforeAnythingIsAdmitted(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "verify", checks.Definition{Command: []string{"true"}})
	h.ineligible[request.Head] = true
	_, err := h.runner.Request(context.Background(), request)
	var refusal checks.Refusal
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "not pushed") {
		t.Fatalf("an ineligible head was not refused: %v", err)
	}
	executions, _ := os.ReadDir(filepath.Join(h.store, "executions"))
	if status, _ := h.runner.Status(request); status.State != checks.StateAbsent || len(executions) != 0 || len(h.events) != 0 {
		t.Fatalf("a refused request left work behind: %+v, %d executions, events %v", status, len(executions), h.events)
	}
	if _, err := h.runner.Request(context.Background(), h.request("example/demo", "verify", checks.Definition{Command: []string{"true"}, TimeoutSeconds: -1})); !errors.As(err, &refusal) {
		t.Fatalf("a definition that cannot run was not refused: %v", err)
	}
}

func TestChecksUseOneHostSlotAndStopAtTheirTimeout(t *testing.T) {
	h := startCheckHost(t)
	first := h.request("example/alpha", "slow", checks.Definition{Command: []string{"sh", "-c", "sleep 3"}})
	second := h.request("example/beta", "next", checks.Definition{Command: []string{"true"}})
	started := h.start(first)
	if started.State != checks.StateRunning {
		t.Fatalf("the first check did not start: %+v", started)
	}
	if status := h.start(second); status.State != checks.StateBusy || status.Execution != "" {
		t.Fatalf("a different repository did not get busy: %+v", status)
	}
	if status, err := h.runner.Status(second); err != nil || status.State != checks.StateAbsent {
		t.Fatalf("the busy request was queued: %+v, %v", status, err)
	}
	if result := h.await(started.Execution); result.State != checks.StatePassed {
		t.Fatalf("the first check did not pass: %+v", result)
	}
	deadline := time.Now().Add(10 * time.Second)
	for status := h.start(second); status.State == checks.StateBusy; status = h.start(second) {
		if time.Now().After(deadline) {
			t.Fatal("the slot never reopened")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if checkContainers(t) > 1 {
		t.Fatal("the first check's container outlived its result")
	}
	hung := h.request("example/alpha", "hung", checks.Definition{Command: []string{"sh", "-c", "sleep 60"}, TimeoutSeconds: 2})
	deadline = time.Now().Add(20 * time.Second)
	for status := h.start(hung); status.State == checks.StateBusy; status = h.start(hung) {
		if time.Now().After(deadline) {
			t.Fatal("the slot never reopened for the hung check")
		}
		time.Sleep(50 * time.Millisecond)
	}
	status, _ := h.runner.Status(hung)
	result := h.await(status.Execution)
	if result.State != checks.StateTimeout || !strings.Contains(result.Reason, "longer than its 2s budget") {
		t.Fatalf("a check past its timeout was not stopped: %+v", result)
	}
	deadline = time.Now().Add(10 * time.Second)
	for again := h.start(hung); again.Execution != result.Execution || again.Result == nil; again = h.start(hung) {
		if again.State != checks.StateRunning || time.Now().After(deadline) {
			t.Fatalf("a timeout was not final: %+v", again)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if checkContainers(t) != 0 {
		t.Fatal("the timed-out container was not removed")
	}
}

func TestChecksWithTheSameDefinitionKeepTheirOwnResults(t *testing.T) {
	h := startCheckHost(t)
	dispatch := checks.Definition{Command: []string{"sh", "-c", `[ "$AI_CREW_CHECK" = lint ]`}}
	lint, test := h.request("example/demo", "lint", dispatch), h.request("example/demo", "test", dispatch)
	test.Head = lint.Head
	passed := h.run(lint)
	if failed := h.run(test); passed.State != checks.StatePassed || failed.State != checks.StateFailed {
		t.Fatalf("two checks dispatching to different work shared a result:\nlint %+v\ntest %+v", passed, failed)
	}
}

func (h *checkHost) reportedOnce(request checks.Request, fault checks.Result) {
	h.t.Helper()
	if told := h.start(request); told.State != fault.State || told.Execution != fault.Execution || told.Result == nil || told.Result.Reason != fault.Reason {
		h.t.Fatalf("the next request was not told about %s %s: %+v", fault.State, fault.Execution, told)
	}
}

func TestHostFaultsAreReportedOnceAndRunAgainOnTheFollowingRequest(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "unrecorded", checks.Definition{Command: []string{"sh", "-c", "echo ran"}})
	h.refuse = "check.started"
	refused := h.run(request)
	if _, err := os.Stat(filepath.Join(h.store, "executions", refused.Execution, "log")); refused.State != checks.StateError || !strings.Contains(refused.Reason, "did not run") || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a check ran although its start was not recorded: %+v", refused)
	}
	h.reportedOnce(request, refused)
	h.mu.Lock()
	h.refuse, h.copyFails = "", true
	h.mu.Unlock()
	uncopied := h.run(request)
	if uncopied.State != checks.StateError || !strings.Contains(uncopied.Reason, "copy the source") || uncopied.Execution == refused.Execution {
		t.Fatalf("a failed source copy was not a fresh host fault: %+v", uncopied)
	}
	h.reportedOnce(request, uncopied)
	h.mu.Lock()
	h.copyFails = false
	h.mu.Unlock()
	passed := h.run(request)
	if passed.State != checks.StatePassed || passed.Execution == uncopied.Execution || !strings.Contains(h.tail(passed.Execution), "ran") {
		t.Fatalf("the check did not run once the host recovered: %+v", passed)
	}
	for _, kept := range []string{refused.Execution, uncopied.Execution} {
		if _, err := os.Stat(filepath.Join(h.store, "executions", kept, "result.json")); err != nil {
			t.Fatalf("the host fault %s was not kept as evidence: %v", kept, err)
		}
	}
}

func TestCheckExit125IsAFailedCheck(t *testing.T) {
	h := startCheckHost(t)
	if result := h.run(h.request("example/exit-code", "exit", checks.Definition{Command: []string{"sh", "-c", "exit 125"}})); result.State != checks.StateFailed || result.ExitCode != 125 {
		t.Fatalf("exit 125 was not treated as a check failure: %+v", result)
	}
}

func TestOwnerRerunSetsAsideOnlyAFinalResultAndSurvivesARestart(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "verify", checks.Definition{Command: []string{"true"}})
	first := h.run(request)
	other := h.run(h.request("example/demo", "kept", checks.Definition{Command: []string{"true"}}))
	h.refuse = "check.superseded"
	if _, err := h.runner.Supersede(first.Execution); err == nil {
		t.Fatal("a rerun the audit could not record was accepted")
	}
	h.mu.Lock()
	h.refuse = ""
	h.mu.Unlock()
	if status, _ := h.runner.Status(request); status.Execution != first.Execution {
		t.Fatalf("an unrecorded rerun set the result aside: %+v", status)
	}
	if moved, err := h.runner.Supersede(first.Execution); err != nil || moved.Execution != first.Execution || h.count("check.superseded") != 1 {
		t.Fatalf("the owner could not set the result aside: %+v, %v, events %v", moved, err, h.events)
	}
	if _, err := h.runner.Supersede(first.Execution); err == nil {
		t.Fatal("a result was set aside twice")
	}
	if _, err := h.runner.Supersede("0123456789abcdef"); err == nil {
		t.Fatal("an unknown execution was set aside")
	}
	if err := h.runner.Close(); err != nil {
		t.Fatal(err)
	}
	h.open("ai-crew-proof-" + randomCommit(t)[:8])
	if status, _ := h.runner.Status(request); status.State != checks.StateAbsent {
		t.Fatalf("a restarted broker reused a result the owner set aside: %+v", status)
	}
	kept := request
	kept.Check, kept.Head = other.Check, other.Head
	if status, _ := h.runner.Status(kept); status.Execution != other.Execution || status.State != checks.StatePassed {
		t.Fatalf("a restarted broker lost a final result: %+v", status)
	}
	if again := h.run(request); again.Execution == first.Execution || again.State != checks.StatePassed {
		t.Fatalf("the next request after a rerun did not run again: %+v", again)
	}
}

func TestUnfinishedCheckWorkIsKeptAcrossABrokerStop(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "interrupted", checks.Definition{Command: []string{"sh", "-c", "echo before the stop; sleep 30"}})
	started := h.start(request)
	execution := filepath.Join(h.store, "executions", started.Execution)
	deadline := time.Now().Add(20 * time.Second)
	for {
		log, _ := os.ReadFile(filepath.Join(execution, "log"))
		if strings.Contains(string(log), "before the stop") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the check did not produce output before shutdown: %q", log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := h.runner.Close(); err != nil {
		t.Fatal(err)
	}
	if abandoned := h.await(started.Execution); abandoned.State != checks.StateAbandoned || h.count("check.abandoned") != 1 || checkContainers(t) != 0 {
		t.Fatalf("stopping the broker did not abandon the running check: %+v, events %v", abandoned, h.events)
	}
	if log, _ := os.ReadFile(filepath.Join(execution, "log")); !strings.Contains(string(log), "before the stop") {
		t.Fatalf("the kept log lost the check's output: %q", log)
	}
	crashed := filepath.Join(h.store, "executions", "00000000000000c1")
	crashedRequest := h.request("example/demo", "crashed", checks.Definition{Command: []string{"true"}})
	attempt, _ := json.Marshal(map[string]any{"request": crashedRequest})
	if err := os.MkdirAll(filepath.Join(crashed, "src"), 0o700); err != nil || os.WriteFile(filepath.Join(crashed, "attempt.json"), attempt, 0o600) != nil || os.WriteFile(filepath.Join(crashed, "log"), []byte("written before a crash\n"), 0o600) != nil {
		t.Fatal(err)
	}
	h.open("ai-crew-proof-" + randomCommit(t)[:8])
	crashedResult := h.await("00000000000000c1")
	if crashedResult.State != checks.StateAbandoned || h.count("check.abandoned") != 2 {
		t.Fatalf("a restarted broker did not abandon a crashed check: %+v, events %v", crashedResult, h.events)
	}
	h.reportedOnce(crashedRequest, crashedResult)
	if rerun := h.run(crashedRequest); rerun.State != checks.StatePassed {
		t.Fatalf("the crashed check did not run again after it was reported: %+v", rerun)
	}
	if log, err := os.ReadFile(filepath.Join(crashed, "log")); err != nil || string(log) != "written before a crash\n" {
		t.Fatalf("a restarted broker did not keep a crashed check's log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(crashed, "src")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the crashed check's source tree was kept: %v", err)
	}
	if status := h.start(request); status.State != checks.StateRunning || status.Execution == started.Execution {
		t.Fatalf("an abandoned check was not run again: %+v", status)
	}
	h.await(h.start(request).Execution)
}

func TestCheckRecoveryAfterBrokerCrash(t *testing.T) {
	const child = "AI_CREW_CHECK_CRASH_TEST_STORE"
	namespace := os.Getenv("AI_CREW_CHECK_CRASH_TEST_NAMESPACE")
	if store := os.Getenv(child); store != "" {
		h := &checkHost{t: t, store: store, image: os.Getenv("AI_CREW_CHECK_CRASH_TEST_IMAGE"), ineligible: map[string]bool{}}
		h.open(namespace)
		h.start(h.request("example/crash", "running", checks.Definition{Command: []string{"sh", "-c", "echo ready >/out/ready && echo ready; exec sleep 120"}}))
		time.Sleep(3 * time.Minute)
		t.Fatal("test broker did not get stopped")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	h := &checkHost{t: t, image: baseImage(t), store: filepath.Join(t.TempDir(), "checks"), ineligible: map[string]bool{}}
	namespace = "ai-crew-crash-" + randomCommit(t)[:12]
	worker := exec.Command(os.Args[0], "-test.run=^TestCheckRecoveryAfterBrokerCrash$")
	worker.Env = append(os.Environ(), child+"="+h.store, "AI_CREW_CHECK_CRASH_TEST_NAMESPACE="+namespace, "AI_CREW_CHECK_CRASH_TEST_IMAGE="+h.image)
	var output bytes.Buffer
	worker.Stdout, worker.Stderr = &output, &output
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if worker.ProcessState == nil {
			_ = worker.Process.Kill()
			_ = worker.Wait()
		}
	}()
	list := func() ([]byte, error) {
		return exec.Command("podman", "ps", "--all", "--quiet", "--filter", "label=ai-crew.check="+namespace).Output()
	}
	defer func() {
		containers, _ := list()
		for _, id := range strings.Fields(string(containers)) {
			_ = exec.Command("podman", "rm", "--force", "--time", "0", "--ignore", id).Run()
		}
	}()
	var execution string
	deadline := time.Now().Add(30 * time.Second)
	for {
		ready, err := filepath.Glob(filepath.Join(h.store, "executions", "*", "log"))
		if err != nil {
			t.Fatal(err)
		}
		if log := []byte(nil); len(ready) == 1 {
			log, _ = os.ReadFile(ready[0])
			if strings.TrimSpace(string(log)) == "ready" {
				execution = filepath.Dir(ready[0])
				break
			}
		}
		if time.Now().After(deadline) {
			_ = worker.Process.Kill()
			_ = worker.Wait()
			t.Fatalf("the container never became ready: %s", &output)
		}
		time.Sleep(50 * time.Millisecond)
	}
	info, err := os.Stat(filepath.Join(execution, "raw", "out"))
	if err != nil {
		t.Fatal(err)
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); !ok || owner.Uid == uint32(os.Geteuid()) || owner.Uid == 0 {
		t.Fatalf("check wrote to the host as the broker or host root: %+v", owner)
	}
	if err := worker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = worker.Wait()
	if containers, err := list(); err != nil || len(strings.Fields(string(containers))) != 1 {
		t.Fatalf("expected an orphaned check container after the crash: %q %v", containers, err)
	}
	h.open(namespace)
	defer func() { _ = h.runner.Close() }()
	containers, err := list()
	if result := h.await(filepath.Base(execution)); err != nil || len(containers) != 0 || result.State != checks.StateAbandoned || h.count("check.abandoned") != 1 {
		t.Fatalf("recovery left containers %q, result %+v, events %v, error %v", containers, result, h.events, err)
	}
	for _, transient := range []string{"src", "raw"} {
		if _, err := os.Stat(filepath.Join(execution, transient)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recovery kept the interrupted %s: %v", transient, err)
		}
	}
	if result := h.run(h.request("example/crash", "next", checks.Definition{Command: []string{"true"}})); result.State != checks.StatePassed {
		t.Fatalf("a new check could not run after recovery: %+v", result)
	}
}

func TestASecondRunnerCannotRecoverAnActiveRunnersWork(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "active", checks.Definition{Command: []string{"sh", "-c", "sleep 3; echo finished"}})
	started := h.start(request)
	quiet := func(string, string, any) error { return nil }
	if second, err := checks.NewRunner(checks.Options{Dir: h.store, Namespace: "ai-crew-proof-" + randomCommit(t)[:8], Source: h, Charge: quiet, Record: quiet, Replay: func(run, event, _ string, data any) error { return quiet(run, event, data) }}); err == nil {
		_ = second.Close()
		t.Fatal("a second runner opened the check store of an active one")
	}
	if result := h.await(started.Execution); result.State != checks.StatePassed {
		t.Fatalf("the active check did not survive a second runner's startup: %+v", result)
	}
}
