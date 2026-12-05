package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
)

const (
	CheckReplyLimit  = 4 << 10
	checkFieldLimit  = 64
	checkReasonLimit = 512
)

type CheckReply struct {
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

func (d *Daemon) openChecks(evidencePath, data string) {
	namespace := sha256.Sum256([]byte(data))
	dir := filepath.Join(evidencePath, "checks")
	d.checks, d.checksErr = checks.NewRunner(checks.Options{
		Store: checks.Store{Dir: dir}, Scratch: os.Getenv("AI_CREW_CHECK_SCRATCH"), Namespace: fmt.Sprintf("ai-crew-%x", namespace[:4]),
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

func (g *githubAccess) serveCheck(w http.ResponseWriter, r *http.Request) {
	d, spec := g.daemon, g.spec
	name, head := r.PathValue("name"), r.URL.Query().Get("head")
	answer := CheckReply{Check: clip(name), Head: clip(head), State: "refused"}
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
	request := checks.Request{Repository: spec.Repository, Check: name, Definition: definition, Head: head, Run: spec.Run}
	status, err := d.checks.Request(r.Context(), request, func(ctx context.Context, dest string) error {
		token, status, err := g.obtain(ctx, "github.token_held")
		if status == http.StatusForbidden {
			return checks.Refusal{Reason: err.Error()}
		}
		if err != nil {
			return err
		}
		source := gateway.Source{Repository: spec.Repository, Prefix: spec.Branch, Head: head, ReadToken: token.Value, Dest: dest}
		var refused gateway.Refusal
		if err = d.gateway.Materialize(ctx, source); errors.As(err, &refused) {
			return checks.Refusal{Reason: refused.Reason}
		}
		return err
	})
	var refused checks.Refusal
	switch {
	case errors.As(err, &refused):
		answer.Reason = refused.Reason
		writeCheck(w, http.StatusConflict, answer)
	case err != nil:
		code := http.StatusBadGateway
		answer.State, answer.Reason = checks.StateError, "the check request failed on the host; the run's audit records why"
		if d.audit.charged(spec.Run, "check.failed", map[string]string{"check": answer.Check, "head": answer.Head, "reason": err.Error()}) != nil {
			code, answer.State, answer.Reason = http.StatusServiceUnavailable, "unavailable", auditFailure
		}
		writeCheck(w, code, answer)
	default:
		writeCheck(w, http.StatusOK, d.checkResult(answer, request, status))
	}
}

func (d *Daemon) checkResult(answer CheckReply, request checks.Request, status checks.Status) CheckReply {
	answer.State, answer.Execution, answer.Reason = status.State, status.Execution, ""
	switch status.State {
	case checks.StateBusy:
		answer.Reason = "another check is running on this host; run the same command again later"
	case checks.StateRunning:
		answer.Reason = "the check is running; run the same command again for its result"
	case checks.StatePreparing:
		answer.Reason = "the host is preparing the check source; run the same command again for its result"
	}
	result := status.Result
	if result == nil {
		return answer
	}
	answer.ExitCode, answer.Reason, answer.Summary = result.ExitCode, result.Reason, result.Summary
	answer.DurationMS = result.Finished.Sub(result.Started).Milliseconds()
	if result.State == checks.StateError && !result.Retryable {
		answer.State = "timeout"
	}
	if result.State == checks.StateFailed || result.State == checks.StateError {
		var err error
		answer.Log, answer.Truncated, err = d.checks.Excerpt(request, checks.LogFile, CheckReplyLimit, result.Execution)
		answer.Truncated = answer.Truncated || result.LogTruncated || err != nil
	}
	return answer
}

func writeCheck(w http.ResponseWriter, code int, answer CheckReply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(encodeCheck(answer))
}

func encodeCheck(answer CheckReply) []byte {
	reason, summary, log := answer.Reason, answer.Summary, answer.Log
	answer.Reason, answer.Summary, answer.Log = fit(reason, checkReasonLimit, false), fit(summary, checks.SummaryLimit, false), ""
	baseline := answer
	baseline.Truncated = true
	fields, _ := json.Marshal(baseline)
	answer.Log = fit(log, CheckReplyLimit-len(fields)-len(`,"log":""`)-1, true)
	answer.Truncated = answer.Truncated || answer.Reason != reason || answer.Summary != summary || answer.Log != log
	encoded, _ := json.Marshal(answer)
	return append(encoded, '\n')
}

func fit(field string, budget int, tail bool) string {
	slice := func(size int) string {
		if tail {
			return strings.ToValidUTF8(field[len(field)-size:], "")
		}
		return strings.ToValidUTF8(field[:size], "")
	}
	tooLong := sort.Search(len(field)+1, func(size int) bool {
		encoded, _ := json.Marshal(slice(size))
		return len(encoded)-2 > budget
	})
	return slice(max(tooLong-1, 0))
}

func clip(field string) string {
	return strings.ToValidUTF8(field[:min(len(field), checkFieldLimit)], "")
}

func (d *Daemon) handleCheckRerun(w http.ResponseWriter, r *http.Request) {
	if d.checks == nil {
		http.Error(w, d.checksUnavailable(), http.StatusServiceUnavailable)
		return
	}
	result, err := d.checks.SupersedeExecution(r.PathValue("execution"))
	var refused checks.Refusal
	switch {
	case errors.As(err, &refused):
		http.Error(w, refused.Reason, http.StatusConflict)
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		reply(w, CheckReply{Execution: result.Execution, Check: result.Check, Head: result.Head, State: result.State})
	}
}
