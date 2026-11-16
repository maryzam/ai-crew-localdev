//go:build integration

package blackbox

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestPinnedCLIsExposeRequestHeadersThatMatchTheirTelemetry(t *testing.T) {
	for _, c := range agentCases {
		t.Run(c.agent, func(t *testing.T) {
			cli := buildCLIImage(t, c.agent, c.pinned)
			var mu sync.Mutex
			var expected []string
			model := func(s sentinels, l *modelLog) http.Handler {
				next := c.model(s, l)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/responses")) {
						mu.Lock()
						id := fmt.Sprintf("request-header-%d", len(expected)+1)
						w.Header().Set("Request-Id", id)
						if c.agent == "claude" {
							expected = append(expected, id)
						} else {
							expected = append(expected, r.Header.Get("Traceparent"))
						}
						mu.Unlock()
					}
					next.ServeHTTP(w, r)
				})
			}
			run := newTelemetryRun(t, cli, model, 0)
			spec := c.run(t, run)
			run.execute(t, spec)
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
			mu.Lock()
			defer mu.Unlock()
			if len(expected) < 2 {
				t.Fatal("the native tool turn did not make two generation requests")
			}
			seen := map[string]bool{}
			for _, header := range expected {
				key := header
				if c.agent == "codex" {
					parts := strings.Split(header, "-")
					if len(parts) != 4 {
						t.Fatal("Codex did not send a W3C traceparent header")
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
