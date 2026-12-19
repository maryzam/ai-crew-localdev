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
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	BundleLimit        = 100 << 20
	BranchLimit        = 200
	DefaultRemote      = "https://github.com"
	incomingRef        = "refs/heads/incoming"
	mirrorHeads        = "+refs/heads/*:refs/heads/*"
	knownHeads         = "+refs/heads/*:refs/remotes/origin/*"
	bundlePattern      = "bundle-*"
	quarantinePattern  = "quarantine-*"
	interruptedFetches = "mirrors/*/*.git/objects/pack/tmp_*"
	headsOutputLimit   = 64 << 20
	minimumGitMajor    = 2
	minimumGitMinor    = 46
)

var refShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

type Refusal struct{ Reason string }

func (r Refusal) Error() string { return r.Reason }

func refuse(format string, args ...any) error { return Refusal{Reason: fmt.Sprintf(format, args...)} }

type Options struct {
	Dir        string
	Remote     *url.URL
	MemoryMiB  int
	CPUSeconds int
}

type Gateway struct {
	dir     string
	remote  *url.URL
	budget  limits
	mu      sync.Mutex
	mirrors map[string]*sync.Mutex
	checked sync.Once
	missing error
}

type Push struct {
	Repository       string
	Prefix           string
	Branch           string
	Bundle           io.Reader
	ReadToken        string
	ProtectWorkflows bool
	Authorize        func(Decision) (string, error)
}

type Decision struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Old        string `json:"old,omitempty"`
	New        string `json:"new"`
	Unmirrored bool   `json:"unmirrored,omitempty"`
}

func New(options Options) (*Gateway, error) {
	if options.Remote.Scheme != "https" && options.Remote.Scheme != "file" {
		return nil, fmt.Errorf("the GitHub remote %s must use https", options.Remote)
	}
	if options.MemoryMiB <= 0 {
		options.MemoryMiB = DefaultMemoryMiB
	}
	if options.CPUSeconds <= 0 {
		options.CPUSeconds = DefaultCPUSeconds
	}
	g := &Gateway{dir: options.Dir, remote: options.Remote, budget: limits{memoryMiB: options.MemoryMiB, cpuSeconds: options.CPUSeconds}, mirrors: map[string]*sync.Mutex{}}
	if err := securefile.EnsureOwnerOnlyDir(g.dir); err != nil {
		return nil, err
	}
	for _, pattern := range []string{bundlePattern, quarantinePattern, interruptedFetches} {
		leftovers, _ := filepath.Glob(filepath.Join(g.dir, pattern))
		for _, leftover := range leftovers {
			if err := os.RemoveAll(leftover); err != nil {
				return nil, fmt.Errorf("remove an interrupted push: %w", err)
			}
		}
	}
	return g, nil
}

func (g *Gateway) usable() error {
	g.checked.Do(func() { g.missing = g.requireGit() })
	return g.missing
}

func (g *Gateway) requireGit() error {
	reported, err := g.trusted("", "", localBudget).run(context.Background(), g.dir, "version")
	var major, minor int
	if _, scanned := fmt.Sscanf(reported, "git version %d.%d", &major, &minor); err != nil || scanned != nil {
		return errors.Join(errors.New("the write gateway needs git on the host"), err, scanned)
	}
	if major < minimumGitMajor || (major == minimumGitMajor && minor < minimumGitMinor) {
		return fmt.Errorf("the write gateway needs git %d.%d or newer to check pushed objects; found %s", minimumGitMajor, minimumGitMinor, reported)
	}
	return nil
}

func (g *Gateway) trusted(transport, token string, wall time.Duration) git {
	return git{limits: limits{memoryMiB: g.budget.memoryMiB, wall: wall}, transport: transport, token: token}
}

func (g *Gateway) untrusted() git {
	return git{limits: limits{memoryMiB: g.budget.memoryMiB, cpuSeconds: g.budget.cpuSeconds, fileMiB: importFileMiB, wall: importBudget}, transport: "file"}
}

func (g *Gateway) Heads(ctx context.Context, repository, readToken string) (map[string]string, error) {
	var found map[string]string
	err := g.withFreshMirror(ctx, repository, readToken, func(mirror string) (err error) {
		found, err = g.heads(ctx, mirror, "refs/heads/")
		return err
	})
	return found, err
}

func (g *Gateway) Push(ctx context.Context, push Push) (Decision, error) {
	if len(push.Branch) > BranchLimit {
		return Decision{Repository: push.Repository}, refuse("the branch name is longer than %d bytes", BranchLimit)
	}
	decision := Decision{Repository: push.Repository, Branch: push.Branch}
	if err := OwnsBranch(push.Prefix, push.Branch); err != nil {
		return decision, err
	}
	bundle, err := g.receive(push.Bundle)
	if err != nil {
		return decision, err
	}
	defer func() { _ = os.Remove(bundle) }()
	quarantine, err := g.quarantine(ctx, push.Repository, push.ReadToken)
	if err != nil {
		return decision, err
	}
	defer func() { _ = os.RemoveAll(quarantine) }()
	inspect := g.untrusted()
	if valid, err := inspect.succeeds(ctx, quarantine, "check-ref-format", "refs/heads/"+push.Branch); err != nil || !valid {
		return decision, errors.Join(refuse("branch %q is not a valid branch name", push.Branch), err)
	}
	if decision.New, err = g.unbundle(ctx, quarantine, bundle); err != nil {
		return decision, err
	}
	if decision.Old, err = g.publishedTip(ctx, quarantine, push.Branch); err != nil {
		return decision, err
	}
	if decision.Old == decision.New {
		return decision, nil
	}
	if decision.Old != "" {
		descends, err := inspect.succeeds(ctx, quarantine, "merge-base", "--is-ancestor", decision.Old, decision.New)
		if err != nil {
			return decision, refuse("the host could not relate the new commit to the published branch within its budget")
		}
		if !descends {
			return decision, refuse("%s does not descend from the published branch %s; published history is append-only, so add a new or revert commit", decision.New, push.Branch)
		}
	}
	if push.ProtectWorkflows {
		changed, err := inspect.run(ctx, quarantine, "log", "--full-history", "-m", "--format=%H", "-1",
			decision.New, "--not", "--glob=refs/remotes/origin/*", "--", ":(icase).github/workflows")
		if err != nil || changed != "" {
			return decision, refuse("host GitHub login cannot publish commits that change GitHub workflows")
		}
	}
	writeToken, err := push.Authorize(decision)
	if err != nil {
		return decision, err
	}
	target := g.remote.JoinPath(push.Repository + ".git").String()
	publish := git{limits: limits{memoryMiB: g.budget.memoryMiB, cpuSeconds: g.budget.cpuSeconds, wall: networkBudget}, transport: g.remote.Scheme, token: writeToken}
	if _, err := publish.run(ctx, quarantine, "push", "--no-verify", "--atomic", target, decision.New+":refs/heads/"+push.Branch); err != nil {
		return decision, err
	}
	decision.Unmirrored = g.withMirror(ctx, push.Repository, func(mirror string) error {
		_, err := g.trusted("file", "", localBudget).run(ctx, mirror, "fetch", "--quiet", "--no-tags", quarantine, "+"+incomingRef+":refs/heads/"+push.Branch)
		return err
	}) != nil
	return decision, nil
}

func (g *Gateway) mirrorPath(repository string) string {
	return filepath.Join(g.dir, "mirrors", repository+".git")
}

func (g *Gateway) withFreshMirror(ctx context.Context, repository, readToken string, use func(mirror string) error) error {
	return g.withMirror(ctx, repository, func(mirror string) error {
		source := g.remote.JoinPath(repository + ".git").String()
		if _, err := g.trusted(g.remote.Scheme, readToken, networkBudget).run(ctx, mirror, "fetch", "--quiet", "--prune", "--no-tags", source, mirrorHeads); err != nil {
			return fmt.Errorf("refresh the host mirror of %s: %w", repository, err)
		}
		return use(mirror)
	})
}

func (g *Gateway) withMirror(ctx context.Context, repository string, use func(mirror string) error) error {
	if err := errors.Join(g.usable(), github.ValidateRepository(repository)); err != nil {
		return err
	}
	g.mu.Lock()
	lock, ok := g.mirrors[repository]
	if !ok {
		lock = &sync.Mutex{}
		g.mirrors[repository] = lock
	}
	g.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	mirror := g.mirrorPath(repository)
	if _, err := os.Stat(mirror); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(mirror), 0o700); err != nil {
			return err
		}
		if _, err := g.trusted("", "", localBudget).run(ctx, g.dir, "init", "--quiet", "--bare", mirror); err != nil {
			return err
		}
	}
	return use(mirror)
}

func (g *Gateway) receive(body io.Reader) (string, error) {
	file, err := os.CreateTemp(g.dir, bundlePattern)
	if err != nil {
		return "", err
	}
	size, err := io.Copy(file, io.LimitReader(body, BundleLimit+1))
	if err != nil {
		err = errors.Join(refuse("the bundle did not arrive whole within the upload budget"), err)
	}
	if err = errors.Join(err, file.Close()); err == nil && size > BundleLimit {
		err = refuse("the bundle exceeds %d MiB; push smaller steps", BundleLimit>>20)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func (g *Gateway) quarantine(ctx context.Context, repository, readToken string) (string, error) {
	dir, err := os.MkdirTemp(g.dir, quarantinePattern)
	if err != nil {
		return "", err
	}
	local := g.trusted("file", "", localBudget)
	_, err = local.run(ctx, g.dir, "init", "--quiet", "--bare", dir)
	if err == nil {
		err = g.withFreshMirror(ctx, repository, readToken, func(mirror string) error {
			if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.Join(mirror, "objects")+"\n"), 0o600); err != nil {
				return err
			}
			_, err := local.run(ctx, dir, "fetch", "--quiet", "--no-tags", mirror, knownHeads)
			return err
		})
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (g *Gateway) unbundle(ctx context.Context, quarantine, bundle string) (string, error) {
	inspect := g.untrusted()
	if _, err := inspect.run(ctx, quarantine, "bundle", "verify", "--quiet", bundle); err != nil {
		return "", refuse("the bundle does not apply to the published repository; fetch and push again")
	}
	listed, err := inspect.run(ctx, quarantine, "bundle", "list-heads", bundle)
	if err != nil {
		return "", refuse("the bundle's branch list is not readable")
	}
	tip, name, single := strings.Cut(listed, " ")
	if !single || strings.Contains(name, "\n") || !safeRef(name) {
		return "", refuse("the bundle must carry exactly one branch")
	}
	if _, err := inspect.run(ctx, quarantine, "-c", "fetch.fsckObjects=true", "-c", "fetch.unpackLimit=1", "-c", "transfer.unpackLimit=1", "fetch", "--quiet", "--no-tags", bundle, name+":"+incomingRef); err != nil {
		return "", refuse("the bundle holds objects Git refuses, or unpacking it needs more than %d MiB of memory, %d seconds of processor time, or %s", g.budget.memoryMiB, g.budget.cpuSeconds, importBudget)
	}
	received, err := inspect.run(ctx, quarantine, "rev-parse", "--verify", incomingRef+"^{commit}")
	if err != nil || received != tip {
		return "", refuse("the bundle does not carry the commit it names")
	}
	return received, nil
}

func (g *Gateway) publishedTip(ctx context.Context, quarantine, branch string) (string, error) {
	local := g.trusted("", "", localBudget)
	published := "refs/remotes/origin/" + branch
	if exists, err := local.succeeds(ctx, quarantine, "show-ref", "--verify", "--quiet", published); err != nil || !exists {
		return "", err
	}
	return local.run(ctx, quarantine, "rev-parse", "--verify", published)
}

func (g *Gateway) heads(ctx context.Context, repository, prefix string) (map[string]string, error) {
	listing := g.trusted("", "", localBudget)
	listing.outputLimit = headsOutputLimit
	listed, err := listing.run(ctx, repository, "for-each-ref", "--format=%(objectname) %(refname)", prefix)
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
