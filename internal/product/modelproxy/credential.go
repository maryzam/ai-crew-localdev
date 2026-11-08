package modelproxy

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	setupTokenPrefix = "sk-ant-oat01-"
	setupTokenLimit  = 4 << 10
)

var setupTokenShape = regexp.MustCompile("^" + setupTokenPrefix + "[A-Za-z0-9_-]+$")

type Credential struct {
	secret string
}

func (Credential) String() string   { return "[redacted]" }
func (Credential) GoString() string { return "modelproxy.Credential{[redacted]}" }

func (c Credential) Len() int { return len(c.secret) }

func LoadClaudeSetupToken(path string) (Credential, error) {
	raw, err := securefile.ReadOwnerOnly(path, setupTokenLimit)
	if err != nil {
		return Credential{}, err
	}
	token := strings.Join(strings.Fields(string(raw)), "")
	if !setupTokenShape.MatchString(token) || strings.Count(token, setupTokenPrefix) != 1 {
		return Credential{}, errors.New("credential file does not hold exactly one Claude setup-token")
	}
	return Credential{secret: token}, nil
}

type CodexCredential struct {
	accessToken string
	accountID   string
}

func (CodexCredential) String() string   { return "[redacted]" }
func (CodexCredential) GoString() string { return "modelproxy.CodexCredential{[redacted]}" }

type CodexCredentialSource interface {
	Resolve(context.Context) (CodexCredential, error)
	Invalidate(string)
}
