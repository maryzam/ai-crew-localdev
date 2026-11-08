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
	"regexp"
	"slices"
	"strconv"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

const (
	EgressOpen      = "open"
	labelCheckout   = "ai-crew.checkout"
	labelRun        = "ai-crew.run"
	labelTask       = "ai-crew.task"
	unsupportedFile = "unsupported-agents"
	labelSpec       = "ai-crew.spec"
	containerHome   = "/agent-home/"
	workspacesRoot  = "/workspaces/"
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

type taskContainer struct {
	Name   string            `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func (s *Service) Up(ctx context.Context, options Options) error {
	if !taskShape.MatchString(options.Task) {
		return fmt.Errorf("task label %q must be 1 to 40 lowercase letters, digits, or hyphens", options.Task)
	}
	if err := s.requireSupported(options.Command); err != nil {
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
	existing, err := s.containers(ctx, checkout.Root)
	if err != nil {
		return err
	}
	var name string
	var spec broker.RunSpec
	for _, container := range existing {
		if container.State != "running" {
			if err := s.podman(ctx, nil, "rm", "--force", "--ignore", container.Name); err != nil {
				return err
			}
			continue
		}
		if container.Labels[labelTask] != options.Task {
			return fmt.Errorf("task %q already runs for this checkout in %s; use another clone or worktree for a second task", container.Labels[labelTask], container.Name)
		}
		if err := json.Unmarshal([]byte(container.Labels[labelSpec]), &spec); err != nil {
			return fmt.Errorf("container %s has no readable run context: %w", container.Name, err)
		}
		name = container.Name
	}
	if name == "" {
		if name, spec, err = s.start(ctx, client, root, checkout, options.Task); err != nil {
			return err
		}
	} else {
		if _, err := client.Register(ctx, spec); err != nil {
			return err
		}
		if err := root.AppendRunEvent(spec.Run, "run.attached", map[string]any{"container": name, "command": options.Command}); err != nil {
			return err
		}
	}
	if err := client.BindContainer(ctx, spec.Run, name); err != nil {
		return err
	}
	return s.exec(ctx, name, workspacesRoot+checkout.Profile.Project, options.Command)
}

func (s *Service) requireSupported(command []string) error {
	if len(command) == 0 {
		return nil
	}
	agent, ok := s.registry.Find(command[0])
	if !ok {
		return nil
	}
	unsupported, err := unsupportedAgents()
	if err != nil {
		return err
	}
	if unsupported[agent.PackageSpec()] || unsupported[agent.Name+"@"+agent.Version] {
		return fmt.Errorf("%s %s is marked unsupported in %s because it has not passed the live model-proxy check", agent.Name, agent.Version, unsupportedFile)
	}
	if _, err := login.Current(s.registry, agent.Name); err != nil {
		return fmt.Errorf("%s needs a host login: %w", agent.Name, err)
	}
	return nil
}

func (s *Service) start(ctx context.Context, client *broker.Client, root *evidence.Root, checkout project.Checkout, task string) (string, broker.RunSpec, error) {
	if err := root.RequireFreeSpace(evidence.MinFreeBytes); err != nil {
		return "", broker.RunSpec{}, fmt.Errorf("refusing to start: %w", err)
	}
	active, err := s.activeRuns(ctx)
	if err != nil {
		return "", broker.RunSpec{}, err
	}
	if _, err := root.PruneTelemetry(evidence.DefaultTelemetryBudget, active); err != nil {
		return "", broker.RunSpec{}, fmt.Errorf("refusing to start: %w", err)
	}
	ref, digest, err := s.taskImage(ctx, checkout)
	if err != nil {
		return "", broker.RunSpec{}, err
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", broker.RunSpec{}, err
	}
	spec := broker.RunSpec{Run: task + "-" + hex.EncodeToString(suffix), Task: task, Project: checkout.Profile.Project, Repository: checkout.Profile.Repository, Branch: checkout.Profile.BranchPrefix + task + "/", ImageDigest: digest, EgressMode: EgressOpen, Agents: map[string]string{}}
	for _, agent := range s.registry.All() {
		spec.Agents[agent.Name] = agent.Version
	}
	registration, err := client.Register(ctx, spec)
	if err != nil {
		return "", broker.RunSpec{}, err
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", broker.RunSpec{}, err
	}
	name := "ai-crew-" + spec.Run
	args := []string{"run", "--detach", "--init", "--name", name, "--pull=never",
		"--label", labelCheckout + "=" + checkout.Root, "--label", labelSpec + "=" + string(encoded),
		"--label", labelRun + "=" + spec.Run, "--label", labelTask + "=" + task,
		"--userns", "keep-id:uid=" + strconv.Itoa(telemetry.ContainerAgentUID) + ",gid=" + strconv.Itoa(telemetry.ContainerAgentUID),
		"--user", "0:0", "--security-opt", "no-new-privileges",
		"--volume", checkout.Root + ":" + workspacesRoot + checkout.Profile.Project + ":Z",
		"--volume", registration.SocketDir + ":" + "/run/ai-crew:Z",
		"--env", "CLAUDE_CODE_OAUTH_TOKEN=" + registration.Placeholders["claude"],
		"--env", CodexPlaceholderEnv + "=" + registration.Placeholders["codex"],
		"--env", "AI_CREW_RUN=" + spec.Run,
		"--workdir", workspacesRoot + checkout.Profile.Project}
	namespace, err := volumeNamespace()
	if err != nil {
		return "", broker.RunSpec{}, err
	}
	for agent := range spec.Agents {
		args = append(args, "--volume", namespace+"-home-"+agent+":"+containerHome+agent)
	}
	for index, cache := range checkout.Profile.Caches {
		args = append(args, "--volume", namespace+"-cache-"+checkout.Profile.Project+"-"+strconv.Itoa(index)+":"+cache)
	}
	if err := s.podman(ctx, s.console.Err, append(args, ref)...); err != nil {
		return "", broker.RunSpec{}, fmt.Errorf("start task container: %w", err)
	}
	event := map[string]any{"container": name, "image": ref, "image_digest": digest, "egress_mode": EgressOpen, "checkout": checkout.Root, "spec": spec}
	return name, spec, root.AppendRunEvent(spec.Run, "run.started", event)
}

func (s *Service) containers(ctx context.Context, checkout string) ([]taskContainer, error) {
	var out bytes.Buffer
	if err := s.podman(ctx, &out, "ps", "--all", "--filter", "label="+labelCheckout+"="+checkout, "--format", "{{json .}}"); err != nil {
		return nil, fmt.Errorf("list task containers: %w", err)
	}
	var containers []taskContainer
	decoder := json.NewDecoder(&out)
	for decoder.More() {
		var raw struct {
			Names  []string          `json:"Names"`
			State  string            `json:"State"`
			Labels map[string]string `json:"Labels"`
		}
		if err := decoder.Decode(&raw); err != nil {
			return nil, fmt.Errorf("read task containers: %w", err)
		}
		if len(raw.Names) > 0 && raw.Labels[labelCheckout] == checkout {
			containers = append(containers, taskContainer{Name: raw.Names[0], State: raw.State, Labels: raw.Labels})
		}
	}
	return containers, nil
}

func (s *Service) activeRuns(ctx context.Context) (map[string]bool, error) {
	var out bytes.Buffer
	if err := s.podman(ctx, &out, "ps", "--filter", "label="+labelRun, "--format", "{{index .Labels \""+labelRun+"\"}}"); err != nil {
		return nil, fmt.Errorf("list active runs: %w", err)
	}
	active := map[string]bool{}
	for _, run := range bytes.Fields(out.Bytes()) {
		active[string(run)] = true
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
	if errors.As(err, &exit) {
		return ExitError{Code: exit.ExitCode()}
	}
	return err
}

func (s *Service) podman(ctx context.Context, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.Stdout, cmd.Stderr = out, s.console.Err
	if out == nil {
		cmd.Stdout = io.Discard
	}
	if slices.Contains(args, "exists") {
		cmd.Stderr = io.Discard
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

func unsupportedAgents() (map[string]bool, error) {
	config, err := paths.Config()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(config, unsupportedFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	marked := map[string]bool{}
	for _, line := range bytes.Fields(data) {
		marked[string(line)] = true
	}
	return marked, nil
}
