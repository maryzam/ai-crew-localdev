package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

var userShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

func ValidateUser(user string) error {
	if !userShape.MatchString(user) {
		return errors.New("GitHub user must be a GitHub account login")
	}
	return nil
}

func (a *API) UserToken(ctx context.Context, repository, user string) (Token, error) {
	if err := errors.Join(ValidateRepository(repository), ValidateUser(user)); err != nil {
		return Token{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	command := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
	command.Dir = "/"
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_DEBUG", "GH_HOST":
		default:
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GH_PROMPT_DISABLED=1")
	output, err := command.Output()
	value := strings.TrimSpace(string(output))
	if err != nil || value == "" || strings.ContainsAny(value, " \r\n\t") {
		return Token{}, fmt.Errorf("sign in to host gh as %s on github.com", user)
	}
	var identity struct {
		Login string `json:"login"`
	}
	if err := a.send(ctx, value, http.MethodGet, "/user", nil, http.StatusOK, &identity); err != nil || !strings.EqualFold(identity.Login, user) {
		return Token{}, fmt.Errorf("could not verify host gh account %s on github.com", user)
	}
	return Token{Value: value, User: identity.Login, Repository: repository}, nil
}
