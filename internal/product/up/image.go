package up

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

//go:embed assets/Containerfile
var baseContainerfile []byte

const (
	CodexPlaceholderEnv = "AI_CREW_CODEX_PLACEHOLDER"
	modelBase           = telemetry.ContainerEndpoint + "/model/"
	baseImage           = "localhost/ai-crew-task-base"
)

func managedFiles() (map[string]telemetry.ImageFile, error) {
	files := telemetry.ImageFiles()
	var claude map[string]any
	if err := json.Unmarshal(files[telemetry.ClaudeManagedSettingsPath].Content, &claude); err != nil {
		return nil, err
	}
	env, _ := claude["env"].(map[string]any)
	env["ANTHROPIC_BASE_URL"] = modelBase + "claude"
	env["DISABLE_AUTOUPDATER"] = "1"
	settings, err := json.MarshalIndent(claude, "", "  ")
	if err != nil {
		return nil, err
	}
	files[telemetry.ClaudeManagedSettingsPath] = telemetry.ImageFile{Content: append(settings, '\n'), Mode: 0o644}
	codex := "model_provider = \"ai_crew\"\ncheck_for_update_on_startup = false\n\n" + string(telemetry.CodexManagedConfig()) +
		"\n[model_providers.ai_crew]\nname = \"AI Crew model proxy\"\nbase_url = \"" + modelBase + "codex/backend-api/codex\"\nwire_api = \"responses\"\nenv_key = \"" + CodexPlaceholderEnv + "\"\nrequires_openai_auth = false\n"
	files[telemetry.CodexManagedConfigPath] = telemetry.ImageFile{Content: []byte(codex), Mode: 0o644}
	return files, nil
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
	if containerfile, ok := checkout.ContainerfilePath(); ok {
		layered := "localhost/ai-crew-project-" + checkout.ID
		if err := s.podman(ctx, s.console.Err, "build", "--pull=never", "--build-arg", "AI_CREW_BASE="+strings.TrimPrefix(base, "sha256:"), "--file", containerfile, "--tag", layered, filepath.Dir(containerfile)); err != nil {
			return "", fmt.Errorf("build project image from %s: %w", containerfile, err)
		}
		if base, err = s.imageID(ctx, layered); err != nil {
			return "", err
		}
	}
	files, err := managedFiles()
	if err != nil {
		return "", err
	}
	managed := "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\nCOPY image/ /\nENV CLAUDE_CONFIG_DIR=/agent-home/claude CODEX_HOME=/agent-home/codex " + strings.Join(telemetry.ImageEnv(), " ") +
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
	if err := s.podman(ctx, s.console.Err, "build", "--quiet", "--pull=missing", "--build-arg", buildArg, "--tag", tag, dir); err != nil {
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
