package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	CheckRef = "refs/heads/check"
	BaseRef  = "refs/heads/base"
)

var commitShape = regexp.MustCompile(`^[0-9a-f]{40}$`)

type Source struct {
	Repository string
	Prefix     string
	Head       string
	Base       string
	ReadToken  string
	Dest       string
}

func (g *Gateway) Eligible(ctx context.Context, source Source, refresh bool) error {
	if err := source.shape(); err != nil {
		return err
	}
	return g.withMirror(ctx, source.Repository, source.ReadToken, refresh, func(mirror string) error {
		return g.requirePushed(ctx, mirror, source)
	})
}

func (g *Gateway) Materialize(ctx context.Context, source Source) (err error) {
	if err := source.shape(); err != nil {
		return err
	}
	if err := errors.Join(g.usable(), github.ValidateRepository(source.Repository)); err != nil {
		return err
	}
	scratch := filepath.Dir(source.Dest)
	mirror, err := os.MkdirTemp(scratch, ".mirror-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(mirror)) }()
	local := g.trusted("", "", localBudget)
	local.tempDir = scratch
	if _, err := local.run(ctx, scratch, "init", "--quiet", "--bare", "--template=", mirror); err != nil {
		return err
	}
	fetch := g.trusted(g.remote.Scheme, source.ReadToken, networkBudget)
	fetch.tempDir = scratch
	remote := g.remote.JoinPath(source.Repository + ".git").String()
	runHeads := "refs/heads/" + source.Prefix + "*"
	if _, err := fetch.run(ctx, mirror, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote, "+"+runHeads+":"+runHeads); err != nil {
		return fmt.Errorf("fetch check source for %s: %w", source.Repository, err)
	}
	if err := g.requirePushed(ctx, mirror, source); err != nil {
		return err
	}
	partial, err := os.MkdirTemp(scratch, ".partial-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(partial)) }()
	if err := errors.Join(g.copyTree(ctx, mirror, source, partial), os.RemoveAll(mirror)); err != nil {
		return err
	}
	return os.Rename(partial, source.Dest)
}

func (s Source) shape() error {
	if !commitShape.MatchString(s.Head) || (s.Base != "" && !commitShape.MatchString(s.Base)) {
		return refuse("head and base must be full 40-character commit SHAs")
	}
	if s.Prefix == "" || !strings.HasSuffix(s.Prefix, "/") || !safeRef(strings.TrimSuffix(s.Prefix, "/")) {
		return refuse("this run has no branch prefix to check commits against")
	}
	return nil
}

func (g *Gateway) requirePushed(ctx context.Context, mirror string, source Source) error {
	inspect := g.untrusted()
	inspect.outputLimit = headsOutputLimit
	stale := refuse("%s is not a commit on a pushed branch under %s; push it through the host first", source.Head, source.Prefix)
	if exists, err := inspect.succeeds(ctx, mirror, "cat-file", "-e", source.Head+"^{commit}"); err != nil || !exists {
		return stale
	}
	listed, err := inspect.run(ctx, mirror, "for-each-ref", "--contains", source.Head, "--format=%(refname)", "refs/heads/"+strings.TrimSuffix(source.Prefix, "/"))
	if err != nil {
		return refuse("the host could not find the branches holding %s within its budget", source.Head)
	}
	owned := false
	for _, ref := range strings.Split(listed, "\n") {
		owned = owned || OwnsBranch(source.Prefix, strings.TrimPrefix(ref, "refs/heads/")) == nil
	}
	if !owned {
		return stale
	}
	if source.Base == "" {
		return nil
	}
	ancestor, err := inspect.succeeds(ctx, mirror, "merge-base", "--is-ancestor", source.Base, source.Head)
	if err != nil {
		return refuse("the host could not relate base %s to head %s within its budget", source.Base, source.Head)
	}
	if !ancestor {
		return refuse("base %s is not an ancestor of head %s", source.Base, source.Head)
	}
	return nil
}

func (g *Gateway) copyTree(ctx context.Context, mirror string, source Source, dest string) error {
	local := g.trusted("", "", localBudget)
	local.tempDir = filepath.Dir(dest)
	if _, err := local.run(ctx, g.dir, "init", "--quiet", "--template=", dest); err != nil {
		return err
	}
	wanted := []string{source.Head + ":" + CheckRef}
	if source.Base != "" {
		wanted = append(wanted, source.Base+":"+BaseRef)
	}
	copying := g.untrusted()
	copying.tempDir = filepath.Dir(dest)
	if _, err := copying.run(ctx, dest, append([]string{"-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", mirror}, wanted...)...); err != nil {
		return refuse("the host could not copy %s from its mirror within %d MiB of memory, %d seconds of processor time, or %s", source.Head, g.budget.memoryMiB, g.budget.cpuSeconds, importBudget)
	}
	if _, err := copying.run(ctx, dest, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", CheckRef); err != nil {
		return refuse("the host could not check out %s within its budget", source.Head)
	}
	return nil
}
