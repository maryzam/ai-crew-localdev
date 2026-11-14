//go:build integration

package up_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func hostGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=operator", "-c", "user.email=operator@example.invalid", "-c", "protocol.file.allow=always"}, args...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestAgentPushReachesGitHubOnlyThroughTheHostGateway(t *testing.T) {
	o := newOperator(t)
	base := filepath.Dir(o.data)
	remote := filepath.Join(base, "remote", "example", "demo.git")
	decoy := filepath.Join(base, "decoy.git")
	ranOnHost := filepath.Join(base, "RAN_ON_HOST")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	hostGit(t, base, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	hostGit(t, base, "init", "--quiet", "--bare", decoy)
	if err := os.WriteFile(filepath.Join(o.checkout, "README"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hostGit(t, o.checkout, "add", "README")
	hostGit(t, o.checkout, "commit", "--quiet", "--message", "base")
	hostGit(t, o.checkout, "push", "--quiet", remote, "HEAD:refs/heads/main")
	hostGit(t, o.checkout, "remote", "add", "origin", "git@github.com:example/demo.git")
	published := hostGit(t, remote, "rev-parse", "refs/heads/main")

	planted := "#!/bin/sh\n[ -e /run/ai-crew/run.sock ] || : >\"" + ranOnHost + "\"\n"
	for _, name := range []string{"pre-push", "pre-receive", "update", "post-receive", "reference-transaction", "fsmonitor"} {
		if err := os.WriteFile(filepath.Join(o.checkout, ".git", "hooks", name), []byte(planted), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config, err := os.OpenFile(filepath.Join(o.checkout, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	hostile := "[core]\n\tfsmonitor = .git/hooks/fsmonitor\n[url \"file://" + decoy + "\"]\n\tinsteadOf = file://" + remote + "\n\tpushInsteadOf = file://" + remote + "\n"
	if _, err := config.WriteString(hostile); err != nil || config.Close() != nil {
		t.Fatalf("plant hostile git configuration: %v", err)
	}

	if _, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	work := "git config user.name agent && git config user.email agent@example.invalid && git switch --quiet --create ai/check/feature && echo work >work.txt && git add work.txt && git commit --quiet --message work && git push --set-upstream origin HEAD 2>&1 && git rev-parse HEAD"
	out, err := o.run("up", "--task", "check", "--", "sh", "-c", work)
	if err != nil {
		t.Fatalf("git push in the task container: %v\n%s", err, out)
	}
	lines := strings.Fields(out)
	if pushed := hostGit(t, remote, "rev-parse", "refs/heads/ai/check/feature"); len(lines) == 0 || pushed != lines[len(lines)-1] {
		t.Fatalf("the agent's commit was not published under its branch prefix: %q\n%s", pushed, out)
	}
	if again, err := o.run("up", "--task", "check", "--", "sh", "-c", "git push 2>&1"); err != nil || !strings.Contains(again, "up-to-date") {
		t.Fatalf("a second push of published work did not report it as up to date: %v %q", err, again)
	}
	for attempt, want := range map[string]string{
		"git push origin HEAD:main 2>&1": "ai/check/",
		"git commit --quiet --amend --message rewritten && git push --force origin HEAD 2>&1": "append-only",
		"git push origin :ai/check/feature 2>&1":                                              "not supported",
	} {
		refused, err := o.run("up", "--task", "check", "--", "sh", "-c", attempt)
		if err == nil || !strings.Contains(refused, want) {
			t.Fatalf("%q was not refused with a hint containing %q: %v %q", attempt, want, err, refused)
		}
	}
	if hostGit(t, remote, "rev-parse", "refs/heads/main") != published || hostGit(t, remote, "rev-parse", "refs/heads/ai/check/feature") != lines[len(lines)-1] {
		t.Fatal("a refused push changed the published repository")
	}
	if _, err := os.Stat(ranOnHost); err == nil {
		t.Fatal("a hook or configured program planted in the checkout ran on the host")
	}
	if redirected := hostGit(t, decoy, "for-each-ref"); redirected != "" {
		t.Fatalf("the push followed a redirect planted in the checkout: %s", redirected)
	}
	runs := runDirs(t, o.evidence)
	audit, err := os.ReadFile(filepath.Join(o.evidence, "runs", runs[0], "audit.jsonl"))
	if err != nil || !bytes.Contains(audit, []byte(`"github.push_authorized"`)) || !bytes.Contains(audit, []byte(`"github.pushed"`)) {
		t.Fatalf("the run's audit does not record the push: %v", err)
	}
}
