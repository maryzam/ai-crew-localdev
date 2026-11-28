package modelproxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

const claudeSessionHeader = "X-Claude-Code-Session-Id"

type ClaudeConfig struct {
	Upstream    *url.URL
	Placeholder string
	Credential  Credential
	Recorder    Recorder
	Admission   Admission
	Transport   http.RoundTripper
}

var claudeGeneration = route{http.MethodPost, "/v1/messages"}

var claudeRoutes = map[route]bool{
	claudeGeneration: true,
	{http.MethodPost, "/v1/messages/count_tokens"}: true,
	{http.MethodGet, "/v1/models"}:                 true,
}

type staticModelSource struct {
	credential  modelCredential
	invalidated atomic.Bool
}

func (s *staticModelSource) Resolve(context.Context) (modelCredential, error) {
	if s.invalidated.Load() {
		return modelCredential{}, errors.New("host model login is unavailable")
	}
	return s.credential, nil
}

func (s *staticModelSource) Invalidate(token string) {
	if token == s.credential.secret {
		s.invalidated.Store(true)
	}
}

func NewClaude(cfg ClaudeConfig) (http.Handler, error) {
	if err := validateModelProxy(cfg.Upstream, cfg.Placeholder, cfg.Recorder); err != nil {
		return nil, err
	}
	if cfg.Credential.Len() == 0 || strings.Contains(cfg.Credential.secret, cfg.Placeholder) {
		return nil, errors.New("host credential must be set and unrelated to the placeholder")
	}
	return &modelProxy{
		upstream: cfg.Upstream, placeholder: cfg.Placeholder, recorder: cfg.Recorder, admission: cfg.Admission, transport: cfg.Transport,
		profile: modelProfile{routes: claudeRoutes, generation: claudeGeneration, allowAPIKey: true, allowDualAuth: true, authErrors: map[string]bool{"authentication_error": true}, sessionHeader: claudeSessionHeader, prepare: prepareClaude, loginHint: "Claude host login is unavailable; renew the setup-token", usage: claudeUsage},
		source:  &staticModelSource{credential: modelCredential{secret: cfg.Credential.secret}},
	}, nil
}

func prepareClaude(headers http.Header, _ modelCredential) {
	const oauthBeta = "oauth-2025-04-20"
	for _, value := range headers.Values("Anthropic-Beta") {
		for _, beta := range strings.Split(value, ",") {
			if strings.TrimSpace(beta) == oauthBeta {
				return
			}
		}
	}
	if current := headers.Get("Anthropic-Beta"); current != "" {
		headers.Set("Anthropic-Beta", current+","+oauthBeta)
	} else {
		headers.Set("Anthropic-Beta", oauthBeta)
	}
}
