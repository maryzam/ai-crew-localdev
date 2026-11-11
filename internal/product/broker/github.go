package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	githubTokenRoute  = "POST /github/token"
	githubReuseMargin = 10 * time.Minute
)

type githubAccess struct {
	daemon *Daemon
	spec   RunSpec
	mu     sync.Mutex
	held   github.Token
}

type githubRelease struct {
	github.Token
	Minted bool `json:"minted"`
}

func (g *githubAccess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, status, err := g.release(r.Context())
	if err != nil {
		http.Error(w, "ai broker: "+err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": token.Value, "expires_at": token.ExpiresAt})
}

func (g *githubAccess) release(ctx context.Context) (github.Token, int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	token, minted, status, err := g.current(ctx)
	if err != nil {
		if recorded := g.daemon.audit.run(g.spec.Run, "github.refused", map[string]string{"reason": err.Error()}); recorded != nil {
			return github.Token{}, http.StatusServiceUnavailable, recorded
		}
		return github.Token{}, status, err
	}
	if err := g.daemon.audit.run(g.spec.Run, "github.token_released", githubRelease{Token: token, Minted: minted}); err != nil {
		return github.Token{}, http.StatusServiceUnavailable, err
	}
	g.held = token
	return token, 0, nil
}

func (g *githubAccess) current(ctx context.Context) (github.Token, bool, int, error) {
	if g.spec.Repository == "" {
		return github.Token{}, false, http.StatusForbidden, errors.New("this run has no GitHub repository; run 'ai init --repository owner/name' on the host and start a new run")
	}
	if time.Until(g.held.ExpiresAt) > githubReuseMargin {
		return g.held, false, 0, nil
	}
	app, err := g.daemon.githubApp()
	if errors.Is(err, github.ErrNotConfigured) {
		return github.Token{}, false, http.StatusForbidden, err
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
