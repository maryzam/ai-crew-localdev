package broker_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

func TestHostGitHubUserCredentialStaysInTheBroker(t *testing.T) {
	const token = "fake-personal-github-credential"
	base := t.TempDir()
	remote := filepath.Join(base, "org", "repo.git")
	checkout := filepath.Join(base, "checkout")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	git(t, remote, "config", "http.receivepack", "true")
	git(t, base, "init", "--quiet", "--initial-branch=main", checkout)
	p := &publishing{t: t, remote: remote, checkout: checkout}
	main := p.commit("base")
	git(t, checkout, "push", "--quiet", remote, "main")
	git(t, checkout, "update-ref", "refs/remotes/origin/main", main)
	tree := git(t, checkout, "rev-parse", "HEAD^{tree}")
	for i := range 32 {
		tip := git(t, remote, "commit-tree", tree, "-p", main, "-m", fmt.Sprintf("fixture branch %d", i))
		git(t, remote, "update-ref", fmt.Sprintf("refs/heads/fixture-%02d", i), tip)
	}
	execPath := git(t, checkout, "--exec-path")
	backend := &cgi.Handler{Path: filepath.Join(execPath, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + base, "GIT_HTTP_EXPORT_ALL=1"}}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/org/repo.git/") {
			if _, password, ok := r.BasicAuth(); !ok || password != token {
				w.Header().Set("WWW-Authenticate", "Basic")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			backend.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("GitHub API did not receive the host account credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			_, _ = io.WriteString(w, `{"login":"owner-login"}`)
		case "GET /repos/org/repo":
			_, _ = io.WriteString(w, `{"default_branch":"main"}`)
		case "GET /repos/org/repo/pulls":
			_, _ = io.WriteString(w, `[]`)
		case "POST /repos/org/repo/pulls":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":3,"html_url":"https://github.com/org/repo/pull/3"}`)
		default:
			t.Errorf("unexpected GitHub API request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	gh := "#!/bin/sh\ncase \"$*\" in\n" +
		"'auth token --hostname github.com --user owner-login') [ -z \"$GH_TOKEN\" ] && printf '%s\\n' '" + token + "' ;;\n" +
		"'pr view 3 --json state --repo github.com/org/repo') [ \"$GH_TOKEN\" = '" + token + "' ] && echo '{\"state\":\"OPEN\"}' ;;\n" +
		"'repo view github.com/org/repo --json name') [ \"$GH_TOKEN\" = '" + token + "' ] && echo '{\"name\":\"repo\"}' ;;\n" +
		"*) exit 2 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(base, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gitTLS := fmt.Sprintf("#!/bin/sh\nexport GIT_SSL_CAINFO=\"$SSL_CERT_FILE\"\nexec %q \"$@\"\n", gitPath)
	if err := os.WriteFile(filepath.Join(base, "git"), []byte(gitTLS), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", base+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "ignore-this-environment-override")
	t.Setenv("AI_CREW_GITHUB_API", upstream.URL)
	t.Setenv("AI_CREW_GITHUB_REMOTE", upstream.URL)
	p.host = startHost(t)
	run := spec("run-a")
	run.Repository = "org/repo"
	run.GitHubUser = "owner-login"
	registration, err := p.host.client.Create(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	p.client = runClient(registration)
	t.Setenv(shim.GitHubRepositoryEnv, run.Repository)
	var reply, complaint bytes.Buffer
	clientShim := shim.Shim{Socket: filepath.Join(registration.SocketDir, broker.RunSocketName), Out: &reply, Err: &complaint}
	if code := clientShim.Run(context.Background(), []string{"gh", "api", "--hostname", "github.com", "user", "--jq", ".login"}); code != 0 || reply.String() != "owner-login\n" {
		t.Fatalf("the publication identity check failed: %d %q %q", code, reply.String(), complaint.String())
	}
	for _, refused := range []struct{ path, body string }{
		{"/github/token", ""},
		{"/github/read", `["pr","merge","3"]`},
		{"/github/read", `["pr","view","3","--repo","org/other-repo"]`},
		{"/github/read", `["pr","view","3","--jq","env"]`},
		{"/github/fetch/org/repo.git/git-receive-pack", ""},
		{"/github/fetch/org/other-repo.git/git-upload-pack", ""},
	} {
		status, body := post(t, p.client, refused.path, "", "application/json", refused.body)
		if status < 400 || strings.Contains(body, token) {
			t.Fatalf("unsafe reply for %s: %d %s", refused.path, status, body)
		}
	}
	status, body := post(t, p.client, "/github/read", "", "application/json", `["pr","view","3","--json","state"]`)
	if status != 200 || !strings.Contains(body, "OPEN") || strings.Contains(body, token) {
		t.Fatalf("scoped read failed: %d %s", status, body)
	}
	status, body = post(t, p.client, "/github/read", "", "application/json", `["repo","view","--json","name"]`)
	if status != 200 || !strings.Contains(body, `"code":0`) || !strings.Contains(body, "repo") {
		t.Fatalf("repository view failed: %d %s", status, body)
	}
	var compressed atomic.Bool
	bridge := httptest.NewServer(&httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.URL.Scheme, r.URL.Host = "http", "run"
			if r.Header.Get("Content-Encoding") == "gzip" {
				compressed.Store(true)
			}
		},
		Transport: p.client.Transport,
	})
	t.Cleanup(bridge.Close)
	fresh := t.TempDir()
	git(t, fresh, "init", "--quiet")
	git(t, fresh, "-c", "protocol.version=2", "fetch", "--quiet", bridge.URL+"/github/fetch/org/repo.git", "refs/heads/*:refs/remotes/origin/*")
	if fetched := git(t, fresh, "rev-parse", "refs/remotes/origin/main"); fetched != main {
		t.Fatalf("broker served %s, want %s", fetched, main)
	}
	if !compressed.Load() {
		t.Fatal("Git did not exercise gzip upload-pack negotiation")
	}
	git(t, checkout, "switch", "--quiet", "--create", "local-work")
	commit := p.commit("ordinary change")
	status, body = p.push("ai/check/work", p.bundle("local-work", "^main"))
	if status != 200 || p.published("ai/check/work") != commit {
		audit, _ := os.ReadFile(filepath.Join(p.host.evidence, "runs", "run-a", "audit.jsonl"))
		t.Fatalf("scoped push failed: %d %s\n%s", status, body, strings.ReplaceAll(string(audit), token, "[redacted]"))
	}
	status, body = post(t, p.client, "/github/pulls", "", "application/json", `{"head":"ai/check/work","title":"Draft","body":"Summary"}`)
	if status != 200 || !strings.Contains(body, "/pull/3") || strings.Contains(body, token) {
		t.Fatalf("draft creation failed: %d %s", status, body)
	}
	path := filepath.Join(checkout, ".github", "workflows", "new.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("name: example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, checkout, "add", ".github/workflows/new.yml")
	workflow := p.commit("add workflow")
	git(t, checkout, "revert", "--no-edit", workflow)
	status, body = p.push("ai/check/work", p.bundle("local-work", "^"+commit))
	if status != 403 || !strings.Contains(body, "workflows") || p.published("ai/check/work") != commit {
		t.Fatalf("a reverted workflow edit was accepted: %d %s", status, body)
	}
	git(t, checkout, "switch", "--quiet", "main")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("name: from main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, checkout, "add", ".github/workflows/new.yml")
	git(t, checkout, "commit", "--quiet", "-m", "Owner updates workflow")
	git(t, checkout, "push", "--quiet", remote, "main")
	git(t, checkout, "switch", "--quiet", "--create", "sync-main", commit)
	git(t, checkout, "merge", "--no-edit", "main")
	merge := git(t, checkout, "rev-parse", "HEAD")
	status, body = p.push("ai/check/work", p.bundle("sync-main", "^"+commit, "^main"))
	if status != 200 || p.published("ai/check/work") != merge {
		t.Fatalf("a merge inheriting the published workflow was refused: %d %s", status, body)
	}
	audit, err := os.ReadFile(filepath.Join(p.host.evidence, "runs", "run-a", "audit.jsonl"))
	if err != nil || strings.Contains(string(audit), token) || !strings.Contains(string(audit), fmt.Sprintf(`"user":%q`, run.GitHubUser)) {
		t.Fatal("run audit did not identify the account without its credential")
	}
}
