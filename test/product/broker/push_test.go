package broker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

type publishing struct {
	t        *testing.T
	host     *host
	github   *fakeGitHub
	remote   string
	checkout string
	client   *http.Client
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=agent", "-c", "user.email=agent@example.invalid", "-c", "protocol.file.allow=always"}, args...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func startPublishing(t *testing.T) *publishing {
	t.Helper()
	base := t.TempDir()
	p := &publishing{t: t, remote: filepath.Join(base, "remote", "example", "demo.git"), checkout: filepath.Join(base, "checkout")}
	if err := os.MkdirAll(filepath.Dir(p.remote), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, base, "init", "--quiet", "--bare", "--initial-branch=main", p.remote)
	git(t, base, "init", "--quiet", "--initial-branch=main", p.checkout)
	p.commit("base")
	git(t, p.checkout, "remote", "add", "origin", p.remote)
	git(t, p.checkout, "push", "--quiet", "origin", "main")
	git(t, p.checkout, "fetch", "--quiet", "origin")
	t.Setenv("AI_CREW_GITHUB_REMOTE", "file://"+filepath.Join(base, "remote"))
	p.host, p.github = githubHost(t)
	p.client = runClient(p.host.register("run-a"))
	return p
}

func (p *publishing) commit(message string) string {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.checkout, "work.txt"), []byte(message+"\n"), 0o600); err != nil {
		p.t.Fatal(err)
	}
	git(p.t, p.checkout, "add", "work.txt")
	git(p.t, p.checkout, "commit", "--quiet", "--message", message)
	return git(p.t, p.checkout, "rev-parse", "HEAD")
}

func (p *publishing) bundle(spec ...string) string {
	p.t.Helper()
	path := filepath.Join(p.t.TempDir(), "push.bundle")
	git(p.t, p.checkout, append([]string{"bundle", "create", "--quiet", path}, spec...)...)
	data, err := os.ReadFile(path)
	if err != nil {
		p.t.Fatal(err)
	}
	return string(data)
}

func (p *publishing) push(branch, bundle string) (int, string) {
	p.t.Helper()
	return post(p.t, p.client, "/github/push?branch="+branch, "", "application/octet-stream", bundle)
}

func (p *publishing) published(branch string) string {
	p.t.Helper()
	out, _ := exec.Command("git", "-C", p.remote, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out))
}

func (p *publishing) audit() string {
	p.t.Helper()
	return eventNames(events(p.t, filepath.Join(p.host.evidence, "runs", "run-a", evidence.AuditFile)))
}

func TestGatewayPublishesOnlyAppendOnlyHistoryUnderTheRunsPrefix(t *testing.T) {
	p := startPublishing(t)
	base := git(t, p.checkout, "rev-parse", "main")
	response, err := p.client.Get("http://run/github/heads")
	if err != nil {
		t.Fatal(err)
	}
	var known struct {
		Repository string            `json:"repository"`
		Prefix     string            `json:"prefix"`
		Heads      map[string]string `json:"heads"`
	}
	if err := json.NewDecoder(response.Body).Decode(&known); err != nil || known.Repository != "example/demo" || known.Prefix != "ai/check/" || known.Heads["refs/heads/main"] != base {
		t.Fatalf("the run does not see its repository, prefix, and published branches: %v %+v", err, known)
	}
	_ = response.Body.Close()

	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	first := p.commit("first step")
	if status, body := p.push("ai/check/feature", p.bundle("ai/check/feature", "--not", "origin/main")); status != http.StatusOK || p.published("ai/check/feature") != first {
		t.Fatalf("a new branch under the prefix was not published: %d %s", status, body)
	}
	if names := p.audit(); !strings.Contains(names, "github.push_authorized,github.pushed") {
		t.Fatalf("the push was not authorized in the audit before it happened: %s", names)
	}
	minted := p.github.requests()
	write := minted[len(minted)-1]
	if len(write.Repositories) != 1 || write.Repositories[0] != "demo" || write.Permissions["contents"] != "write" || write.Permissions["workflows"] != "" || write.Permissions["pull_requests"] != "" || write.Permissions["administration"] != "" {
		t.Fatalf("the push credential is wider than contents on the run's repository: %+v", write)
	}
	if recorded, err := os.ReadFile(filepath.Join(p.host.evidence, "runs", "run-a", evidence.AuditFile)); err != nil || strings.Contains(string(recorded), "ghs_fake") {
		t.Fatalf("the audit holds a GitHub token: %v", err)
	}
	if revoked := p.github.revocations(); len(revoked) != 1 {
		t.Fatalf("the push credential was not revoked after use: %v", revoked)
	}

	before := len(p.github.requests())
	if status, _ := p.push("ai/check/feature", p.bundle("ai/check/feature", "--not", "origin/main")); status != http.StatusOK || len(p.github.requests()) != before {
		t.Fatalf("pushing published history again was not a no-op without a write credential: %d", status)
	}
	second := p.commit("second step")
	if status, body := p.push("ai/check/feature", p.bundle("ai/check/feature", "--not", first)); status != http.StatusOK || p.published("ai/check/feature") != second {
		t.Fatalf("an appended commit was not published: %d %s", status, body)
	}

	git(t, p.checkout, "commit", "--quiet", "--amend", "--message", "rewritten")
	if status, body := p.push("ai/check/feature", p.bundle("ai/check/feature", "--not", "origin/main")); status != http.StatusForbidden || !strings.Contains(body, "append-only") || p.published("ai/check/feature") != second {
		t.Fatalf("rewritten history replaced the published branch: %d %s", status, body)
	}
	for _, outside := range []string{"main", "ai/other/feature", "ai/check/", "ai/check/../../main"} {
		if status, _ := p.push(outside, p.bundle("ai/check/feature", "--not", "origin/main")); status != http.StatusForbidden || p.published("main") != base || p.published("ai/other/feature") != "" {
			t.Fatalf("a push to %q outside the run's prefix was accepted: %d", outside, status)
		}
	}
	if names := p.audit(); strings.Count(names, "github.push_refused") != 5 {
		t.Fatalf("each refused push was not audited: %s", names)
	}
}

func TestGatewayRefusesBundlesThatDoNotBelongToThePublishedRepository(t *testing.T) {
	p := startPublishing(t)
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	unpublished := p.commit("never published")
	p.commit("built on it")
	git(t, p.checkout, "branch", "ai/check/second")
	for name, bundle := range map[string]string{
		"a bundle that needs a commit GitHub does not have": p.bundle("ai/check/feature", "--not", unpublished),
		"a bundle with two branches":                        p.bundle("ai/check/feature", "ai/check/second", "--not", "origin/main"),
		"a body that is not a bundle":                       "not a bundle",
		"a bundle whose head is a tag":                      p.bundle(git(t, p.checkout, "tag", "--annotate", "--message", "tagged", "v1")+"v1", "--not", "origin/main"),
	} {
		if status, body := p.push("ai/check/feature", bundle); status != http.StatusForbidden || p.published("ai/check/feature") != "" {
			t.Fatalf("%s was published: %d %s", name, status, body)
		}
	}
	whole := p.bundle("ai/check/feature", "--not", "origin/main")
	for _, branch := range []string{"main", "ai/other/feature", "ai/check/", "ai/check/../../main", "ai/check/feature.lock", "ai/check/@{1}"} {
		if status, body := p.push(url.PathEscape(branch), whole); status != http.StatusForbidden {
			t.Fatalf("a push to %q was not refused: %d %s", branch, status, body)
		}
	}
	if heads := git(t, p.remote, "for-each-ref", "--format=%(refname)", "refs/"); heads != "refs/heads/main" {
		t.Fatalf("a refused push changed the remote: %s", heads)
	}
	for _, request := range p.github.requests() {
		if request.Permissions["contents"] == "write" {
			t.Fatal("a write credential was minted for a refused push")
		}
	}
}

func TestAppendOnlyHoldsForABranchAmongThousands(t *testing.T) {
	p := startPublishing(t)
	base := git(t, p.checkout, "rev-parse", "main")
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/zz-last")
	published := p.commit("published")
	git(t, p.checkout, "push", "--quiet", p.remote, "ai/check/zz-last")
	var branches strings.Builder
	for serial := range 3000 {
		fmt.Fprintf(&branches, "create refs/heads/ai/check/earlier-%04d %s\n", serial, base)
	}
	seed := exec.Command("git", "-C", p.remote, "update-ref", "--stdin")
	seed.Stdin = strings.NewReader(branches.String())
	if out, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("seed branches: %v\n%s", err, out)
	}
	response, err := p.client.Get("http://run/github/heads")
	if err != nil {
		t.Fatal(err)
	}
	var known struct {
		Heads map[string]string `json:"heads"`
	}
	if err := json.NewDecoder(response.Body).Decode(&known); err != nil || len(known.Heads) != 3002 || known.Heads["refs/heads/ai/check/zz-last"] != published {
		t.Fatalf("the run does not see every published branch: %v, %d branches", err, len(known.Heads))
	}
	_ = response.Body.Close()
	git(t, p.checkout, "commit", "--quiet", "--amend", "--message", "rewritten")
	before := len(p.github.requests())
	if status, body := p.push("ai/check/zz-last", p.bundle("ai/check/zz-last", "--not", "main")); status != http.StatusForbidden || !strings.Contains(body, "append-only") || p.published("ai/check/zz-last") != published {
		t.Fatalf("rewritten history was not refused by the host for a branch among thousands: %d %s", status, body)
	}
	for _, request := range p.github.requests()[before:] {
		if request.Permissions["contents"] == "write" {
			t.Fatal("a write credential was minted for history the host should have refused")
		}
	}
}

func TestGatewayRefusesABundleThatNeedsMoreMemoryThanItsBudget(t *testing.T) {
	t.Setenv("AI_CREW_GIT_MEMORY_MIB", "300")
	p := startPublishing(t)
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	small := p.commit("fits the budget")
	if status, body := p.push("ai/check/feature", p.bundle("ai/check/feature", "--not", "origin/main")); status != http.StatusOK || p.published("ai/check/feature") != small {
		t.Fatalf("an ordinary push failed under the memory budget: %d %s", status, body)
	}
	inflating := filepath.Join(p.checkout, "inflating.bin")
	if err := os.WriteFile(inflating, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(inflating, 400<<20); err != nil {
		t.Fatal(err)
	}
	git(t, p.checkout, "add", "inflating.bin")
	git(t, p.checkout, "commit", "--quiet", "--message", "small on the wire, large in memory")
	bundle := p.bundle("ai/check/feature", "--not", small)
	if len(bundle) > 8<<20 {
		t.Fatalf("the bundle is %d bytes, too large to show that the wire size is not the limit", len(bundle))
	}
	if status, body := p.push("ai/check/feature", bundle); status != http.StatusForbidden || !strings.Contains(body, "memory") || p.published("ai/check/feature") != small {
		t.Fatalf("a bundle that unpacks beyond the memory budget was not refused: %d %s", status, body)
	}
}

func TestABundleThatIsCostlyToUnpackIsCutOffWithinItsBudget(t *testing.T) {
	t.Setenv("AI_CREW_GIT_CPU_SECONDS", "2")
	p := startPublishing(t)
	parent := git(t, p.checkout, "rev-parse", "main")
	tree := git(t, p.checkout, "rev-parse", "main^{tree}")
	bundle := bundleThatIsCheapToSendAndCostlyToUnpack(parent, tree, "refs/heads/ai/check/costly", 60)
	if len(bundle) > 1<<20 {
		t.Fatalf("the bundle is %d bytes, too large to show that the wire size is not the limit", len(bundle))
	}
	other := runClient(p.host.register("run-b"))
	started := time.Now()
	finished := make(chan struct{})
	var status int
	var body string
	go func() {
		status, body = p.push("ai/check/costly", bundle)
		close(finished)
	}()
	time.Sleep(time.Second)
	response, err := other.Get("http://run/github/heads")
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("another run's GitHub access waited behind a costly bundle: %v", err)
	}
	_ = response.Body.Close()
	<-finished
	if elapsed := time.Since(started); status != http.StatusForbidden || !strings.Contains(body, "processor time") || elapsed > 30*time.Second || p.published("ai/check/costly") != "" {
		t.Fatalf("a bundle that is costly to unpack was not cut off within its budget: %d after %s: %s", status, elapsed, body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(processesWorkingUnder(p.host.data)) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if left := processesWorkingUnder(p.host.data); len(left) > 0 {
		t.Fatalf("Git processes outlived the refused push: %v", left)
	}
}

func TestAStalledUploadDoesNotBlockOtherRuns(t *testing.T) {
	p := startPublishing(t)
	stalled, err := net.Dial("unix", filepath.Join(p.host.runtime, "ai-crew", "runs", "run-a", broker.RunSocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stalled.Close() }()
	if _, err := stalled.Write([]byte("POST /github/push?branch=ai/check/feature HTTP/1.1\r\nHost: run\r\nContent-Length: 4096\r\n\r\npartial")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	queued := runClient(p.host.attach("run-a"))
	queued.Timeout = 2 * time.Second
	if status, _ := post(t, queued, "/github/push?branch=ai/check/feature", "", "application/octet-stream", "second upload"); status != 0 {
		t.Fatalf("a second push of the same run did not wait for the first: %d", status)
	}
	if _, err := queued.Get("http://run/github/heads"); err == nil {
		t.Fatal("a branch listing of the same run did not wait for its push")
	}
	if spooled, _ := filepath.Glob(filepath.Join(p.host.data, "ai-crew", "broker", "git", "bundle-*")); len(spooled) != 1 {
		t.Fatalf("the run holds %d spooled uploads on the host instead of one", len(spooled))
	}
	other := runClient(p.host.register("run-b"))
	response, err := other.Get("http://run/github/heads")
	if err != nil {
		t.Fatalf("another run's GitHub access hung behind a stalled upload: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("another run's GitHub access failed behind a stalled upload: %d", response.StatusCode)
	}
}

func TestALosingBrokerStartupLeavesTheRunningBrokersWorkIntact(t *testing.T) {
	p := startPublishing(t)
	stalled, err := net.Dial("unix", filepath.Join(p.host.runtime, "ai-crew", "runs", "run-a", broker.RunSocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stalled.Close() }()
	if _, err := stalled.Write([]byte("POST /github/push?branch=ai/check/feature HTTP/1.1\r\nHost: run\r\nContent-Length: 4096\r\n\r\npartial")); err != nil {
		t.Fatal(err)
	}
	spooled := filepath.Join(p.host.data, "ai-crew", "broker", "git", "bundle-*")
	deadline := time.Now().Add(5 * time.Second)
	for found, _ := filepath.Glob(spooled); len(found) != 1; found, _ = filepath.Glob(spooled) {
		if time.Now().After(deadline) {
			t.Fatalf("the running broker holds %d spooled uploads instead of one", len(found))
		}
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, aiBinary, "broker").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "another broker is already running") {
		t.Fatalf("a second broker did not stop at the running one: %v\n%s", err, out)
	}
	if found, _ := filepath.Glob(spooled); len(found) != 1 {
		t.Fatal("a losing broker startup removed the running broker's in-flight upload")
	}
}

func TestPushIsBlockedWhenTheAuditCannotRecordIt(t *testing.T) {
	p := startPublishing(t)
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	p.commit("first step")
	bundle := p.bundle("ai/check/feature", "--not", "origin/main")
	if err := os.Chmod(filepath.Join(p.host.evidence, "runs", "run-a", evidence.AuditFile), 0o400); err != nil {
		t.Fatal(err)
	}
	if status, _ := p.push("ai/check/feature", bundle); status != http.StatusServiceUnavailable || p.published("ai/check/feature") != "" {
		t.Fatalf("a push happened without a durable audit record: %d", status)
	}
}

func TestOneRunCannotFillTheAuditForOtherRuns(t *testing.T) {
	t.Setenv("AI_CREW_RUN_AUDIT_BYTES", "4096")
	p := startPublishing(t)
	auditPath := filepath.Join(p.host.evidence, "runs", "run-a", evidence.AuditFile)
	endless := strings.Repeat("x", 1000)
	if status, body := p.push("ai/check/"+endless, "bundle"); status != http.StatusForbidden || !strings.Contains(body, "longer than") {
		t.Fatalf("an oversized branch name was not refused: %d %s", status, body)
	}
	if recorded, err := os.ReadFile(auditPath); err != nil || strings.Contains(string(recorded), endless) {
		t.Fatalf("the audit holds the oversized branch name: %v", err)
	}
	status, body := http.StatusOK, ""
	for attempt := 0; attempt < 200 && status == http.StatusOK; attempt++ {
		status, body = post(t, p.client, "/github/token", "", "", "")
	}
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "audit budget") {
		t.Fatalf("the run kept receiving tokens past its audit budget: %d %s", status, body)
	}
	if status, _ := post(t, p.client, "/github/token", "", "", ""); status != http.StatusServiceUnavailable {
		t.Fatalf("a run past its audit budget received a token: %d", status)
	}
	if names := p.audit(); strings.Count(names, "audit.budget_spent") != 1 {
		t.Fatalf("the spent budget was not recorded exactly once: %s", names)
	}
	if info, err := os.Stat(auditPath); err != nil || info.Size() > 2*4096 {
		t.Fatalf("the run's audit grew past its budget: %v", err)
	}
	if status, body := post(t, runClient(p.host.register("run-b")), "/github/token", "", "", ""); status != http.StatusOK {
		t.Fatalf("one run's spent audit budget stopped another run: %d %s", status, body)
	}
}
