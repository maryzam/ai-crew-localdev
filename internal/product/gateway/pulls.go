package gateway

import (
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

const (
	TitleLimit = 256
	BodyLimit  = 64 << 10
)

func OwnsBranch(prefix, branch string) error {
	if prefix == "" || !strings.HasPrefix(branch, prefix) || len(branch) == len(prefix) || !safeRef(branch) {
		return refuse("branch %q is outside this run's prefix; use %s<name>", branch, prefix)
	}
	return nil
}

func OwnsPull(repository, prefix string, pull github.Pull) error {
	if !pull.Open {
		return refuse("pull request #%d is not open", pull.Number)
	}
	if !strings.EqualFold(pull.HeadRepository, repository) || OwnsBranch(prefix, pull.HeadRef) != nil {
		return refuse("pull request #%d does not belong to this run: its branch is not under %s in %s", pull.Number, prefix, repository)
	}
	return nil
}

func Editable(pull github.Pull) error {
	if !pull.Draft {
		return refuse("pull request #%d is no longer a draft, so the host does not edit it; comment on it instead", pull.Number)
	}
	return nil
}

func FitsPull(head, base, title, body string) error {
	if len(head) > BranchLimit || len(base) > BranchLimit {
		return refuse("a branch name is longer than %d bytes", BranchLimit)
	}
	if len(title) > TitleLimit || strings.ContainsAny(title, "\r\n") {
		return refuse("the title must be one line of at most %d bytes", TitleLimit)
	}
	if len(body) > BodyLimit {
		return refuse("the text must be at most %d KiB", BodyLimit>>10)
	}
	return nil
}
