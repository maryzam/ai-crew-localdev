package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	pullCreate      = "create"
	pullEdit        = "edit"
	pullComment     = "comment"
	pullRequestSize = 256 << 10
)

type pullRequest struct {
	Number int     `json:"number,omitempty"`
	Head   string  `json:"head,omitempty"`
	Base   *string `json:"base,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
}

type pullRecord struct {
	Action  string `json:"action"`
	Outcome string `json:"outcome,omitempty"`
	Number  int    `json:"number,omitempty"`
	Head    string `json:"head,omitempty"`
	Base    string `json:"base,omitempty"`
	Title   string `json:"title,omitempty"`
	Bytes   int    `json:"body_bytes,omitempty"`
	URL     string `json:"url,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type pullWrite func(context.Context, *github.API, github.Token) (int, string, error)

func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (g *githubAccess) servePull(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var asked pullRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, pullRequestSize)).Decode(&asked); err != nil {
			http.Error(w, "ai broker: the request must be JSON of at most 256 KiB", http.StatusBadRequest)
			return
		}
		if action == pullCreate {
			asked.Number = 0
		}
		read, status, err := g.obtain(r.Context(), "github.token_held")
		if err != nil {
			http.Error(w, "ai broker: "+err.Error(), status)
			return
		}
		acting, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestBudget)
		defer cancel()
		record := pullRecord{Action: action, Number: asked.Number, Bytes: len(text(asked.Body))}
		api := github.NewAPI(g.daemon.githubAPI)
		var write pullWrite
		err = gateway.FitsPull(asked.Head, text(asked.Base), text(asked.Title), text(asked.Body))
		if err == nil {
			record.Head, record.Base, record.Title = asked.Head, text(asked.Base), text(asked.Title)
			write, err = g.planPull(acting, api, read, action, asked, &record)
		}
		var refusal gateway.Refusal
		if errors.As(err, &refusal) {
			record.Reason = refusal.Reason
			if recorded := g.daemon.audit.charged(g.spec.Run, "github.pull_refused", record); recorded != nil {
				http.Error(w, "ai broker: "+unrecorded(recorded).Error(), http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "ai broker: refused: "+refusal.Reason, http.StatusForbidden)
			return
		}
		authorized := false
		if err == nil {
			authorized, err = g.writePull(acting, api, read, write, &record)
		}
		if err != nil {
			record.Reason = err.Error()
			g.fail(w, "github.pull_failed", record, authorized)
			return
		}
		reply(w, map[string]any{"outcome": record.Outcome, "number": record.Number, "url": record.URL})
	}
}

func (g *githubAccess) planPull(ctx context.Context, app *github.API, read github.Token, action string, asked pullRequest, record *pullRecord) (pullWrite, error) {
	target, found, err := g.findPull(ctx, app, read, asked)
	if err != nil {
		return nil, err
	}
	base := ""
	if asked.Base != nil || (!found && action == pullCreate) {
		if base, err = g.pullBase(ctx, app, read, text(asked.Base)); err != nil {
			return nil, err
		}
		record.Base = base
	}
	record.Number, record.Head = target.Number, target.HeadRef
	if !found {
		record.Head = asked.Head
	}
	switch {
	case !found && action != pullCreate:
		return nil, gateway.Refusal{Reason: "there is no open pull request for " + asked.Head + "; create one with gh pr create"}
	case action == pullComment && asked.Body == nil:
		return nil, gateway.Refusal{Reason: "a comment needs a body"}
	case action == pullComment:
		record.Outcome = "commented on"
		return func(ctx context.Context, app *github.API, write github.Token) (int, string, error) {
			url, err := app.CommentOnPull(ctx, write, target.Number, *asked.Body)
			return target.Number, url, err
		}, nil
	case found:
		if err := gateway.Editable(target); err != nil {
			return nil, err
		}
		record.Outcome = "updated draft"
		return func(ctx context.Context, app *github.API, write github.Token) (int, string, error) {
			updated, err := app.UpdatePull(ctx, write, target.Number, github.PullChange{Title: asked.Title, Body: asked.Body, Base: asked.Base})
			return target.Number, updated.URL, err
		}, nil
	case asked.Title == nil:
		return nil, gateway.Refusal{Reason: "a new pull request needs a title"}
	}
	record.Outcome = "created draft"
	return func(ctx context.Context, app *github.API, write github.Token) (int, string, error) {
		created, err := app.CreateDraftPull(ctx, write, asked.Head, base, *asked.Title, text(asked.Body))
		return created.Number, created.URL, err
	}, nil
}

func (g *githubAccess) pullBase(ctx context.Context, app *github.API, read github.Token, asked string) (string, error) {
	if asked != "" && gateway.OwnsBranch(g.spec.Branch, asked) == nil {
		return asked, nil
	}
	trunk, err := app.DefaultBranch(ctx, read)
	if err != nil {
		return "", err
	}
	if asked != "" && asked != trunk {
		return "", gateway.Refusal{Reason: "a pull request from this run can target only " + trunk + " or a branch under " + g.spec.Branch}
	}
	return trunk, nil
}

func (g *githubAccess) findPull(ctx context.Context, app *github.API, read github.Token, asked pullRequest) (github.Pull, bool, error) {
	if asked.Number > 0 {
		target, err := app.Pull(ctx, read, asked.Number)
		if err != nil {
			return github.Pull{}, false, err
		}
		return target, true, gateway.OwnsPull(g.spec.Repository, g.spec.Branch, target)
	}
	if err := gateway.OwnsBranch(g.spec.Branch, asked.Head); err != nil {
		return github.Pull{}, false, err
	}
	target, found, err := app.OpenPull(ctx, read, asked.Head)
	if err != nil || !found {
		return target, false, err
	}
	return target, true, gateway.OwnsPull(g.spec.Repository, g.spec.Branch, target)
}

func (g *githubAccess) writePull(ctx context.Context, api *github.API, read github.Token, write pullWrite, record *pullRecord) (authorized bool, err error) {
	if err := g.daemon.audit.charged(g.spec.Run, "github.pull_authorized", record); err != nil {
		return false, err
	}
	token := read
	if read.User == "" {
		app, err := g.daemon.githubApp()
		if err != nil {
			return true, err
		}
		token, err = app.PullToken(ctx, g.spec.Repository)
		if err != nil {
			return true, err
		}
	}
	defer g.revoke(token)
	if record.Number, record.URL, err = write(ctx, api, token); err != nil {
		return true, err
	}
	return true, g.daemon.audit.run(g.spec.Run, "github.pull_written", record)
}
