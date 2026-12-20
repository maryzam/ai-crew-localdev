package github

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
)

type ReadResult struct {
	Output string `json:"output"`
	Code   int    `json:"code"`
}

var (
	readValue   = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.,/-]{0,255}$`)
	readID      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./-]{0,255}$`)
	ErrReadArgs = errors.New("host GitHub login supports scoped gh pr view, list, diff, checks, gh run view, list, gh repo view and gh api user")
)

func ValidateRead(args []string) error {
	if slices.Equal(args, []string{"api", "user"}) || slices.Equal(args, []string{"api", "user", "--jq", ".login"}) {
		return nil
	}
	if len(args) < 2 || len(args) > 14 {
		return ErrReadArgs
	}
	operation := args[0] + " " + args[1]
	switch operation {
	case "pr view", "pr diff", "pr checks", "run view":
		if len(args) < 3 || !readID.MatchString(args[2]) {
			return ErrReadArgs
		}
		if operation == "run view" {
			if n, err := strconv.Atoi(args[2]); err != nil || n <= 0 {
				return ErrReadArgs
			}
		}
		args = args[3:]
	case "pr list", "run list", "repo view":
		args = args[2:]
	default:
		return ErrReadArgs
	}
	for len(args) > 0 {
		flag := args[0]
		args = args[1:]
		switch flag {
		case "--name-only", "--patch":
			if operation != "pr diff" {
				return ErrReadArgs
			}
			continue
		case "--json", "--branch", "--commit", "--state", "--limit":
		default:
			return ErrReadArgs
		}
		if len(args) == 0 || !readValue.MatchString(args[0]) {
			return ErrReadArgs
		}
		if flag == "--limit" {
			if n, err := strconv.Atoi(args[0]); err != nil || n < 1 || n > 100 {
				return ErrReadArgs
			}
		}
		args = args[1:]
	}
	return nil
}

func ReadWithCLI(ctx context.Context, config string, token Token, args []string) (ReadResult, error) {
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	command := exec.CommandContext(ctx, "gh", scopedReadArgs(args, token.Repository)...)
	command.Dir = "/"
	command.Env = []string{"PATH=/usr/bin:/bin", "GH_TOKEN=" + token.Value, "GH_CONFIG_DIR=" + config,
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1"}
	reader, err := command.StdoutPipe()
	if err != nil {
		return ReadResult{}, err
	}
	if err := command.Start(); err != nil {
		return ReadResult{}, err
	}
	const limit = 1 << 20
	output, readErr := io.ReadAll(io.LimitReader(reader, limit+1))
	_ = reader.Close()
	err = command.Wait()
	if readErr != nil || len(output) > limit || ctx.Err() != nil {
		return ReadResult{}, errors.New("host gh read exceeded its execution budget")
	}
	if bytes.Contains(output, []byte(token.Value)) {
		return ReadResult{}, errors.New("host gh returned credential material")
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return ReadResult{}, err
		}
		return ReadResult{Output: string(output), Code: exit.ExitCode()}, nil
	}
	return ReadResult{Output: string(output)}, nil
}

func scopedReadArgs(args []string, repository string) []string {
	repository = "github.com/" + repository
	if args[0] == "repo" {
		return slices.Insert(slices.Clone(args), 2, repository)
	}
	return append(slices.Clone(args), "--repo", repository)
}
