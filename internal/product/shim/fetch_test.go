package shim

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

func TestGitFetchHelperRoutesOnlyTheExactRepositoryThroughTheBroker(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git-remote-https"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(GitHubRepositoryEnv, "org/repo")
	for _, test := range []struct{ path, target string }{
		{"org/repo", telemetry.ContainerEndpoint + "/github/fetch/org/repo.git"},
		{"Org/Repo.git", telemetry.ContainerEndpoint + "/github/fetch/org/repo.git"},
		{"org/repo-other.git", "https://github.com/org/repo-other.git"},
		{"org/other-repo", "https://github.com/org/other-repo"},
	} {
		var out, complaint bytes.Buffer
		shim := Shim{In: strings.NewReader(""), Out: &out, Err: &complaint}
		code := shim.Run(context.Background(), []string{"git-fetch", "origin", FetchScheme + "://github.com/" + test.path})
		if code != 0 || out.String() != "origin\n"+test.target+"\n" {
			t.Errorf("route %q = %q, status %d, stderr %q", test.path, out.String(), code, complaint.String())
		}
	}
}
