package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	CheckReplyLimit      = 4096
	checkAdmissionBudget = 18 * time.Minute
	checkReasonLimit     = 512
	checkFieldLimit      = 128
	checksDir            = "checks"
	ownerRun             = "owner"
)

type CheckRerun struct {
	Repository string            `json:"repository"`
	Check      string            `json:"check"`
	Definition checks.Definition `json:"definition"`
	Head       string            `json:"head"`
	Base       string            `json:"base,omitempty"`
}

type checkAccess struct {
	daemon *Daemon
	spec   RunSpec
	github *githubAccess
}

type checkReply struct {
	Check      string   `json:"check"`
	Head       string   `json:"head"`
	Base       string   `json:"base,omitempty"`
	State      string   `json:"state"`
	Execution  string   `json:"execution,omitempty"`
	Position   int      `json:"position,omitempty"`
	ExitCode   int      `json:"exit_code,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	DurationMS int64    `json:"duration_ms,omitempty"`
	Outputs    []string `json:"outputs,omitempty"`
	File       string   `json:"file,omitempty"`
	Excerpt    string   `json:"excerpt,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
}

func (d *Daemon) openChecks(evidencePath, data string) error {
	namespace := sha256.Sum256([]byte(data))
	directory := filepath.Join(evidencePath, checksDir)
	runner, err := checks.NewRunner(checks.Options{
		Store: checks.Store{Dir: directory}, Namespace: "ai-crew-" + hex.EncodeToString(namespace[:4]), Charge: d.audit.chargeCheck, Record: d.audit.run, Replay: d.audit.replayCheck,
		Prune: func() error { return d.root.PruneCheckArtifacts(directory, evidence.CheckArtifactBudget) },
	})
	d.checks = runner
	return err
}

func (c *checkAccess) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /checks/{name}", c.serveRequest)
	mux.HandleFunc("GET /checks/{name}", c.serveStatus)
	mux.HandleFunc("GET /checks/{name}/excerpt", c.serveExcerpt)
}

func (c *checkAccess) request(w http.ResponseWriter, r *http.Request) (checks.Request, bool) {
	request := checks.Request{Repository: c.spec.Repository, Check: r.PathValue("name"), Head: r.URL.Query().Get("head"), Base: r.URL.Query().Get("base"), Run: c.spec.Run}
	definition, approved := c.spec.Checks[request.Check]
	if !approved || c.spec.Repository == "" {
		writeCheckFailure(w, http.StatusNotFound, request, "this check is not approved for this run; the owner approves checks with 'ai init --checks' and starts a new run")
		return request, false
	}
	request.Definition = definition
	return request, true
}

func (c *checkAccess) source(request checks.Request) gateway.Source {
	return gateway.Source{Repository: request.Repository, Prefix: c.spec.Branch, Head: request.Head, Base: request.Base}
}

func (c *checkAccess) serveRequest(w http.ResponseWriter, r *http.Request) {
	request, ok := c.request(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), checkAdmissionBudget)
	defer cancel()
	source := c.source(request)
	status, err := c.daemon.checks.Admission(request)
	inFlight := status.State == checks.StateQueued || status.State == checks.StateRunning
	if err == nil && !inFlight {
		var token github.Token
		token, _, err = c.github.obtain(ctx, "github.token_held")
		source.ReadToken = token.Value
	}
	if err == nil {
		err = c.daemon.gateway.Eligible(ctx, source, !inFlight)
	}
	if err == nil {
		source.ReadToken = ""
		status, err = c.daemon.checks.Request(request, func(work context.Context, dest string) error {
			source.Dest = dest
			return c.daemon.gateway.Materialize(work, source)
		})
	}
	c.answer(w, request, status, err, true)
}

func (c *checkAccess) serveStatus(w http.ResponseWriter, r *http.Request) {
	if request, ok := c.request(w, r); ok {
		status, err := c.readable(r.Context(), request)
		c.answer(w, request, status, err, false)
	}
}

func (c *checkAccess) serveExcerpt(w http.ResponseWriter, r *http.Request) {
	request, ok := c.request(w, r)
	if !ok {
		return
	}
	status, err := c.readable(r.Context(), request)
	if err == nil && status.Result == nil {
		err = checks.Refusal{Reason: "this check has no result for this head and base yet"}
	}
	if err != nil {
		c.answer(w, request, status, err, false)
		return
	}
	reply := replyFor(request, status)
	reply.File = r.URL.Query().Get("file")
	if reply.Excerpt, reply.Truncated, err = c.daemon.checks.Excerpt(request, reply.File, CheckReplyLimit); err != nil {
		writeCheckFailure(w, http.StatusNotFound, request, "the requested check artifact is unavailable")
		return
	}
	writeCheckReply(w, http.StatusOK, reply)
}

func (c *checkAccess) readable(ctx context.Context, request checks.Request) (checks.Status, error) {
	status, err := c.daemon.checks.Status(request)
	if err != nil || status.State == checks.StateAbsent {
		return status, err
	}
	if err := c.daemon.gateway.Eligible(ctx, c.source(request), false); err != nil {
		return checks.Status{}, err
	}
	return status, nil
}

func (c *checkAccess) answer(w http.ResponseWriter, request checks.Request, status checks.Status, err error, audited bool) {
	var stale gateway.Refusal
	var refused checks.Refusal
	evidence := map[string]string{"check": bounded(request.Check, checkFieldLimit), "head": bounded(request.Head, checkFieldLimit), "base": bounded(request.Base, checkFieldLimit)}
	switch {
	case errors.As(err, &stale) || errors.As(err, &refused):
		evidence["reason"] = stale.Reason + refused.Reason
		if recorded := c.record(audited, "check.refused", evidence); recorded != nil {
			writeCheckFailure(w, http.StatusServiceUnavailable, request, auditFailure)
			return
		}
		writeCheckFailure(w, http.StatusConflict, request, "check refused: "+evidence["reason"])
	case err != nil:
		evidence["reason"] = err.Error()
		status := http.StatusBadGateway
		if recorded := c.record(audited, "check.failed", evidence); recorded != nil {
			status = http.StatusServiceUnavailable
		}
		writeCheckFailure(w, status, request, "the check request failed on the host; the run's audit records why")
	default:
		writeCheckReply(w, http.StatusOK, replyFor(request, status))
	}
}

func (c *checkAccess) record(audited bool, event string, evidence map[string]string) error {
	if !audited {
		return nil
	}
	return c.daemon.audit.charged(c.spec.Run, event, evidence)
}

func writeCheckFailure(w http.ResponseWriter, status int, request checks.Request, reason string) {
	writeCheckReply(w, status, checkReply{Check: request.Check, Head: request.Head, Base: request.Base, State: "refused", Reason: reason})
}

func replyFor(request checks.Request, status checks.Status) checkReply {
	reply := checkReply{Check: request.Check, Head: request.Head, Base: request.Base, State: status.State, Execution: status.Execution, Position: status.Position}
	if result := status.Result; result != nil {
		reply.ExitCode, reply.Reason, reply.Outputs = result.ExitCode, result.Reason, result.Outputs
		reply.DurationMS = result.Finished.Sub(result.Started).Milliseconds()
	}
	return reply
}

func writeCheckReply(w http.ResponseWriter, status int, reply checkReply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encodeCheckReply(reply))
}

func encodeCheckReply(reply checkReply) []byte {
	reply.Reason = bounded(reply.Reason, checkReasonLimit)
	reply.Check, reply.Head, reply.Base, reply.File = bounded(reply.Check, checkFieldLimit), bounded(reply.Head, checkFieldLimit), bounded(reply.Base, checkFieldLimit), bounded(reply.File, checkFieldLimit)
	raw, _ := json.Marshal(reply)
	if len(raw) < CheckReplyLimit {
		return append(raw, '\n')
	}
	reply.Truncated, reply.Outputs = true, nil
	excerpt := []rune(reply.Excerpt)
	low, high := 0, len(excerpt)
	reply.Excerpt = ""
	best, _ := json.Marshal(reply)
	for low <= high {
		keep := (low + high) / 2
		reply.Excerpt = string(excerpt[len(excerpt)-keep:])
		if raw, _ = json.Marshal(reply); len(raw) < CheckReplyLimit {
			best, low = raw, keep+1
		} else {
			high = keep - 1
		}
	}
	return append(best, '\n')
}

func bounded(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit])
	}
	return text
}

func (d *Daemon) handleCheckRerun(w http.ResponseWriter, r *http.Request) {
	var rerun CheckRerun
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, specLimit)).Decode(&rerun); err != nil {
		http.Error(w, "invalid check rerun: "+err.Error(), http.StatusBadRequest)
		return
	}
	moved, err := d.checks.Supersede(checks.Request{Repository: rerun.Repository, Check: rerun.Check, Definition: rerun.Definition, Head: rerun.Head, Base: rerun.Base, Run: ownerRun})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	reply(w, map[string]string{"superseded": moved})
}
