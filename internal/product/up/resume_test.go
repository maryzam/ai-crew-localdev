package up

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func TestCodexResumeKeepsOptionsAndPromptAtTheirNativeBoundaries(t *testing.T) {
	for _, example := range []struct{ original, resumed []string }{
		{[]string{"codex", "exec", "--", "prompt"}, []string{"codex", "exec", "resume", "--last", "--", "prompt"}},
		{[]string{"codex", "-m", "exec", "exec", "--json", "prompt"}, []string{"codex", "-m", "exec", "exec", "--json", "resume", "--last", "prompt"}},
		{[]string{"codex", "exec", "resume"}, []string{"codex", "exec", "resume", "--last", "resume"}},
		{[]string{"codex", "exec", "resume", "--last", "prompt"}, []string{"codex", "exec", "resume", "--last", "prompt"}},
		{[]string{"codex", "exec", "--image", "pic.png", "--", "prompt"}, []string{"codex", "exec", "resume", "--last", "--image", "pic.png", "--", "prompt"}},
		{[]string{"codex", "exec", "--image", "pic.png", "--sandbox=workspace-write", "prompt"}, nil},
		{[]string{"codex", "exec", "--image", "pic.png", "-sworkspace-write", "prompt"}, nil},
	} {
		resumed, ok := resumeCommand("codex", example.original)
		if ok != (example.resumed != nil) || !slices.Equal(resumed, example.resumed) {
			t.Fatalf("%q cannot resume its prompt with the original options: %q", example.original, resumed)
		}
	}
}

func TestContinuationStopsWhenItsWaitCannotBeRecorded(t *testing.T) {
	root, err := evidence.Open(filepath.Join(t.TempDir(), "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(-time.Minute)
	if err := root.AppendRunEvent("run-a", broker.UsageLimitEvent, broker.UsageLimit{Agent: "claude", ResetAt: &reset}); err != nil {
		t.Fatal(err)
	}
	dir, err := root.RunDir("run-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, evidence.RunFile), 0o400); err != nil {
		t.Fatal(err)
	}
	var diagnostic bytes.Buffer
	service := New(agents.Default(), Console{Out: io.Discard, Err: &diagnostic})
	err = service.continueAfterLimits(context.Background(), root, nil, broker.RunSpec{Run: "run-a"}, "container-a", "/project", []string{"claude", "-p", "continue"}, time.Time{}, ExitError{Code: 7})
	var exit ExitError
	if !errors.As(err, &exit) || exit.Code != 7 || !strings.Contains(diagnostic.String(), "could not record run.limit_wait") {
		t.Fatalf("continuation did not stop with its original exit status and a visible evidence error: %v", err)
	}
}
