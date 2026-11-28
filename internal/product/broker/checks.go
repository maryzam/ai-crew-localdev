package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"

	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
)

const (
	CheckReplyLimit  = 4096
	checkReasonLimit = 512
	checksDir        = "checks"
	ownerRun         = "owner"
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
	runner, err := checks.NewRunner(checks.Options{Store: checks.Store{Dir: filepath.Join(evidencePath, checksDir)}, Namespace: "ai-crew-" + hex.EncodeToString(namespace[:4]), Charge: d.audit.charged, Record: d.audit.run})
	d.checks = runner
	return err
}

func (c *checkAccess) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /checks/{name}", c.serveRequest)
	mux.HandleFunc("GET /checks/{name}", c.serveStatus)
	mux.HandleFunc("GET /checks/{name}/excerpt", c.serveExcerpt)
}

func (c *checkAccess) request(w http.ResponseWriter, r *http.Request) (checks.Request, bool) {
	name := r.PathValue("name")
	definition, approved := c.spec.Checks[name]
	if !approved || c.spec.Repository == "" {
		http.Error(w, "ai broker: check "+name+" is not approved for this run; the owner approves checks with 'ai init --checks' and starts a new run", http.StatusNotFound)
		return checks.Request{}, false
	}
	return checks.Request{Repository: c.spec.Repository, Check: name, Definition: definition, Head: r.URL.Query().Get("head"), Base: r.URL.Query().Get("base"), Run: c.spec.Run}, true
}

func (c *checkAccess) serveRequest(w http.ResponseWriter, r *http.Request) {
	request, ok := c.request(w, r)
	if !ok {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	status, err := c.daemon.checks.Request(request, func(dest string) error {
		token, _, err := c.github.obtain(ctx, "github.token_held")
		if err != nil {
			return err
		}
		return c.daemon.gateway.Materialize(ctx, gateway.Source{Repository: request.Repository, Prefix: c.spec.Branch, Head: request.Head, Base: request.Base, ReadToken: token.Value, Dest: dest})
	})
	c.answer(w, request, status, err)
}

func (c *checkAccess) serveStatus(w http.ResponseWriter, r *http.Request) {
	if request, ok := c.request(w, r); ok {
		status, err := c.daemon.checks.Status(request)
		c.answer(w, request, status, err)
	}
}

func (c *checkAccess) serveExcerpt(w http.ResponseWriter, r *http.Request) {
	request, ok := c.request(w, r)
	if !ok {
		return
	}
	status, err := c.daemon.checks.Status(request)
	if err == nil && status.Result == nil {
		err = checks.Refusal{Reason: "check " + request.Check + " has no result for this head and base yet"}
	}
	if err != nil {
		c.answer(w, request, status, err)
		return
	}
	reply := replyFor(request, status)
	reply.File = r.URL.Query().Get("file")
	if reply.Excerpt, reply.Truncated, err = c.daemon.checks.Excerpt(request, reply.File, CheckReplyLimit); err != nil {
		http.Error(w, "ai broker: "+reply.File+" is not an output of this check", http.StatusNotFound)
		return
	}
	writeCheckReply(w, reply)
}

func (c *checkAccess) answer(w http.ResponseWriter, request checks.Request, status checks.Status, err error) {
	var stale gateway.Refusal
	var refused checks.Refusal
	switch {
	case errors.As(err, &stale) || errors.As(err, &refused):
		reason := stale.Reason + refused.Reason
		if recorded := c.daemon.audit.charged(c.spec.Run, "check.refused", map[string]string{"check": request.Check, "head": request.Head, "base": request.Base, "reason": reason}); recorded != nil {
			http.Error(w, "ai broker: "+auditFailure, http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "ai broker: check refused: "+reason, http.StatusConflict)
	case err != nil:
		status := http.StatusBadGateway
		if recorded := c.daemon.audit.charged(c.spec.Run, "check.failed", map[string]string{"check": request.Check, "head": request.Head, "base": request.Base, "reason": err.Error()}); recorded != nil {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, "ai broker: the check request failed on the host; the run's audit records why", status)
	default:
		writeCheckReply(w, replyFor(request, status))
	}
}

func replyFor(request checks.Request, status checks.Status) checkReply {
	reply := checkReply{Check: request.Check, Head: request.Head, Base: request.Base, State: status.State, Position: status.Position}
	if result := status.Result; result != nil {
		reply.ExitCode, reply.Reason, reply.Outputs = result.ExitCode, result.Reason, result.Outputs
		reply.DurationMS = result.Finished.Sub(result.Started).Milliseconds()
	}
	return reply
}

func writeCheckReply(w http.ResponseWriter, reply checkReply) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encodeCheckReply(reply))
}

func encodeCheckReply(reply checkReply) []byte {
	reply.Reason = bounded(reply.Reason, checkReasonLimit)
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
