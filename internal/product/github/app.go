package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	ConfigFile    = "github-app.json"
	DefaultAPI    = "https://api.github.com"
	configLimit   = 16 << 10
	keyLimit      = 64 << 10
	responseLimit = 1 << 20
	requestBudget = 30 * time.Second
	jwtBackdate   = time.Minute
	jwtLifetime   = 9 * time.Minute
)

var (
	ErrNotConfigured = errors.New("GitHub access is not configured on this host")
	repositoryShape  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	readPermissions  = []string{"metadata", "contents", "pull_requests", "issues", "actions", "checks", "statuses"}
)

type App struct {
	id  string
	key *rsa.PrivateKey
	*API
}

type API struct {
	api  *url.URL
	http *http.Client
}

func NewAPI(api *url.URL) *API {
	return &API{api: api, http: &http.Client{Timeout: requestBudget, CheckRedirect: refuseRedirect}}
}

type Token struct {
	Value       string            `json:"-"`
	User        string            `json:"user,omitempty"`
	Repository  string            `json:"repository"`
	Permissions map[string]string `json:"permissions"`
	ExpiresAt   time.Time         `json:"expires_at"`
}

type installation struct {
	ID          int64             `json:"id"`
	Permissions map[string]string `json:"permissions"`
}

func ValidateRepository(repository string) error {
	if !repositoryShape.MatchString(repository) || strings.HasSuffix(repository, ".git") || strings.Contains(repository, "..") {
		return fmt.Errorf("repository %q must be written as owner/name", repository)
	}
	return nil
}

func Load(configDir string, api *url.URL) (*App, error) {
	data, err := securefile.ReadOwnerOnly(filepath.Join(configDir, ConfigFile), configLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s is missing", ErrNotConfigured, filepath.Join(configDir, ConfigFile))
	}
	if err != nil {
		return nil, fmt.Errorf("GitHub App configuration: %w", err)
	}
	var config struct {
		AppID      string `json:"app_id"`
		PrivateKey string `json:"private_key"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("GitHub App configuration: %w", err)
	}
	if config.AppID == "" || !filepath.IsAbs(config.PrivateKey) {
		return nil, errors.New("GitHub App configuration needs app_id and an absolute private_key path")
	}
	encoded, err := securefile.ReadOwnerOnly(config.PrivateKey, keyLimit)
	if err != nil {
		return nil, fmt.Errorf("GitHub App private key: %w", err)
	}
	key, err := parseKey(encoded)
	if err != nil {
		return nil, fmt.Errorf("GitHub App private key %s: %w", config.PrivateKey, err)
	}
	return &App{id: config.AppID, key: key, API: NewAPI(api)}, nil
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func parseKey(encoded []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(encoded)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("not a PKCS1 or PKCS8 RSA private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("PKCS8 key is not RSA")
	}
	return key, nil
}

func (a *App) ReadToken(ctx context.Context, repository string) (Token, error) {
	found, err := a.installation(ctx, repository)
	if err != nil {
		return Token{}, err
	}
	permissions := map[string]string{}
	for _, name := range readPermissions {
		if found.Permissions[name] != "" {
			permissions[name] = "read"
		}
	}
	if permissions["contents"] == "" {
		return Token{}, fmt.Errorf("the GitHub App installation on %s does not grant contents access", repository)
	}
	return a.token(ctx, found.ID, repository, permissions)
}

func (a *App) PushToken(ctx context.Context, repository string) (Token, error) {
	found, err := a.installation(ctx, repository)
	if err != nil {
		return Token{}, err
	}
	if found.Permissions["contents"] != "write" {
		return Token{}, fmt.Errorf("the GitHub App installation on %s does not grant contents write access", repository)
	}
	return a.token(ctx, found.ID, repository, map[string]string{"metadata": "read", "contents": "write"})
}

func (a *App) Revoke(ctx context.Context, token Token) error {
	if err := a.send(ctx, token.Value, http.MethodDelete, "/installation/token", nil, http.StatusNoContent, nil); err != nil {
		return fmt.Errorf("revoke the GitHub token for %s: %w", token.Repository, err)
	}
	return nil
}

func (a *App) installation(ctx context.Context, repository string) (installation, error) {
	var found installation
	if err := ValidateRepository(repository); err != nil {
		return found, err
	}
	if err := a.call(ctx, http.MethodGet, "/repos/"+repository+"/installation", nil, http.StatusOK, &found); err != nil {
		return found, fmt.Errorf("find the GitHub App installation on %s: %w", repository, err)
	}
	if found.ID <= 0 {
		return found, fmt.Errorf("GitHub returned no installation for %s", repository)
	}
	return found, nil
}

func (a *App) token(ctx context.Context, installationID int64, repository string, permissions map[string]string) (Token, error) {
	_, name, _ := strings.Cut(repository, "/")
	request := map[string]any{"repositories": []string{name}, "permissions": permissions}
	var issued struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := a.call(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", installationID), request, http.StatusCreated, &issued); err != nil {
		return Token{}, fmt.Errorf("issue a GitHub token for %s: %w", repository, err)
	}
	if issued.Token == "" || issued.ExpiresAt.IsZero() {
		return Token{}, errors.New("GitHub returned an incomplete token")
	}
	token := Token{Value: issued.Token, Repository: repository, Permissions: issued.Permissions, ExpiresAt: issued.ExpiresAt}
	if len(issued.Repositories) != 1 || !strings.EqualFold(issued.Repositories[0].FullName, repository) {
		return Token{}, errors.Join(fmt.Errorf("GitHub issued a token that is not limited to %s", repository), a.Revoke(ctx, token))
	}
	for name, level := range issued.Permissions {
		if permissions[name] == "" || (level != permissions[name] && level != "read") {
			return Token{}, errors.Join(fmt.Errorf("GitHub issued a token with %s:%s, which was not requested", name, level), a.Revoke(ctx, token))
		}
	}
	return token, nil
}

func (a *App) call(ctx context.Context, method, path string, body any, want int, out any) error {
	assertion, err := a.jwt(time.Now())
	if err != nil {
		return err
	}
	return a.send(ctx, assertion, method, path, body, want, out)
}

func (a *API) send(ctx context.Context, bearer, method, path string, body any, want int, out any) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}
	path, query, _ := strings.Cut(path, "?")
	target := a.api.JoinPath(path)
	target.RawQuery = query
	request, err := http.NewRequestWithContext(ctx, method, target.String(), payload)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := a.http.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, responseLimit))
	if err != nil {
		return err
	}
	if response.StatusCode != want {
		var refusal struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &refusal)
		return fmt.Errorf("GitHub answered %d %s", response.StatusCode, refusal.Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (a *App) jwt(now time.Time) (string, error) {
	segment := func(value any) string {
		encoded, _ := json.Marshal(value)
		return base64.RawURLEncoding.EncodeToString(encoded)
	}
	signed := segment(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." +
		segment(map[string]any{"iss": a.id, "iat": now.Add(-jwtBackdate).Unix(), "exp": now.Add(jwtLifetime).Unix()})
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign the GitHub App assertion: %w", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}
