//go:build integration

package blackbox

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/wirecapture"
)

func TestPinnedCLIsExposeRequestHeadersThatMatchTheirTelemetry(t *testing.T) {
	for _, c := range agentCases {
		t.Run(c.agent, func(t *testing.T) {
			cli := buildCLIImage(t, c.agent, c.pinned)
			var mu sync.Mutex
			requests := 0
			model := func(s sentinels, l *modelLog) http.Handler {
				next := c.model(s, l)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/responses")) {
						mu.Lock()
						requests++
						w.Header().Set("Request-Id", fmt.Sprintf("request-header-%d", requests))
						mu.Unlock()
					}
					next.ServeHTTP(w, r)
				})
			}
			run := newTelemetryRun(t, cli, model, 0)
			spec := c.run(t, run)
			run.execute(t, spec)
			if err := run.recorder.Close(); err != nil {
				t.Fatal(err)
			}
			var expected []string
			if err := wirecapture.Each(run.root, run.context.RunID, func(exchange wirecapture.Exchange, _, _ []byte) error {
				generation := strings.HasSuffix(exchange.Path, "/messages") || strings.HasSuffix(exchange.Path, "/responses")
				if exchange.Method == http.MethodPost && exchange.Status == http.StatusOK && generation {
					header := http.Header(exchange.ResponseHeaders).Get("Request-Id")
					if c.agent == "codex" {
						header = http.Header(exchange.RequestHeaders).Get("Traceparent")
					}
					expected = append(expected, header)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			var visit func(any)
			visit = func(value any) {
				switch node := value.(type) {
				case map[string]any:
					if node["key"] == "request_id" {
						if field, ok := node["value"].(map[string]any); ok {
							if id, ok := field["stringValue"].(string); ok {
								found[id] = true
							}
						}
					}
					trace, _ := node["traceId"].(string)
					span, _ := node["spanId"].(string)
					if trace != "" && span != "" {
						found[trace+"/"+span] = true
					}
					for _, child := range node {
						visit(child)
					}
				case []any:
					for _, child := range node {
						visit(child)
					}
				}
			}
			for _, line := range run.stored(t, spec.label, "logs", "spans") {
				var value any
				if err := json.Unmarshal(line, &value); err != nil {
					t.Fatal(err)
				}
				visit(value)
			}
			if len(expected) < 2 {
				t.Fatal("the native tool turn did not make two generation requests")
			}
			seen := map[string]bool{}
			for _, header := range expected {
				key := header
				if c.agent == "codex" {
					parts := strings.Split(header, "-")
					if len(parts) != 4 {
						t.Fatal("the captured Codex generation has no W3C traceparent header")
					}
					key = parts[1] + "/" + parts[2]
				}
				if seen[key] {
					t.Fatalf("%s reused a correlation identifier across generation requests", c.agent)
				}
				seen[key] = true
				if !found[key] {
					t.Fatalf("%s request header has no matching native telemetry record", c.agent)
				}
			}
		})
	}
}
