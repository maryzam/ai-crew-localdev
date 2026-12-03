package up

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

const (
	EgressOpen         = "open"
	SupportedFile      = "supported-agents"
	labelRun           = "ai-crew.run"
	labelSpec          = "ai-crew.spec"
	containerHome      = "/agent-home/"
	workspacesRoot     = "/workspaces/"
	supportedLimit     = 16 << 10
	runSuffixBytes     = 11
	cacheSetupBudget   = 10 * time.Second
	cacheCleanupBudget = 10 * time.Second
)

var taskShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

type Console struct {
	In       io.Reader
	Out      io.Writer
	Err      io.Writer
	Terminal bool
}

type Options struct {
	Dir     string
	Task    string
	Command []string
}

type ExitError struct{ Code int }

func (e ExitError) Error() string { return "task command exited with status " + strconv.Itoa(e.Code) }

type Service struct {
	registry agents.Registry
	console  Console
}

func New(registry agents.Registry, console Console) *Service {
	return &Service{registry: registry, console: console}
}

type container struct {
	ID    string `json:"Id"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
}

func (s *Service) Up(ctx context.Context, options Options) error {
	if !taskShape.MatchString(options.Task) {
		return fmt.Errorf("task label %q must be 1 to 40 lowercase letters, digits, or hyphens", options.Task)
	}
	supported, err := s.supportedAgents(options.Command)
	if err != nil {
		return err
	}
	checkout, err := project.Load(options.Dir)
	if err != nil {
		return err
	}
	root, err := openEvidence()
	if err != nil {
		return err
	}
	client, err := broker.Dial()
	if err != nil {
		return err
	}
	if err := client.Ensure(ctx); err != nil {
		return err
	}
	name := "ai-crew-" + checkout.ID
	var spec broker.RunSpec
	existing, err := s.inspect(ctx, name)
	if err != nil {
		return err
	}
	attached := false
	if existing != nil {
		attached, err = s.resume(ctx, client, root, existing, &spec, options, supported, name)
		if err != nil {
			return err
		}
	}
	if attached && !reflect.DeepEqual(spec.Checks, checkout.Profile.Checks) {
		return fmt.Errorf("run %s carries other checks than the ones approved now; stop %s so the next 'ai up' starts a run with them", spec.Run, name)
	}
	if attached {
		if err := root.AppendRunEvent(spec.Run, "run.attached", map[string]any{"container": name, "command": options.Command}); err != nil {
			return err
		}
	}
	if !attached {
		if existing != nil {
			if err := s.podman(ctx, nil, "rm", "--force", "--time", "10", existing.ID); err != nil {
				return fmt.Errorf("remove ended task container %s: %w", name, err)
			}
		}
		if spec, err = s.start(ctx, client, root, checkout, name, options.Task, supported); err != nil {
			return err
		}
		if existing, err = s.inspect(ctx, name); err != nil || existing == nil {
			return errors.Join(fmt.Errorf("task container %s is gone after starting", name), err)
		}
	}
	if leaked := proxyVariables(existing.Config.Env); len(leaked) > 0 {
		return errors.Join(fmt.Errorf("task container %s carries the host proxy variables %s, which can hold proxy credentials; it predates AI Crew keeping them out, or the env list in Podman's containers.conf adds them. Remove any such entries, then run 'podman stop %s' so the next 'ai up' replaces it", name, strings.Join(leaked, ", "), name), root.AppendRunEvent(spec.Run, "run.isolation_refused", map[string]any{"container": name, "proxy_variables": leaked}))
	}
	if err := client.BindContainer(ctx, spec.Run, name); err != nil {
		return err
	}
	workdir, started := workspacesRoot+checkout.Profile.Project, time.Now()
	return s.continueAfterLimits(ctx, root, client, spec, name, workdir, options.Command, started, s.exec(ctx, name, workdir, options.Command))
}

func proxyVariables(env []string) []string {
	var found []string
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if lower := strings.ToLower(name); strings.HasSuffix(lower, "_proxy") && lower != "no_proxy" {
			found = append(found, name)
		}
	}
	return found
}

func (s *Service) supportedAgents(command []string) (map[string]string, error) {
	config, err := paths.Config()
	if err != nil {
		return nil, err
	}
	data, err := securefile.ReadOwnerOnly(filepath.Join(config, SupportedFile), supportedLimit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("supported agents: %w", err)
	}
	listed := map[string]bool{}
	for _, entry := range strings.Fields(string(data)) {
		listed[entry] = true
	}
	supported := map[string]string{}
	for _, agent := range s.registry.All() {
		if !listed[agent.Name+"@"+agent.Version] {
			continue
		}
		if _, err := login.Current(s.registry, agent.Name); err == nil {
			supported[agent.Name] = agent.Version
		}
	}
	if len(command) > 0 {
		if agent, ok := s.registry.Find(filepath.Base(command[0])); ok && supported[agent.Name] == "" {
			return nil, fmt.Errorf("%s %s is not a supported agent here: it needs 'ai login %s' and a passing 'make v0-acceptance' recorded in %s", agent.Name, agent.Version, agent.Name, SupportedFile)
		}
	}
	if len(supported) == 0 {
		return nil, fmt.Errorf("no supported agent: log in with 'ai login <agent>' and record a passing 'make v0-acceptance' in %s", SupportedFile)
	}
	return supported, nil
}

func (s *Service) resume(ctx context.Context, client *broker.Client, root *evidence.Root, existing *container, spec *broker.RunSpec, options Options, supported map[string]string, name string) (bool, error) {
	running := existing.State.Running
	unreadable := json.Unmarshal([]byte(existing.Config.Labels[labelSpec]), spec)
	switch {
	case unreadable != nil && running:
		return false, fmt.Errorf("container %s has no readable run context: %w", name, unreadable)
	case unreadable != nil:
		return false, nil
	case running && spec.Task != options.Task:
		return false, fmt.Errorf("task %q already runs for this checkout in %s; use another clone or worktree for a second task", spec.Task, name)
	case running:
		if err := s.attachable(*spec, supported, options.Command, name); err != nil {
			return false, err
		}
	}
	_, err := client.Attach(ctx, *spec)
	if err != nil && !errors.Is(err, broker.ErrRunEnded) {
		return false, err
	}
	if running && err == nil {
		started, failed, invalid := false, false, false
		malformed, readErr := root.RunEvents(spec.Run, func(event evidence.RunEvent) {
			if event.Event != "run.started" && event.Event != "run.start_failed" && event.Event != "run.cache_setup_failed" {
				return
			}
			var details struct {
				Container string         `json:"container"`
				Spec      broker.RunSpec `json:"spec"`
			}
			if json.Unmarshal(event.Data, &details) != nil || details.Container != name {
				invalid = true
				return
			}
			switch event.Event {
			case "run.started":
				if details.Spec.Run != spec.Run {
					invalid = true
					return
				}
				started = true
			case "run.start_failed", "run.cache_setup_failed":
				failed = true
			}
		})
		if readErr != nil || malformed > 0 || invalid || (started && failed) {
			return false, errors.Join(errors.New("cannot verify task initialization"), readErr)
		}
		if failed {
			return false, nil
		}
		if !started {
			return false, errors.New("the task container is still initializing; retry after the starting command finishes")
		}
		return true, nil
	}
	if err == nil {
		return false, fmt.Errorf("run %s is still closing after %s stopped; run 'ai up' again", spec.Run, name)
	}
	_, _ = fmt.Fprintf(s.console.Err, "run %s has ended; replacing %s with a new run\n", spec.Run, name)
	return false, nil
}

func (s *Service) attachable(spec broker.RunSpec, supported map[string]string, command []string, name string) error {
	for agent, version := range spec.Agents {
		if supported[agent] != version {
			return fmt.Errorf("run %s carries %s %s, which is not the accepted version here; stop %s so the next 'ai up' starts a fresh run", spec.Run, agent, version, name)
		}
	}
	if len(command) > 0 {
		if agent, ok := s.registry.Find(filepath.Base(command[0])); ok && spec.Agents[agent.Name] == "" {
			return fmt.Errorf("run %s has no route for %s; stop %s so the next 'ai up' starts a run with it", spec.Run, agent.Name, name)
		}
	}
	return nil
}

func (s *Service) start(ctx context.Context, client *broker.Client, root *evidence.Root, checkout project.Checkout, name, task string, supported map[string]string) (broker.RunSpec, error) {
	active, err := s.activeRuns(ctx)
	if err != nil {
		return broker.RunSpec{}, err
	}
	if _, err := root.PruneTelemetry(evidence.DefaultTelemetryBudget, active); err != nil {
		return broker.RunSpec{}, fmt.Errorf("refusing to start: %w", err)
	}
	if err := root.RequireFreeSpace(evidence.MinFreeBytes); err != nil {
		return broker.RunSpec{}, fmt.Errorf("refusing to start: %w", err)
	}
	image, err := s.taskImage(ctx, checkout)
	if err != nil {
		return broker.RunSpec{}, err
	}
	suffix := make([]byte, runSuffixBytes)
	if _, err := rand.Read(suffix); err != nil {
		return broker.RunSpec{}, err
	}
	spec := broker.RunSpec{Run: task + "-" + hex.EncodeToString(suffix), Task: task, Project: checkout.Profile.Project, Repository: checkout.Profile.Repository, AWSRole: checkout.Profile.AWSRole, AWSProfile: checkout.Profile.AWSProfile, Branch: project.BranchPrefix + task + "/", ImageDigest: image, EgressMode: EgressOpen, Agents: supported, Checks: checkout.Profile.Checks}
	registration, err := client.Create(ctx, spec)
	if err != nil {
		return broker.RunSpec{}, err
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return broker.RunSpec{}, err
	}
	namespace, err := volumeNamespace()
	if err != nil {
		return broker.RunSpec{}, err
	}
	workspace := workspacesRoot + checkout.Profile.Project
	args := []string{"run", "--detach", "--init", "--name", name, "--pull=never",
		"--label", labelSpec + "=" + string(encoded), "--label", labelRun + "=" + spec.Run,
		"--userns", "keep-id:uid=" + strconv.Itoa(telemetry.ContainerAgentUID) + ",gid=" + strconv.Itoa(telemetry.ContainerAgentUID),
		"--user", "0:0", "--security-opt", "no-new-privileges", "--http-proxy=false",
		"--volume", checkout.Root + ":" + workspace + ":Z",
		"--volume", registration.SocketDir + ":/run/ai-crew:ro,Z",
		"--env", "AI_CREW_RUN=" + spec.Run, "--workdir", workspace}
	placeholderEnv := map[string]string{"claude": "CLAUDE_CODE_OAUTH_TOKEN", "codex": CodexPlaceholderEnv}
	for agent := range supported {
		args = append(args, "--volume", namespace+"-home-"+agent+":"+containerHome+agent, "--env", placeholderEnv[agent]+"="+broker.Placeholder(agent))
	}
	if region := checkout.Profile.AWSRegion; region != "" {
		args = append(args, "--env", "AWS_REGION="+region, "--env", "AWS_DEFAULT_REGION="+region)
	}
	for _, cache := range checkout.Profile.Caches {
		digest := sha256.Sum256([]byte(cache))
		args = append(args, "--volume", namespace+"-cache-"+checkout.ID+"-"+hex.EncodeToString(digest[:8])+":"+cache)
	}
	if err := s.podman(ctx, s.console.Err, append(args, strings.TrimPrefix(image, "sha256:"))...); err != nil {
		return broker.RunSpec{}, errors.Join(fmt.Errorf("start task container: %w", err), root.AppendRunEvent(spec.Run, "run.start_failed", map[string]any{"container": name, "error": err.Error()}))
	}
	if err := s.prepareCaches(ctx, name, checkout.Profile.Caches); err != nil {
		return broker.RunSpec{}, errors.Join(err, root.AppendRunEvent(spec.Run, "run.cache_setup_failed", map[string]any{"container": name, "error": err.Error()}))
	}
	event := map[string]any{"container": name, "image_digest": image, "egress_mode": EgressOpen, "checkout": checkout.Root, "caches": checkout.Profile.Caches, "spec": spec}
	return spec, root.AppendRunEvent(spec.Run, "run.started", event)
}

func (s *Service) prepareCaches(ctx context.Context, name string, caches []string) error {
	if len(caches) == 0 {
		return nil
	}
	setup, cancelSetup := context.WithTimeout(ctx, cacheSetupBudget)
	owner := telemetry.ContainerAgentUser + ":" + telemetry.ContainerAgentUser
	err := s.podman(setup, nil, append([]string{"exec", "--user", "0:0", name, "chown", owner}, caches...)...)
	cancelSetup()
	if err == nil {
		return nil
	}
	cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), cacheCleanupBudget)
	defer cancelCleanup()
	if cleanupErr := s.podman(cleanup, nil, "rm", "--force", "--time", "0", name); cleanupErr != nil {
		err = errors.Join(err, fmt.Errorf("remove unready task container %s: %w", name, cleanupErr))
	}
	return fmt.Errorf("hand the declared caches to the agent: %w", err)
}

func (s *Service) inspect(ctx context.Context, name string) (*container, error) {
	err := exec.CommandContext(ctx, "podman", "container", "exists", name).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check task container %s: %w", name, err)
	}
	var out bytes.Buffer
	if err := s.podman(ctx, &out, "container", "inspect", name); err != nil {
		return nil, fmt.Errorf("inspect task container %s: %w", name, err)
	}
	var found []container
	if err := json.Unmarshal(out.Bytes(), &found); err != nil || len(found) != 1 {
		return nil, fmt.Errorf("inspect task container %s: unexpected output", name)
	}
	return &found[0], nil
}

func (s *Service) activeRuns(ctx context.Context) (map[string]bool, error) {
	var out bytes.Buffer
	if err := s.podman(ctx, &out, "ps", "--filter", "label="+labelRun, "--format", "{{index .Labels \""+labelRun+"\"}}"); err != nil {
		return nil, fmt.Errorf("list active runs: %w", err)
	}
	active := map[string]bool{}
	for _, run := range strings.Fields(out.String()) {
		active[run] = true
	}
	return active, nil
}

func (s *Service) exec(ctx context.Context, name, workdir string, command []string) error {
	if len(command) == 0 {
		command = []string{"bash"}
	}
	args := []string{"exec", "--interactive", "--user", telemetry.ContainerAgentUser, "--workdir", workdir}
	if s.console.Terminal {
		args = append(args, "--tty")
	}
	cmd := exec.CommandContext(ctx, "podman", append(append(args, name), command...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.console.In, s.console.Out, s.console.Err
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return ExitError{Code: 128 + int(status.Signal())}
	}
	return ExitError{Code: exit.ExitCode()}
}

func (s *Service) podman(ctx context.Context, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.Stdout, cmd.Stderr = out, s.console.Err
	if out == nil {
		cmd.Stdout = io.Discard
	}
	return cmd.Run()
}

func volumeNamespace() (string, error) {
	data, err := paths.Data()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(data))
	return "ai-crew-" + hex.EncodeToString(digest[:4]), nil
}

func openEvidence() (*evidence.Root, error) {
	path, err := paths.Evidence()
	if err != nil {
		return nil, err
	}
	return evidence.Open(path)
}
