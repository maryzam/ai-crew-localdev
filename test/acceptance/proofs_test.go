package acceptance

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
	"github.com/maryzam/ai-crew-localdev/internal/product/wirecapture"
)

type refreshRecord struct {
	Time     time.Time           `json:"time"`
	Agent    string              `json:"agent"`
	Decision modelproxy.Decision `json:"decision"`
}

func candidateRefreshVerified(records []json.RawMessage, audit []evidence.RunEvent, agent string, started time.Time) bool {
	if started.IsZero() {
		return false
	}
	var rotated time.Time
	for _, record := range records {
		var refresh refreshRecord
		if json.Unmarshal(record, &refresh) != nil {
			return false
		}
		if refresh.Agent == agent && refresh.Decision == modelproxy.RefreshRotated && !refresh.Time.Before(started) {
			rotated = refresh.Time
		}
	}
	if rotated.IsZero() {
		return false
	}
	for _, event := range audit {
		if event.Event != "model."+agent || !event.Time.After(rotated) {
			continue
		}
		var request modelproxy.Event
		if json.Unmarshal(event.Data, &request) == nil && request.Decision == modelproxy.Completed && request.Status >= 200 && request.Status < 300 && request.Method == http.MethodPost && (strings.HasSuffix(request.Path, "/responses") || strings.HasSuffix(request.Path, "/messages")) {
			return true
		}
	}
	return false
}

func roleChainingDenial(output string) error {
	if !strings.Contains(output, "AccessDenied") || strings.Contains(output, "SecretAccessKey") {
		return errors.New("AWS role chaining was not denied without issuing credentials")
	}
	return nil
}

type correlationRecord struct {
	TraceID    string `json:"traceId"`
	SpanID     string `json:"spanId"`
	Attributes []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue string `json:"stringValue"`
		} `json:"value"`
	} `json:"attributes"`
}

type correlationScope struct {
	LogRecords []correlationRecord `json:"logRecords"`
	Spans      []correlationRecord `json:"spans"`
}

type correlationResource struct {
	ScopeLogs  []correlationScope `json:"scopeLogs"`
	ScopeSpans []correlationScope `json:"scopeSpans"`
}

func telemetryCorrelations(data []byte) ([]correlationRecord, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var records []correlationRecord
	for {
		var batch struct {
			ResourceLogs  []correlationResource `json:"resourceLogs"`
			ResourceSpans []correlationResource `json:"resourceSpans"`
		}
		err := decoder.Decode(&batch)
		if errors.Is(err, io.EOF) {
			return records, nil
		}
		if err != nil {
			return nil, err
		}
		for _, resource := range append(batch.ResourceLogs, batch.ResourceSpans...) {
			for _, scope := range append(resource.ScopeLogs, resource.ScopeSpans...) {
				records = append(records, scope.LogRecords...)
				records = append(records, scope.Spans...)
			}
		}
	}
}

func capturedHeader(headers map[string][]string, name string) string {
	var value string
	for header, values := range headers {
		if strings.EqualFold(header, name) {
			if len(values) != 1 || value != "" {
				return ""
			}
			value = values[0]
		}
	}
	return value
}

func exchangeCorrelationKey(exchange wirecapture.Exchange) string {
	switch exchange.Agent {
	case "claude":
		requestID := capturedHeader(exchange.ResponseHeaders, "request-id")
		if requestID != "" {
			return "claude:" + requestID
		}
	case "codex":
		parent := strings.Split(capturedHeader(exchange.RequestHeaders, "traceparent"), "-")
		if len(parent) != 4 || parent[0] != "00" || len(parent[1]) != 32 || len(parent[2]) != 16 || len(parent[3]) != 2 || parent[1] == strings.Repeat("0", 32) || parent[2] == strings.Repeat("0", 16) {
			return ""
		}
		if _, err := hex.DecodeString(parent[1] + parent[2] + parent[3]); err != nil {
			return ""
		}
		return "codex:" + parent[1] + ":" + parent[2]
	}
	return ""
}

func exchangeMatchesTelemetry(exchange wirecapture.Exchange, records []correlationRecord) bool {
	key := exchangeCorrelationKey(exchange)
	if key == "" {
		return false
	}
	for _, record := range records {
		switch exchange.Agent {
		case "claude":
			for _, attribute := range record.Attributes {
				if attribute.Key == "request_id" && "claude:"+attribute.Value.StringValue == key {
					return true
				}
			}
		case "codex":
			if "codex:"+record.TraceID+":"+record.SpanID == key {
				return true
			}
		}
	}
	return false
}

func TestAcceptanceRequiresCandidateRefreshAndASubsequentSuccessfulGeneration(t *testing.T) {
	started := time.Unix(1000, 0).UTC()
	rotation := func(at time.Time) []json.RawMessage {
		data, err := json.Marshal(refreshRecord{Time: at, Agent: "codex", Decision: modelproxy.RefreshRotated})
		if err != nil {
			t.Fatal(err)
		}
		return []json.RawMessage{data}
	}
	audit := []evidence.RunEvent{{Time: started.Add(2 * time.Second), Event: "model.codex", Data: json.RawMessage(`{"decision":"completed","method":"POST","path":"/responses","status":200}`)}}
	if candidateRefreshVerified(rotation(started.Add(-time.Second)), audit, "codex", started) {
		t.Fatal("historical refresh certified the candidate")
	}
	current := rotation(started.Add(time.Second))
	if candidateRefreshVerified(current, nil, "codex", started) {
		t.Fatal("refresh without a subsequent successful generation passed")
	}
	if !candidateRefreshVerified(current, audit, "codex", started) {
		t.Fatal("the candidate's refresh and subsequent successful generation were not accepted")
	}
}

func TestAcceptanceNeverPrintsUnexpectedChainedCredentials(t *testing.T) {
	secret, token := "do-not-print-secret", "do-not-print-session-token"
	err := roleChainingDenial(`{"Credentials":{"SecretAccessKey":"` + secret + `","SessionToken":"` + token + `"}}`)
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), token) {
		t.Fatalf("unexpected credentials did not produce a safe failure: %v", err)
	}
	if err := roleChainingDenial("AccessDenied: role chaining is denied"); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptanceRequiresRequestLevelTelemetryLinkage(t *testing.T) {
	data := []byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"request_id","value":{"stringValue":"shared-session"}}]},"scopeLogs":[{"logRecords":[{"attributes":[{"key":"request_id","value":{"stringValue":"req-proof"}}]}]}]}]}
{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"0123456789abcdef0123456789abcdef","spanId":"0123456789abcdef"}]}]}]}`)
	records, err := telemetryCorrelations(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, exchange := range []wirecapture.Exchange{
		{Agent: "claude", ResponseHeaders: map[string][]string{"Session-Id": {"shared-session"}}},
		{Agent: "claude", ResponseHeaders: map[string][]string{"Request-Id": {"shared-session"}}},
		{Agent: "codex", RequestHeaders: map[string][]string{"traceparent": {"00-0123456789abcdef0123456789abcdef-ffffffffffffffff-01"}}},
	} {
		if exchangeMatchesTelemetry(exchange, records) {
			t.Fatal("session, resource, or trace-only evidence certified a request")
		}
	}
	for _, exchange := range []wirecapture.Exchange{
		{Agent: "claude", ResponseHeaders: map[string][]string{"request-id": {"req-proof"}}},
		{Agent: "codex", RequestHeaders: map[string][]string{"Traceparent": {"00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"}}},
	} {
		if !exchangeMatchesTelemetry(exchange, records) {
			t.Fatalf("a matching native request record was not accepted for %s", exchange.Agent)
		}
	}
}
