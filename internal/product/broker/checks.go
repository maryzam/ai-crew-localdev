package broker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
)

const (
	CheckReplyLimit  = 4 << 10
	checkFieldLimit  = 64
	checkReasonLimit = 512
	encodedQuotes    = len("\"\"\n")
	checkFailure     = "the check request failed on the host; the run's audit records why"
	checkBusy        = "another check is running on this host; run the same command again later"
	checkRunning     = "the check is running; run the same command again for its result"
)

type CheckRerun struct {
	Execution string `json:"execution"`
	Check     string `json:"check"`
	Head      string `json:"head"`
	State     string `json:"state"`
}

type checkReply struct {
	Check      string `json:"check"`
	Head       string `json:"head"`
	State      string `json:"state"`
	Execution  string `json:"execution,omitempty"`
	ExitCode   int    `json:"exit_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Log        string `json:"log,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

type checkSource struct{ gateway *gateway.Gateway }

func (s checkSource) Eligible(ctx context.Context, repository, prefix, head string) error {
	return asCheckRefusal(s.gateway.Eligible(ctx, repository, prefix, head))
}

func (s checkSource) CopySource(ctx context.Context, repository, head, dest string) error {
	return asCheckRefusal(s.gateway.CopySource(ctx, repository, head, dest))
}

func asCheckRefusal(err error) error {
	var refused gateway.Refusal
	if errors.As(err, &refused) {
		return checks.Refusal{Reason: refused.Reason}
	}
	return err
}

func (d *Daemon) openChecks(evidencePath, data string) {
	namespace := sha256.Sum256([]byte(data))
	dir := filepath.Join(evidencePath, "checks")
	d.checks, d.checksErr = checks.NewRunner(checks.Options{
		Dir: dir, Namespace: "ai-crew-" + hex.EncodeToString(namespace[:4]), Source: checkSource{gateway: d.gateway},
		Charge: d.audit.chargeCheck, Record: d.audit.run, Replay: d.audit.replayCheck,
		Prune: func() error { return d.root.PruneCheckArtifacts(dir, evidence.CheckArtifactBudget) },
	})
	if d.checksErr != nil {
		_, _ = fmt.Fprintf(os.Stderr, "checks are unavailable: %v\n", d.checksErr)
	}
}

func (d *Daemon) checksUnavailable() string {
	return "checks are unavailable on this host: " + d.checksErr.Error() + "; fix it and restart the broker"
}

func (d *Daemon) serveCheck(spec RunSpec) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, head := r.PathValue("name"), r.URL.Query().Get("head")
		answer := checkReply{Check: clip(name), Head: clip(head), State: "refused"}
		definition, approved := spec.Checks[name]
		if !approved {
			answer.Reason = "check " + answer.Check + " is not approved for this run; the owner approves checks with 'ai init --checks' and starts a new run"
			writeCheck(w, http.StatusConflict, answer)
			return
		}
		if d.checks == nil {
			answer.State, answer.Reason = "unavailable", d.checksUnavailable()
			writeCheck(w, http.StatusServiceUnavailable, answer)
			return
		}
		status, err := d.checks.Request(r.Context(), checks.Request{Repository: spec.Repository, Check: name, Definition: definition, Head: head, Run: spec.Run, Prefix: spec.Branch})
		var refused checks.Refusal
		switch {
		case errors.As(err, &refused):
			answer.Reason = refused.Reason
			writeCheck(w, http.StatusConflict, answer)
		case err != nil:
			code := http.StatusBadGateway
			answer.State, answer.Reason = checks.StateError, checkFailure
			if d.audit.charged(spec.Run, "check.failed", map[string]string{"check": answer.Check, "head": answer.Head, "reason": err.Error()}) != nil {
				code, answer.State, answer.Reason = http.StatusServiceUnavailable, "unavailable", auditFailure
			}
			writeCheck(w, code, answer)
		default:
			writeCheck(w, http.StatusOK, d.checkResult(answer, status))
		}
	}
}

func (d *Daemon) checkResult(answer checkReply, status checks.Status) checkReply {
	answer.State, answer.Execution, answer.Reason = status.State, status.Execution, ""
	switch status.State {
	case checks.StateBusy:
		answer.Reason = checkBusy
	case checks.StateRunning:
		answer.Reason = checkRunning
	}
	result := status.Result
	if result == nil {
		return answer
	}
	answer.ExitCode, answer.Reason, answer.Summary = result.ExitCode, result.Reason, result.Summary
	answer.DurationMS = result.Finished.Sub(result.Started).Milliseconds()
	if slices.Contains([]string{checks.StateFailed, checks.StateTimeout, checks.StateError, checks.StateAbandoned}, result.State) {
		var err error
		answer.Log, answer.Truncated, err = d.checks.Tail(result.Execution, CheckReplyLimit)
		answer.Truncated = answer.Truncated || err != nil
	}
	return answer
}

func writeCheck(w http.ResponseWriter, code int, answer checkReply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(encodeCheck(answer))
}

func encodeCheck(answer checkReply) []byte {
	var reasonCut, summaryCut bool
	answer.Reason, reasonCut = fit(answer.Reason, checkReasonLimit)
	answer.Summary, summaryCut = fit(answer.Summary, checks.SummaryLimit)
	answer.Truncated = answer.Truncated || reasonCut || summaryCut
	for {
		encoded := encodeJSON(answer)
		excess := len(encoded) - CheckReplyLimit
		if excess <= 0 || answer.Log == "" {
			return encoded
		}
		answer.Truncated = true
		answer.Log = shorten(answer.Log, excess, true)
	}
}

func fit(text string, budget int) (string, bool) {
	cut := false
	for excess := len(encodeJSON(text)) - encodedQuotes - budget; excess > 0; excess = len(encodeJSON(text)) - encodedQuotes - budget {
		text, cut = shorten(text, excess, false), true
	}
	return text, cut
}

func shorten(text string, excess int, keepEnd bool) string {
	cut := min(max(excess/len(`\u0000`), 1), len(text))
	if keepEnd {
		return strings.ToValidUTF8(text[cut:], "")
	}
	return strings.ToValidUTF8(text[:len(text)-cut], "")
}

func encodeJSON(value any) []byte {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return encoded.Bytes()
}

func clip(field string) string {
	return strings.ToValidUTF8(field[:min(len(field), checkFieldLimit)], "")
}

func (d *Daemon) handleCheckRerun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Execution string `json:"execution"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, specLimit)).Decode(&body); err != nil {
		http.Error(w, "invalid check rerun: "+err.Error(), http.StatusBadRequest)
		return
	}
	if d.checks == nil {
		http.Error(w, d.checksUnavailable(), http.StatusServiceUnavailable)
		return
	}
	result, err := d.checks.Supersede(body.Execution)
	var refused checks.Refusal
	switch {
	case errors.As(err, &refused):
		http.Error(w, refused.Reason, http.StatusConflict)
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		reply(w, CheckRerun{Execution: result.Execution, Check: result.Check, Head: result.Head, State: result.State})
	}
}
