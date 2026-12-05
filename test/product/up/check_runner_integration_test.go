//go:build integration

package up_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
)

const probeScript = `out="$AI_CREW_CHECK_OUT"
{ echo "== env"; env; echo "== mounts"; cat /proc/self/mountinfo; echo "== net"; ls /sys/class/net
  echo "== memory $(cat /sys/fs/cgroup/memory.max)"; echo "== pids $(cat /sys/fs/cgroup/pids.max)"; grep CapEff /proc/self/status; } > "$out/report"
for path in "$@"; do [ -e "$path" ] && echo "reachable $path" >> "$out/report"; done
echo probe finished
`

type checkHost struct {
	t       *testing.T
	runner  *checks.Runner
	store   string
	scratch string
	refuse  string
	image   string
	mu      sync.Mutex
	events  []string
	sources map[string]string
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
	h := &checkHost{t: t, image: baseImage(t), sources: map[string]string{}, store: filepath.Join(t.TempDir(), "checks"), scratch: checkScratch(t)}
	namespace := "ai-crew-proof-" + randomCommit(t)[:8]
	h.open(namespace)
	t.Cleanup(func() {
		if err := h.runner.Close(); err != nil {
			t.Error(err)
		}
		volumes, _ := exec.Command("podman", "volume", "ls", "--quiet", "--filter", "name="+namespace).Output()
		for _, volume := range strings.Fields(string(volumes)) {
			_ = exec.Command("podman", "volume", "rm", "--force", volume).Run()
		}
	})
	return h
}

func checkScratch(t *testing.T) string {
	t.Helper()
	parent := os.Getenv("AI_CREW_TEST_CHECK_SCRATCH")
	if parent == "" {
		parent = "/dev/shm"
	}
	dir, err := os.MkdirTemp(parent, "ai-crew-check-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func (h *checkHost) open(namespace string) {
	h.t.Helper()
	record := func(run, event string, _ any) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if event == h.refuse {
			return errors.New("the audit is full")
		}
		h.events = append(h.events, run+" "+event)
		return nil
	}
	var err error
	if h.runner, err = checks.NewRunner(checks.Options{Store: checks.Store{Dir: h.store}, Scratch: h.scratch, Namespace: namespace, Charge: record, Record: record, Replay: func(run, event, _ string, data any) error { return record(run, event, data) }}); err != nil {
		h.t.Fatal(err)
	}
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
	for _, value := range []struct {
		field    *int
		fallback int
	}{{&definition.MemoryMiB, checks.DefaultMemoryMiB}, {&definition.Pids, checks.DefaultPids}, {&definition.CPUs, checks.DefaultCPUs}, {&definition.TimeoutSeconds, checks.DefaultTimeoutSeconds}} {
		if *value.field == 0 {
			*value.field = value.fallback
		}
	}
	return checks.Request{Repository: repository, Check: name, Definition: definition, Head: randomCommit(h.t), Run: "run-a"}
}

func writeProbe(dest string) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dest, "probe.sh"), []byte(probeScript), 0o755)
}

func (h *checkHost) start(request checks.Request) checks.Status {
	h.t.Helper()
	status, err := h.runner.Request(context.Background(), request, func(_ context.Context, dest string) error { return writeProbe(dest) })
	if err != nil {
		h.t.Fatalf("request %s: %v", request.Check, err)
	}
	return status
}

func (h *checkHost) await(request checks.Request) checks.Result {
	h.t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		status, err := h.runner.Status(request)
		if err != nil {
			h.t.Fatal(err)
		}
		if status.Result != nil {
			return *status.Result
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("check %s is still %s; events %v", request.Check, status.State, h.events)
		}
		time.Sleep(100 * time.Millisecond)
	}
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
	if err := os.WriteFile(override, []byte("[containers]\nenv = [\"HOST_DEFAULT="+hostSecret+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTAINERS_CONF_OVERRIDE", override)
	t.Setenv("CONTAINER_HOST", "unix://"+filepath.Join(home, "absent-podman.sock"))
	probe := append([]string{"sh", "probe.sh", "/run/ai-crew", "/run/podman/podman.sock", os.Getenv("XDG_RUNTIME_DIR") + "/podman/podman.sock"}, hostState...)
	request := h.request("example/demo", "probe", checks.Definition{Command: probe, MemoryMiB: 512, Pids: 256, CPUs: 1, TimeoutSeconds: 120})
	h.start(request)
	result := h.await(request)
	text, _, err := h.runner.Excerpt(request, "report", 1<<20)
	if result.State != checks.StatePassed || err != nil {
		log, _, _ := h.runner.Excerpt(request, checks.LogFile, 4096)
		t.Fatalf("the probe check did not pass with a report: %+v %v, log %q", result, err, log)
	}
	for _, leaked := range append([]string{hostSecret, "reachable ", "GH_TOKEN", "AWS_", "SSH_AUTH_SOCK", "XDG_", "proxy.invalid"}, hostState...) {
		if strings.Contains(text, leaked) {
			t.Fatalf("the check could reach %q:\n%s", leaked, text)
		}
	}
	network := text[strings.Index(text, "== net\n")+len("== net\n"):]
	for _, want := range []string{"lo\n== memory " + strconv.Itoa(512<<20), "== pids 256", "CapEff:\t0000000000000000"} {
		if !strings.Contains(network, want) {
			t.Fatalf("the check ran with network, limits or capabilities beyond its definition (want %q):\n%s", want, text)
		}
	}
	if len(result.Outputs) != 1 || result.Outputs[0] != "report" || result.Disk == nil || result.LogBytes == 0 || result.SourceBytes == 0 {
		t.Fatalf("the result does not record outputs, sizes and the disk budget: %+v", result)
	}
	if excerpt, _, err := h.runner.Excerpt(request, checks.LogFile, 4096); err != nil || !strings.Contains(excerpt, "probe finished") {
		t.Fatalf("the log tail is not readable through the store: %q %v", excerpt, err)
	}
}

func TestCheckRefusesSharedScratchAndPersistentCaches(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/repo", "verify", checks.Definition{Command: []string{"true"}, Caches: []string{"/cache/build"}})
	noCopy := func(context.Context, string) error { return errors.New("refused check started a source copy") }
	_, err := h.runner.Request(context.Background(), request, noCopy)
	if err == nil || !strings.Contains(err.Error(), "persistent check caches are disabled") {
		t.Fatalf("persistent caches were accepted: %v", err)
	}
	store := filepath.Join(t.TempDir(), "checks")
	scratch := filepath.Join(t.TempDir(), "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	quiet := func(string, string, any) error { return nil }
	runner, err := checks.NewRunner(checks.Options{Store: checks.Store{Dir: store}, Scratch: scratch, Namespace: "ai-crew-proof-" + randomCommit(t)[:8], Charge: quiet, Record: quiet, Replay: func(string, string, string, any) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Close() }()
	request.Definition.Caches = nil
	_, err = runner.Request(context.Background(), request, noCopy)
	if err == nil || !strings.Contains(err.Error(), "must be on a separate filesystem") {
		t.Fatalf("scratch on the evidence filesystem was accepted: %v", err)
	}
}

func TestCheckHasReadOnlyRootAndBoundedTempWithRecordedResult(t *testing.T) {
	h := startCheckHost(t)
	command := `if (echo writable >/etc/check-write) 2>/dev/null; then exit 90; fi
if dd if=/dev/zero of=/tmp/full bs=1M count=257 2>/out/write-error; then exit 91; fi
grep -q 'No space left on device' /out/write-error || exit 92
echo 'temporary write refused' && exit 23`
	request := h.request("example/repo", "verify", checks.Definition{Command: []string{"sh", "-c", command}, MemoryMiB: 512})
	h.start(request)
	result := h.await(request)
	if result.State != checks.StateFailed || result.ExitCode != 23 || result.Disk == nil || h.count("check.finished") != 1 {
		t.Fatalf("the bounded check failed to record its outcome: %+v, %v", result, h.events)
	}
	if output, _, err := h.runner.Excerpt(request, "write-error", 4096); err != nil || !strings.Contains(output, "No space left on device") {
		t.Fatalf("the failed write was not in the stored evidence: %q, %v", output, err)
	}
}

func TestNetworkEnabledChecksUsePasta(t *testing.T) {
	if _, err := exec.LookPath("pasta"); err != nil {
		t.Skip("pasta not available")
	}
	h := startCheckHost(t)
	request := h.request("example/network", "network", checks.Definition{
		Network: true, Command: []string{"sh", "-c", "ls /sys/class/net >/out/interfaces"},
	})
	h.start(request)
	result := h.await(request)
	interfaces, _, err := h.runner.Excerpt(request, "interfaces", 4096)
	if result.State != checks.StatePassed || err != nil || strings.TrimSpace(interfaces) == "lo" {
		t.Fatalf("the approved network did not start: %+v, interfaces %q, err %v", result, interfaces, err)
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
	if status := h.start(request); status.State != checks.StateRunning {
		t.Fatalf("the first request did not start the check: %+v", status)
	}
	for range 20 {
		if status := h.start(request); status.State != checks.StateRunning {
			t.Fatalf("a repeated request did not join the running check: %+v", status)
		}
	}
	first := h.await(request)
	for range 20 {
		if status := h.start(request); status.Result == nil || status.Result.Finished != first.Finished {
			t.Fatalf("a request after the result started another run: %+v", status)
		}
	}
	if h.count("check.queued") != 1 || h.count("check.started") != 1 || h.count("check.finished") != 1 || checkContainers(t) != 0 {
		t.Fatalf("one key ran more than once or left a container: %v", h.events)
	}
}

func TestChecksUseOneHostSlotAndStopAtTheirTimeout(t *testing.T) {
	h := startCheckHost(t)
	first := h.request("example/alpha", "slow", checks.Definition{Command: []string{"sh", "-c", "sleep 3"}})
	second := h.request("example/beta", "next", checks.Definition{Command: []string{"true"}})
	if status := h.start(first); status.State != checks.StateRunning {
		t.Fatalf("the first check did not start: %+v", status)
	}
	noCopy := func(context.Context, string) error { return errors.New("the busy request tried to copy a source") }
	if status, err := h.runner.Request(context.Background(), second, noCopy); err != nil || status.State != checks.StateBusy || status.Execution != "" {
		t.Fatalf("a different repository did not get busy: %+v, %v", status, err)
	}
	if status, err := h.runner.Status(second); err != nil || status.State != checks.StateAbsent {
		t.Fatalf("the busy request was queued: %+v, %v", status, err)
	}
	if result := h.await(first); result.State != checks.StatePassed || checkContainers(t) != 0 {
		t.Fatalf("the first check was not complete before the slot reopened: %+v", result)
	}
	h.start(second)
	if result := h.await(second); result.State != checks.StatePassed {
		t.Fatalf("the next repository could not use the released slot: %+v", result)
	}
	hung := h.request("example/alpha", "hung", checks.Definition{Command: []string{"sh", "-c", "sleep 60"}, TimeoutSeconds: 2})
	h.start(hung)
	result := h.await(hung)
	if result.State != checks.StateError || !strings.Contains(result.Reason, "longer than its 2s budget") || checkContainers(t) != 0 {
		t.Fatalf("a check past its timeout was not stopped and removed: %+v, %d containers", result, checkContainers(t))
	}
	if retry := h.start(hung); retry.Result == nil || retry.Execution != result.Execution {
		t.Fatalf("a check timeout was treated as a host fault: %+v", retry)
	}
}

func TestChecksWithTheSameDefinitionKeepTheirOwnResults(t *testing.T) {
	h := startCheckHost(t)
	dispatch := checks.Definition{Command: []string{"sh", "-c", `[ "$AI_CREW_CHECK" = lint ]`}}
	lint, test := h.request("example/demo", "lint", dispatch), h.request("example/demo", "test", dispatch)
	test.Head = lint.Head
	h.start(lint)
	passed := h.await(lint)
	h.start(test)
	if failed := h.await(test); passed.State != checks.StatePassed || failed.State != checks.StateFailed {
		t.Fatalf("two checks dispatching to different work shared a result: lint %s, test %s", passed.State, failed.State)
	}
}

func TestPreparingChecksDoNotAcknowledgeAnExecution(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/alpha", "verify", checks.Definition{Command: []string{"true"}})
	other := request
	other.Repository = "example/beta"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, checked := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := h.runner.Request(ctx, request, func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
		checked <- err
	}()
	<-started
	noCopy := func(context.Context, string) error { return errors.New("a second source copy started") }
	if status, err := h.runner.Request(ctx, request, noCopy); err != nil || status.State != checks.StatePreparing || status.Execution != "" {
		t.Fatalf("the duplicate acknowledged an execution before admission: %+v, %v", status, err)
	}
	if status, err := h.runner.Status(request); err != nil || status.State != checks.StatePreparing || status.Execution != "" {
		t.Fatalf("status exposed an execution before admission: %+v, %v", status, err)
	}
	if status, err := h.runner.Request(ctx, other, noCopy); err != nil || status.State != checks.StateBusy {
		t.Fatalf("a second repository could prepare concurrently: %+v, %v", status, err)
	}
	cancel()
	if err := <-checked; !errors.Is(err, context.Canceled) {
		t.Fatalf("the original request returned %v after cancellation", err)
	}
	if status, err := h.runner.Status(request); err != nil || status.State != checks.StateAbsent || h.count("check.queued") != 0 {
		t.Fatalf("the canceled preparation was admitted: %+v, %v", status, err)
	}
	if status := h.start(request); status.State != checks.StateRunning || status.Execution == "" {
		t.Fatalf("retry could not start an execution: %+v", status)
	}
	h.await(request)
}

func TestChecksRejectCPUAndMemoryAboveHostCeilings(t *testing.T) {
	h := startCheckHost(t)
	for _, definition := range []checks.Definition{
		{Command: []string{"true"}, CPUs: checks.MaxCPUs + 1},
		{Command: []string{"true"}, MemoryMiB: checks.MaxMemoryMiB + 1},
	} {
		request := h.request("example/alpha", "verify", definition)
		_, err := h.runner.Request(context.Background(), request, func(context.Context, string) error {
			return errors.New("the oversized request tried to copy its source")
		})
		var refusal checks.Refusal
		if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "4096 MiB of memory and 2 CPUs") {
			t.Fatalf("the check did not enforce its host ceiling: %v", err)
		}
		if err := (checks.Set{request.Check: request.Definition}).Validate(); err == nil {
			t.Fatal("approval allowed resource limits above the host ceiling")
		}
	}
}

func TestAStartTheAuditCannotRecordNeverRunsAndCanBeRetried(t *testing.T) {
	h := startCheckHost(t)
	h.refuse = "check.started"
	request := h.request("example/demo", "unrecorded", checks.Definition{Command: []string{"sh", "-c", "echo ran"}})
	h.start(request)
	refused := h.await(request)
	if refused.State != checks.StateError || !strings.Contains(refused.Reason, "did not run") || refused.LogBytes != 0 {
		t.Fatalf("a check ran although its start was not recorded: %+v", refused)
	}
	h.mu.Lock()
	h.refuse = ""
	h.mu.Unlock()
	h.start(request)
	passed := h.await(request)
	if passed.State != checks.StatePassed || passed.Execution == refused.Execution || passed.LogBytes == 0 {
		t.Fatalf("the attempt did not run after the audit became available: %+v", passed)
	}
	retained, err := filepath.Glob(filepath.Join(h.store, "example", "demo", request.Key()+".superseded-*", "result.json"))
	if err != nil || len(retained) != 1 {
		t.Fatalf("retry lost the original attempt: %v %v", retained, err)
	}
}

func TestCheckExit125IsAFailedCheck(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/exit-code", "exit", checks.Definition{Command: []string{"sh", "-c", "exit 125"}})
	h.start(request)
	if result := h.await(request); result.State != checks.StateFailed || result.ExitCode != 125 {
		t.Fatalf("exit 125 was not treated as a check failure: %+v", result)
	}
}

func TestUnfinishedCheckWorkIsKeptAcrossABrokerStop(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "interrupted", checks.Definition{Command: []string{"sh", "-c", "echo before the stop; sleep 30"}})
	started := h.start(request)
	logPath := filepath.Join(h.store, ".work", started.Execution, "log")
	deadline := time.Now().Add(20 * time.Second)
	for {
		log, _ := os.ReadFile(logPath)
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
	kept, _ := filepath.Glob(filepath.Join(h.store, ".unfinished", "*", "log"))
	if len(kept) != 1 || h.count("check.abandoned") != 1 || checkContainers(t) != 0 {
		t.Fatalf("stopping the broker did not keep the running check's log: %v, events %v", kept, h.events)
	}
	if log, _ := os.ReadFile(kept[0]); !strings.Contains(string(log), "before the stop") {
		t.Fatalf("the kept log lost the check's output: %q", log)
	}
	crashed := filepath.Join(h.store, ".work", "crashed-1")
	if err := os.MkdirAll(filepath.Join(crashed, "src"), 0o700); err != nil || os.WriteFile(filepath.Join(crashed, "log"), []byte("written before a crash\n"), 0o600) != nil {
		t.Fatal(err)
	}
	h.open("ai-crew-proof-" + randomCommit(t)[:8])
	if log, err := os.ReadFile(filepath.Join(h.store, ".unfinished", "crashed-1", "log")); err != nil || string(log) != "written before a crash\n" {
		t.Fatalf("a restarted broker did not keep a crashed check's log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.store, ".unfinished", "crashed-1", "src")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the crashed check's source tree was kept: %v", err)
	}
}

func TestCheckRecoveryAfterBrokerCrash(t *testing.T) {
	const child = "AI_CREW_CHECK_CRASH_TEST_STORE"
	namespace := os.Getenv("AI_CREW_CHECK_CRASH_TEST_NAMESPACE")
	if store := os.Getenv(child); store != "" {
		h := &checkHost{t: t, store: store, scratch: os.Getenv("AI_CREW_CHECK_CRASH_TEST_SCRATCH"), image: os.Getenv("AI_CREW_CHECK_CRASH_TEST_IMAGE")}
		h.open(namespace)
		h.start(h.request("example/crash", "running", checks.Definition{Command: []string{"sh", "-c", "echo ready >/out/ready && echo ready; exec sleep 120"}}))
		time.Sleep(3 * time.Minute)
		t.Fatal("test broker did not get stopped")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	h := &checkHost{t: t, image: baseImage(t), store: filepath.Join(t.TempDir(), "checks"), scratch: checkScratch(t)}
	namespace = "ai-crew-crash-" + randomCommit(t)[:12]
	worker := exec.Command(os.Args[0], "-test.run=^TestCheckRecoveryAfterBrokerCrash$")
	worker.Env = append(os.Environ(), child+"="+h.store, "AI_CREW_CHECK_CRASH_TEST_NAMESPACE="+namespace, "AI_CREW_CHECK_CRASH_TEST_IMAGE="+h.image, "AI_CREW_CHECK_CRASH_TEST_SCRATCH="+h.scratch)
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
	deadline := time.Now().Add(30 * time.Second)
	for {
		ready, err := filepath.Glob(filepath.Join(h.store, ".work", "*", "log"))
		if err != nil {
			t.Fatal(err)
		}
		if len(ready) == 1 {
			log, _ := os.ReadFile(ready[0])
			if strings.TrimSpace(string(log)) != "ready" {
				time.Sleep(50 * time.Millisecond)
				if time.Now().Before(deadline) {
					continue
				}
				t.Fatalf("the container did not write its ready marker: %q", log)
			}
			info, err := os.Stat(filepath.Join(h.scratch, filepath.Base(filepath.Dir(ready[0])), "raw", "out"))
			if err != nil {
				t.Fatal(err)
			}
			owner, ok := info.Sys().(*syscall.Stat_t)
			if !ok || owner.Uid == uint32(os.Geteuid()) || owner.Uid == 0 {
				t.Fatalf("check wrote to the host as the broker or host root: %+v", owner)
			}
			break
		}
		if time.Now().After(deadline) {
			_ = worker.Process.Kill()
			_ = worker.Wait()
			t.Fatalf("the container never became ready: %s", &output)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := worker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = worker.Wait()
	containers, err := list()
	if err != nil || len(strings.Fields(string(containers))) != 1 {
		t.Fatalf("expected an orphaned check container after the crash: %q %v", containers, err)
	}
	func() {
		original := h.scratch + "-original"
		if err := os.Rename(h.scratch, original); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Rename(original, h.scratch); err != nil {
				t.Fatal(err)
			}
		}()
		if err := os.Mkdir(h.scratch, 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Remove(h.scratch); err != nil {
				t.Error(err)
			}
		}()
		quiet := func(string, string, any) error { return nil }
		opened, err := checks.NewRunner(checks.Options{
			Store: checks.Store{Dir: h.store}, Scratch: h.scratch, Namespace: namespace,
			Charge: quiet, Record: quiet, Replay: func(run, event, _ string, data any) error {
				t.Errorf("recovery recorded %s before cleaning the original scratch directory", event)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := opened.Close(); err == nil || !strings.Contains(err.Error(), "original scratch directory") {
				t.Errorf("closing the blocked runner lost the recovery failure: %v", err)
			}
		}()
		request := h.request("example/crash", "blocked", checks.Definition{Command: []string{"true"}})
		_, err = opened.Request(context.Background(), request, func(context.Context, string) error {
			t.Error("a blocked runner prepared another check")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "original scratch directory") {
			t.Fatalf("recovery did not refuse new checks after scratch replacement: %v", err)
		}
		attempts, err := filepath.Glob(filepath.Join(h.store, ".work", "*", "attempt.json"))
		if err != nil || len(attempts) != 1 {
			t.Fatalf("blocked recovery did not retain the interrupted attempt: %v, %v", attempts, err)
		}
		if _, err := os.Stat(filepath.Join(original, filepath.Base(filepath.Dir(attempts[0])))); err != nil {
			t.Fatalf("blocked recovery did not retain the interrupted scratch directory: %v", err)
		}
	}()
	h.open(namespace)
	defer func() { _ = h.runner.Close() }()
	containers, err = list()
	preserved, globErr := filepath.Glob(filepath.Join(h.store, ".unfinished", "*", "attempt.json"))
	if err != nil || globErr != nil || len(containers) != 0 || len(preserved) != 1 || h.count("check.abandoned") != 1 {
		t.Fatalf("recovery left containers %q, attempts %v, events %v, errors %v %v", containers, preserved, h.events, err, globErr)
	}
	if _, err := os.Stat(filepath.Join(h.scratch, filepath.Base(filepath.Dir(preserved[0])))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery kept the interrupted scratch workspace: %v", err)
	}
	next := h.request("example/crash", "next", checks.Definition{Command: []string{"true"}})
	h.start(next)
	if result := h.await(next); result.State != checks.StatePassed {
		t.Fatalf("a new check could not use scratch after recovery: %+v", result)
	}

}

func TestASecondRunnerCannotRecoverAnActiveRunnersWork(t *testing.T) {
	h := startCheckHost(t)
	request := h.request("example/demo", "active", checks.Definition{Command: []string{"sh", "-c", "sleep 3; echo finished"}})
	h.start(request)
	deadline := time.Now().Add(20 * time.Second)
	for status, _ := h.runner.Status(request); status.State != checks.StateRunning; status, _ = h.runner.Status(request) {
		if time.Now().After(deadline) {
			t.Fatalf("the check never started: %s", status.State)
		}
		time.Sleep(50 * time.Millisecond)
	}
	quiet := func(string, string, any) error { return nil }
	if second, err := checks.NewRunner(checks.Options{Store: checks.Store{Dir: h.store}, Scratch: h.scratch, Namespace: "ai-crew-proof-" + randomCommit(t)[:8], Charge: quiet, Record: quiet, Replay: func(run, event, _ string, data any) error { return quiet(run, event, data) }}); err == nil {
		_ = second.Close()
		t.Fatal("a second runner opened the check store of an active one")
	}
	if result := h.await(request); result.State != checks.StatePassed {
		t.Fatalf("the active check did not survive a second runner's startup: %+v", result)
	}
}
