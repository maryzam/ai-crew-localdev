package cli

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
	"github.com/spf13/cobra"
)

func newCheckCommand(out io.Writer) *cobra.Command {
	var base string
	command := &cobra.Command{Use: "check", Short: "Run owner-approved checks of pushed commits and read their results"}
	command.PersistentFlags().StringVar(&base, "base", "", "full SHA of an ancestor of the head that the check compares against")
	inTask := func(action, use, short string, args cobra.PositionalArgs, file bool) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: args, RunE: func(command *cobra.Command, args []string) error {
			name, rest, path := args[0], args[1:], ""
			if file {
				path, rest = rest[0], rest[1:]
			}
			head := ""
			if len(rest) > 0 {
				head = rest[0]
			}
			return shim.Default().Check(command.Context(), action, name, path, head, base)
		}}
	}
	rerun := &cobra.Command{
		Use:   "rerun <name> <head>",
		Short: "On the host, set aside a stored check result so the next request runs the check again",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			checkout, err := project.Load(".")
			if err != nil {
				return err
			}
			definition, approved := checkout.Profile.Checks[args[0]]
			if !approved {
				return fmt.Errorf("check %s is not approved for this checkout", args[0])
			}
			head, err := commit(command.Context(), args[1])
			resolvedBase := ""
			if err == nil && base != "" {
				resolvedBase, err = commit(command.Context(), base)
			}
			var client *broker.Client
			if err == nil {
				client, err = broker.Dial()
			}
			if err == nil {
				err = client.Ensure(command.Context())
			}
			var moved string
			if err == nil {
				moved, err = client.RerunCheck(command.Context(), broker.CheckRerun{Repository: checkout.Profile.Repository, Check: args[0], Definition: definition, Head: head, Base: resolvedBase})
			}
			if err == nil {
				_, err = fmt.Fprintf(out, "the stored result moved to %s; the next request runs check %s again\n", moved, args[0])
			}
			return err
		},
	}
	command.AddCommand(
		inTask("run", "run <name> [head]", "In a task container, request a check of a pushed commit (default HEAD)", cobra.RangeArgs(1, 2), false),
		inTask("status", "status <name> [head]", "In a task container, read a check's state without starting it", cobra.RangeArgs(1, 2), false),
		inTask("excerpt", "excerpt <name> <log|output> [head]", "In a task container, read the tail of a finished check's log or a named output", cobra.RangeArgs(2, 3), true),
		rerun)
	return command
}

func commit(ctx context.Context, revision string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--end-of-options", revision+"^{commit}").Output()
	if err != nil {
		return "", fmt.Errorf("%s is not a commit in this checkout", revision)
	}
	return strings.TrimSpace(string(out)), nil
}
