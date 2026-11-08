package up

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/project"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
)

//go:embed assets/Containerfile
var taskContainerfile []byte

const (
	baseRepository      = "localhost/ai-crew-task"
	CodexPlaceholderEnv = "AI_CREW_CODEX_PLACEHOLDER"
	modelBase           = telemetry.ContainerEndpoint + "/model/"
)

func imageFiles() (map[string]telemetry.ImageFile, error) {
	files := telemetry.ImageFiles()
	var claude struct {
		Cleanup int               `json:"cleanupPeriodDays"`
		Env     map[string]string `json:"env"`
	}
	if err := json.Unmarshal(files[telemetry.ClaudeManagedSettingsPath].Content, &claude); err != nil {
		return nil, err
	}
	claude.Env["ANTHROPIC_BASE_URL"] = modelBase + "claude"
	claude.Env["DISABLE_AUTOUPDATER"] = "1"
	settings, err := json.MarshalIndent(claude, "", "  ")
	if err != nil {
		return nil, err
	}
	files[telemetry.ClaudeManagedSettingsPath] = telemetry.ImageFile{Content: append(settings, '\n'), Mode: 0o644}
	codex := `model_provider = "ai_crew"
check_for_update_on_startup = false

` + string(telemetry.CodexManagedConfig()) + `
[model_providers.ai_crew]
name = "AI Crew model proxy"
base_url = "` + modelBase + `codex/backend-api/codex"
wire_api = "responses"
env_key = "` + CodexPlaceholderEnv + `"
requires_openai_auth = false
`
	files[telemetry.CodexManagedConfigPath] = telemetry.ImageFile{Content: []byte(codex), Mode: 0o644}
	return files, nil
}

func (s *Service) baseImage(ctx context.Context) (string, error) {
	files, err := imageFiles()
	if err != nil {
		return "", err
	}
	var specs []string
	for _, agent := range s.registry.All() {
		specs = append(specs, agent.PackageSpec())
	}
	packages := strings.Join(specs, " ")
	digest := sha256.New()
	_, _ = digest.Write(taskContainerfile)
	_, _ = digest.Write([]byte(packages))
	for _, path := range sortedKeys(files) {
		_, _ = fmt.Fprintf(digest, "\x00%s\x00%o\x00", path, files[path].Mode)
		_, _ = digest.Write(files[path].Content)
	}
	for _, env := range telemetry.ImageEnv() {
		_, _ = digest.Write([]byte("\x00" + env))
	}
	ref := baseRepository + ":" + hex.EncodeToString(digest.Sum(nil))[:24]
	if s.podman(ctx, nil, "image", "exists", ref) == nil {
		return ref, nil
	}
	dir, err := os.MkdirTemp("", "ai-task-image-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	recipe := append(bytes.Clone(taskContainerfile), []byte("ENV "+strings.Join(telemetry.ImageEnv(), " ")+"\n")...)
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), recipe, 0o644); err != nil {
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
	if err := s.podman(ctx, s.console.Err, "build", "--pull=missing", "--build-arg", "AGENT_PACKAGES="+packages, "--tag", ref, dir); err != nil {
		return "", fmt.Errorf("build task image: %w", err)
	}
	return ref, nil
}

func (s *Service) taskImage(ctx context.Context, checkout project.Checkout) (string, string, error) {
	ref, err := s.baseImage(ctx)
	if err != nil {
		return "", "", err
	}
	if containerfile, ok := checkout.ContainerfilePath(); ok {
		projectRef := "localhost/ai-crew-project-" + checkout.Profile.Project + ":latest"
		if err := s.podman(ctx, s.console.Err, "build", "--pull=missing", "--build-arg", "AI_CREW_BASE="+ref, "--file", containerfile, "--tag", projectRef, filepath.Dir(containerfile)); err != nil {
			return "", "", fmt.Errorf("build project image from %s: %w", containerfile, err)
		}
		ref = projectRef
	}
	var id bytes.Buffer
	if err := s.podman(ctx, &id, "image", "inspect", "--format", "{{.Id}}", ref); err != nil {
		return "", "", err
	}
	return ref, "sha256:" + strings.TrimPrefix(strings.TrimSpace(id.String()), "sha256:"), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
