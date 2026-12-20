package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
)

func (s Shim) ghRead(ctx context.Context, args []string) int {
	var filter string
	if len(args) > 0 && args[0] == "api" {
		if len(args) >= 3 && slices.Equal(args[:3], []string{"api", "--hostname", "github.com"}) {
			args = slices.Delete(slices.Clone(args), 1, 3)
		}
		if !slices.Equal(args, []string{"api", "user"}) && !slices.Equal(args, []string{"api", "user", "--jq", ".login"}) {
			return s.fail(errors.New("host GitHub login supports only github.com's gh api user with optional --jq .login"))
		}
	} else {
		if i := slices.Index(args, "--jq"); i >= 0 && i+1 < len(args) {
			filter = args[i+1]
			args = slices.Delete(slices.Clone(args), i, i+2)
		}
	}
	if len(args) >= 2 && args[0] == "pr" && slices.Contains([]string{"view", "diff", "checks"}, args[1]) &&
		(len(args) == 2 || len(args[2]) > 0 && args[2][0] == '-') {
		branch, err := s.git(ctx, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return s.fail(err)
		}
		args = slices.Insert(slices.Clone(args), 2, branch)
	}
	payload, _ := json.Marshal(args)
	var result struct {
		Output string `json:"output"`
		Code   int    `json:"code"`
	}
	if err := s.call(ctx, http.MethodPost, "/github/read", bytes.NewReader(payload), requestBudget, &result); err != nil {
		return s.fail(err)
	}
	if filter == "" || result.Output == "" {
		_, _ = io.WriteString(s.Out, result.Output)
	} else {
		command := exec.CommandContext(ctx, "/usr/bin/jq", "-r", "--", filter)
		command.Stdin, command.Stdout, command.Stderr = bytes.NewBufferString(result.Output), s.Out, s.Err
		if err := command.Run(); err != nil {
			return s.fail(err)
		}
	}
	if result.Code != 0 {
		_, _ = fmt.Fprintf(s.Err, "host gh read exited with status %d\n", result.Code)
	}
	return result.Code
}
