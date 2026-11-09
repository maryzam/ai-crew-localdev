package broker_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	server *httptest.Server
	mu     sync.Mutex
	auth   []string
}

func (p *provider) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.auth...)
}

type host struct {
	t        *testing.T
	data     string
	evidence string
	runtime  string
	provider *provider
	daemon   *exec.Cmd
	client   *broker.Client
	podman   string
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
		h.provider.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"ok"}]}`)
	}))
	t.Cleanup(h.provider.server.Close)
	certificate := filepath.Join(base, "provider.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.provider.server.Certificate().Raw})
	if err := os.WriteFile(certificate, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"container) case \"$5\" in missing*) exit 1 ;; esac; echo \"id-$5-$(cat \"" + base + "/instance-$5\" 2>/dev/null) true\" ;;\n" +
		"wait) while [ ! -e \"" + base + "/stopped-$2\" ]; do sleep 0.05; done ;;\n" +
		"*) exit 2 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(h.podman, "podman"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(filepath.Dir(h.podman), "stopped-id-"+container+"-"), nil, 0o600); err != nil {
		h.t.Fatal(err)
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
	if again := h.attach("run-a"); again.SocketDir != registration.SocketDir || again.Placeholders["claude"] != registration.Placeholders["claude"] {
		t.Fatal("re-registering the same run changed its socket or placeholder")
	}
	changed := spec("run-a")
	changed.Repository = "example/other"
	if _, err := h.client.Attach(context.Background(), changed); err == nil {
		t.Fatal("a live run was rebound to another repository")
	}
	client := runClient(registration)
	status, body := post(t, client, "/model/claude/v1/messages", registration.Placeholders["claude"], "application/json", `{"messages":[]}`)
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

func TestRunSocketRefusesAnotherRunsPlaceholder(t *testing.T) {
	h := startHost(t)
	a := h.register("run-a")
	b := h.register("run-b")
	if a.Placeholders["claude"] == b.Placeholders["claude"] || a.SocketDir == b.SocketDir {
		t.Fatal("runs share a placeholder or socket")
	}
	status, _ := post(t, runClient(a), "/model/claude/v1/messages", b.Placeholders["claude"], "application/json", `{}`)
	if status != http.StatusForbidden || len(h.provider.calls()) != 0 {
		t.Fatalf("run A's socket accepted run B's placeholder: %d", status)
	}
}

func TestAuditFailureStopsModelAccessAndNewRuns(t *testing.T) {
	h := startHost(t)
	registration := h.register("run-a")
	if err := os.Chmod(filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile), 0o400); err != nil {
		t.Fatal(err)
	}
	status, _ := post(t, runClient(registration), "/model/claude/v1/messages", registration.Placeholders["claude"], "application/json", `{}`)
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
		if lifecycle = events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)); strings.Contains(eventNames(lifecycle), "run.socket_closed") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var container []evidence.RunEvent
	for _, event := range lifecycle {
		if event.Event == "run.container_bound" || event.Event == "run.socket_closed" {
			container = append(container, event)
		}
	}
	if eventNames(container) != "run.container_bound,run.socket_closed" || !strings.Contains(string(container[0].Data), `"container":"container-a","id":"id-container-a-"`) || !strings.Contains(string(container[1].Data), `"id":"id-container-a-"`) {
		t.Fatalf("lifecycle does not tie the container to the run: %s", eventNames(lifecycle))
	}
	if _, err := h.client.Attach(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("a run whose container stopped was attached again: %v", err)
	}
	if _, err := h.client.Create(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a run whose container stopped was created again: %v", err)
	}
	h.stop()
	if status, _ := post(t, runClient(b), "/model/claude/v1/messages", b.Placeholders["claude"], "application/json", `{}`); status != 0 {
		t.Fatalf("model request succeeded with the broker down: %d", status)
	}
	if len(h.provider.calls()) != 0 {
		t.Fatal("provider was reached with the broker down")
	}
}

func TestRestartedBrokerReattachesTheMountedSocketWithTheSameContext(t *testing.T) {
	h := startHost(t)
	before := h.register("run-a")
	info, err := os.Stat(before.SocketDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err != nil {
		t.Fatal(err)
	}
	if err := h.daemon.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = h.daemon.Wait()
	if _, err := os.Stat(filepath.Join(before.SocketDir, broker.RunSocketName)); !os.IsNotExist(err) {
		t.Fatal("a stopped broker left its run socket")
	}
	h.start()
	changed := spec("run-a")
	changed.Branch = "ai/elsewhere/"
	if _, err := h.client.Attach(context.Background(), changed); err == nil {
		t.Fatal("a restarted broker rebound a run to another branch")
	}
	if _, err := h.client.Create(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a restarted broker created a second run under an existing run ID: %v", err)
	}
	after := h.attach("run-a")
	if err := h.client.BindContainer(context.Background(), "run-a", "container-b"); err == nil {
		t.Fatal("a re-attached run was bound to another container")
	}
	h.replaceContainer("container-a")
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err == nil {
		t.Fatal("a re-attached run was bound to a new container that reuses the old name")
	}
	h.restoreContainer("container-a")
	if err := h.client.BindContainer(context.Background(), "run-a", "container-a"); err != nil {
		t.Fatalf("a re-attached run refused its own container: %v", err)
	}
	again, err := os.Stat(after.SocketDir)
	if err != nil || !os.SameFile(info, again) || after.Placeholders["claude"] != before.Placeholders["claude"] {
		t.Fatal("restart changed the mounted socket directory or the run's placeholder")
	}
	if status, body := post(t, runClient(after), "/model/claude/v1/messages", before.Placeholders["claude"], "application/json", `{}`); status != http.StatusOK {
		t.Fatalf("re-attached run returned %d %s", status, body)
	}
	if status, body := post(t, runClient(after), "/model/codex/backend-api/codex/responses", after.Placeholders["codex"], "application/json", `{}`); status != http.StatusServiceUnavailable || !strings.Contains(body, "ai login codex") {
		t.Fatalf("codex without a host login returned %d %s", status, body)
	}
	audit := events(t, filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile))
	var bound struct {
		Upstreams   map[string]string `json:"upstreams"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := json.Unmarshal(audit[0].Data, &bound); err != nil || bound.Upstreams["claude"] != h.provider.server.URL || !strings.HasPrefix(bound.Credentials["claude"], "generation ") || bound.Credentials["codex"] != "unavailable" {
		t.Fatalf("run.bound does not name the upstream and credential binding: %s", audit[0].Data)
	}
}

func TestRestartedBrokerRefusesRunsWithoutReadableBindingEvidence(t *testing.T) {
	h := startHost(t)
	if _, err := h.client.Attach(context.Background(), spec("run-unknown")); err == nil {
		t.Fatal("a run was attached without ever being registered")
	}
	h.register("run-a")
	h.stop()
	audit, err := os.OpenFile(filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audit.WriteString(`{"time":"2026-01-01T00:00:00Z","event":"run.bound","data":{"spec":"elsewhere"}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := audit.Close(); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(h.evidence, "runs", "run-z")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, evidence.RunFile), []byte(`{"event":"run.started"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	for _, refused := range []func(context.Context, broker.RunSpec) (broker.Registration, error){h.client.Attach, h.client.Create} {
		if _, err := refused(context.Background(), spec("run-a")); err == nil || !strings.Contains(err.Error(), "unreadable") {
			t.Fatalf("a run with an unreadable binding record was bound again: %v", err)
		}
	}
	if _, err := h.client.Create(context.Background(), spec("run-z")); err == nil || !strings.Contains(err.Error(), "no readable binding") {
		t.Fatalf("a run was created over existing run evidence: %v", err)
	}
}
