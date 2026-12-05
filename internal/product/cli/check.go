package cli

import (
	"fmt"
	"io"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
	"github.com/maryzam/ai-crew-localdev/internal/product/up"
	"github.com/spf13/cobra"
)

func newCheckCommand(out io.Writer) *cobra.Command {
	command := &cobra.Command{Use: "check", Short: "Run owner-approved checks of commits pushed through the host"}
	run := &cobra.Command{
		Use:   "run <name> [head]",
		Short: "In a task container, start a check of a pushed commit (default HEAD) or read its result; run it again to poll",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(command *cobra.Command, args []string) error {
			head := "HEAD"
			if len(args) == 2 {
				head = args[1]
			}
			if code := shim.Default().Check(command.Context(), args[0], head); code != 0 {
				return up.ExitError{Code: code}
			}
			return nil
		},
	}
	rerun := &cobra.Command{
		Use:   "rerun <execution>",
		Short: "On the host, set aside a check's stored result so the next request runs it again",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			client, err := broker.Dial()
			if err == nil {
				err = client.Ensure(command.Context())
			}
			var rerun broker.CheckReply
			if err == nil {
				rerun, err = client.RerunCheck(command.Context(), args[0])
			}
			if err == nil {
				_, err = fmt.Fprintf(out, "set aside execution %s: check %s of %s, which ended %s; the next request runs it again\n", rerun.Execution, rerun.Check, rerun.Head, rerun.State)
			}
			return err
		},
	}
	command.AddCommand(run, rerun)
	return command
}
