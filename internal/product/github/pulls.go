package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type Pull struct {
	Number         int    `json:"number"`
	URL            string `json:"url"`
	Open           bool   `json:"open"`
	Draft          bool   `json:"draft"`
	HeadRef        string `json:"head"`
	HeadRepository string `json:"head_repository"`
}

type PullChange struct {
	Title *string `json:"title,omitempty"`
	Body  *string `json:"body,omitempty"`
	Base  *string `json:"base,omitempty"`
}

type wirePull struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Head    struct {
		Ref        string `json:"ref"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

func (w wirePull) pull() Pull {
	return Pull{Number: w.Number, URL: w.HTMLURL, Open: w.State == "open", Draft: w.Draft, HeadRef: w.Head.Ref, HeadRepository: w.Head.Repository.FullName}
}

func (a *App) PullToken(ctx context.Context, repository string) (Token, error) {
	found, err := a.installation(ctx, repository)
	if err != nil {
		return Token{}, err
	}
	if found.Permissions["pull_requests"] != "write" {
		return Token{}, fmt.Errorf("the GitHub App installation on %s does not grant pull request write access", repository)
	}
	return a.token(ctx, found.ID, repository, map[string]string{"metadata": "read", "pull_requests": "write"})
}

func (a *App) DefaultBranch(ctx context.Context, token Token) (string, error) {
	var repository struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := a.send(ctx, token.Value, http.MethodGet, "/repos/"+token.Repository, nil, http.StatusOK, &repository); err != nil || repository.DefaultBranch == "" {
		return "", fmt.Errorf("find the default branch of %s: %w", token.Repository, err)
	}
	return repository.DefaultBranch, nil
}

func (a *App) OpenPull(ctx context.Context, token Token, branch string) (Pull, bool, error) {
	owner, _, _ := strings.Cut(token.Repository, "/")
	query := url.Values{"state": {"open"}, "head": {owner + ":" + branch}}
	var found []wirePull
	if err := a.send(ctx, token.Value, http.MethodGet, "/repos/"+token.Repository+"/pulls?"+query.Encode(), nil, http.StatusOK, &found); err != nil {
		return Pull{}, false, fmt.Errorf("look up the pull request for %s: %w", branch, err)
	}
	for _, candidate := range found {
		if candidate.Head.Ref == branch {
			return candidate.pull(), true, nil
		}
	}
	return Pull{}, false, nil
}

func (a *App) Pull(ctx context.Context, token Token, number int) (Pull, error) {
	var found wirePull
	if err := a.send(ctx, token.Value, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", token.Repository, number), nil, http.StatusOK, &found); err != nil {
		return Pull{}, fmt.Errorf("look up pull request #%d: %w", number, err)
	}
	return found.pull(), nil
}

func (a *App) CreateDraftPull(ctx context.Context, token Token, head, base, title, body string) (Pull, error) {
	request := map[string]any{"head": head, "base": base, "title": title, "body": body, "draft": true}
	var created wirePull
	if err := a.send(ctx, token.Value, http.MethodPost, "/repos/"+token.Repository+"/pulls", request, http.StatusCreated, &created); err != nil {
		return Pull{}, fmt.Errorf("create the draft pull request for %s: %w", head, err)
	}
	return created.pull(), nil
}

func (a *App) UpdatePull(ctx context.Context, token Token, number int, change PullChange) (Pull, error) {
	var updated wirePull
	if err := a.send(ctx, token.Value, http.MethodPatch, fmt.Sprintf("/repos/%s/pulls/%d", token.Repository, number), change, http.StatusOK, &updated); err != nil {
		return Pull{}, fmt.Errorf("update pull request #%d: %w", number, err)
	}
	return updated.pull(), nil
}

func (a *App) CommentOnPull(ctx context.Context, token Token, number int, body string) (string, error) {
	var created struct {
		HTMLURL string `json:"html_url"`
	}
	if err := a.send(ctx, token.Value, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", token.Repository, number), map[string]string{"body": body}, http.StatusCreated, &created); err != nil {
		return "", fmt.Errorf("comment on pull request #%d: %w", number, err)
	}
	return created.HTMLURL, nil
}
