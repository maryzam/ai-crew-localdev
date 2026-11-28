package modelproxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

const codexPrefix = "/backend-api/codex"

var codexGeneration = route{http.MethodPost, codexPrefix + "/responses"}

var codexRoutes = map[route]bool{
	codexGeneration: true,
	{http.MethodGet, codexPrefix + "/models"}: true,
}

type CodexConfig struct {
	Upstream    *url.URL
	Placeholder string
	Auth        CodexCredentialSource
	Recorder    Recorder
	Admission   Admission
	Transport   http.RoundTripper
}

type codexModelSource struct {
	auth CodexCredentialSource
}

func (s codexModelSource) Resolve(ctx context.Context) (modelCredential, error) {
	credential, err := s.auth.Resolve(ctx)
	if err == nil && credential.accountID == "" {
		return modelCredential{}, errors.New("codex broker login has no account ID")
	}
	return modelCredential{secret: credential.accessToken, accountID: credential.accountID}, err
}

func (s codexModelSource) Invalidate(token string) { s.auth.Invalidate(token) }

func NewCodex(cfg CodexConfig) (http.Handler, error) {
	if err := validateModelProxy(cfg.Upstream, cfg.Placeholder, cfg.Recorder); err != nil {
		return nil, err
	}
	if cfg.Auth == nil {
		return nil, errors.New("codex proxy needs a host credential source")
	}
	return &modelProxy{
		upstream: cfg.Upstream, placeholder: cfg.Placeholder, recorder: cfg.Recorder, admission: cfg.Admission, transport: cfg.Transport,
		profile: modelProfile{routes: codexRoutes, generation: codexGeneration, authErrors: map[string]bool{"invalid_token": true, "token_expired": true, "revoked_token": true}, prepare: prepareCodex, loginHint: "Codex broker login is unavailable; renew the dedicated login", usage: codexUsage},
		source:  codexModelSource{auth: cfg.Auth},
	}, nil
}

func prepareCodex(headers http.Header, credential modelCredential) {
	headers.Set("ChatGPT-Account-ID", credential.accountID)
}
