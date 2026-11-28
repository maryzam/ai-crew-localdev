package modelproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type Decision string

const (
	Refused          Decision = "refused"
	Forwarded        Decision = "forwarded"
	Completed        Decision = "completed"
	RefreshRequested Decision = "credential_refresh_requested"
	RefreshRotated   Decision = "credential_refresh_rotated"
	RefreshFailed    Decision = "credential_refresh_failed"
	RefreshDeferred  Decision = "credential_refresh_deferred"
	Invalidated      Decision = "credential_invalidated"
)

const (
	reasonRoute       = "route is not a model endpoint"
	reasonCredential  = "credential is not the run placeholder"
	reasonEvidence    = "evidence is unavailable"
	shouldRetryHeader = "X-Should-Retry"
)

type Event struct {
	Decision         Decision `json:"decision"`
	Reason           string   `json:"reason,omitempty"`
	Method           string   `json:"method"`
	Path             string   `json:"path"`
	CredentialVia    []string `json:"credential_via"`
	SessionID        string   `json:"session_id,omitempty"`
	Status           int      `json:"status,omitempty"`
	DurationMS       int64    `json:"duration_ms,omitempty"`
	ResponseBytes    int64    `json:"response_bytes,omitempty"`
	CredentialEchoed bool     `json:"credential_echoed,omitempty"`
	Generation       bool     `json:"generation,omitempty"`
	Usage            *Usage   `json:"usage,omitempty"`
}

type Recorder interface {
	Record(Event) error
}

type Admission interface {
	Admit(recordForward func() error) (refusal string, err error)
}

type route struct {
	method string
	path   string
}

type modelCredential struct {
	secret    string
	accountID string
}

type modelSource interface {
	Resolve(context.Context) (modelCredential, error)
	Invalidate(string)
}

type modelProfile struct {
	routes        map[route]bool
	generation    route
	allowAPIKey   bool
	allowDualAuth bool
	authErrors    map[string]bool
	sessionHeader string
	prepare       func(http.Header, modelCredential)
	loginHint     string
	usage         usageFormat
}

type modelProxy struct {
	upstream       *url.URL
	placeholder    string
	recorder       Recorder
	admission      Admission
	transport      http.RoundTripper
	profile        modelProfile
	source         modelSource
	evidenceBroken atomic.Bool
}

var blockedCredentialHeaders = []string{
	"Cookie", "Proxy-Authorization", "X-Gateway-Key", "OpenAI-Organization", "OpenAI-Project", "ChatGPT-Account-ID", "X-OpenAI-API-Key",
}

func validateModelProxy(upstream *url.URL, placeholder string, recorder Recorder) error {
	if upstream == nil || upstream.Scheme != "https" || upstream.Host == "" || upstream.Path != "" || upstream.RawQuery != "" || upstream.Fragment != "" || upstream.User != nil {
		return errors.New("model upstream must be an https origin")
	}
	if len(placeholder) < 32 || strings.ContainsAny(placeholder, " \t\r\n") || recorder == nil {
		return errors.New("model proxy needs a long run placeholder and evidence recorder")
	}
	return nil
}

func (p *modelProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ev := Event{Method: auditMethod(r.Method), Path: auditPath(p.profile.routes, r.URL.Path), CredentialVia: credentialVia(r.Header), SessionID: safeSessionID(r.Header.Get(p.profile.sessionHeader))}
	if p.evidenceBroken.Load() {
		refuse(w, http.StatusServiceUnavailable, reasonEvidence)
		return
	}
	if reason := p.refusal(r); reason != "" {
		p.reject(w, ev, http.StatusForbidden, reason)
		return
	}
	ev.Generation = route{r.Method, r.URL.Path} == p.profile.generation
	credential, err := p.source.Resolve(r.Context())
	if err != nil || credential.secret == "" || strings.Contains(credential.secret, p.placeholder) {
		p.reject(w, ev, http.StatusServiceUnavailable, p.profile.loginHint)
		return
	}
	ev.Decision = Forwarded
	if ev.Generation && p.admission != nil {
		refusal, err := p.admission.Admit(func() error { return p.recorder.Record(ev) })
		switch {
		case err != nil:
			p.evidenceBroken.Store(true)
			refuse(w, http.StatusServiceUnavailable, reasonEvidence)
			return
		case refusal != "":
			p.reject(w, ev, http.StatusTooManyRequests, refusal)
			return
		}
	} else if !p.record(ev) {
		refuse(w, http.StatusServiceUnavailable, reasonEvidence)
		return
	}
	start := time.Now()
	out := &outcome{}
	meter := newUsageMeter(p.profile.usage, ev.Generation)
	forward := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     p.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.upstream)
			for _, name := range blockedCredentialHeaders {
				pr.Out.Header.Del(name)
			}
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Set("Accept-Encoding", "identity")
			pr.Out.Header.Set("Authorization", "Bearer "+credential.secret)
			if p.profile.prepare != nil {
				p.profile.prepare(pr.Out.Header, credential)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
				return errors.New("encoded model response cannot be inspected")
			}
			for name, values := range resp.Header {
				if strings.EqualFold(name, "Set-Cookie") || strings.EqualFold(name, "Trailer") {
					resp.Header.Del(name)
					continue
				}
				for i, value := range values {
					values[i] = strings.ReplaceAll(value, credential.secret, "[redacted]")
				}
			}
			resp.Trailer = nil
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1
			if resp.StatusCode == http.StatusUnauthorized {
				confirmed, err := confirmedAuthError(resp, p.profile.authErrors)
				if err != nil {
					return err
				}
				if confirmed {
					if !p.record(Event{Decision: Invalidated, Method: ev.Method, Path: ev.Path, SessionID: ev.SessionID, Status: resp.StatusCode}) {
						return errors.New(reasonEvidence)
					}
					p.source.Invalidate(credential.secret)
				}
			}
			meter.observe(resp)
			resp.Body = &trailerDropper{ReadCloser: &echoScanner{ReadCloser: resp.Body, needle: []byte(credential.secret), outcome: out}, response: resp}
			return nil
		},
	}
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	forward.ServeHTTP(sw, r)
	ev.Decision = Completed
	ev.Status = sw.status
	ev.DurationMS = time.Since(start).Milliseconds()
	ev.ResponseBytes = out.bytes
	ev.CredentialEchoed = out.echoed
	ev.Usage = meter.result()
	p.record(ev)
}

func confirmedAuthError(resp *http.Response, authErrors map[string]bool) (bool, error) {
	for _, value := range resp.Header.Values("Www-Authenticate") {
		if len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
			_, challenge, err := mime.ParseMediaType("application/x-auth; " + strings.ReplaceAll(value[7:], ",", ";"))
			if err == nil && challenge["error"] == "invalid_token" {
				return true, nil
			}
		}
	}
	const limit = 16 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return false, err
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(data), resp.Body), resp.Body}
	if len(data) > limit {
		return false, nil
	}
	var payload struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return false, nil
	}
	return authErrors[payload.Error.Type] || authErrors[payload.Error.Code], nil
}

type trailerDropper struct {
	io.ReadCloser
	response *http.Response
}

func (d *trailerDropper) Close() error {
	err := d.ReadCloser.Close()
	d.response.Trailer = nil
	return err
}

func (p *modelProxy) refusal(r *http.Request) string {
	if !p.profile.routes[route{r.Method, r.URL.Path}] || r.URL.RawPath != "" || r.URL.EscapedPath() != r.URL.Path || r.URL.Fragment != "" {
		return reasonRoute
	}
	for _, name := range blockedCredentialHeaders {
		if len(r.Header.Values(name)) != 0 {
			return reasonCredential
		}
	}
	authorizations := r.Header.Values("Authorization")
	apiKeys := r.Header.Values("X-Api-Key")
	if len(authorizations) > 1 || len(apiKeys) > 1 || len(authorizations)+len(apiKeys) == 0 || !p.profile.allowAPIKey && len(apiKeys) != 0 || !p.profile.allowDualAuth && len(authorizations)+len(apiKeys) != 1 {
		return reasonCredential
	}
	if len(authorizations) == 1 && authorizations[0] != "Bearer "+p.placeholder || len(apiKeys) == 1 && apiKeys[0] != p.placeholder {
		return reasonCredential
	}
	return ""
}

func (p *modelProxy) reject(w http.ResponseWriter, ev Event, status int, reason string) {
	ev.Decision, ev.Reason = Refused, reason
	if !p.record(ev) {
		refuse(w, http.StatusServiceUnavailable, reasonEvidence)
		return
	}
	refuse(w, status, reason)
}

func (p *modelProxy) record(ev Event) bool {
	if err := p.recorder.Record(ev); err != nil {
		p.evidenceBroken.Store(true)
		return false
	}
	return true
}

func credentialVia(h http.Header) []string {
	via := []string{}
	for _, name := range []string{"Authorization", "X-Api-Key", "X-OpenAI-API-Key", "ChatGPT-Account-ID", "Cookie"} {
		if len(h.Values(name)) > 0 {
			via = append(via, strings.ToLower(name))
		}
	}
	return via
}

func auditPath(routes map[route]bool, path string) string {
	if routes[route{http.MethodGet, path}] || routes[route{http.MethodPost, path}] {
		return path
	}
	return "other"
}

func auditMethod(method string) string {
	if method == http.MethodPost || method == http.MethodGet {
		return method
	}
	return "other"
}

func safeSessionID(value string) string {
	if len(value) > 128 || strings.IndexFunc(value, func(r rune) bool {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return false
		default:
			return true
		}
	}) >= 0 {
		return ""
	}
	return value
}

func refuse(w http.ResponseWriter, status int, reason string) {
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "permission_error", "message": "model proxy: " + reason},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(shouldRetryHeader, "false")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

type outcome struct {
	bytes  int64
	echoed bool
}

type echoScanner struct {
	io.ReadCloser
	needle  []byte
	pending []byte
	ready   []byte
	eof     bool
	readErr error
	outcome *outcome
}

func (s *echoScanner) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(s.ready) == 0 {
		if s.readErr != nil {
			return 0, s.readErr
		}
		if s.eof {
			if len(s.pending) == 0 {
				return 0, io.EOF
			}
			s.ready = append(s.ready, s.pending...)
			s.pending = nil
			break
		}
		var chunk [4096]byte
		n, err := s.ReadCloser.Read(chunk[:])
		for _, b := range chunk[:n] {
			s.pending = append(s.pending, b)
			for len(s.pending) > 0 && !bytes.HasPrefix(s.needle, s.pending) {
				s.ready = append(s.ready, s.pending[0])
				s.pending = s.pending[1:]
			}
			if bytes.Equal(s.pending, s.needle) {
				s.ready = append(s.ready, "[redacted]"...)
				s.pending = nil
				s.outcome.echoed = true
			}
		}
		s.outcome.bytes += int64(n)
		if err == io.EOF {
			s.eof = true
		} else if err != nil {
			s.readErr = err
			s.pending = nil
			if len(s.ready) == 0 {
				return 0, err
			}
		} else if n == 0 {
			return 0, nil
		}
	}
	n := copy(p, s.ready)
	s.ready = s.ready[n:]
	return n, nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
