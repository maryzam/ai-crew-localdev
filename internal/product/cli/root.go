package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/runevidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
	"github.com/maryzam/ai-crew-localdev/internal/product/up"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

var Version = "dev"

type loginService interface {
	Login(context.Context, string) (login.Credential, error)
}

type upService interface {
	Up(context.Context, up.Options) error
}

func NewRoot(registry agents.Registry, service loginService, tasks upService, evidence evidenceService, out, errOut io.Writer) *cobra.Command {
	root := &cobra.Command{Use: "ai", Short: "Run native coding agents in a governed Podman environment", Version: Version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(out)
	root.SetErr(errOut)
	root.AddCommand(newInitCommand(out), newUpCommand(tasks), newLoginCommand(registry, service, out), newLogsCommand(evidence, out), newCaptureCommand(evidence, out), newBrokerCommand(registry), newShimCommand())
	return root
}

func newLoginCommand(registry agents.Registry, service loginService, out io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:       "login <claude|codex>",
		Short:     "Create a broker-only native subscription login",
		Args:      cobra.ExactArgs(1),
		ValidArgs: registry.Names(),
		RunE: func(command *cobra.Command, args []string) error {
			credential, err := service.Login(command.Context(), args[0])
			if credential.Generation != "" {
				if _, printErr := fmt.Fprintf(out, "%s login published for the broker as generation %s\n", credential.Agent, credential.Generation); printErr != nil && err == nil {
					err = printErr
				}
			}
			if err == nil && credential.RefreshBinary != "" {
				_, err = fmt.Fprintf(out, "%s refresh binary pinned at %s with SHA-256 %s\n", credential.Agent, credential.RefreshBinary, credential.RefreshBinarySHA256)
			}
			return err
		},
	}
}

func newInitCommand(out io.Writer) *cobra.Command {
	var options project.InitOptions
	var githubUser string
	command := &cobra.Command{
		Use:   "init",
		Short: "Create or update the AI Crew profile for this checkout",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if command.Flags().Changed("github-user") {
				options.GitHubUser = &githubUser
			}
			checkout, err := project.Init(".", options)
			if err == nil {
				_, err = fmt.Fprintf(out, "project %s profile saved for %s\n", checkout.Profile.Project, checkout.Root)
			}
			if err == nil && options.ApproveContainerfile {
				_, err = fmt.Fprintf(out, "approved .ai-crew/Containerfile with SHA-256 %s\n", checkout.Profile.ContainerfileSHA256)
			}
			if err == nil && options.ApproveChecks {
				err = printChecks(out, checkout.Profile)
			}
			if err == nil && checkout.Profile.GitHubUser != "" {
				_, err = fmt.Fprintf(out, "broker uses host GitHub account %s for %s\n", checkout.Profile.GitHubUser, checkout.Profile.Repository)
			} else if err == nil && checkout.Profile.Repository != "" {
				_, err = fmt.Fprintf(out, "task containers get read-only GitHub access to %s\n", checkout.Profile.Repository)
			}
			if err == nil && len(checkout.Profile.Caches) > 0 {
				_, err = fmt.Fprintf(out, "task containers keep %s across container replacement\n", strings.Join(checkout.Profile.Caches, ", "))
			}
			if err == nil && checkout.Profile.AWSRole != "" {
				_, err = fmt.Fprintf(out, "task containers get short read-only AWS sessions for %s\n", checkout.Profile.AWSRole)
			}
			return err
		},
	}
	command.Flags().BoolVar(&options.ApproveContainerfile, "containerfile", false, "create or approve .ai-crew/Containerfile, layered on the task image")
	command.Flags().BoolVar(&options.ApproveChecks, "checks", false, "approve .ai-crew/checks.json, pinning each check image to its local image ID")
	command.Flags().StringVar(&options.Repository, "repository", "", "GitHub repository as owner/name that task containers may read")
	command.Flags().StringVar(&githubUser, "github-user", "", "use this saved host gh login through the broker; pass an empty value to use the GitHub App")
	command.Flags().StringVar(&options.AWSRole, "aws-role", "", "IAM role ARN that task containers may use through short read-only sessions")
	command.Flags().StringVar(&options.AWSProfile, "aws-profile", "", "host AWS CLI profile the broker uses to assume the role")
	command.Flags().StringVar(&options.AWSRegion, "aws-region", "", "AWS region set in task containers")
	command.Flags().StringArrayVar(&options.Caches, "cache", nil, "container path kept across container replacement, such as a dependency cache; repeat for more, replacing the earlier list")
	return command
}

func printChecks(out io.Writer, profile project.Profile) error {
	if len(profile.Checks) == 0 {
		_, err := fmt.Fprintln(out, "no checks approved")
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(profile.Checks)) {
		if _, err := fmt.Fprintf(out, "approved check %s with image %s\n", name, profile.Checks[name].Image); err != nil {
			return err
		}
	}
	return nil
}

func newShimCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "shim",
		Short:              "Serve a wrapped tool inside a task container",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(command *cobra.Command, args []string) error {
			if code := shim.Default().Run(command.Context(), args); code != 0 {
				return up.ExitError{Code: code}
			}
			return nil
		},
	}
}

func newUpCommand(tasks upService) *cobra.Command {
	var task string
	command := &cobra.Command{
		Use:   "up [--task <label>] [-- <command>...]",
		Short: "Start or attach to this checkout's task container",
		RunE: func(command *cobra.Command, args []string) error {
			return tasks.Up(command.Context(), up.Options{Dir: ".", Task: task, Command: args})
		},
	}
	command.Flags().StringVar(&task, "task", "main", "task label that links this run's evidence")
	return command
}

func newBrokerCommand(registry agents.Registry) *cobra.Command {
	return &cobra.Command{
		Use:    "broker",
		Short:  "Serve the host broker that holds external credentials",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return broker.Serve(command.Context(), registry)
		},
	}
}

func Execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	registry := agents.Default()
	console := login.Console{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Terminal: isTerminal(os.Stdin) && isTerminal(os.Stdout)}
	terminal := isTerminal(os.Stdin) && isTerminal(os.Stdout)
	tasks := up.New(registry, up.Console{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Terminal: terminal})
	root := NewRoot(registry, login.New(registry, console), tasks, runevidence.New(), os.Stdout, os.Stderr)
	root.SetContext(ctx)
	return root.Execute()
}

func isTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}
