package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	githubReuseMargin = 10 * time.Minute
	uploadBudget      = 2 * time.Minute
	publishBudget     = 15 * time.Minute
	hostFailure       = "GitHub access failed on the host; the run's audit records why"
	auditFailure      = "the host could not record this in the run's audit, so nothing was released or published"
)

type githubAccess struct {
	daemon *Daemon
	spec   RunSpec
	mu     sync.Mutex
	held   github.Token
	job    chan struct{}
}

type githubRelease struct {
	github.Token
	Minted bool `json:"minted"`
}

type pushOutcome struct {
	gateway.Decision
	Reason string `json:"reason,omitempty"`
}

func (g *githubAccess) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /github/token", g.serveToken)
	mux.HandleFunc("GET /github/fetch/{owner}/{repository}/info/refs", g.serveFetch)
	mux.HandleFunc("POST /github/fetch/{owner}/{repository}/git-upload-pack", g.serveFetch)
	mux.HandleFunc("POST /github/read", g.serveRead)
	mux.HandleFunc("GET /github/heads", g.serveHeads)
	mux.HandleFunc("POST /github/push", g.servePush)
	mux.HandleFunc("POST /github/pulls", g.servePull(pullCreate))
	mux.HandleFunc("POST /github/pulls/edit", g.servePull(pullEdit))
	mux.HandleFunc("POST /github/pulls/comment", g.servePull(pullComment))
}

func (g *githubAccess) serveToken(w http.ResponseWriter, r *http.Request) {
	if g.spec.GitHubUser != "" {
		if err := g.daemon.audit.charged(g.spec.Run, "github.token_refused", map[string]string{"user": g.spec.GitHubUser}); err != nil {
			http.Error(w, unrecorded(err).Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "host GitHub login stays in the broker", http.StatusForbidden)
		return
	}
	token, status, err := g.obtain(r.Context(), "github.token_released")
	if err != nil {
		http.Error(w, "ai broker: "+err.Error(), status)
		return
	}
	reply(w, map[string]any{"token": token.Value, "expires_at": token.ExpiresAt})
}

func (g *githubAccess) admit(r *http.Request) bool {
	select {
	case g.job <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	}
}

func (g *githubAccess) serveHeads(w http.ResponseWriter, r *http.Request) {
	if !g.admit(r) {
		return
	}
	defer func() { <-g.job }()
	token, status, err := g.obtain(r.Context(), "github.token_held")
	if err != nil {
		http.Error(w, "ai broker: "+err.Error(), status)
		return
	}
	heads, err := g.daemon.gateway.Heads(r.Context(), g.spec.Repository, token.Value)
	if err != nil {
		g.fail(w, "github.heads_failed", pushOutcome{Reason: err.Error()}, false)
		return
	}
	reply(w, map[string]any{"repository": g.spec.Repository, "prefix": g.spec.Branch, "heads": heads})
}

func (g *githubAccess) servePush(w http.ResponseWriter, r *http.Request) {
	if !g.admit(r) {
		return
	}
	defer func() { <-g.job }()
	read, status, err := g.obtain(r.Context(), "github.token_held")
	if err != nil {
		http.Error(w, "ai broker: "+err.Error(), status)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadBudget))
	publishing, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), publishBudget)
	defer cancel()
	var write github.Token
	decision, err := g.daemon.gateway.Push(publishing, gateway.Push{
		Repository: g.spec.Repository, Prefix: g.spec.Branch, Branch: r.URL.Query().Get("branch"), Bundle: r.Body, ReadToken: read.Value,
		ProtectWorkflows: read.User != "",
		Authorize: func(decision gateway.Decision) (string, error) {
			if err := g.daemon.audit.charged(g.spec.Run, "github.push_authorized", decision); err != nil {
				return "", err
			}
			if read.User != "" {
				write = read
				return write.Value, nil
			}
			app, err := g.daemon.githubApp()
			if err != nil {
				return "", err
			}
			write, err = app.PushToken(publishing, g.spec.Repository)
			return write.Value, err
		},
	})
	if write.Value != "" {
		g.revoke(write)
	}
	var refusal gateway.Refusal
	switch {
	case errors.As(err, &refusal):
		if recorded := g.daemon.audit.charged(g.spec.Run, "github.push_refused", pushOutcome{Decision: decision, Reason: refusal.Reason}); recorded != nil {
			http.Error(w, "ai broker: "+auditFailure, http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "ai broker: push refused: "+refusal.Reason, http.StatusForbidden)
	case err != nil:
		g.fail(w, "github.push_failed", pushOutcome{Decision: decision, Reason: err.Error()}, write.Value != "")
	default:
		if write.Value != "" {
			if recorded := g.daemon.audit.run(g.spec.Run, "github.pushed", decision); recorded != nil {
				http.Error(w, "ai broker: the branch was published, but the host could not record it in the run's audit", http.StatusServiceUnavailable)
				return
			}
		}
		reply(w, decision)
	}
}

func unrecorded(err error) error {
	if errors.Is(err, ErrRunAuditBudget) {
		return ErrRunAuditBudget
	}
	return errors.New(auditFailure)
}

func (g *githubAccess) revoke(token github.Token) {
	if token.User != "" {
		return
	}
	app, err := g.daemon.githubApp()
	if err == nil {
		revoking, cancel := context.WithTimeout(context.Background(), requestBudget)
		defer cancel()
		err = app.Revoke(revoking, token)
	}
	if err != nil {
		_ = g.daemon.audit.run(g.spec.Run, "github.revoke_failed", map[string]string{"reason": err.Error()})
	}
}

func (g *githubAccess) fail(w http.ResponseWriter, event string, outcome any, authorized bool) {
	status := http.StatusBadGateway
	record := g.daemon.audit.charged
	if authorized {
		record = g.daemon.audit.run
	}
	if err := record(g.spec.Run, event, outcome); err != nil {
		status = http.StatusServiceUnavailable
	}
	http.Error(w, "ai broker: "+hostFailure, status)
}

func (g *githubAccess) obtain(ctx context.Context, event string) (github.Token, int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	token, minted, status, err := g.current(ctx)
	if err != nil {
		if recorded := g.daemon.audit.charged(g.spec.Run, "github.refused", map[string]string{"reason": err.Error()}); recorded != nil {
			return github.Token{}, http.StatusServiceUnavailable, unrecorded(recorded)
		}
		if status != http.StatusForbidden {
			err = errors.New(hostFailure)
		}
		return github.Token{}, status, err
	}
	if err := g.daemon.audit.charged(g.spec.Run, event, githubRelease{Token: token, Minted: minted}); err != nil {
		return github.Token{}, http.StatusServiceUnavailable, unrecorded(err)
	}
	if token.User == "" {
		g.held = token
	}
	return token, 0, nil
}

func (g *githubAccess) current(ctx context.Context) (github.Token, bool, int, error) {
	if g.spec.Repository == "" {
		return github.Token{}, false, http.StatusForbidden, errors.New("this run has no GitHub repository; run 'ai init --repository owner/name' on the host and start a new run")
	}
	if g.spec.GitHubUser != "" {
		token, err := github.NewAPI(g.daemon.githubAPI).UserToken(ctx, g.spec.Repository, g.spec.GitHubUser)
		if err != nil {
			return github.Token{}, false, http.StatusForbidden, err
		}
		return token, false, 0, nil
	}
	if time.Until(g.held.ExpiresAt) > githubReuseMargin {
		return g.held, false, 0, nil
	}
	app, err := g.daemon.githubApp()
	if errors.Is(err, github.ErrNotConfigured) {
		return github.Token{}, false, http.StatusForbidden, github.ErrNotConfigured
	}
	if err != nil {
		return github.Token{}, false, http.StatusServiceUnavailable, err
	}
	token, err := app.ReadToken(ctx, g.spec.Repository)
	if err != nil {
		return github.Token{}, false, http.StatusBadGateway, err
	}
	return token, true, 0, nil
}

func (d *Daemon) githubApp() (*github.App, error) {
	d.githubMu.Lock()
	defer d.githubMu.Unlock()
	if d.github != nil {
		return d.github, nil
	}
	app, err := github.Load(d.configDir, d.githubAPI)
	if err == nil {
		d.github = app
	}
	return app, err
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
