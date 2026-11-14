package shim

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

const (
	RemoteScheme = "aicrew"
	pushBudget   = 10 * time.Minute
	pushRefs     = "refs/ai-crew/push-"
	headsPrefix  = "refs/heads/"
)

type published struct {
	Repository string            `json:"repository"`
	Prefix     string            `json:"prefix"`
	Heads      map[string]string `json:"heads"`
}

func (s Shim) gitRemote(ctx context.Context, args []string) int {
	if len(args) != 2 {
		return s.fail(errors.New("the push helper is started by git as: git-remote-" + RemoteScheme + " <remote> <url>"))
	}
	var remote published
	var pushes []string
	dryRun := false
	lines := bufio.NewScanner(s.In)
	for lines.Scan() {
		command, argument, _ := strings.Cut(lines.Text(), " ")
		switch {
		case command == "capabilities":
			_, _ = io.WriteString(s.Out, "push\noption\n\n")
		case command == "option":
			dryRun = dryRun || argument == "dry-run true"
			if strings.HasPrefix(argument, "dry-run ") {
				_, _ = io.WriteString(s.Out, "ok\n")
			} else {
				_, _ = io.WriteString(s.Out, "unsupported\n")
			}
		case command == "list":
			if err := s.publishedHeads(ctx, args[1], &remote); err != nil {
				return s.fail(err)
			}
			_, _ = io.WriteString(s.Out, remote.listing())
		case command == "push":
			pushes = append(pushes, argument)
		case command == "" && len(pushes) > 0:
			for _, refspec := range pushes {
				_, _ = io.WriteString(s.Out, s.publish(ctx, remote, refspec, dryRun)+"\n")
			}
			_, _ = io.WriteString(s.Out, "\n")
			pushes = nil
		case command == "":
			return 0
		default:
			return s.fail(fmt.Errorf("the push helper only publishes branches; git asked it to %q", command))
		}
	}
	return 0
}

func (s Shim) publishedHeads(ctx context.Context, address string, remote *published) error {
	if err := s.call(ctx, http.MethodGet, "/github/heads", nil, pushBudget, remote); err != nil {
		return err
	}
	target, err := url.Parse(address)
	if err != nil {
		return err
	}
	if asked := strings.TrimSuffix(strings.Trim(target.Path, "/"), ".git"); !strings.EqualFold(asked, remote.Repository) {
		return fmt.Errorf("this run publishes only to %s, not %s", remote.Repository, asked)
	}
	return nil
}

func (p published) listing() string {
	var names []string
	for name := range p.Heads {
		if strings.HasPrefix(name, headsPrefix+p.Prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var listing strings.Builder
	for _, name := range names {
		listing.WriteString(p.Heads[name] + " " + name + "\n")
	}
	listing.WriteString("\n")
	return listing.String()
}

func (s Shim) publish(ctx context.Context, remote published, refspec string, dryRun bool) string {
	source, destination, _ := strings.Cut(strings.TrimPrefix(refspec, "+"), ":")
	refuse := func(reason string) string {
		return "error " + destination + " " + strings.Join(strings.Fields(reason), " ")
	}
	switch {
	case source == "":
		return refuse("deleting a published branch is not supported")
	case !strings.HasPrefix(destination, headsPrefix+remote.Prefix):
		return refuse("the host publishes only normal pushes to " + headsPrefix + remote.Prefix + "<name>; try: git push origin HEAD:" + remote.Prefix + "<name>")
	case dryRun:
		return "ok " + destination
	}
	intended, err := s.git(ctx, nil, "rev-parse", "--verify", source+"^{commit}")
	switch {
	case err != nil:
		return refuse(err.Error())
	case remote.Heads[destination] == intended:
		return "ok " + destination
	}
	published, err := s.send(ctx, remote, intended, strings.TrimPrefix(destination, headsPrefix))
	switch {
	case err != nil:
		return refuse(err.Error())
	case published != intended:
		return refuse("the host published " + published + " instead of " + intended + "; fetch and check the branch")
	}
	return "ok " + destination
}

func (s Shim) send(ctx context.Context, remote published, intended, branch string) (string, error) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	ref := pushRefs + hex.EncodeToString(suffix)
	if _, err := s.git(ctx, nil, "update-ref", ref, intended); err != nil {
		return "", err
	}
	defer func() { _, _ = s.git(context.WithoutCancel(ctx), nil, "update-ref", "-d", ref) }()
	selection, err := s.unpublished(ctx, ref, remote.Heads)
	if err != nil {
		return "", err
	}
	count, err := s.git(ctx, strings.NewReader(selection), "rev-list", "--count", "--stdin")
	if err != nil {
		return "", err
	}
	if count == "0" {
		return "", errors.New("GitHub already has that commit on another branch, and the host publishes only new commits; commit first")
	}
	reader, writer := io.Pipe()
	create := s.gitCommand(ctx, "bundle", "create", "--quiet", "-", "--stdin")
	create.Stdin, create.Stdout, create.Stderr = strings.NewReader(selection), writer, s.Err
	if err := create.Start(); err != nil {
		return "", err
	}
	bundled := make(chan error, 1)
	go func() {
		err := create.Wait()
		_ = writer.CloseWithError(err)
		bundled <- err
	}()
	var decision struct {
		New string `json:"new"`
	}
	sent := s.call(ctx, http.MethodPost, "/github/push?branch="+url.QueryEscape(branch), reader, pushBudget, &decision)
	_ = reader.Close()
	if err := <-bundled; err != nil && sent == nil {
		return "", fmt.Errorf("git could not bundle %s: %w", branch, err)
	}
	return decision.New, sent
}

func (s Shim) unpublished(ctx context.Context, ref string, heads map[string]string) (string, error) {
	var asked strings.Builder
	for _, sha := range heads {
		asked.WriteString(sha + "^{commit}\n")
	}
	checked, err := s.git(ctx, strings.NewReader(asked.String()), "cat-file", "--batch-check")
	if err != nil {
		return "", err
	}
	var selection strings.Builder
	selection.WriteString(ref + "\n")
	excluded := map[string]bool{}
	for _, line := range strings.Split(checked, "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == "commit" && !excluded[fields[0]] {
			excluded[fields[0]] = true
			selection.WriteString("^" + fields[0] + "\n")
		}
	}
	return selection.String(), nil
}

func (s Shim) gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", args...)
	if s.GitDir != "" {
		command.Env = append(os.Environ(), "GIT_DIR="+s.GitDir)
	}
	return command
}

func (s Shim) git(ctx context.Context, input io.Reader, args ...string) (string, error) {
	command := s.gitCommand(ctx, args...)
	var complaint strings.Builder
	command.Stdin, command.Stderr = input, &complaint
	out, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(complaint.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
