package gateway

import (
	"context"
	"strings"
)

func (g git) protectWorkflows(ctx context.Context, repository, head string) error {
	const workflows = ":(icase).github/workflows"
	ctx, cancel := context.WithTimeout(ctx, localBudget)
	defer cancel()
	changed, err := g.run(ctx, repository, "log", "--full-history", "-m", "--format=%H %P",
		head, "--not", "--glob=refs/remotes/origin/*", "--", workflows)
	if err != nil {
		return refuse("host GitHub login could not verify workflow history")
	}
	for line := range strings.SplitSeq(changed, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		inherited := false
		if len(fields) > 2 {
			for _, parent := range fields[1:] {
				same, err := g.succeeds(ctx, repository, "diff", "--quiet", parent, fields[0], "--", workflows)
				if err != nil {
					return refuse("host GitHub login could not compare merged workflows")
				}
				if same {
					inherited = true
					break
				}
			}
		}
		if !inherited {
			return refuse("host GitHub login cannot publish commits that change GitHub workflows")
		}
	}
	return nil
}
