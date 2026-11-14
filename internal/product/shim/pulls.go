package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

const (
	bodyLimit  = 64 << 10
	fillFlag   = "fill"
	ignoreFlag = "draft"
)

var pullFlags = map[string]map[string]string{
	"create": {
		"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file",
		"--base": "base", "-B": "base", "--head": "head", "-H": "head", "--draft": ignoreFlag, "-d": ignoreFlag, "--fill": fillFlag, "-f": fillFlag,
	},
	"edit":    {"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file", "--base": "base", "-B": "base"},
	"comment": {"--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file"},
}

var pullRoutes = map[string]string{"create": "/github/pulls", "edit": "/github/pulls/edit", "comment": "/github/pulls/comment"}

type pullAsk struct {
	Number int     `json:"number,omitempty"`
	Head   string  `json:"head,omitempty"`
	Base   *string `json:"base,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
}

func hostPullAction(args []string) (string, bool) {
	if len(args) < 2 || args[0] != "pr" {
		return "", false
	}
	action := args[1]
	if action == "new" {
		action = "create"
	}
	_, known := pullFlags[action]
	return action, known
}

func (s Shim) hostPull(ctx context.Context, action string, args []string) int {
	ask, err := s.pullAsk(ctx, action, args)
	if err == nil {
		var done struct {
			Outcome string `json:"outcome"`
			Number  int    `json:"number"`
			URL     string `json:"url"`
		}
		encoded, _ := json.Marshal(ask)
		if err = s.call(ctx, http.MethodPost, pullRoutes[action], bytes.NewReader(encoded), requestBudget, &done); err == nil {
			_, _ = fmt.Fprintln(s.Out, done.URL)
			_, _ = fmt.Fprintf(s.Err, "ai: the host %s pull request #%d\n", done.Outcome, done.Number)
			return 0
		}
	}
	_, _ = fmt.Fprintf(s.Err, "ai: gh pr %s did not happen: %v\n", action, err)
	return 1
}

func (s Shim) pullAsk(ctx context.Context, action string, args []string) (pullAsk, error) {
	var ask pullAsk
	given, target, err := parsePullFlags(action, args)
	if err != nil {
		return ask, err
	}
	if file, ok := given["body-file"]; ok {
		if given["body"], err = s.readBody(file); err != nil {
			return ask, err
		}
	}
	optional := func(name string) *string {
		if value, ok := given[name]; ok {
			return &value
		}
		return nil
	}
	ask.Title, ask.Body, ask.Base = optional("title"), optional("body"), optional("base")
	number, err := strconv.Atoi(target[strings.LastIndex(target, "/")+1:])
	switch {
	case action == "create" && target != "":
		return ask, errors.New("gh pr create takes no positional argument here")
	case target != "" && err == nil && (number > 0) && (strings.Contains(target, "/pull/") || !strings.Contains(target, "/")):
		ask.Number = number
	case target != "":
		ask.Head = target
	case given["head"] != "":
		ask.Head = given["head"]
	default:
		if ask.Head, err = s.git(ctx, nil, "branch", "--show-current"); err != nil || ask.Head == "" {
			return ask, errors.New("name the branch with --head; no branch is checked out")
		}
	}
	if _, fill := given[fillFlag]; fill && action == "create" {
		for field, format := range map[**string]string{&ask.Title: "%s", &ask.Body: "%b"} {
			if *field == nil {
				text, err := s.git(ctx, nil, "log", "-1", "--format="+format, ask.Head)
				if err != nil {
					return ask, err
				}
				*field = &text
			}
		}
	}
	return ask, nil
}

func parsePullFlags(action string, args []string) (map[string]string, string, error) {
	known := pullFlags[action]
	given := map[string]string{}
	target := ""
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if !strings.HasPrefix(argument, "-") {
			if target != "" {
				return nil, "", fmt.Errorf("unexpected argument %q", argument)
			}
			target = argument
			continue
		}
		flag, value, inline := strings.Cut(argument, "=")
		field, ok := known[flag]
		switch {
		case !ok:
			return nil, "", fmt.Errorf("%s is not supported here; the host handles only %s", flag, strings.Join(supportedFlags(known), " "))
		case field == fillFlag || field == ignoreFlag:
			given[field] = ""
		case inline:
			given[field] = value
		case index+1 < len(args):
			index++
			given[field] = args[index]
		default:
			return nil, "", fmt.Errorf("%s needs a value", flag)
		}
	}
	return given, target, nil
}

func supportedFlags(known map[string]string) []string {
	var long []string
	for flag := range known {
		if strings.HasPrefix(flag, "--") {
			long = append(long, flag)
		}
	}
	sort.Strings(long)
	return long
}

func (s Shim) readBody(file string) (string, error) {
	source := s.In
	if file != "-" {
		opened, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer func() { _ = opened.Close() }()
		source = opened
	}
	text, err := io.ReadAll(io.LimitReader(source, bodyLimit+1))
	if err == nil && len(text) > bodyLimit {
		err = fmt.Errorf("the body is larger than %d KiB", bodyLimit>>10)
	}
	return string(text), err
}
