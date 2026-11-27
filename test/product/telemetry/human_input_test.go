package blackbox

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

func timedRecord(second int, name string, attributes ...string) string {
	return fmt.Sprintf(`{"timeUnixNano":"%d000000000","body":{"stringValue":"%s"},"attributes":[%s]}`, 1_800_000_000+second, name, strings.Join(attributes, ","))
}

func TestLogsCountHumanInputAndIdleTimeAwaitingIt(t *testing.T) {
	root := isolateHome(t)
	const run = "run-human"
	r := startReceiver(t, root, hostContext(run))
	claudeSession := stringAttribute("session.id", "claude-session")
	codexSession := stringAttribute("conversation.id", "codex-session")
	reviewSession := stringAttribute("conversation.id", "review-session")
	nonInteractive := stringAttribute("originator", "codex_exec")
	batches := map[string][]string{
		"/otlp/claude/v1/logs": {
			timedRecord(81, "claude_code.user_prompt", claudeSession),
			timedRecord(82, "claude_code.tool_decision", claudeSession, stringAttribute("source", "config")),
			timedRecord(10, "claude_code.user_prompt", claudeSession),
			timedRecord(12, "claude_code.api_request", claudeSession),
			timedRecord(20, "claude_code.tool_decision", claudeSession, stringAttribute("source", "user_temporary")),
			timedRecord(21, "claude_code.api_request", claudeSession),
		},
		"/otlp/codex/v1/logs": {
			timedRecord(5, "codex.user_prompt", codexSession),
			timedRecord(6, "codex.sse_event", codexSession),
			`{"timeUnixNano":"1800000050000000000","body":{},"attributes":[]}`,
			timedRecord(66, "codex.user_prompt", codexSession),
			timedRecord(100, "codex.user_prompt", reviewSession, nonInteractive),
			timedRecord(101, "codex.api_request", reviewSession, nonInteractive),
			timedRecord(200, "codex.user_prompt", reviewSession, nonInteractive),
		},
	}
	for path, records := range batches {
		body := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[` + strings.Join(records, ",") + `]}]}]}`
		if status := r.post(t, path, "application/json", strings.NewReader(body), nil); status != http.StatusOK {
			t.Fatalf("%s status %d", path, status)
		}
	}
	dir, err := root.RunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	resumed := `{"time":"` + time.Unix(1_800_000_070, 0).UTC().Format(time.RFC3339Nano) + `","event":"run.resumed","data":{"agent":"claude","command":["claude","--continue"],"resume":1}}` + "\n"
	file, err := os.OpenFile(filepath.Join(dir, evidence.RunFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(resumed); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := runAI(t, "logs", run)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"claude: 2 prompts, 1 permission decisions, 19s idle awaiting input",
		"codex: 2 prompts, 0 permission decisions, 1m0s idle awaiting input",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ai logs does not show %q:\n%s", want, out)
		}
	}
}
