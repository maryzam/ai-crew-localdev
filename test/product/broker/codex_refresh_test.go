package broker_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
)

func codexJWT(expires time.Time) string {
	claims, _ := json.Marshal(map[string]int64{"exp": expires.Unix()})
	return "test." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func codexAuth(access, refresh string) []byte {
	data, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": access, "refresh_token": refresh, "account_id": "acct"}})
	return data
}

func fakeAppServer() int {
	home := os.Getenv("CODEX_HOME")
	if home == "" || !slices.Contains(os.Args, `cli_auth_credentials_store="file"`) {
		return 2
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var message struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(scanner.Bytes(), &message)
		switch message.Method {
		case "initialize":
			fmt.Println(`{"id":1,"result":{}}`)
		case "account/read":
			if err := os.WriteFile(filepath.Join(home, "auth.json"), codexAuth(codexJWT(time.Now().Add(time.Hour)), "rotated-refresh"), 0o600); err != nil {
				return 3
			}
			fmt.Println(`{"id":2,"result":{"account":{"type":"chatgpt"}}}`)
		}
	}
	return 0
}

type custodyRecorder struct{ events []modelproxy.Event }

func (r *custodyRecorder) Record(event modelproxy.Event) error {
	r.events = append(r.events, event)
	return nil
}

func TestCodexHostRefreshPublishesThroughLoginCustody(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	pinDigest := sha256.Sum256(binary)
	pin := hex.EncodeToString(pinDigest[:])
	declared := agents.Default().All()
	for i := range declared {
		if declared[i].Refresh != nil {
			declared[i].Refresh.SHA256 = map[string]string{runtime.GOARCH: pin}
		}
	}
	registry := agents.NewRegistry(declared...)
	codex, _ := registry.Find("codex")
	paths, err := login.ResolvePaths(codex)
	if err != nil {
		t.Fatal(err)
	}
	generation := "0123456789abcdef"
	original := codexAuth(codexJWT(time.Now().Add(time.Minute)), "first-refresh")
	for _, dir := range []string{filepath.Join(paths.AgentRoot, generation), paths.BinaryDir, paths.Evidence} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for current := paths.AgentRoot; current != data; current = filepath.Dir(current) {
		_ = os.Chmod(current, 0o700)
	}
	_ = os.Chmod(filepath.Dir(paths.BinaryDir), 0o700)
	if err := os.WriteFile(filepath.Join(paths.AgentRoot, generation, codex.CredentialFile), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Binary, binary, 0o700); err != nil {
		t.Fatal(err)
	}
	credentialDigest := sha256.Sum256(original)
	record, _ := json.Marshal(map[string]any{"time": time.Now().UTC(), "agent": "codex", "decision": "credential_published", "generation": generation, "credential_sha256": hex.EncodeToString(credentialDigest[:]), "binary_sha256": pin, "duration_ms": 0})
	if err := os.WriteFile(filepath.Join(paths.Evidence, "custody.jsonl"), append(record, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := login.NewHostLogin(registry, "codex")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &custodyRecorder{}
	source, err := modelproxy.NewCodexAuthSource(host, recorder)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := login.Current(registry, "codex")
	if err != nil || current.Generation == generation {
		t.Fatalf("refresh did not publish a new custody generation: %#v, %v", current, err)
	}
	published, err := os.ReadFile(current.Path)
	if err != nil || !strings.Contains(string(published), "rotated-refresh") {
		t.Fatalf("published login %s, %v", published, err)
	}
	if len(recorder.events) != 2 || recorder.events[1].Decision != modelproxy.RefreshRotated {
		t.Fatalf("refresh evidence %+v", recorder.events)
	}
	if _, err := os.Stat(filepath.Join(paths.AgentRoot, generation)); !os.IsNotExist(err) {
		t.Fatal("superseded generation kept")
	}
}

type unusedCodexSource struct{}

func (unusedCodexSource) Resolve(context.Context) (modelproxy.CodexCredential, error) {
	return modelproxy.CodexCredential{}, fmt.Errorf("unused")
}

func (unusedCodexSource) Invalidate(string) {}

func TestEveryAgentPlaceholderIsAcceptedByItsModelProxy(t *testing.T) {
	upstream, _ := url.Parse("https://provider.example")
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sk-ant-oat01-host-credential-for-the-placeholder-check\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	credential, err := modelproxy.LoadClaudeSetupToken(token)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &custodyRecorder{}
	for _, agent := range agents.Default().All() {
		switch agent.Name {
		case "claude":
			_, err = modelproxy.NewClaude(modelproxy.ClaudeConfig{Upstream: upstream, Placeholder: broker.Placeholder(agent.Name), Credential: credential, Recorder: recorder})
		case "codex":
			_, err = modelproxy.NewCodex(modelproxy.CodexConfig{Upstream: upstream, Placeholder: broker.Placeholder(agent.Name), Auth: unusedCodexSource{}, Recorder: recorder})
		default:
			err = fmt.Errorf("no model proxy check for %s", agent.Name)
		}
		if err != nil {
			t.Fatalf("%s placeholder %q is refused by its model proxy: %v", agent.Name, broker.Placeholder(agent.Name), err)
		}
	}
}
