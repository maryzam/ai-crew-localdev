package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

const checkRequestBudget = 20 * time.Minute

func (s Shim) Check(ctx context.Context, action, name, file, head, base string) error {
	if head == "" {
		out, err := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD^{commit}").Output()
		if err != nil {
			return errors.New("name the commit to check: this directory has no git HEAD")
		}
		head = strings.TrimSpace(string(out))
	}
	query := url.Values{"head": {head}}
	if base != "" {
		query.Set("base", base)
	}
	method, path, budget := http.MethodGet, "/checks/"+url.PathEscape(name), requestBudget
	switch action {
	case "run":
		method, budget = http.MethodPost, checkRequestBudget
	case "excerpt":
		path += "/excerpt"
		query.Set("file", file)
	}
	var reply json.RawMessage
	if err := s.call(ctx, method, path+"?"+query.Encode(), nil, budget, &reply); err != nil {
		return err
	}
	_, err := fmt.Fprintln(s.Out, string(reply))
	return err
}
