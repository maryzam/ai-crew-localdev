package shim

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

const (
	FetchScheme         = "aicrew-fetch"
	GitHubRepositoryEnv = "AI_CREW_GITHUB_REPOSITORY"
)

func (s Shim) gitFetch(ctx context.Context, args []string) int {
	if len(args) != 2 {
		return s.fail(errors.New("the Git fetch helper requires a remote name and URL"))
	}
	address, err := url.Parse(args[1])
	if err != nil || address.Scheme != FetchScheme || address.Host != "github.com" || address.User != nil {
		return s.fail(errors.New("the Git fetch helper requires a GitHub repository URL"))
	}
	repository := os.Getenv(GitHubRepositoryEnv)
	address.Scheme = "https"
	target := address.String()
	if requested := strings.TrimSuffix(strings.Trim(address.Path, "/"), ".git"); repository != "" && strings.EqualFold(repository, requested) {
		target = telemetry.ContainerEndpoint + "/github/fetch/" + repository + ".git"
	}
	command := exec.CommandContext(ctx, "git-remote-https", args[0], target)
	command.Stdin, command.Stdout, command.Stderr = s.In, s.Out, s.Err
	if err := command.Run(); err != nil {
		return s.fail(err)
	}
	return 0
}
