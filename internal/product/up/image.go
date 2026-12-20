package up

import (
	"bytes"
	"context"
	"debug/elf"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/podman"
	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

//go:embed assets/Containerfile
var baseContainerfile []byte

const (
	CodexPlaceholderEnv    = "AI_CREW_CODEX_PLACEHOLDER"
	modelBase              = telemetry.ContainerEndpoint + "/model/"
	baseImage              = "localhost/ai-crew-task-base"
	shimPath               = "/usr/local/bin/ai"
	ghWrapperPath          = "/usr/local/bin/gh"
	gitConfigPath          = "/etc/gitconfig"
	gitHostLoginConfigPath = "/etc/ai-crew/gitconfig-host-login"
	awsConfigPath          = "/etc/ai-crew/aws-config"
	gitConfig              = "[credential \"https://github.com\"]\n\thelper = " + shimPath + " shim git-credential\n" +
		"[url \"https://github.com/\"]\n\tinsteadOf = git@github.com:\n\tinsteadOf = ssh://git@github.com/\n" +
		gitPushConfig
	gitHostLoginConfig = "[url \"" + shim.FetchScheme + "://github.com/\"]\n\tinsteadOf = https://github.com/\n\tinsteadOf = git@github.com:\n\tinsteadOf = ssh://git@github.com/\n" +
		"[protocol \"" + shim.FetchScheme + "\"]\n\tallow = always\n" +
		gitPushConfig
	gitPushConfig    = "[url \"" + shim.RemoteScheme + "://github.com/\"]\n\tpushInsteadOf = https://github.com/\n\tpushInsteadOf = git@github.com:\n\tpushInsteadOf = ssh://git@github.com/\n"
	remoteHelperPath = "/usr/local/bin/git-remote-" + shim.RemoteScheme
)

var (
	claudeHookEvents = []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PermissionDenied", "PostToolUse", "PostToolUseFailure",
		"SubagentStart", "SubagentStop", "PreCompact", "PostCompact", "Notification", "Stop", "StopFailure"}
	codexHookEvents = []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "SubagentStart", "SubagentStop", "PreCompact", "PostCompact", "Stop", "Interrupt"}
)

func hookCommand(agent string) string { return shimPath + " shim hook " + agent }

func claudeHooks() map[string]any {
	recorded := []any{map[string]any{"hooks": []any{map[string]string{"type": "command", "command": hookCommand("claude")}}}}
	hooks := map[string]any{}
	for _, event := range claudeHookEvents {
		hooks[event] = recorded
	}
	return hooks
}

func codexHooks() string {
	var hooks strings.Builder
	for _, event := range codexHookEvents {
		hooks.WriteString("\n[[hooks." + event + "]]\n[[hooks." + event + ".hooks]]\ntype = \"command\"\ncommand = \"" + hookCommand("codex") + "\"\n")
	}
	return hooks.String()
}

func managedFiles() (map[string]telemetry.ImageFile, error) {
	files := telemetry.ImageFiles()
	var claude map[string]any
	if err := json.Unmarshal(files[telemetry.ClaudeManagedSettingsPath].Content, &claude); err != nil {
		return nil, err
	}
	env, _ := claude["env"].(map[string]any)
	env["ANTHROPIC_BASE_URL"] = modelBase + "claude"
	env["DISABLE_AUTOUPDATER"] = "1"
	claude["permissions"] = map[string]any{"defaultMode": "bypassPermissions"}
	claude["skipDangerousModePermissionPrompt"] = true
	claude["autoContinueAtUsageLimit"] = true
	claude["hooks"] = claudeHooks()
	settings, err := json.MarshalIndent(claude, "", "  ")
	if err != nil {
		return nil, err
	}
	files[telemetry.ClaudeManagedSettingsPath] = telemetry.ImageFile{Content: append(settings, '\n'), Mode: 0o644}
	codex := "model_provider = \"ai_crew\"\ncheck_for_update_on_startup = false\napproval_policy = \"never\"\nsandbox_mode = \"danger-full-access\"\n\n" + string(telemetry.CodexManagedConfig()) +
		"\n[model_providers.ai_crew]\nname = \"AI Crew model proxy\"\nbase_url = \"" + modelBase + "codex/backend-api/codex\"\nwire_api = \"responses\"\nenv_key = \"" + CodexPlaceholderEnv + "\"\nrequires_openai_auth = false\n\n[features]\nhooks = true\n" + codexHooks()
	files[telemetry.CodexManagedConfigPath] = telemetry.ImageFile{Content: []byte(codex), Mode: 0o644}
	binary, err := staticExecutable()
	if err != nil {
		return nil, err
	}
	files[shimPath] = telemetry.ImageFile{Content: binary, Mode: 0o755}
	files[ghWrapperPath] = telemetry.ImageFile{Content: []byte("#!/bin/sh\nexec " + shimPath + " shim gh \"$@\"\n"), Mode: 0o755}
	files[remoteHelperPath] = telemetry.ImageFile{Content: []byte("#!/bin/sh\nexec " + shimPath + " shim git-remote \"$@\"\n"), Mode: 0o755}
	files["/usr/local/bin/git-remote-"+shim.FetchScheme] = telemetry.ImageFile{Content: []byte("#!/bin/sh\nexec " + shimPath + " shim git-fetch \"$@\"\n"), Mode: 0o755}
	files[gitConfigPath] = telemetry.ImageFile{Content: []byte(gitConfig), Mode: 0o644}
	files[gitHostLoginConfigPath] = telemetry.ImageFile{Content: []byte(gitHostLoginConfig), Mode: 0o644}
	files[awsConfigPath] = telemetry.ImageFile{Content: []byte("[default]\ncredential_process = " + shimPath + " shim aws-credentials\n"), Mode: 0o644}
	return files, nil
}

func staticExecutable() ([]byte, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	binary, err := elf.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s for the task image: %w", path, err)
	}
	defer func() { _ = binary.Close() }()
	for _, program := range binary.Progs {
		if program.Type == elf.PT_INTERP {
			return nil, fmt.Errorf("%s is dynamically linked and cannot run inside the task image; build ai with CGO_ENABLED=0", path)
		}
	}
	return os.ReadFile(path)
}

func (s *Service) taskImage(ctx context.Context, checkout project.Checkout) (string, error) {
	var specs []string
	for _, agent := range s.registry.All() {
		specs = append(specs, agent.PackageSpec())
	}
	base, err := s.build(ctx, baseImage, baseContainerfile, nil, "AGENT_PACKAGES="+strings.Join(specs, " "))
	if err != nil {
		return "", err
	}
	if checkout.Containerfile != nil {
		if base, err = s.build(ctx, "localhost/ai-crew-project-"+checkout.ID, checkout.Containerfile, nil, "AI_CREW_BASE="+strings.TrimPrefix(base, "sha256:")); err != nil {
			return "", fmt.Errorf("build the approved project Containerfile: %w", err)
		}
	}
	files, err := managedFiles()
	if err != nil {
		return "", err
	}
	managed := "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\nCOPY . /\nENV CLAUDE_CONFIG_DIR=/agent-home/claude CODEX_HOME=/agent-home/codex AWS_CONFIG_FILE=" + awsConfigPath + " " + strings.Join(telemetry.ImageEnv(), " ") +
		"\nUSER root\nENTRYPOINT [\"" + telemetry.OTLPForwarderPath + "\"]\nCMD [\"sleep\", \"infinity\"]\n"
	return s.build(ctx, "localhost/ai-crew-task-"+checkout.ID, []byte(managed), files, "AI_CREW_BASE="+strings.TrimPrefix(base, "sha256:"))
}

func (s *Service) build(ctx context.Context, tag string, containerfile []byte, files map[string]telemetry.ImageFile, buildArg string) (string, error) {
	dir, err := os.MkdirTemp("", "ai-task-image-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), containerfile, 0o644); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, "image"), 0o755); err != nil {
		return "", err
	}
	for path, file := range files {
		target := filepath.Join(dir, "image", path)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(target, file.Content, file.Mode); err != nil {
			return "", err
		}
		if err := os.Chmod(target, file.Mode); err != nil {
			return "", err
		}
	}
	build, err := podman.Build(ctx, "build", "--quiet", "--pull=missing", "--build-arg", buildArg, "--file", filepath.Join(dir, "Containerfile"), "--tag", tag, filepath.Join(dir, "image"))
	if err != nil {
		return "", err
	}
	if err := s.run(build, s.console.Err); err != nil {
		return "", fmt.Errorf("build %s: %w", tag, err)
	}
	return s.imageID(ctx, tag)
}

func (s *Service) imageID(ctx context.Context, ref string) (string, error) {
	var id bytes.Buffer
	if err := s.podman(ctx, &id, "image", "inspect", "--format", "{{.Id}}", ref); err != nil {
		return "", fmt.Errorf("inspect %s: %w", ref, err)
	}
	return "sha256:" + strings.TrimPrefix(strings.TrimSpace(id.String()), "sha256:"), nil
}
