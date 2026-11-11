package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	BundleLimit   = 100 << 20
	DefaultRemote = "https://github.com"
	incomingRef   = "refs/heads/incoming"
	mirrorHeads   = "+refs/heads/*:refs/heads/*"
	knownHeads    = "+refs/heads/*:refs/remotes/origin/*"
)

var refShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

type Refusal struct{ Reason string }

func (r Refusal) Error() string { return r.Reason }

func refuse(format string, args ...any) error { return Refusal{Reason: fmt.Sprintf(format, args...)} }

type Gateway struct {
	dir    string
	remote *url.URL
	mu     sync.Mutex
}

type Push struct {
	Repository string
	Prefix     string
	Branch     string
	Bundle     io.Reader
	ReadToken  string
	Authorize  func(Decision) (string, error)
}

type Decision struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Old        string `json:"old,omitempty"`
	New        string `json:"new"`
}

func New(dir string, remote *url.URL) (*Gateway, error) {
	if remote.Scheme != "https" && remote.Scheme != "file" {
		return nil, fmt.Errorf("the GitHub remote %s must use https", remote)
	}
	return &Gateway{dir: dir, remote: remote}, securefile.EnsureOwnerOnlyDir(dir)
}

func (g *Gateway) Heads(ctx context.Context, repository, readToken string) (map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	mirror, err := g.refresh(ctx, repository, readToken)
	if err != nil {
		return nil, err
	}
	return heads(ctx, mirror, "refs/heads/")
}

func (g *Gateway) Push(ctx context.Context, push Push) (Decision, error) {
	decision := Decision{Repository: push.Repository, Branch: push.Branch}
	if !strings.HasPrefix(push.Branch, push.Prefix) || len(push.Branch) == len(push.Prefix) || !safeRef(push.Branch) {
		return decision, refuse("branch %q is outside this run's prefix; push to %s<name>", push.Branch, push.Prefix)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	mirror, err := g.refresh(ctx, push.Repository, push.ReadToken)
	if err != nil {
		return decision, err
	}
	bundle, err := g.receive(push.Bundle)
	if err != nil {
		return decision, err
	}
	defer func() { _ = os.Remove(bundle) }()
	quarantine, err := g.quarantine(ctx, mirror)
	if err != nil {
		return decision, err
	}
	defer func() { _ = os.RemoveAll(quarantine) }()
	local := git{transport: "file"}
	if valid, err := local.succeeds(ctx, quarantine, "check-ref-format", "refs/heads/"+push.Branch); err != nil || !valid {
		return decision, errors.Join(refuse("branch %q is not a valid branch name", push.Branch), err)
	}
	if decision.New, err = g.unbundle(ctx, quarantine, bundle); err != nil {
		return decision, err
	}
	known, err := heads(ctx, quarantine, "refs/remotes/origin/")
	if err != nil {
		return decision, err
	}
	decision.Old = known["refs/remotes/origin/"+push.Branch]
	if decision.Old == decision.New {
		return decision, nil
	}
	if decision.Old != "" {
		descends, err := local.succeeds(ctx, quarantine, "merge-base", "--is-ancestor", decision.Old, decision.New)
		if err != nil {
			return decision, err
		}
		if !descends {
			return decision, refuse("%s does not descend from the published branch %s; published history is append-only, so add a new or revert commit", decision.New, push.Branch)
		}
	}
	writeToken, err := push.Authorize(decision)
	if err != nil {
		return decision, err
	}
	target := g.remote.JoinPath(push.Repository + ".git").String()
	_, err = git{transport: g.remote.Scheme, token: writeToken}.run(ctx, quarantine, "push", "--no-verify", "--atomic", target, decision.New+":refs/heads/"+push.Branch)
	return decision, err
}

func (g *Gateway) refresh(ctx context.Context, repository, readToken string) (string, error) {
	if err := github.ValidateRepository(repository); err != nil {
		return "", err
	}
	mirror := filepath.Join(g.dir, "mirrors", repository+".git")
	if _, err := os.Stat(mirror); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(mirror), 0o700); err != nil {
			return "", err
		}
		if _, err := (git{}).run(ctx, g.dir, "init", "--quiet", "--bare", mirror); err != nil {
			return "", err
		}
	}
	source := g.remote.JoinPath(repository + ".git").String()
	if _, err := (git{transport: g.remote.Scheme, token: readToken}).run(ctx, mirror, "fetch", "--quiet", "--prune", "--no-tags", source, mirrorHeads); err != nil {
		return "", fmt.Errorf("refresh the host mirror of %s: %w", repository, err)
	}
	return mirror, nil
}

func (g *Gateway) receive(body io.Reader) (string, error) {
	file, err := os.CreateTemp(g.dir, "bundle-*")
	if err != nil {
		return "", err
	}
	size, err := io.Copy(file, io.LimitReader(body, BundleLimit+1))
	if err = errors.Join(err, file.Close()); err == nil && size > BundleLimit {
		err = refuse("the bundle exceeds %d MiB; push smaller steps", BundleLimit>>20)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func (g *Gateway) quarantine(ctx context.Context, mirror string) (string, error) {
	dir, err := os.MkdirTemp(g.dir, "quarantine-*")
	if err != nil {
		return "", err
	}
	local := git{transport: "file"}
	_, err = local.run(ctx, g.dir, "init", "--quiet", "--bare", dir)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.Join(mirror, "objects")+"\n"), 0o600)
	}
	if err == nil {
		_, err = local.run(ctx, dir, "fetch", "--quiet", "--no-tags", mirror, knownHeads)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (g *Gateway) unbundle(ctx context.Context, quarantine, bundle string) (string, error) {
	local := git{transport: "file"}
	if _, err := local.run(ctx, quarantine, "bundle", "verify", "--quiet", bundle); err != nil {
		return "", refuse("the bundle does not apply to the published repository; fetch and push again")
	}
	listed, err := local.run(ctx, quarantine, "bundle", "list-heads", bundle)
	if err != nil {
		return "", err
	}
	tip, name, single := strings.Cut(listed, " ")
	if !single || strings.Contains(name, "\n") || !safeRef(name) {
		return "", refuse("the bundle must carry exactly one branch")
	}
	if _, err := local.run(ctx, quarantine, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", bundle, name+":"+incomingRef); err != nil {
		return "", refuse("the bundle holds objects Git refuses")
	}
	received, err := local.run(ctx, quarantine, "rev-parse", "--verify", incomingRef+"^{commit}")
	if err != nil || received != tip {
		return "", errors.Join(refuse("the bundle does not carry the commit it names"), err)
	}
	return received, nil
}

func heads(ctx context.Context, repository, prefix string) (map[string]string, error) {
	listed, err := (git{}).run(ctx, repository, "for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for _, line := range strings.Split(listed, "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok {
			found[name] = sha
		}
	}
	return found, nil
}

func safeRef(name string) bool {
	return refShape.MatchString(name) && !strings.Contains(name, "..") && !strings.HasSuffix(name, "/") && !strings.Contains(name, "//")
}
