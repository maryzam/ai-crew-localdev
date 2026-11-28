//go:build integration

package up_test

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	h := &checkHost{t: t, image: baseImage(t), sources: map[string]string{}}
	namespace := "ai-crew-proof-" + randomCommit(t)[:8]
	record := func(run, event string, _ any) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, run+" "+event)
		return nil
	}
	var err error
	if h.runner, err = checks.NewRunner(checks.Options{Store: checks.Store{Dir: filepath.Join(t.TempDir(), "checks")}, Namespace: namespace, Charge: record, Record: record}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.runner.Close()
		volumes, _ := exec.Command("podman", "volume", "ls", "--quiet", "--filter", "name="+namespace).Output()
		for _, volume := range strings.Fields(string(volumes)) {
			_ = exec.Command("podman", "volume", "rm", "--force", volume).Run()
		}
	})
	return h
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

func (h *checkHost) start(request checks.Request) checks.Status {
	h.t.Helper()
	status, err := h.runner.Request(request, func(dest string) error {
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dest, "probe.sh"), []byte(probeScript), 0o755)
	})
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
	h := startCheckHost(t)
	probe := append([]string{"sh", "probe.sh", "/run/ai-crew", "/run/podman/podman.sock", os.Getenv("XDG_RUNTIME_DIR") + "/podman/podman.sock"}, hostState...)
	request := h.request("example/demo", "probe", checks.Definition{Command: probe, MemoryMiB: 512, Pids: 256, CPUs: 1, TimeoutSeconds: 120, Caches: []string{"/cache/build"}})
	h.start(request)
	result := h.await(request)
	text, _, err := h.runner.Excerpt(request, "report", 1<<20)
	if result.State != checks.StatePassed || err != nil {
		t.Fatalf("the probe check did not pass with a report: %+v %v", result, err)
	}
	for _, leaked := range append([]string{hostSecret, "reachable ", "GH_TOKEN", "AWS_", "SSH_AUTH_SOCK", "XDG_"}, hostState...) {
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
	if len(result.Caches) != 1 || result.Caches[0].LastWriter != "" || result.Outputs[0] != "report" || result.LogBytes == 0 || result.SourceBytes == 0 {
		t.Fatalf("the result does not record cache identity, outputs and sizes: %+v", result)
	}
	if excerpt, _, err := h.runner.Excerpt(request, checks.LogFile, 4096); err != nil || !strings.Contains(excerpt, "probe finished") {
		t.Fatalf("the log tail is not readable through the store: %q %v", excerpt, err)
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

func TestChecksQueuePerRepositoryAndStopAtTheirTimeout(t *testing.T) {
	h := startCheckHost(t)
	slow := checks.Definition{Command: []string{"sh", "-c", "sleep 3"}}
	firstA, secondA, firstB := h.request("example/alpha", "slow", slow), h.request("example/alpha", "slow", slow), h.request("example/beta", "slow", slow)
	states := []checks.Status{h.start(firstA), h.start(secondA), h.start(firstB)}
	if states[0].State != checks.StateRunning || states[1].State != checks.StateQueued || states[1].Position != 1 || states[2].State != checks.StateRunning {
		t.Fatalf("checks did not queue per repository: %+v", states)
	}
	a1, a2, b1 := h.await(firstA), h.await(secondA), h.await(firstB)
	if a2.Started.Before(a1.Finished) || !b1.Started.Before(a1.Finished) {
		t.Fatalf("two checks of one repository overlapped or another repository waited: a1 %s-%s, a2 %s, b1 %s", a1.Started, a1.Finished, a2.Started, b1.Started)
	}
	hung := h.request("example/alpha", "hung", checks.Definition{Command: []string{"sh", "-c", "sleep 60"}, TimeoutSeconds: 2})
	h.start(hung)
	if result := h.await(hung); result.State != checks.StateError || !strings.Contains(result.Reason, "longer than its 2s budget") || checkContainers(t) != 0 {
		t.Fatalf("a check past its timeout was not stopped and removed: %+v, %d containers", result, checkContainers(t))
	}
}
