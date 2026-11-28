package gateway

import (
	"context"
	"regexp"
	"strings"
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

func (g *Gateway) Materialize(ctx context.Context, source Source) error {
	if !commitShape.MatchString(source.Head) || (source.Base != "" && !commitShape.MatchString(source.Base)) {
		return refuse("head and base must be full 40-character commit SHAs")
	}
	if source.Prefix == "" || !strings.HasSuffix(source.Prefix, "/") || !safeRef(strings.TrimSuffix(source.Prefix, "/")) {
		return refuse("this run has no branch prefix to check commits against")
	}
	return g.withFreshMirror(ctx, source.Repository, source.ReadToken, func(mirror string) error {
		if err := g.requirePushed(ctx, mirror, source); err != nil {
			return err
		}
		return g.copyTree(ctx, mirror, source)
	})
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

func (g *Gateway) copyTree(ctx context.Context, mirror string, source Source) error {
	local := g.trusted("", "", localBudget)
	if _, err := local.run(ctx, g.dir, "init", "--quiet", "--template=", source.Dest); err != nil {
		return err
	}
	wanted := []string{source.Head + ":" + CheckRef}
	if source.Base != "" {
		wanted = append(wanted, source.Base+":"+BaseRef)
	}
	copying := g.untrusted()
	if _, err := copying.run(ctx, source.Dest, append([]string{"-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", mirror}, wanted...)...); err != nil {
		return refuse("the host could not copy %s from its mirror within %d MiB of memory, %d seconds of processor time, or %s", source.Head, g.budget.memoryMiB, g.budget.cpuSeconds, importBudget)
	}
	if _, err := copying.run(ctx, source.Dest, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", CheckRef); err != nil {
		return refuse("the host could not check out %s within its budget", source.Head)
	}
	return nil
}
