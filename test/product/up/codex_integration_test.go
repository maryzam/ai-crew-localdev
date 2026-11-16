//go:build integration

package up_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const codexPinned = "codex@0.163.0"

type codexScript struct {
	auth       []string
	bodies     [][]byte
	limitUntil time.Time
	limitFor   time.Duration
}

func (m *scriptedModel) codexCalls() ([]string, [][]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.codex.auth...), append([][]byte(nil), m.codex.bodies...)
}

func (m *scriptedModel) limitCodexFor(wait time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codex.limitUntil, m.codex.limitFor = time.Time{}, wait
}

func (m *scriptedModel) codexReset() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.codex.limitUntil
}

func (m *scriptedModel) answerCodex(w http.ResponseWriter, r *http.Request, body []byte) {
	m.mu.Lock()
	m.codex.auth = append(m.codex.auth, r.Header.Get("Authorization"))
	m.codex.bodies = append(m.codex.bodies, body)
	if m.codex.limitFor > 0 && m.codex.limitUntil.IsZero() {
		m.codex.limitUntil = time.Now().Add(m.codex.limitFor).UTC().Truncate(time.Second)
	}
	reset := m.codex.limitUntil
	m.mu.Unlock()
	if time.Now().Before(reset) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","message":"%s","resets_at":%d}}`, limitBodyText, reset.Unix())
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "resp_up"}},
		{"type": "response.output_item.done", "item": map[string]any{"type": "message", "role": "assistant", "id": "msg_up", "content": []any{map[string]any{"type": "output_text", "text": modelAnswer}}}},
		{"type": "response.completed", "response": map[string]any{"id": "resp_up", "usage": map[string]any{"input_tokens": 12, "input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens": 6, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": 18}}},
	} {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
}

func (o *operator) publishCodexLogin() string {
	o.t.Helper()
	binary, err := exec.Command("podman", "run", "--rm", "--entrypoint", "sh", "localhost/ai-crew-task-base", "-c", `cat "$(find /usr/local/lib/node_modules/@openai -type f -name codex -path '*vendor*')"`).Output()
	if err != nil || len(binary) == 0 {
		o.t.Fatalf("read the pinned codex binary from the task image: %v", err)
	}
	claims, _ := json.Marshal(map[string]int64{"exp": time.Now().Add(24 * time.Hour).Unix()})
	access := "host." + base64.RawURLEncoding.EncodeToString(claims) + ".codex-credential"
	auth, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": access, "refresh_token": "host-codex-refresh", "account_id": "acct"}})
	generation := "c0de0123456789ab"
	broker := filepath.Join(o.data, "ai-crew", "broker")
	files := map[string][]byte{
		filepath.Join(broker, "login", "codex", generation, "auth.json"): auth,
		filepath.Join(broker, "bin", "codex-0.163.0", "codex"):           binary,
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			o.t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o700); err != nil {
			o.t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(broker, "login", "codex", generation, "auth.json"), 0o600); err != nil {
		o.t.Fatal(err)
	}
	credential, pin := sha256.Sum256(auth), sha256.Sum256(binary)
	record, _ := json.Marshal(map[string]any{"time": time.Now().UTC(), "agent": "codex", "decision": "credential_published", "generation": generation,
		"credential_sha256": hex.EncodeToString(credential[:]), "binary_sha256": hex.EncodeToString(pin[:]), "duration_ms": 0})
	journal, err := os.OpenFile(filepath.Join(o.evidence, "custody.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		o.t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	if _, err := journal.Write(append(record, '\n')); err != nil {
		o.t.Fatal(err)
	}
	return access
}

func TestThinUpCarriesTheGenuineCodexCLIThroughTheModelProxy(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	if out, err := o.run("up", "--task", "check", "--", "true"); err != nil {
		t.Fatalf("ai up: %v\n%s", err, out)
	}
	hostCredential := o.publishCodexLogin()
	if _, err := o.run("up", "--task", "check", "--", "codex", "exec", "hi"); err == nil || !strings.Contains(err.Error(), "not a supported agent") {
		t.Fatalf("codex was launched before it was accepted on this host: %v", err)
	}
	o.support("claude@2.1.302\n" + codexPinned + "\n")
	for _, name := range o.containers() {
		_ = exec.Command("podman", "rm", "--force", "--time", "0", name).Run()
	}
	out, err := o.run("up", "--task", "check", "--", "codex", "-c", "features.hooks=false", "exec", "Reply with the marker.")
	if err != nil || !strings.Contains(out, modelAnswer) {
		t.Fatalf("codex did not return the scripted answer: %v %q", err, out)
	}
	stored := o.latestRunFile("otel.jsonl")
	for _, want := range []string{`"ai_crew.hook"`, `hook_event_name\":\"SessionStart\"`, `hook_event_name\":\"UserPromptSubmit\"`, `hook_event_name\":\"Stop\"`, `{"key":"ai.agent","value":{"stringValue":"codex"}}`} {
		if !strings.Contains(stored, want) {
			t.Fatalf("the override invocation did not record %s for codex", want)
		}
	}
	pinned, err := o.run("up", "--task", "check", "--", "sh", "-c", "codex exec 'Reply with the marker.' 2>&1")
	for _, setting := range []string{"approval: never", "sandbox: danger-full-access"} {
		if err != nil || !strings.Contains(pinned, setting) {
			t.Fatalf("codex did not load %q from its managed settings: %v %q", setting, err, pinned)
		}
	}
	calls, _ := o.model.codexCalls()
	for _, auth := range calls {
		if auth != "Bearer "+hostCredential {
			t.Fatalf("the provider received %q instead of the host credential", auth)
		}
	}
	if len(calls) == 0 {
		t.Fatal("the provider was never reached")
	}
	inside, err := o.run("up", "--task", "check", "--", "sh", "-c", "env; cat /proc/1/environ; grep -rs . /agent-home /etc/codex")
	if err != nil || strings.Contains(inside, hostCredential) || strings.Contains(inside, "host-codex-refresh") {
		t.Fatalf("the agent can see the host credential: %v", err)
	}
	o.model.limitCodexFor(8 * time.Second)
	out, err = o.run("up", "--task", "check", "--", "codex", "-m", "gpt-6-sol", "exec", "--", "Reply with the marker once more.")
	reset := o.model.codexReset()
	recorded := o.runFile()
	if err != nil || !strings.Contains(out, modelAnswer) || reset.IsZero() || time.Now().Before(reset) {
		t.Fatalf("a codex command the limit ended was not resumed after the reset: %v %q", err, out)
	}
	for _, want := range []string{`"run.usage_limit"`, `"agent":"codex"`, `"reset_at":"` + reset.UTC().Format("2006-01-02T15:04:05Z") + `"`, `"run.resumed"`, `"resume","--last"`, `"run.usage_limit_cleared"`} {
		if !strings.Contains(recorded, want) {
			t.Fatalf("the run does not record %s: %s", want, recorded)
		}
	}
	if strings.Contains(recorded, limitBodyText) {
		t.Fatal("the run file holds the refusal's body")
	}
	_, bodies := o.model.codexCalls()
	if resumed := bodies[len(bodies)-1]; bytes.Count(resumed, []byte("Reply with the marker once more.")) < 2 {
		t.Fatal("the resumed request does not carry the earlier turn of the same session")
	}

	o.stopBroker()
	for _, name := range o.containers() {
		if out, err := exec.Command("podman", "stop", "--time", "0", name).CombinedOutput(); err != nil {
			t.Fatalf("stop: %v %s", err, out)
		}
	}
	out, err = o.run("up", "--task", "check", "--", "codex", "exec", "resume", "--last", "Carry on after replacement.")
	_, bodies = o.model.codexCalls()
	if err != nil || !strings.Contains(out, modelAnswer) || !bytes.Contains(bodies[len(bodies)-1], []byte("Reply with the marker once more.")) {
		t.Fatalf("codex needed a new login or could not continue its earlier session after replacement: %v %q", err, out)
	}
	if len(runDirs(t, o.evidence)) != 3 {
		t.Fatal("replacing the container did not start a new run")
	}
}
