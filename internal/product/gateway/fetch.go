package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

func (g *Gateway) FetchPack(ctx context.Context, repository, token, protocol string, input io.Reader, budget time.Duration) (*http.Response, error) {
	if err := github.ValidateRepository(repository); err != nil {
		return nil, err
	}
	method, service, query := http.MethodPost, "git-upload-pack", ""
	if input == nil {
		method, service, query = http.MethodGet, "info/refs", "service=git-upload-pack"
	}
	target := g.remote.JoinPath(repository+".git", service)
	target.RawQuery = query
	request, err := http.NewRequestWithContext(ctx, method, target.String(), input)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth("x-access-token", token)
	if input != nil {
		request.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	}
	if protocol == "version=1" || protocol == "version=2" {
		request.Header.Set("Git-Protocol", protocol)
	}
	client := http.Client{Timeout: budget, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	result, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if result.StatusCode != http.StatusOK {
		_ = result.Body.Close()
		return nil, errors.New("GitHub refused git-upload-pack")
	}
	return result, nil
}
