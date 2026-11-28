package broker_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
)

type stubCodexLogin struct{ binary, digest string }

func (l stubCodexLogin) Load() ([]byte, error) {
	return codexAuth(codexJWT(time.Now().Add(48*time.Hour)), "stub-refresh"), nil
}

func (l stubCodexLogin) RefreshBinary() (string, string, error) { return l.binary, l.digest, nil }

func (stubCodexLogin) Refresh(func(string) error) error { return errors.New("refresh is not expected") }

type completionRecorder struct {
	mu        sync.Mutex
	events    []modelproxy.Event
	completed chan modelproxy.Event
}

func (r *completionRecorder) Record(event modelproxy.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	if event.Decision == modelproxy.Completed {
		r.completed <- event
	}
	return nil
}

type meteredProxy struct {
	front    *httptest.Server
	recorder *completionRecorder
	agent    string
}

func meterUpstream(t *testing.T, agent string, upstream http.HandlerFunc) *meteredProxy {
	t.Helper()
	server := httptest.NewTLSServer(upstream)
	t.Cleanup(server.Close)
	origin, _ := url.Parse(server.URL)
	recorder := &completionRecorder{completed: make(chan modelproxy.Event, 1)}
	var handler http.Handler
	var err error
	switch agent {
	case "claude":
		token := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(token, []byte("sk-ant-oat01-host-credential-for-usage-metering\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		credential, loadErr := modelproxy.LoadClaudeSetupToken(token)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		handler, err = modelproxy.NewClaude(modelproxy.ClaudeConfig{Upstream: origin, Placeholder: broker.Placeholder(agent), Credential: credential, Recorder: recorder, Transport: server.Client().Transport})
	case "codex":
		binary := filepath.Join(t.TempDir(), "codex")
		content := []byte("#!/bin/sh\nexit 1\n")
		if err := os.WriteFile(binary, content, 0o700); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(content)
		source, sourceErr := modelproxy.NewCodexAuthSource(stubCodexLogin{binary: binary, digest: hex.EncodeToString(digest[:])}, recorder)
		if sourceErr != nil {
			t.Fatal(sourceErr)
		}
		handler, err = modelproxy.NewCodex(modelproxy.CodexConfig{Upstream: origin, Placeholder: broker.Placeholder(agent), Auth: source, Recorder: recorder, Transport: server.Client().Transport})
	}
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(handler)
	t.Cleanup(front.Close)
	return &meteredProxy{front: front, recorder: recorder, agent: agent}
}

func (m *meteredProxy) send(t *testing.T, path string) *http.Response {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPost, m.front.URL+path, strings.NewReader(`{"stream":true}`))
	request.Header.Set("Authorization", "Bearer "+broker.Placeholder(m.agent))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (m *meteredProxy) completed(t *testing.T) modelproxy.Event {
	t.Helper()
	select {
	case event := <-m.recorder.completed:
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy wrote no completed record")
		return modelproxy.Event{}
	}
}

func streamOf(contentType string, chunks ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", contentType)
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, chunk)
			w.(http.Flusher).Flush()
		}
	}
}

func bytewise(text string) []string {
	chunks := make([]string, len(text))
	for i := range text {
		chunks[i] = text[i : i+1]
	}
	return chunks
}

func tokens(values ...int64) []*int64 {
	pointers := make([]*int64, len(values))
	for i := range values {
		if values[i] >= 0 {
			pointers[i] = &values[i]
		}
	}
	return pointers
}

func assertUsage(t *testing.T, label string, got *modelproxy.Usage, input, output, cacheRead, cacheWrite, reasoning int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: completed record has no usage", label)
	}
	want := tokens(input, output, cacheRead, cacheWrite, reasoning)
	for i, field := range []*int64{got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens, got.ReasoningTokens} {
		switch {
		case want[i] == nil && field != nil:
			t.Errorf("%s: field %d invented as %d", label, i, *field)
		case want[i] != nil && (field == nil || *field != *want[i]):
			t.Errorf("%s: field %d = %v, want %d", label, i, field, *want[i])
		}
	}
}

const claudeStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-m","usage":{"input_tokens":10,"cache_creation_input_tokens":5,"cache_read_input_tokens":3,"output_tokens":1}}}` + "\n\n" +
	": keep-alive\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"the \"usage\":{\"output_tokens\":999} trap"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func TestModelProxyRecordsClaudeStreamUsageInItsCompletedRecord(t *testing.T) {
	for name, chunks := range map[string][]string{
		"whole":     {claudeStream},
		"bytewise":  bytewise(claudeStream),
		"crlf":      {strings.ReplaceAll(claudeStream, "\n", "\r\n")},
		"multiline": {strings.Replace(claudeStream, `"usage":{"output_tokens":42}}`, "\"usage\":\ndata: {\"output_tokens\":42}}", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			proxy := meterUpstream(t, "claude", streamOf("text/event-stream; charset=utf-8", chunks...))
			response := proxy.send(t, "/v1/messages")
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if string(body) != strings.Join(chunks, "") {
				t.Fatalf("the stream changed on its way through the proxy:\n%q", body)
			}
			assertUsage(t, name, proxy.completed(t).Usage, 10, 42, 3, 5, -1)
		})
	}
}

func TestModelProxyRecordsCodexResponsesUsagePastALargeCompletedEvent(t *testing.T) {
	output := strings.Repeat("x", 256<<10)
	completed := `{"type":"response.completed","response":{"id":"resp_1","instructions":"` + output + `","output":[{"type":"message","content":[{"type":"output_text","text":"\"usage\":{\"input_tokens\":1}"}],"usage":{"input_tokens":7}}],` +
		`"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12},"total_tokens":130},"tools":[]},"sequence_number":9}`
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"usage\":null}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
		"event: response.completed\ndata: " + completed + "\n\n"
	proxy := meterUpstream(t, "codex", streamOf("text/event-stream", stream[:len(stream)/2], stream[len(stream)/2:]))
	response := proxy.send(t, "/backend-api/codex/responses")
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if len(body) != len(stream) {
		t.Fatalf("stream length %d, want %d", len(body), len(stream))
	}
	assertUsage(t, "codex", proxy.completed(t).Usage, 100, 30, 40, -1, 12)
}

func TestModelProxyLeavesUnreportedUsageAbsentAndKeepsReportedZeros(t *testing.T) {
	oversized := `{"input_tokens":1,"padding":"` + strings.Repeat("p", 8<<10) + `"}`
	for name, tc := range map[string]struct {
		contentType string
		body        string
		path        string
		want        []int64
	}{
		"zero cache read, no cache write": {"text/event-stream", "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":4,\"cache_read_input_tokens\":0,\"output_tokens\":2}}}\n\n", "/v1/messages", []int64{4, 2, 0, -1, -1}},
		"non-streaming message":           {"application/json", `{"type":"message","content":[],"usage":{"input_tokens":8,"output_tokens":6}}`, "/v1/messages", []int64{8, 6, -1, -1, -1}},
		"stream cut before usage":         {"text/event-stream", "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tok", "/v1/messages", nil},
		"error event":                     {"text/event-stream", "event: error\ndata: {\"type\":\"error\",\"usage\":{\"input_tokens\":5}}\n\n", "/v1/messages", nil},
		"oversized usage":                 {"application/json", `{"usage":` + oversized + `}`, "/v1/messages", nil},
		"token count is not generation":   {"application/json", `{"input_tokens":9,"usage":{"input_tokens":9}}`, "/v1/messages/count_tokens", nil},
		"plain text":                      {"text/plain", `usage: {"input_tokens":9}`, "/v1/messages", nil},
	} {
		t.Run(name, func(t *testing.T) {
			proxy := meterUpstream(t, "claude", streamOf(tc.contentType, tc.body))
			response := proxy.send(t, tc.path)
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			event := proxy.completed(t)
			encoded, _ := json.Marshal(event)
			if tc.want == nil {
				if event.Usage != nil || strings.Contains(string(encoded), `"usage"`) {
					t.Fatalf("usage invented: %s", encoded)
				}
				return
			}
			assertUsage(t, name, event.Usage, tc.want[0], tc.want[1], tc.want[2], tc.want[3], tc.want[4])
			if strings.Contains(string(encoded), "cache_write_tokens") || strings.Contains(string(encoded), "reasoning_tokens") {
				t.Errorf("absent values were written: %s", encoded)
			}
		})
	}
}

func TestModelProxyDeliversStreamEventsBeforeTheUpstreamFinishes(t *testing.T) {
	release := make(chan struct{})
	proxy := meterUpstream(t, "claude", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"usage\":{\"output_tokens\":7}}\n\n")
	})
	response := proxy.send(t, "/v1/messages")
	first := make([]byte, len("event: message_start\n"))
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "event: message_start\n" {
		t.Fatalf("first event held back: %q, %v", first, err)
	}
	close(release)
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	assertUsage(t, "streamed", proxy.completed(t).Usage, 2, 7, -1, -1, -1)
}
