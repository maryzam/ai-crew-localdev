package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

func TestHookAdapterStoresThePayloadAsReceivedAndNeverAnswersTheAgent(t *testing.T) {
	h := startHost(t)
	socket := filepath.Join(h.register("run-a").SocketDir, broker.RunSocketName)
	adapter := func(socket string, payload io.Reader, args ...string) string {
		t.Helper()
		var out, said bytes.Buffer
		started := time.Now()
		code := shim.Shim{Socket: socket, In: payload, Out: &out, Err: &said}.Run(context.Background(), append([]string{"hook"}, args...))
		if code != 0 || out.Len() != 0 || time.Since(started) > 4*time.Second {
			t.Fatalf("the adapter answered the agent or held it up: exit %d, output %q, after %s", code, out.String(), time.Since(started))
		}
		return said.String()
	}
	payload := `{"hook_event_name":"PreToolUse","tool_input":{"command":"printf \"a\\tb\" > out"}}`
	if said := adapter(socket, strings.NewReader(payload), "claude"); said != "" {
		t.Fatalf("a hook payload was not recorded: %s", said)
	}
	stored, err := os.ReadFile(filepath.Join(h.evidence, "runs", "run-a", evidence.TelemetryFile))
	if err != nil {
		t.Fatal(err)
	}
	var line struct {
		ResourceLogs []struct {
			Resource struct {
				Attributes []struct {
					Key   string
					Value struct{ StringValue string }
				}
			}
			ScopeLogs []struct {
				LogRecords []struct {
					Body struct{ StringValue string }
				}
			}
		}
	}
	if err := json.Unmarshal(bytes.TrimSpace(stored), &line); err != nil || len(line.ResourceLogs) != 1 || line.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.StringValue != payload {
		t.Fatalf("the stored hook record does not hold the payload as received: %v %s", err, stored)
	}
	stamped := false
	for _, attribute := range line.ResourceLogs[0].Resource.Attributes {
		stamped = stamped || (attribute.Key == "ai.run.id" && attribute.Value.StringValue == "run-a")
	}
	if !stamped {
		t.Fatalf("the stored hook record does not carry the run context: %s", stored)
	}

	unending, held := io.Pipe()
	defer func() { _ = held.Close() }()
	for name, unrecorded := range map[string]string{
		"no run socket":                  adapter(filepath.Join(t.TempDir(), "missing.sock"), strings.NewReader(payload), "claude"),
		"an agent the run does not have": adapter(socket, strings.NewReader(payload), "gemini"),
		"an oversized payload":           adapter(socket, strings.NewReader(strings.Repeat("x", 5<<20)), "claude"),
		"a payload that never ends":      adapter(socket, unending, "claude"),
		"no agent name":                  adapter(socket, strings.NewReader(payload)),
	} {
		if !strings.Contains(unrecorded, "not recorded") {
			t.Fatalf("with %s the adapter did not say the event was not recorded: %q", name, unrecorded)
		}
	}
}
