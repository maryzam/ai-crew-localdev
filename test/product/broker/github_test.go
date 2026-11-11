package broker_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

const githubAppID = "4242"

type tokenRequest struct {
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

type fakeGitHub struct {
	server   *httptest.Server
	key      *rsa.PrivateKey
	mu       sync.Mutex
	minted   []tokenRequest
	revoked  []string
	widen    bool
	pulls    map[int]*fakePull
	comments map[int][]string
}

func (g *fakeGitHub) revocations() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.revoked...)
}

func (g *fakeGitHub) requests() []tokenRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]tokenRequest(nil), g.minted...)
}

func (g *fakeGitHub) signedByTheApp(r *http.Request) bool {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&g.key.PublicKey, crypto.SHA256, digest[:], signature) != nil {
		return false
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	var decoded struct {
		Issuer  string `json:"iss"`
		Expires int64  `json:"exp"`
	}
	return err == nil && json.Unmarshal(claims, &decoded) == nil && decoded.Issuer == githubAppID && time.Unix(decoded.Expires, 0).After(time.Now())
}

func startGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGitHub{key: key}
	g.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			g.mu.Lock()
			g.revoked = append(g.revoked, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			g.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_") {
			g.serveInstallation(w, r)
			return
		}
		if !g.signedByTheApp(r) {
			http.Error(w, `{"message":"bad credentials"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/demo/installation":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "permissions": map[string]string{
				"metadata": "read", "contents": "write", "pull_requests": "write", "issues": "read", "workflows": "write", "administration": "write"}})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens":
			var asked tokenRequest
			_ = json.NewDecoder(r.Body).Decode(&asked)
			g.mu.Lock()
			g.minted = append(g.minted, asked)
			serial, widen := len(g.minted), g.widen
			g.mu.Unlock()
			repositories := []map[string]string{{"full_name": "example/demo"}}
			if widen {
				repositories = append(repositories, map[string]string{"full_name": "example/other"})
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_fake_read_token_%d", serial), "expires_at": time.Now().Add(time.Hour).UTC(), "permissions": asked.Permissions, "repositories": repositories})
		default:
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(g.server.Close)
	t.Setenv("AI_CREW_GITHUB_API", g.server.URL)
	return g
}

func (g *fakeGitHub) installApp(t *testing.T) {
	t.Helper()
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ai-crew")
	if err := os.MkdirAll(config, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(config, "github-app.pem")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(g.key)})
	settings, _ := json.Marshal(map[string]string{"app_id": githubAppID, "private_key": keyPath})
	for path, content := range map[string][]byte{keyPath: encoded, filepath.Join(config, "github-app.json"): settings} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func githubHost(t *testing.T) (*host, *fakeGitHub) {
	t.Helper()
	g := startGitHub(t)
	h := startHost(t)
	g.installApp(t)
	return h, g
}

func TestRunSocketReleasesOnlyAReadTokenForTheRunsOwnRepository(t *testing.T) {
	h, g := githubHost(t)
	client := runClient(h.register("run-a"))
	status, first := post(t, client, "/github/token", "", "application/json", `{"repository":"example/other","permissions":{"contents":"write"}}`)
	if status != http.StatusOK || !strings.Contains(first, "ghs_fake_read_token_1") {
		t.Fatalf("the run did not receive a GitHub token: %d %s", status, first)
	}
	minted := g.requests()
	if len(minted) != 1 || len(minted[0].Repositories) != 1 || minted[0].Repositories[0] != "demo" {
		t.Fatalf("the token was not requested for the run's repository alone: %+v", minted)
	}
	if len(minted[0].Permissions) == 0 || minted[0].Permissions["contents"] != "read" {
		t.Fatalf("the token does not grant read access to contents: %+v", minted[0].Permissions)
	}
	for name, level := range minted[0].Permissions {
		if level != "read" || name == "workflows" || name == "administration" {
			t.Fatalf("the container token carries %s:%s", name, level)
		}
	}
	if status, second := post(t, client, "/github/token", "", "", ""); status != http.StatusOK || second != first || len(g.requests()) != 1 {
		t.Fatalf("a valid token was not reused: %d, %d mints", status, len(g.requests()))
	}
	auditPath := filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)
	if names := eventNames(events(t, auditPath)); strings.Count(names, "github.token_released") != 2 {
		t.Fatalf("each release was not audited: %s", names)
	}
	if recorded, err := os.ReadFile(auditPath); err != nil || bytes.Contains(recorded, []byte("ghs_fake_read_token")) {
		t.Fatalf("the audit holds the token itself: %v", err)
	}

	unconfigured := spec("run-b")
	unconfigured.Repository = ""
	registration, err := h.client.Create(context.Background(), unconfigured)
	if err != nil {
		t.Fatal(err)
	}
	if status, body := post(t, runClient(registration), "/github/token", "", "", ""); status != http.StatusForbidden || !strings.Contains(body, "ai init --repository") || len(g.requests()) != 1 {
		t.Fatalf("a run without a repository was not refused with the way forward: %d %s", status, body)
	}
	if names := eventNames(events(t, filepath.Join(h.evidence, "runs", "run-b", evidence.AuditFile))); !strings.Contains(names, "github.refused") {
		t.Fatalf("the refusal was not audited: %s", names)
	}
}

func TestGitHubTokenIsWithheldWhenItCannotBeAuditedOrIsScopedTooWide(t *testing.T) {
	h, g := githubHost(t)
	g.widen = true
	wide := runClient(h.register("run-wide"))
	if status, body := post(t, wide, "/github/token", "", "", ""); status == http.StatusOK || strings.Contains(body, "ghs_fake") {
		t.Fatalf("a token GitHub scoped beyond the run's repository was released: %d %s", status, body)
	}
	g.widen = false
	registration := h.register("run-a")
	if err := os.Chmod(filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile), 0o400); err != nil {
		t.Fatal(err)
	}
	if status, body := post(t, runClient(registration), "/github/token", "", "", ""); status != http.StatusServiceUnavailable || strings.Contains(body, "ghs_fake") {
		t.Fatalf("a token was released without durable audit: %d %s", status, body)
	}
}

func TestContainerShimHandsGitAndGhTheRunsReadToken(t *testing.T) {
	h, g := githubHost(t)
	socket := filepath.Join(h.register("run-a").SocketDir, broker.RunSocketName)
	fakeGH := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(fakeGH, []byte("#!/bin/sh\necho \"token=$GH_TOKEN args=$*\"\nexit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(input string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := shim.Shim{Socket: socket, GH: fakeGH, In: strings.NewReader(input), Out: &out, Err: &errOut}.Run(context.Background(), args)
		return code, out.String(), errOut.String()
	}
	if code, out, _ := run("protocol=https\nhost=gitlab.com\n\n", "git-credential", "get"); code != 0 || out != "" || len(g.requests()) != 0 {
		t.Fatalf("a credential was offered to a host other than GitHub: %d %q", code, out)
	}
	if code, out, errOut := run("protocol=https\nhost=github.com\n\n", "git-credential", "get"); code != 0 || out != "username=x-access-token\npassword=ghs_fake_read_token_1\n" {
		t.Fatalf("git did not receive the run's token: %d %q %q", code, out, errOut)
	}
	code, out, errOut := run("", "gh", "pr", "merge", "7")
	if code != 3 || !strings.Contains(out, "token=ghs_fake_read_token_1 args=pr merge 7") || !strings.Contains(errOut, "read-only") {
		t.Fatalf("gh did not run with the read token and report its failure: %d %q %q", code, out, errOut)
	}
}
