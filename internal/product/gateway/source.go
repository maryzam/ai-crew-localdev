package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const checkRef = "refs/heads/check"

var commitShape = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (g *Gateway) Eligible(ctx context.Context, repository, prefix, head string) error {
	if err := errors.Join(g.usable(), github.ValidateRepository(repository)); err != nil {
		return err
	}
	if !commitShape.MatchString(head) {
		return refuse("the head must be a full 40-character commit SHA")
	}
	if prefix == "" || !strings.HasSuffix(prefix, "/") || !safeRef(strings.TrimSuffix(prefix, "/")) {
		return refuse("this run has no branch prefix to check commits against")
	}
	stale := refuse("%s is not a commit on a branch under %s that the host knows; push it through the host first", head, prefix)
	mirror := g.mirrorPath(repository)
	if _, err := os.Stat(mirror); errors.Is(err, os.ErrNotExist) {
		return stale
	}
	inspect := g.untrusted()
	inspect.outputLimit = headsOutputLimit
	if exists, err := inspect.succeeds(ctx, mirror, "cat-file", "-e", head+"^{commit}"); err != nil || !exists {
		return stale
	}
	listed, err := inspect.run(ctx, mirror, "for-each-ref", "--contains", head, "--format=%(refname)", "refs/heads/"+strings.TrimSuffix(prefix, "/"))
	if err != nil {
		return refuse("the host could not find the branches holding %s within its budget", head)
	}
	for _, ref := range strings.Split(listed, "\n") {
		if OwnsBranch(prefix, strings.TrimPrefix(ref, "refs/heads/")) == nil {
			return nil
		}
	}
	return stale
}

func (g *Gateway) CopySource(ctx context.Context, repository, head, dest string) error {
	if err := errors.Join(g.usable(), github.ValidateRepository(repository)); err != nil {
		return err
	}
	if !commitShape.MatchString(head) {
		return refuse("the head must be a full 40-character commit SHA")
	}
	partial, err := os.MkdirTemp(filepath.Dir(dest), ".partial-")
	if err != nil {
		return err
	}
	if err := g.copyCommit(ctx, repository, head, partial); err != nil {
		return errors.Join(err, os.RemoveAll(partial))
	}
	return os.Rename(partial, dest)
}

func (g *Gateway) copyCommit(ctx context.Context, repository, head, dest string) error {
	if _, err := g.trusted("", "", localBudget).run(ctx, g.dir, "init", "--quiet", "--template=", dest); err != nil {
		return err
	}
	copying := g.untrusted()
	if _, err := copying.run(ctx, dest, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--depth=1", "file://"+g.mirrorPath(repository), head+":"+checkRef); err != nil {
		return refuse("the host could not copy %s from its mirror within %d MiB of memory, %d seconds of processor time, or %s", head, g.budget.memoryMiB, g.budget.cpuSeconds, importBudget)
	}
	if _, err := copying.run(ctx, dest, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", checkRef); err != nil {
		return refuse("the host could not check out %s within its budget", head)
	}
	return nil
}
