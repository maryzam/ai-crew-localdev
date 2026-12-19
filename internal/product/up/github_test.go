package up

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

func TestHostLoginGitConfigSeparatesFetchAndPush(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(config, []byte(gitHostLoginConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = dir
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	for _, prefix := range []string{"https://github.com/", "git@github.com:", "ssh://git@github.com/"} {
		git("config", "remote.origin.url", prefix+"example/demo.git")
		if got := git("remote", "get-url", "origin"); got != telemetry.ContainerEndpoint+"/github/fetch/example/demo.git" {
			t.Errorf("fetch for %q resolved to %q", prefix, got)
		}
		if got := git("remote", "get-url", "--push", "origin"); got != "aicrew://github.com/example/demo.git" {
			t.Errorf("push for %q resolved to %q", prefix, got)
		}
	}
}
