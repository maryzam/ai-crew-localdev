package broker_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/wirecapture"
)

const hostToken = "sk-ant-oat01-host-only-credential-0123456789abcdef"

var aiBinary string

func TestMain(m *testing.M) {
	if slices.Contains(os.Args[1:], "app-server") {
		os.Exit(fakeAppServer())
	}
	dir, err := os.MkdirTemp("", "ai-broker-bin-")
	if err != nil {
		panic(err)
	}
	aiBinary = filepath.Join(dir, "ai")
	if out, err := exec.Command("go", "build", "-o", aiBinary, "../../../cmd/ai").CombinedOutput(); err != nil {
		panic(fmt.Sprintf("build ai: %v\n%s", err, out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type provider struct {
	server  *httptest.Server
	mu      sync.Mutex
	auth    []string
	refusal *refusal
}

type refusal struct {
	header map[string]string
	body   string
}

func (p *provider) refuse(with *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refusal = with
}

func (p *provider) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.auth...)
}

type collector struct {
	server *httptest.Server
	mu     sync.Mutex
	status int
	posted []string
}

func (c *collector) answer(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

func (c *collector) received(status int, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, batch := range c.posted {
		if strings.HasPrefix(batch, strconv.Itoa(status)+" ") && strings.Contains(batch, name) {
			return true
		}
	}
	return false
}

func startCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{status: http.StatusOK}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		status := c.status
		c.posted = append(c.posted, strconv.Itoa(status)+" "+r.URL.Path+" "+string(body))
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(c.server.Close)
	_, port, _ := net.SplitHostPort(c.server.Listener.Addr().String())
	t.Setenv("AI_CREW_PHOENIX_COLLECTOR_PORT", port)
	return c
}

type host struct {
	t         *testing.T
	collector *collector
	data      string
	evidence  string
	runtime   string
	provider  *provider
	daemon    *exec.Cmd
	client    *broker.Client
	podman    string
}

func startHost(t *testing.T) *host {
	t.Helper()
	base, err := os.MkdirTemp("", "aib-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	h := &host{t: t, data: filepath.Join(base, "data"), runtime: filepath.Join(base, "rt"), podman: filepath.Join(base, "bin")}
	h.evidence = filepath.Join(h.data, "ai-crew", "evidence")
	for _, dir := range []string{h.data, h.runtime, h.podman, filepath.Join(base, "config")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.provider = &provider{}
	h.provider.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.provider.mu.Lock()
		h.provider.auth = append(h.provider.auth, r.Header.Get("Authorization"))
		refused := h.provider.refusal
		h.provider.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if refused != nil {
			for name, value := range refused.header {
				w.Header().Set(name, value)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, refused.body)
			return
		}
		_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"ok"}]}`)
	}))
	t.Cleanup(h.provider.server.Close)
	certificate := filepath.Join(base, "provider.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.provider.server.Certificate().Raw})
	if err := os.WriteFile(certificate, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncd \"" + base + "\"\n[ \"$1\" = --remote=false ] && shift 2\ncase \"$1\" in\n" +
		"container) [ \"$2\" = exists ] && exit 1; case \"$6\" in missing*) echo \"Error: no such container $6\" >&2; exit 125 ;; esac\n" +
		"  [ -e \"removed-$6\" ] && { echo \"Error: no such container \\\"$6\\\"\" >&2; exit 125; }\n" +
		"  [ -e inspect-fails ] && { echo \"Error: database is locked\" >&2; exit 125; }\n" +
		"  id=\"id-$6-$(cat \"instance-$6\" 2>/dev/null)\"; started=$(cat \"started-$6\" 2>/dev/null || echo 1000000000); running=true\n" +
		"  [ -e \"down-$6\" ] && running=false\n" +
		"  echo \"$id $running $started\"\n" +
		"  [ -e \"restart-after-inspect-$6\" ] && { rm \"restart-after-inspect-$6\"; : >\"died-$id-$started\"; echo 2000000000 >\"started-$6\"; }\n" +
		"  exit 0 ;;\n" +
		"events) id=\"${5#container=}\"; since=$(echo \"$3\" | tr -d .); since=${since#\"${since%%[!0]*}\"}\n" +
		"  [ -e events-fail ] && { echo \"Error: cannot read the journal\" >&2; exit 125; }\n" +
		"  while [ -e hold-events ] || [ ! -e \"died-$id-$since\" ]; do sleep 0.05; done; echo died ;;\n" +
		"wait) name=\"${2#id-}\"; name=\"${name%-*}\"; while [ ! -e \"down-$name\" ]; do sleep 0.05; done ;;\n" +
		"info) if [ -e no-events ]; then echo none; else echo file; fi ;;\n" +
		"create) while [ \"$#\" -gt 1 ]; do case \"$1\" in --name) id=${2#ai-crew-check-} ;; --volume) case \"$2\" in *:/src:Z) src=${2%:/src:Z} ;; *:/out:Z) out=${2%:/out:Z} ;; esac ;; esac; shift; done; " +
		"printf '%s\\n' \"$src\" \"$out\" >\"check-$id\"; echo \"$id\" ;;\n" +
		"inspect) { read -r src; read -r out; } <\"check-$5\"; " +
		"printf '{\"HostConfig\":{\"PidMode\":\"private\",\"IpcMode\":\"private\",\"UTSMode\":\"private\",\"NetworkMode\":\"none\"},\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"%s\",\"Destination\":\"/src\"},{\"Type\":\"bind\",\"Source\":\"%s\",\"Destination\":\"/out\"}]}' \"$src\" \"$out\" ;;\n" +
		"start) while [ -e hold-checks ]; do sleep 0.05; done ;;\n" +
		"ps) [ -e ps-fails ] && { echo \"Error: database is locked\" >&2; exit 125; }; exit 0 ;;\n" +
		"rm|kill) ;;\n" +
		"unshare) shift; [ \"$1\" = chown ] || \"$@\" ;;\n" +
		"*) echo \"unexpected podman $*\" >&2; exit 2 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(h.podman, "podman"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h.collector = startCollector(t)
	t.Setenv("XDG_DATA_HOME", h.data)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_RUNTIME_DIR", h.runtime)
	t.Setenv("AI_CREW_CLAUDE_UPSTREAM", h.provider.server.URL)
	t.Setenv("SSL_CERT_FILE", certificate)
	t.Setenv("PATH", h.podman+string(os.PathListSeparator)+os.Getenv("PATH"))
	h.publishClaudeLogin()
	h.client, err = broker.Dial()
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	return h
}

func (h *host) stopContainer(container string) {
	h.t.Helper()
	for _, marker := range []string{"down-" + container, "died-id-" + container + "--1000000000"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), marker), nil, 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *host) replaceContainer(container string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), "instance-"+container), []byte("recreated"), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) restoreContainer(container string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(filepath.Dir(h.podman), "instance-"+container)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) start() {
	h.t.Helper()
	h.daemon = exec.Command(aiBinary, "broker")
	h.daemon.Stdout, h.daemon.Stderr = os.Stderr, os.Stderr
	h.daemon.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := h.daemon.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(h.stop)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", filepath.Join(h.runtime, "ai-crew", broker.ControlSocketName)); err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("broker did not start")
}

func (h *host) stop() {
	if h.daemon != nil && h.daemon.ProcessState == nil {
		_ = h.daemon.Process.Kill()
		_ = h.daemon.Wait()
	}
}

func (h *host) publishClaudeLogin() {
	h.t.Helper()
	generation := randomHex(h.t, 8)
	dir := filepath.Join(h.data, "ai-crew", "broker", "login", "claude", generation)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	for current := dir; current != h.data; current = filepath.Dir(current) {
		if err := os.Chmod(current, 0o700); err != nil {
			h.t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(hostToken+"\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(hostToken + "\n"))
	if err := os.MkdirAll(h.evidence, 0o700); err != nil {
		h.t.Fatal(err)
	}
	record, _ := json.Marshal(map[string]any{"time": time.Now().UTC(), "agent": "claude", "decision": "credential_published", "generation": generation, "credential_sha256": hex.EncodeToString(digest[:]), "duration_ms": 0})
	if err := os.WriteFile(filepath.Join(h.evidence, "custody.jsonl"), append(record, '\n'), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) register(run string) broker.Registration {
	h.t.Helper()
	registration, err := h.client.Create(context.Background(), spec(run))
	if err != nil {
		h.t.Fatal(err)
	}
	return registration
}

func (h *host) attach(run string) broker.Registration {
	h.t.Helper()
	registration, err := h.client.Attach(context.Background(), spec(run))
	if err != nil {
		h.t.Fatal(err)
	}
	return registration
}

func spec(run string) broker.RunSpec {
	return broker.RunSpec{Run: run, Task: "check", Project: "demo", Repository: "example/demo", Branch: "ai/check/", EgressMode: "open", Agents: map[string]string{"claude": "2.1.302", "codex": "0.163.0"}}
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(value)
}

func runClient(registration broker.Registration) *http.Client {
	socket := filepath.Join(registration.SocketDir, broker.RunSocketName)
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
}

func post(t *testing.T, client *http.Client, path, placeholder, contentType, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://run"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", contentType)
	if placeholder != "" {
		request.Header.Set("Authorization", "Bearer "+placeholder)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(data)
}

func events(t *testing.T, path string) []evidence.RunEvent {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []evidence.RunEvent
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var event evidence.RunEvent
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		out = append(out, event)
	}
	return out
}

func eventNames(list []evidence.RunEvent) string {
	names := make([]string, len(list))
	for i, event := range list {
		names[i] = event.Event
	}
	return strings.Join(names, ",")
}

func TestRunSocketServesModelsAndTelemetryUnderHostAuthority(t *testing.T) {
	h := startHost(t)
	registration := h.register("run-a")
	if _, err := h.client.Create(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second run was created under an existing run ID: %v", err)
	}
	if again := h.attach("run-a"); again.SocketDir != registration.SocketDir {
		t.Fatal("re-attaching the same run changed its socket")
	}
	changed := spec("run-a")
	changed.Repository = "example/other"
	if _, err := h.client.Attach(context.Background(), changed); err == nil || errors.Is(err, broker.ErrRunEnded) {
		t.Fatal("a live run was rebound to another repository")
	}
	client := runClient(registration)
	status, body := post(t, client, "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{"messages":[]}`)
	if status != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("model request returned %d %s", status, body)
	}
	if calls := h.provider.calls(); len(calls) != 1 || calls[0] != "Bearer "+hostToken {
		t.Fatalf("provider saw %v", calls)
	}
	logs := `{"resourceLogs":[{"resource":{"attributes":[{"key":"ai.run.id","value":{"stringValue":"run-b"}}]},"scopeLogs":[]}]}`
	if status, body := post(t, client, "/otlp/claude/v1/logs", "", "application/json", logs); status != http.StatusOK {
		t.Fatalf("telemetry returned %d %s", status, body)
	}
	telemetry, err := os.ReadFile(filepath.Join(h.evidence, "runs", "run-a", evidence.TelemetryFile))
	if err != nil || !strings.Contains(string(telemetry), `"stringValue":"run-a"`) || strings.Contains(string(telemetry), "run-b") {
		t.Fatalf("telemetry was not stamped with the socket's run: %s, %v", telemetry, err)
	}
	audit := events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile))
	if eventNames(audit) != "run.bound,model.claude,model.claude" {
		t.Fatalf("audit = %s", eventNames(audit))
	}
	root, err := evidence.Open(h.evidence)
	if err != nil {
		t.Fatal(err)
	}
	h.stop()
	summary, err := wirecapture.Summarize(root, "run-a")
	if err != nil || summary.Exchanges != 1 || summary.Failed != 0 {
		t.Fatalf("wire capture %+v, %v", summary, err)
	}
	for _, path := range []string{filepath.Join(h.evidence, "runs", "run-a")} {
		_ = filepath.Walk(path, func(file string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				if data, _ := os.ReadFile(file); bytes.Contains(data, []byte(hostToken)) {
					t.Errorf("%s stores the host credential", file)
				}
			}
			return nil
		})
	}
}

func TestRunSocketRefusesTokensOtherThanThePlaceholder(t *testing.T) {
	h := startHost(t)
	a := h.register("run-a")
	if b := h.register("run-b"); a.SocketDir == b.SocketDir {
		t.Fatal("runs share a socket")
	}
	for _, forged := range []string{"", "sk-ant-oat01-forged", hostToken} {
		if status, _ := post(t, runClient(a), "/model/claude/v1/messages", forged, "application/json", `{}`); status != http.StatusForbidden {
			t.Fatalf("the run socket accepted %q instead of the placeholder: %d", forged, status)
		}
	}
	if len(h.provider.calls()) != 0 {
		t.Fatal("a request without the placeholder reached the provider")
	}
}

func TestAuditFailureStopsModelAccessAndNewRuns(t *testing.T) {
	h := startHost(t)
	registration := h.register("run-a")
	if err := os.Chmod(filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile), 0o400); err != nil {
		t.Fatal(err)
	}
	status, _ := post(t, runClient(registration), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{}`)
	if status != http.StatusServiceUnavailable || len(h.provider.calls()) != 0 {
		t.Fatalf("model access continued without durable audit: %d", status)
	}
	if _, err := h.client.Create(context.Background(), spec("run-b")); err == nil || !strings.Contains(err.Error(), "audit") {
		t.Fatalf("broker accepted a new run after audit failed: %v", err)
	}
}

func TestModelAccessStopsWithBrokerAndSocketClosesWithContainer(t *testing.T) {
	h := startHost(t)
	a := h.register("run-a")
	b := h.register("run-b")
	if err := h.client.BindContainer(context.Background(), "run-a", "missing-a"); err == nil {
		t.Fatal("a run was bound to a container that is not running")
	}
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err != nil {
		t.Fatal(err)
	}
	if err := h.client.BindContainer(context.Background(), "run-a", "container-other"); err == nil {
		t.Fatal("a bound run was rebound to another container")
	}
	h.replaceContainer("container-a")
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err == nil {
		t.Fatal("a bound run was rebound to a new container that reuses the old name")
	}
	h.restoreContainer("container-a")
	h.stopContainer("container-a")
	socket := filepath.Join(a.SocketDir, broker.RunSocketName)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socket); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatal("run socket outlived its container")
	}
	deadline = time.Now().Add(5 * time.Second)
	var lifecycle []evidence.RunEvent
	for time.Now().Before(deadline) {
		if lifecycle = events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)); strings.Contains(eventNames(lifecycle), "run.ended") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var container []evidence.RunEvent
	for _, event := range lifecycle {
		if event.Event == "run.container_bound" || event.Event == "run.ended" {
			container = append(container, event)
		}
	}
	if eventNames(container) != "run.container_bound,run.ended" || !strings.Contains(string(container[0].Data), `"container":"container-a","id":"id-container-a-"`) || !strings.Contains(string(container[1].Data), `"id":"id-container-a-"`) {
		t.Fatalf("lifecycle does not tie the container to the run: %s", eventNames(lifecycle))
	}
	if _, err := h.client.Attach(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("a run whose container stopped was attached again: %v", err)
	}
	if _, err := h.client.Create(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a run whose container stopped was created again: %v", err)
	}
	h.stop()
	if status, _ := post(t, runClient(b), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{}`); status != 0 {
		t.Fatalf("model request succeeded with the broker down: %d", status)
	}
	if len(h.provider.calls()) != 0 {
		t.Fatal("provider was reached with the broker down")
	}
}

func (h *host) bound(run, container string) broker.Registration {
	h.t.Helper()
	registration := h.register(run)
	if err := h.client.BindContainer(context.Background(), run, container); err != nil {
		h.t.Fatal(err)
	}
	return registration
}

func (h *host) restart(signal syscall.Signal, group bool) {
	h.t.Helper()
	target := h.daemon.Process.Pid
	if group {
		target = -target
	}
	if err := syscall.Kill(target, signal); err != nil {
		h.t.Fatal(err)
	}
	_ = h.daemon.Wait()
	h.start()
}

func TestRestartedBrokerRebindsARunOnlyToItsRecordedRunningContainer(t *testing.T) {
	h := startHost(t)
	before := h.bound("run-a", "container-a")
	h.restart(syscall.SIGTERM, false)
	failing := filepath.Join(filepath.Dir(h.podman), "inspect-fails")
	if err := os.WriteFile(failing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Attach(context.Background(), spec("run-a")); err == nil || errors.Is(err, broker.ErrRunEnded) {
		t.Fatalf("a run was rebound or ended without confirming its container: %v", err)
	}
	if err := os.Remove(failing); err != nil {
		t.Fatal(err)
	}
	if status, _ := post(t, runClient(before), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{}`); status != 0 {
		t.Fatalf("a run was served before anything attached to it: %d", status)
	}
	after := h.attach("run-a")
	if after.SocketDir != before.SocketDir {
		t.Fatal("a rebound run moved its socket away from the mounted directory")
	}
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err != nil {
		t.Fatalf("a rebound run refused its own container: %v", err)
	}
	if status, body := post(t, runClient(after), "/model/claude/v1/messages", broker.Placeholder("claude"), "application/json", `{}`); status != http.StatusOK {
		t.Fatalf("a rebound run did not reach the model proxy: %d %s", status, body)
	}
	audit := events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile))
	var lifecycle []evidence.RunEvent
	for _, event := range audit {
		if strings.HasPrefix(event.Event, "run.") {
			lifecycle = append(lifecycle, event)
		}
	}
	if eventNames(lifecycle) != "run.bound,run.container_bound,run.broker_disconnected,run.broker_rebound" || !strings.Contains(string(lifecycle[2].Data), `"broker stopped"`) {
		t.Fatalf("the audit does not record the broker leaving and rebinding the run: %s", eventNames(lifecycle))
	}
	for _, event := range []evidence.RunEvent{lifecycle[0], lifecycle[3]} {
		var bound struct {
			Upstreams   map[string]string `json:"upstreams"`
			Credentials map[string]string `json:"credentials"`
		}
		if err := json.Unmarshal(event.Data, &bound); err != nil || bound.Upstreams["claude"] != h.provider.server.URL || !strings.HasPrefix(bound.Credentials["claude"], "generation ") || bound.Credentials["codex"] != "unavailable" {
			t.Fatalf("%s does not name the upstream and credential binding: %s", event.Event, event.Data)
		}
	}
}

func TestLostContainerWatchOrInterruptNeverEndsARunWhoseContainerStillRuns(t *testing.T) {
	h := startHost(t)
	registration := h.bound("run-a", "container-a")
	if out, err := exec.Command("pkill", "-INT", "-f", filepath.Join(h.podman, "podman")+" events --since 1.000000000 --filter container=id-container-a-").CombinedOutput(); err != nil {
		t.Fatalf("interrupt the container watch: %v %s", err, out)
	}
	audit := filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(eventNames(events(t, audit)), "run.broker_disconnected") {
		time.Sleep(20 * time.Millisecond)
	}
	if names := eventNames(events(t, audit)); names != "run.bound,run.container_bound,run.broker_disconnected" {
		t.Fatalf("a lost container watch did not leave the run resumable: %s", names)
	}
	if h.attach("run-a").SocketDir != registration.SocketDir {
		t.Fatal("the resumed run moved its socket")
	}
	h.restart(syscall.SIGINT, true)
	h.attach("run-a")
	if names := eventNames(events(t, audit)); strings.Contains(names, "run.ended") {
		t.Fatalf("a terminal interrupt ended a run whose container still runs: %s", names)
	}
}

func TestRebindEndsARunWhoseContainerRestartsDuringActivation(t *testing.T) {
	h := startHost(t)
	h.bound("run-a", "container-a")
	h.restart(syscall.SIGTERM, false)
	hold := filepath.Join(filepath.Dir(h.podman), "hold-events")
	for _, marker := range []string{hold, filepath.Join(filepath.Dir(h.podman), "restart-after-inspect-container-a")} {
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	registration := h.attach("run-a")
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	audit := filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.HasSuffix(eventNames(events(t, audit)), "run.ended") {
		time.Sleep(20 * time.Millisecond)
	}
	if names := eventNames(events(t, audit)); names != "run.bound,run.container_bound,run.broker_disconnected,run.broker_rebound,run.ended" {
		t.Fatalf("a container restarted during rebind kept its run: %s", names)
	}
	if _, err := os.Stat(filepath.Join(registration.SocketDir, broker.RunSocketName)); !os.IsNotExist(err) {
		t.Fatal("the run socket outlived the container incarnation it was bound to")
	}
	if _, err := h.client.Attach(context.Background(), spec("run-a")); !errors.Is(err, broker.ErrRunEnded) {
		t.Fatalf("a run whose container restarted was attached again: %v", err)
	}
}

func TestRunsNeedAContainerEventLogAndTheirWatchesDieWithTheBroker(t *testing.T) {
	h := startHost(t)
	marker := filepath.Join(filepath.Dir(h.podman), "no-events")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.register("run-a")
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err == nil || !strings.Contains(err.Error(), "events_logger") {
		t.Fatalf("a container was bound without an event log to watch it: %v", err)
	}
	if names := eventNames(events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile))); strings.Contains(names, "run.container_bound") {
		t.Fatalf("a refused binding was recorded: %s", names)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err != nil {
		t.Fatal(err)
	}
	watcher := filepath.Join(h.podman, "podman") + " events"
	if err := exec.Command("pgrep", "-f", watcher).Run(); err != nil {
		t.Fatal("no container watch is running")
	}
	if err := h.daemon.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = h.daemon.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for exec.Command("pgrep", "-f", watcher).Run() == nil {
		if time.Now().After(deadline) {
			t.Fatal("a container watch outlived its killed broker")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestALostContainerWatchRecordsWhyItWasLost(t *testing.T) {
	h := startHost(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), "events-fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.bound("run-a", "container-a")
	audit := filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.HasSuffix(eventNames(events(t, audit)), "run.broker_disconnected") {
		time.Sleep(20 * time.Millisecond)
	}
	lifecycle := events(t, audit)
	if last := lifecycle[len(lifecycle)-1]; last.Event != "run.broker_disconnected" || !strings.Contains(string(last.Data), "cannot read the journal") {
		t.Fatalf("a lost watch did not record its cause: %s %s", last.Event, last.Data)
	}
}

func TestRestartedBrokerEndsRunsItCannotSafelyRebind(t *testing.T) {
	h := startHost(t)
	mark := func(name string) {
		if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), name), []byte("2"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(run string){
		"replaced container":  func(run string) { h.replaceContainer("container-" + run) },
		"restarted container": func(run string) { mark("started-container-" + run) },
		"removed container":   func(run string) { mark("removed-container-" + run) },
		"duplicate binding": func(run string) {
			audit := filepath.Join(h.evidence, "runs", run, evidence.AuditFile)
			data, err := os.ReadFile(audit)
			if err != nil {
				t.Fatal(err)
			}
			first, _, _ := bytes.Cut(data, []byte("\n"))
			if err := os.WriteFile(audit, append(data, append(first, '\n')...), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"stopped container": func(run string) { h.stopContainer("container-" + run) },
		"unreadable audit": func(run string) {
			file, err := os.OpenFile(filepath.Join(h.evidence, "runs", run, evidence.AuditFile), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = file.WriteString(`{"event":"run.container_bound","data":{}}` + "\n")
			_ = file.Close()
		},
		"changed context": func(string) {},
		"no container":    func(string) {},
		"retired version": func(string) {},
	}
	requested := map[string]func(broker.RunSpec) broker.RunSpec{
		"changed context": func(s broker.RunSpec) broker.RunSpec { s.Branch = "ai/other/"; return s },
		"retired version": func(s broker.RunSpec) broker.RunSpec { s.Agents = map[string]string{"claude": "2.0.0"}; return s },
	}
	runs := map[string]string{}
	for name := range cases {
		run := "run-" + strings.ReplaceAll(name, " ", "-")
		runs[name] = run
		if name == "no container" {
			h.register(run)
			continue
		}
		original := spec(run)
		if name == "retired version" {
			original = requested[name](original)
		}
		if _, err := h.client.Create(context.Background(), original); err != nil {
			t.Fatal(err)
		}
		if err := h.client.BindContainer(context.Background(), run, "container-"+run); err != nil {
			t.Fatal(err)
		}
	}
	h.restart(syscall.SIGTERM, false)
	for name, tamper := range cases {
		run := runs[name]
		tamper(run)
		request := spec(run)
		if change, ok := requested[name]; ok {
			request = change(request)
		}
		for range 2 {
			if _, err := h.client.Attach(context.Background(), request); !errors.Is(err, broker.ErrRunEnded) {
				t.Fatalf("%s: the broker rebound a run it cannot vouch for: %v", name, err)
			}
		}
		names := eventNames(events(t, filepath.Join(h.evidence, "runs", run, evidence.AuditFile)))
		if strings.Count(names, "run.ended") != 1 || !strings.HasSuffix(names, ",run.ended") {
			t.Fatalf("%s: the refused run was not ended exactly once: %s", name, names)
		}
	}
}

func TestRunIDsAreCreatedOnceAndNeverReused(t *testing.T) {
	h := startHost(t)
	if _, err := h.client.Attach(context.Background(), spec("run-unknown")); !errors.Is(err, broker.ErrRunEnded) {
		t.Fatalf("a run was attached without ever being registered: %v", err)
	}
	orphan := filepath.Join(h.evidence, "runs", "run-z")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, evidence.RunFile), []byte(`{"event":"run.started"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Create(context.Background(), spec("run-z")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a run was created over existing run evidence: %v", err)
	}
}
