//go:build integration

package up_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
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
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
)

const (
	hostToken   = "sk-ant-oat01-host-only-credential-0123456789abcdef"
	hostSecret  = "host-only-operator-secret"
	modelAnswer = "AI_CREW_MODEL_OK"
	githubToken = "ghs_fake_read_token_for_the_run"
	toolPrompt  = "RUN_THE_SCRIPTED_TOOL"
	toolCall    = "toolu_scripted_up_1"
	toolCommand = "echo ran-without-approval >/tmp/scripted-tool-marker"

	awsSessionSecret = "fake-secret-access-key-for-the-run"
)

type scriptedModel struct {
	server *httptest.Server
	mu     sync.Mutex
	auth   []string
	refuse func(body []byte) (reset string, refused bool)
	bodies [][]byte

	finalRefusals bool
	codex         codexScript
}

func (m *scriptedModel) requests() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]byte(nil), m.bodies...)
}

func (m *scriptedModel) calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.auth...)
}

func newScriptedModel(t *testing.T) *scriptedModel {
	model := &scriptedModel{}
	model.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model.mu.Lock()
		model.auth = append(model.auth, r.Header.Get("Authorization"))
		model.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/responses") {
			model.answerCodex(w, r, body)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":1,"data":[]}`)
			return
		}
		model.mu.Lock()
		model.bodies = append(model.bodies, body)
		refuse := model.refuse
		model.mu.Unlock()
		if refuse != nil {
			if reset, refused := refuse(body); refused {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
				if reset != "" {
					w.Header().Set("anthropic-ratelimit-unified-reset", reset)
				}
				if model.finalRefusals {
					w.Header().Set("x-should-retry", "false")
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"`+limitBodyText+`"}}`)
				return
			}
		}
		usage := map[string]any{"input_tokens": 12, "output_tokens": 6, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}
		if !bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_up", "type": "message", "role": "assistant", "model": "scripted", "content": []any{map[string]any{"type": "text", "text": modelAnswer}}, "stop_reason": "end_turn", "usage": usage})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(name string, payload any) {
			data, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
		}
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_up", "type": "message", "role": "assistant", "model": "scripted", "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}})
		if bytes.Contains(body, []byte(toolPrompt)) && !bytes.Contains(body, []byte(`"tool_use_id":"`+toolCall+`"`)) {
			command, _ := json.Marshal(map[string]string{"command": toolCommand})
			event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": toolCall, "name": "Bash", "input": map[string]any{}}})
			event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(command)}})
			event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 6}})
			event("message_stop", map[string]any{"type": "message_stop"})
			return
		}
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": modelAnswer}})
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 6}})
		event("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(model.server.Close)
	return model
}

type operator struct {
	t        *testing.T
	ai       string
	env      []string
	data     string
	config   string
	evidence string
	checkout string
	model    *scriptedModel
	phoenix  string
}

func unusedPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

func newOperator(t *testing.T) *operator {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	base, err := os.MkdirTemp("", "aiup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("podman", "unshare", "rm", "-rf", base).Run(); _ = os.RemoveAll(base) })
	o := &operator{t: t, ai: filepath.Join(base, "bin", "ai"), data: filepath.Join(base, "data"), checkout: filepath.Join(base, "demo"), model: newScriptedModel(t)}
	o.evidence = filepath.Join(o.data, "ai-crew", "evidence")
	o.config = filepath.Join(base, "config")
	build := exec.Command("go", "build", "-o", o.ai, "../../../cmd/ai")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build ai: %v\n%s", err, out)
	}
	podman, err := exec.LookPath("podman")
	if err != nil {
		t.Fatal(err)
	}
	var restore []string
	for _, name := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			restore = append(restore, name+"="+value)
		} else {
			restore = append(restore, "-u", name)
		}
	}
	wrapper := "#!/bin/sh\nexec env " + strings.Join(restore, " ") + " " + podman + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(base, "bin", "podman"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	hostAWS := "#!/bin/sh\nidentity=\"\"\nwhile [ $# -gt 0 ]; do [ \"$1\" = --source-identity ] && identity=\"$2\"; shift; done\n" +
		"echo \"{\\\"Credentials\\\":{\\\"AccessKeyId\\\":\\\"ASIAFAKEKEY\\\",\\\"SecretAccessKey\\\":\\\"" + awsSessionSecret + "\\\",\\\"SessionToken\\\":\\\"fake-session-token\\\",\\\"Expiration\\\":\\\"$(date -u -d '+15 minutes' +%Y-%m-%dT%H:%M:%S+00:00)\\\"},\\\"AssumedRoleUser\\\":{\\\"Arn\\\":\\\"arn:aws:sts::123456789012:assumed-role/reader/ai-crew-$identity\\\"},\\\"SourceIdentity\\\":\\\"$identity\\\"}\"\n"
	if err := os.WriteFile(filepath.Join(base, "bin", "aws"), []byte(hostAWS), 0o755); err != nil {
		t.Fatal(err)
	}
	certificate := filepath.Join(base, "model.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.model.server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{o.data, filepath.Join(base, "config"), filepath.Join(base, "rt"), o.checkout} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	o.env = append(os.Environ(), "XDG_DATA_HOME="+o.data, "XDG_CONFIG_HOME="+filepath.Join(base, "config"), "XDG_RUNTIME_DIR="+filepath.Join(base, "rt"),
		"PATH="+filepath.Join(base, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"AI_CREW_CLAUDE_UPSTREAM="+o.model.server.URL, "AI_CREW_CODEX_UPSTREAM="+o.model.server.URL, "SSL_CERT_FILE="+certificate, "AI_CREW_GITHUB_API="+o.installGitHubApp(),
		"AI_CREW_GITHUB_REMOTE=file://"+filepath.Join(base, "remote"), "AI_CREW_PHOENIX_PORT="+unusedPort(t), "AI_CREW_PHOENIX_COLLECTOR_PORT="+unusedPort(t))
	o.phoenix = "http://127.0.0.1:" + strings.TrimPrefix(o.env[len(o.env)-2], "AI_CREW_PHOENIX_PORT=")
	o.env = append(o.env, "SSH_AUTH_SOCK="+filepath.Join(base, hostSecret+"-agent.sock"), "AWS_ACCESS_KEY_ID="+hostSecret+"-aws-key", "AWS_SECRET_ACCESS_KEY="+hostSecret+"-aws-secret", "GH_TOKEN="+hostSecret+"-gh", "GITHUB_TOKEN="+hostSecret+"-github")
	o.publishClaudeLogin()
	if out, err := exec.Command("git", "init", "-q", o.checkout).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Cleanup(o.cleanup)
	return o
}

func (o *operator) installGitHubApp() string {
	o.t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":7,"permissions":{"metadata":"read","contents":"write"}}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		var asked struct {
			Permissions map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": githubToken, "expires_at": time.Now().Add(time.Hour).UTC(), "permissions": asked.Permissions, "repositories": []map[string]string{{"full_name": "example/demo"}}})
	}))
	o.t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		o.t.Fatal(err)
	}
	dir := filepath.Join(o.config, "ai-crew")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		o.t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "github-app.pem")
	settings, _ := json.Marshal(map[string]string{"app_id": "4242", "private_key": keyPath})
	for path, content := range map[string][]byte{keyPath: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), filepath.Join(dir, "github-app.json"): settings} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			o.t.Fatal(err)
		}
	}
	return server.URL
}

func (o *operator) run(args ...string) (string, error) {
	cmd := exec.Command(o.ai, args...)
	cmd.Dir, cmd.Env = o.checkout, o.env
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%v: %s", err, errOut.String())
	}
	return out.String(), nil
}

func (o *operator) publishClaudeLogin() {
	o.t.Helper()
	value := make([]byte, 8)
	_, _ = rand.Read(value)
	generation := hex.EncodeToString(value)
	dir := filepath.Join(o.data, "ai-crew", "broker", "login", "claude", generation)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		o.t.Fatal(err)
	}
	for current := dir; current != o.data; current = filepath.Dir(current) {
		_ = os.Chmod(current, 0o700)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(hostToken+"\n"), 0o600); err != nil {
		o.t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(hostToken + "\n"))
	_ = os.MkdirAll(o.evidence, 0o700)
	record, _ := json.Marshal(map[string]any{"time": time.Now().UTC(), "agent": "claude", "decision": "credential_published", "generation": generation, "credential_sha256": hex.EncodeToString(digest[:]), "duration_ms": 0})
	if err := os.WriteFile(filepath.Join(o.evidence, "custody.jsonl"), append(record, '\n'), 0o600); err != nil {
		o.t.Fatal(err)
	}
}

func (o *operator) containers() []string {
	root, err := filepath.EvalSymlinks(o.checkout)
	if err != nil {
		root = o.checkout
	}
	digest := sha256.Sum256([]byte(root))
	name := "ai-crew-" + hex.EncodeToString(digest[:6])
	if exec.Command("podman", "container", "exists", name).Run() != nil {
		return nil
	}
	return []string{name}
}

func (o *operator) cleanup() {
	for _, name := range o.containers() {
		_ = exec.Command("podman", "rm", "--force", "--time", "0", name).Run()
	}
	namespace := o.namespace()
	for _, agent := range []string{"claude", "codex"} {
		_ = exec.Command("podman", "volume", "rm", "--force", namespace+"-home-"+agent).Run()
	}
	if broker, err := os.ReadFile(filepath.Join(o.data, "ai-crew", "broker", "broker.log")); err == nil && o.t.Failed() {
		o.t.Logf("broker log:\n%s", broker)
	}
	_ = exec.Command("pkill", "-f", o.ai+" broker").Run()
	for stopping := time.Now().Add(15 * time.Second); exec.Command("pgrep", "-f", o.ai+" broker").Run() == nil && time.Now().Before(stopping); {
		time.Sleep(50 * time.Millisecond)
	}
	view := o.viewContainers()
	_ = exec.Command("podman", append([]string{"rm", "--force", "--ignore", "--time", "0"}, view...)...).Run()
	_ = exec.Command("podman", "network", "rm", "--force", view[1]).Run()
	_ = exec.Command("podman", "volume", "rm", "--force", view[1]).Run()
}

func (o *operator) namespace() string {
	digest := sha256.Sum256([]byte(filepath.Join(o.data, "ai-crew")))
	return "ai-crew-" + hex.EncodeToString(digest[:4])
}

func (o *operator) viewContainers() []string {
	return []string{o.namespace() + "-phoenix-collector", o.namespace() + "-phoenix"}
}

func (o *operator) stopBroker() {
	o.t.Helper()
	if err := exec.Command("pkill", "-TERM", "-f", o.ai+" broker").Run(); err != nil {
		o.t.Fatalf("stop broker: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for exec.Command("pgrep", "-f", o.ai+" broker").Run() == nil {
		if time.Now().After(deadline) {
			o.t.Fatal("the broker did not stop")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runDirs(t *testing.T, evidence string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(evidence, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, entry := range entries {
		runs = append(runs, entry.Name())
	}
	return runs
}

func (o *operator) support(entries string) {
	o.t.Helper()
	dir := filepath.Join(o.config, "ai-crew")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		o.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "supported-agents"), []byte(entries), 0o600); err != nil {
		o.t.Fatal(err)
	}
}

func TestThinUpCarriesTheGenuineClaudeCLIThroughTheModelProxy(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init", "--repository", "example/demo", "--aws-role", "arn:aws:iam::123456789012:role/reader", "--aws-region", "eu-west-1", "--cache", "/cache/deps"); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(o.checkout, ".ai-crew", "Containerfile")
	if err := os.MkdirAll(filepath.Dir(planted), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planted, []byte("ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\nRUN rm -f /usr/bin/socat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	if _, err := o.run("up", "--task", "check", "--", "true"); err == nil || !strings.Contains(err.Error(), "not the approved project Containerfile") || len(o.containers()) != 0 {
		t.Fatalf("an unapproved project Containerfile was built: %v", err)
	}
	if err := os.Remove(planted); err != nil {
		t.Fatal(err)
	}
	o.support("")
	if _, err := o.run("up", "--task", "check", "--", "claude", "-p", "hi"); err == nil || !strings.Contains(err.Error(), "not a supported agent") || len(o.containers()) != 0 {
		t.Fatalf("an agent that has not passed acceptance was launched: %v", err)
	}
	o.support("claude@2.1.302\ncodex@0.163.0\n")
	if _, err := o.run("up", "--task", "check", "--", "codex", "exec", "hi"); err == nil || !strings.Contains(err.Error(), "not a supported agent") {
		t.Fatalf("an agent without a host login was launched: %v", err)
	}
	hostProxy := "http://operator:" + hostSecret + "-proxy@proxy.invalid:3128"
	o.env = append(o.env, "HTTPS_PROXY="+hostProxy, "https_proxy="+hostProxy, "HTTP_PROXY="+hostProxy, "http_proxy="+hostProxy)
	out, err := o.run("up", "--task", "check", "--", "claude", "-p", "Reply with the marker.", "--output-format", "text")
	if err != nil {
		t.Fatalf("ai up: %v\n%s", err, out)
	}
	if !strings.Contains(out, modelAnswer) {
		t.Fatalf("claude did not return the scripted answer: %q", out)
	}
	calls := o.model.calls()
	if len(calls) == 0 {
		t.Fatal("the model was never reached")
	}
	for _, auth := range calls {
		if auth != "Bearer "+hostToken {
			t.Fatalf("the provider received %q instead of the host credential", auth)
		}
	}
	names := o.containers()
	if len(names) != 1 {
		t.Fatalf("task containers = %v", names)
	}
	inspect, err := exec.Command("podman", "inspect", names[0]).Output()
	if err != nil || bytes.Contains(inspect, []byte(hostToken)) {
		t.Fatalf("the task container holds the host credential or cannot be inspected: %v", err)
	}
	inside, err := o.run("up", "--task", "check", "--", "sh", "-c", "env; cat /proc/1/environ; grep -rs . /agent-home /etc/claude-code /etc/codex; echo kept >/agent-home/claude/replacement-marker")
	if err != nil || strings.Contains(inside, hostToken) || strings.Contains(inside, hostToken[:20]) || strings.Contains(inside, hostSecret) {
		t.Fatalf("the agent can see a host credential: %v", err)
	}
	mounted, err := exec.Command("podman", "inspect", "--format", "{{range .Mounts}}{{.Destination}} {{end}}", names[0]).Output()
	destinations := strings.Fields(string(mounted))
	slices.Sort(destinations)
	if err != nil || !slices.Equal(destinations, []string{"/agent-home/claude", "/cache/deps", "/run/ai-crew", "/workspaces/demo"}) {
		t.Fatalf("the task container mounts more than the project, its run socket, the agent home, and the declared cache: %v %v", err, destinations)
	}
	pinned, err := o.run("up", "--task", "check", "--", "sh", "-c", "claude --version; codex --version; ls -d /root/.ssh /home/*/.ssh /home/*/.aws /home/*/.config/gh 2>/dev/null; true")
	claude, _ := agents.Default().Find("claude")
	codex, _ := agents.Default().Find("codex")
	if err != nil || !strings.Contains(pinned, claude.Version) || !strings.Contains(pinned, codex.Version) || strings.Contains(pinned, "/.") {
		t.Fatalf("the task image does not hold exactly the pinned native CLIs and no host login state: %v %q", err, pinned)
	}
	credential, err := o.run("up", "--task", "check", "--", "sh", "-c", `printf 'protocol=https\nhost=github.com\n\n' | git credential fill && gh --version >/dev/null`)
	if err != nil || !strings.Contains(credential, "password="+githubToken) {
		t.Fatalf("git and gh in the task container did not get the run's GitHub token: %v %q", err, credential)
	}
	session, err := o.run("up", "--task", "check", "--", "sh", "-c", `echo "region=$AWS_REGION"; $(sed -n 's/^credential_process = //p' "$AWS_CONFIG_FILE")`)
	if err != nil || !strings.Contains(session, "region=eu-west-1") || !strings.Contains(session, awsSessionSecret) {
		t.Fatalf("the task container's AWS configuration did not yield the run's session: %v %q", err, session)
	}
	if out, err := o.run("up", "--task", "check", "--", "claude", "-p", toolPrompt, "--output-format", "text"); err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("claude did not finish a turn that uses a tool: %v %q", err, out)
	}
	if ran, err := o.run("up", "--task", "check", "--", "cat", "/tmp/scripted-tool-marker"); err != nil || strings.TrimSpace(ran) != "ran-without-approval" {
		t.Fatalf("claude did not run a shell tool in the container without an approval: %v %q", err, ran)
	}
	stored, err := os.ReadFile(filepath.Join(o.evidence, "runs", runDirs(t, o.evidence)[0], "otel.jsonl"))
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"} {
		if err != nil || !bytes.Contains(stored, []byte(`hook_event_name\":\"`+event+`\"`)) {
			t.Fatalf("the run's telemetry holds no %s hook payload: %v", event, err)
		}
	}
	if !bytes.Contains(stored, []byte(`"ai_crew.hook"`)) || !bytes.Contains(stored, []byte("ran-without-approval")) {
		t.Fatal("the hook records do not carry the tool call as the CLI reported it")
	}
	codexStart, _ := o.run("up", "--task", "check", "--", "sh", "-c", "cd /tmp && AI_CREW_CODEX_PLACEHOLDER=unused timeout -s INT 5 codex -c features.hooks=false exec --skip-git-repo-check hi 2>&1; true")
	for _, loaded := range []string{"approval: never", "sandbox: danger-full-access", "hook: SessionStart Completed", "hook: UserPromptSubmit Completed", "hook: Interrupt Completed"} {
		if !strings.Contains(codexStart, loaded) {
			t.Fatalf("codex did not load its managed settings and run the hook adapter (%s missing): %q", loaded, codexStart)
		}
	}
	settings, err := o.run("up", "--task", "check", "--", "cat", "/etc/claude-code/managed-settings.json", "/etc/codex/managed_config.toml")
	for _, pinned := range []string{`"autoContinueAtUsageLimit": true`, `"defaultMode": "bypassPermissions"`, `approval_policy = "never"`, `sandbox_mode = "danger-full-access"`} {
		if err != nil || !strings.Contains(settings, pinned) {
			t.Fatalf("the managed settings do not pin %s: %v", pinned, err)
		}
	}
	if _, err := o.run("up", "--task", "other", "--", "true"); err == nil || !strings.Contains(err.Error(), "already runs for this checkout") {
		t.Fatalf("a second task container on the checkout was not refused: %v", err)
	}
	if out, err := o.run("up", "--task", "check", "--", "claude", "-p", "Again.", "--output-format", "text"); err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("attaching to the running task failed: %v %q", err, out)
	}
	runs := runDirs(t, o.evidence)
	if len(runs) != 1 {
		t.Fatalf("runs = %v", runs)
	}
	dir := filepath.Join(o.evidence, "runs", runs[0])
	for file, want := range map[string][]string{
		"audit.jsonl": {`"run.bound"`, `"run.container_bound"`, `"model.claude"`, `"forwarded"`},
		"run.jsonl":   {`"run.started"`, `"run.attached"`, `"egress_mode":"open"`},
		"otel.jsonl":  {`"ai.run.id"`, `"stringValue":"` + runs[0] + `"`},
	} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, marker := range want {
			if !bytes.Contains(data, []byte(marker)) {
				t.Fatalf("%s lacks %s", file, marker)
			}
		}
		if bytes.Contains(data, []byte(hostToken)) {
			t.Fatalf("%s stores the host credential", file)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "wire")); err != nil || len(entries) == 0 {
		t.Fatalf("wire capture stored nothing: %v", err)
	}
	if _, err := o.run("up", "--task", "check", "--", "sh", "-c", "echo progress >/tmp/in-container-progress"); err != nil {
		t.Fatalf("record in-container progress: %v", err)
	}
	o.stopBroker()
	if out, err := o.run("up", "--task", "check", "--", "claude", "-p", "After restart.", "--output-format", "text"); err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("ai up after a broker restart: %v %q", err, out)
	}
	if kept, err := o.run("up", "--task", "check", "--", "cat", "/tmp/in-container-progress"); err != nil || strings.TrimSpace(kept) != "progress" {
		t.Fatalf("a broker restart lost in-container progress: %v %q", err, kept)
	}
	if resumed := runDirs(t, o.evidence); len(resumed) != 1 {
		t.Fatalf("a broker restart split the run: %v", resumed)
	}
	if audit, err := os.ReadFile(filepath.Join(dir, "audit.jsonl")); err != nil || !bytes.Contains(audit, []byte(`"run.broker_disconnected"`)) || !bytes.Contains(audit, []byte(`"run.broker_rebound"`)) || bytes.Contains(audit, []byte(`"run.ended"`)) {
		t.Fatalf("the run does not record resuming across the broker restart: %v", err)
	}
	if out, err := o.run("up", "--task", "check", "--", "sh", "-c", "echo kept >/cache/deps/marker && echo lost >/tmp/container-marker"); err != nil {
		t.Fatalf("the agent cannot write its declared cache: %v %s", err, out)
	}
	o.stopBroker()
	if out, err := exec.Command("podman", "stop", "--time", "0", names[0]).CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	replaced, err := o.run("up", "--task", "check", "--", "cat", "/agent-home/claude/replacement-marker")
	if err != nil || strings.TrimSpace(replaced) != "kept" {
		t.Fatalf("the replacement container lost the home volume: %v %q", err, replaced)
	}
	if kept, err := o.run("up", "--task", "check", "--", "sh", "-c", "cat /cache/deps/marker; ls /tmp/container-marker 2>&1; true"); err != nil || !strings.Contains(kept, "kept") || !strings.Contains(kept, "No such file") {
		t.Fatalf("replacement did not keep the declared cache and nothing else: %v %q", err, kept)
	}
	earlier := len(o.model.requests())
	if out, err := o.run("up", "--task", "check", "--", "claude", "-p", "Carry on.", "--continue", "--output-format", "text"); err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("claude needed a new login or could not continue after replacement: %v %q", err, out)
	}
	if !slices.ContainsFunc(o.model.requests()[earlier:], func(request []byte) bool {
		return bytes.Contains(request, []byte("Carry on.")) && bytes.Contains(request, []byte("After restart."))
	}) {
		t.Fatal("the session continued after replacement does not carry the earlier turn")
	}
	after := runDirs(t, o.evidence)
	if ended, err := os.ReadFile(filepath.Join(dir, "audit.jsonl")); err != nil || !bytes.Contains(ended, []byte(`"run.ended"`)) {
		t.Fatalf("the replaced run does not record its end: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("replacing the container did not start a new run: %v", after)
	}
	for _, run := range after {
		if !strings.HasPrefix(run, "check-") {
			t.Fatalf("run %s lost the task label", run)
		}
	}
	second := after[0]
	if second == runs[0] {
		second = after[1]
	}
	for i, change := range [][]string{{"restart", "--time", "0", names[0]}, {"rm", "--force", "--time", "0", names[0]}} {
		before := runDirs(t, o.evidence)
		if out, err := exec.Command("podman", change...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", change[0], err, out)
		}
		o.awaitEnded(second, change[0])
		if _, err := o.run("up", "--task", "check", "--", "true"); err != nil {
			t.Fatalf("ai up after podman %s: %v", change[0], err)
		}
		after := runDirs(t, o.evidence)
		if len(after) != len(before)+1 {
			t.Fatalf("podman %s did not lead to a new run: %v", change[0], after)
		}
		if i == 0 {
			second = newest(before, after)
		}
	}
}

func (o *operator) awaitEnded(run, change string) {
	o.t.Helper()
	const budget = 5 * time.Second
	deadline := time.Now().Add(budget)
	for {
		audit, err := os.ReadFile(filepath.Join(o.evidence, "runs", run, "audit.jsonl"))
		if err == nil && bytes.Contains(audit, []byte(`"run.ended"`)) {
			return
		}
		if time.Now().After(deadline) {
			o.t.Fatalf("run %s outlived podman %s by more than %s", run, change, budget)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func newest(before, after []string) string {
	for _, run := range after {
		if !slices.Contains(before, run) {
			return run
		}
	}
	return ""
}
