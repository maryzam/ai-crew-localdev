package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

type fakePull struct {
	Number int
	Head   string
	Fork   string
	Base   string
	Title  string
	Body   string
	Draft  bool
	Closed bool
}

func (p *fakePull) wire() map[string]any {
	state, repository := "open", "example/demo"
	if p.Closed {
		state = "closed"
	}
	if p.Fork != "" {
		repository = p.Fork
	}
	return map[string]any{"number": p.Number, "html_url": fmt.Sprintf("https://github.example/example/demo/pull/%d", p.Number), "state": state, "draft": p.Draft,
		"head": map[string]any{"ref": p.Head, "repo": map[string]string{"full_name": repository}}}
}

func (g *fakeGitHub) pull(number int) fakePull {
	g.mu.Lock()
	defer g.mu.Unlock()
	if found, ok := g.pulls[number]; ok {
		return *found
	}
	return fakePull{}
}

func (g *fakeGitHub) seed(pull fakePull) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pulls == nil {
		g.pulls, g.comments = map[int]*fakePull{}, map[int][]string{}
	}
	g.pulls[pull.Number] = &pull
}

func (g *fakeGitHub) serveInstallation(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pulls == nil {
		g.pulls, g.comments = map[int]*fakePull{}, map[int][]string{}
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	serial, _ := strconv.Atoi(token[strings.LastIndex(token, "_")+1:])
	if serial < 1 || serial > len(g.minted) || slices.Contains(g.revoked, token) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && g.minted[serial-1].Permissions["pull_requests"] != "write" {
		http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
		return
	}
	var asked struct {
		Head  string  `json:"head"`
		Base  *string `json:"base"`
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Draft bool    `json:"draft"`
	}
	_ = json.NewDecoder(r.Body).Decode(&asked)
	w.Header().Set("Content-Type", "application/json")
	rest := strings.TrimPrefix(r.URL.Path, "/repos/example/demo")
	number, _ := strconv.Atoi(rest[strings.LastIndex(rest, "/")+1:])
	if strings.HasSuffix(rest, "/comments") {
		number, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rest, "/issues/"), "/comments"))
	}
	target := g.pulls[number]
	switch {
	case r.Method == http.MethodGet && rest == "":
		_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
	case r.Method == http.MethodGet && rest == "/pulls":
		listed := []map[string]any{}
		for _, candidate := range g.pulls {
			if !candidate.Closed && candidate.Fork == "" && "example:"+candidate.Head == r.URL.Query().Get("head") {
				listed = append(listed, candidate.wire())
			}
		}
		_ = json.NewEncoder(w).Encode(listed)
	case r.Method == http.MethodPost && rest == "/pulls":
		created := &fakePull{Number: len(g.pulls) + 1, Head: asked.Head, Draft: asked.Draft}
		created.Base, created.Title, created.Body = *asked.Base, *asked.Title, *asked.Body
		g.pulls[created.Number] = created
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created.wire())
	case target == nil:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(target.wire())
	case r.Method == http.MethodPatch:
		for field, value := range map[*string]*string{&target.Base: asked.Base, &target.Title: asked.Title, &target.Body: asked.Body} {
			if value != nil {
				*field = *value
			}
		}
		_ = json.NewEncoder(w).Encode(target.wire())
	case r.Method == http.MethodPost && strings.HasSuffix(rest, "/comments"):
		g.comments[number] = append(g.comments[number], *asked.Body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"html_url": fmt.Sprintf("https://github.example/example/demo/pull/%d#issuecomment-%d", number, len(g.comments[number]))})
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

func TestHostWritesOnlyTheRunsOwnDraftPullRequest(t *testing.T) {
	h, g := githubHost(t)
	client := runClient(h.register("run-a"))
	ask := func(route, body string) (int, string) {
		return post(t, client, route, "", "application/json", body)
	}
	if status, said := ask("/github/pulls", `{"head":"ai/check/feature","title":"Add the feature","body":"BODY-TEXT-ONE"}`); status != http.StatusOK || !strings.Contains(said, `"created draft"`) || !strings.Contains(said, "/pull/1") {
		t.Fatalf("the draft pull request was not created: %d %s", status, said)
	}
	if created := g.pull(1); !created.Draft || created.Head != "ai/check/feature" || created.Base != "main" || created.Title != "Add the feature" {
		t.Fatalf("the pull request is not a draft from the run's branch onto the default branch: %+v", created)
	}
	minted := g.requests()
	write := minted[len(minted)-1]
	if write.Permissions["pull_requests"] != "write" || write.Permissions["contents"] != "" || write.Permissions["workflows"] != "" || len(write.Repositories) != 1 || len(g.revocations()) != 1 {
		t.Fatalf("the pull request credential is wider than pull requests on the run's repository, or was not revoked: %+v, %d revoked", write, len(g.revocations()))
	}
	if status, said := ask("/github/pulls", `{"head":"ai/check/feature","title":"Add the feature, revised"}`); status != http.StatusOK || !strings.Contains(said, `"updated draft"`) || g.pull(1).Title != "Add the feature, revised" || g.pull(2).Number != 0 {
		t.Fatalf("creating again did not update the run's existing draft: %d %s", status, said)
	}
	if status, said := ask("/github/pulls/edit", `{"number":1,"body":"BODY-TEXT-TWO"}`); status != http.StatusOK || g.pull(1).Body != "BODY-TEXT-TWO" || g.pull(1).Title != "Add the feature, revised" {
		t.Fatalf("editing the body failed or changed the title: %d %s", status, said)
	}
	if status, said := ask("/github/pulls/comment", `{"head":"ai/check/feature","body":"review notes"}`); status != http.StatusOK || !strings.Contains(said, `"commented on"`) || len(g.comments[1]) != 1 {
		t.Fatalf("commenting on the run's pull request failed: %d %s", status, said)
	}

	g.seed(fakePull{Number: 2, Head: "feature/by-a-human", Draft: true})
	g.seed(fakePull{Number: 3, Head: "ai/check/feature", Fork: "attacker/demo", Draft: true})
	g.seed(fakePull{Number: 4, Head: "ai/check/closed", Draft: true, Closed: true})
	g.seed(fakePull{Number: 5, Head: "ai/check/ready", Draft: false})
	for name, attempt := range map[string][2]string{
		"a pull request from a branch outside the prefix":   {"/github/pulls", `{"head":"main","title":"x"}`},
		"a pull request from another run's prefix":          {"/github/pulls", `{"head":"ai/other/feature","title":"x"}`},
		"a title with a second line":                        {"/github/pulls", `{"head":"ai/check/second","title":"x\ny"}`},
		"an edit of a human's pull request":                 {"/github/pulls/edit", `{"number":2,"title":"taken over"}`},
		"a comment on a human's pull request":               {"/github/pulls/comment", `{"number":2,"body":"hello"}`},
		"an edit of a fork's pull request with our branch":  {"/github/pulls/edit", `{"number":3,"title":"taken over"}`},
		"a comment on a closed pull request":                {"/github/pulls/comment", `{"number":4,"body":"hello"}`},
		"an edit of a pull request that is no longer draft": {"/github/pulls/edit", `{"number":5,"title":"changed after review started"}`},
		"an edit with no pull request for the branch":       {"/github/pulls/edit", `{"head":"ai/check/nothing","title":"x"}`},
		"a pull request onto a branch the run does not own": {"/github/pulls", `{"head":"ai/check/second","base":"release","title":"x"}`},
		"a move onto a branch the run does not own":         {"/github/pulls/edit", `{"number":1,"base":"release"}`},
	} {
		before := len(g.requests())
		if status, said := ask(attempt[0], attempt[1]); status != http.StatusForbidden {
			t.Fatalf("%s was not refused: %d %s", name, status, said)
		}
		for _, request := range g.requests()[before:] {
			if request.Permissions["pull_requests"] == "write" {
				t.Fatalf("a write credential was minted for %s", name)
			}
		}
	}
	if status, said := ask("/github/pulls/edit", `{"number":1,"base":"ai/check/earlier"}`); status != http.StatusOK || g.pull(1).Base != "ai/check/earlier" {
		t.Fatalf("stacking the draft on the run's own branch failed: %d %s", status, said)
	}
	if g.pull(2).Title != "" || g.pull(3).Title != "" || g.pull(5).Title != "" || len(g.comments[2])+len(g.comments[4]) != 0 || g.pull(6).Number != 0 {
		t.Fatal("a refused request changed GitHub")
	}
	if status, said := ask("/github/pulls/comment", `{"number":5,"body":"still allowed"}`); status != http.StatusOK || len(g.comments[5]) != 1 {
		t.Fatalf("commenting on the run's pull request after it left draft failed: %d %s", status, said)
	}

	auditPath := filepath.Join(h.evidence, "runs", "run-a", evidence.AuditFile)
	names := eventNames(events(t, auditPath))
	if strings.Count(names, "github.pull_authorized,github.pull_written") != 6 || strings.Count(names, "github.pull_refused") != 11 {
		t.Fatalf("the audit does not show each write authorized before it happened and each refusal: %s", names)
	}
	if recorded, err := os.ReadFile(auditPath); err != nil || bytes.Contains(recorded, []byte("BODY-TEXT")) || bytes.Contains(recorded, []byte("ghs_fake")) {
		t.Fatalf("the audit holds pull request text or a credential: %v", err)
	}
	if err := os.Chmod(auditPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if status, _ := ask("/github/pulls", `{"head":"ai/check/unrecorded","title":"x"}`); status != http.StatusServiceUnavailable || g.pull(6).Number != 0 {
		t.Fatalf("a pull request was written without a durable audit record: %d", status)
	}
}

func TestGhWrapperSendsOnlyPullRequestWritesToTheHost(t *testing.T) {
	p := startPublishing(t)
	git(t, p.checkout, "switch", "--quiet", "--create", "ai/check/feature")
	git(t, p.checkout, "commit", "--quiet", "--allow-empty", "--message", "Subject from the commit", "--message", "Body from the commit")
	fakeGH := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(fakeGH, []byte("#!/bin/sh\necho \"real gh ran: $*\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(p.host.runtime, "ai-crew", "runs", "run-a", broker.RunSocketName)
	gh := func(input string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := shim.Shim{Socket: socket, GH: fakeGH, GitDir: filepath.Join(p.checkout, ".git"), In: strings.NewReader(input), Out: &out, Err: &errOut}.Run(context.Background(), append([]string{"gh"}, args...))
		return code, out.String(), errOut.String()
	}
	if code, out, said := gh("", "pr", "new", "--fill", "--draft"); code != 0 || !strings.Contains(out, "/pull/1") || !strings.Contains(said, "created draft pull request #1") || strings.Contains(out, "real gh ran") {
		t.Fatalf("gh pr create did not go to the host: %d %q %q", code, out, said)
	}
	if created := p.github.pull(1); created.Head != "ai/check/feature" || created.Title != "Subject from the commit" || created.Body != "Body from the commit" {
		t.Fatalf("the pull request does not carry the current branch and the commit's text: %+v", created)
	}
	if code, _, said := gh("", "pr", "edit", "1", "--title=Retitled", "-B", "main"); code != 0 || !strings.Contains(said, "updated draft pull request #1") || p.github.pull(1).Title != "Retitled" {
		t.Fatalf("gh pr edit did not go to the host: %d %q", code, said)
	}
	if code, _, said := gh("notes from standard input", "pr", "comment", "https://github.example/example/demo/pull/1", "--body-file", "-"); code != 0 || !strings.Contains(said, "commented on pull request #1") || len(p.github.comments[1]) != 1 || p.github.comments[1][0] != "notes from standard input" {
		t.Fatalf("gh pr comment did not go to the host: %d %q", code, said)
	}
	if code, out, said := gh("", "pr", "create", "--title", "x", "--reviewer", "someone"); code == 0 || !strings.Contains(said, "did not happen") || !strings.Contains(said, "--reviewer") || !strings.Contains(said, "--title") || out != "" {
		t.Fatalf("an unsupported option was not refused with the supported ones: %d %q", code, said)
	}
	if code, out, _ := gh("", "pr", "view", "1"); code != 0 || !strings.Contains(out, "real gh ran: pr view 1") {
		t.Fatalf("a read did not go to the real gh: %d %q", code, out)
	}
}
