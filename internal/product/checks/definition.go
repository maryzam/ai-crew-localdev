package checks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	MaxMemoryMiB             = 4096
	DefaultMemoryMiB         = MaxMemoryMiB
	DefaultPids              = 4096
	MaxCPUs                  = 2
	DefaultCPUs              = MaxCPUs
	DefaultTimeoutSeconds    = 1800
	commandLimit             = 64
	SetLimit                 = 16 << 10
	inspectBudget            = 30 * time.Second
	persistentCachesDisabled = "persistent check caches are disabled; remove caches from the check definition"
)

var (
	nameShape    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	imageIDShape = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reservedRoot = []string{"/etc", "/usr", "/run", "/proc", "/sys", "/dev", "/src", "/out"}
)

type Definition struct {
	Image          string   `json:"image"`
	Command        []string `json:"command"`
	Network        bool     `json:"network,omitempty"`
	MemoryMiB      int      `json:"memory_mib,omitempty"`
	Pids           int      `json:"pids,omitempty"`
	CPUs           int      `json:"cpus,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
	Caches         []string `json:"caches,omitempty"`
}

type Set map[string]Definition

type ImageResolver func(ctx context.Context, reference string) (string, error)

func Approve(ctx context.Context, data []byte, resolve ImageResolver) (Set, error) {
	var proposed struct {
		Checks Set `json:"checks"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&proposed); err != nil {
		return nil, fmt.Errorf("checks file: %w", err)
	}
	approved := Set{}
	for name, definition := range proposed.Checks {
		if len(definition.Caches) != 0 {
			return nil, fmt.Errorf("check %q: %s", name, persistentCachesDisabled)
		}
		if definition.Image == "" || strings.HasPrefix(definition.Image, "-") {
			return nil, fmt.Errorf("check %q needs an image reference", name)
		}
		id, err := resolve(ctx, definition.Image)
		if err != nil {
			return nil, fmt.Errorf("check %q image %s: %w", name, definition.Image, err)
		}
		definition.Image = id
		approved[name] = definition.withDefaults()
	}
	return approved, approved.Validate()
}

func InspectImage(ctx context.Context, reference string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, inspectBudget)
	defer cancel()
	out, err := exec.CommandContext(bounded, "podman", "image", "inspect", "--format", "{{.Id}}", "--", reference).Output()
	if err != nil {
		return "", errors.New("it is not a local Podman image; build or pull it first")
	}
	return "sha256:" + strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:"), nil
}

func (s Set) Validate() error {
	if encoded, _ := json.Marshal(s); len(encoded) > SetLimit {
		return fmt.Errorf("the approved checks take %d bytes; keep them under %d", len(encoded), SetLimit)
	}
	for name, definition := range s {
		if !nameShape.MatchString(name) {
			return fmt.Errorf("check name %q must be 1 to 40 lowercase letters, digits, or hyphens", name)
		}
		if err := definition.validate(); err != nil {
			return fmt.Errorf("check %q: %w", name, err)
		}
	}
	return nil
}

func (d Definition) Digest() string {
	encoded, _ := json.Marshal(d)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (d Definition) withDefaults() Definition {
	for _, value := range []struct {
		field    *int
		fallback int
	}{{&d.MemoryMiB, DefaultMemoryMiB}, {&d.Pids, DefaultPids}, {&d.CPUs, DefaultCPUs}, {&d.TimeoutSeconds, DefaultTimeoutSeconds}} {
		if *value.field == 0 {
			*value.field = value.fallback
		}
	}
	return d
}

func (d Definition) validate() error {
	if !imageIDShape.MatchString(d.Image) {
		return fmt.Errorf("image %q is not an approved image ID", d.Image)
	}
	if len(d.Command) == 0 || len(d.Command) > commandLimit || d.Command[0] == "" || slices.ContainsFunc(d.Command, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
		return fmt.Errorf("command must be 1 to %d arguments with a non-empty entrypoint", commandLimit)
	}
	if d.MemoryMiB <= 0 || d.Pids <= 0 || d.CPUs <= 0 || d.TimeoutSeconds <= 0 || int64(d.TimeoutSeconds) > int64((1<<63-1)/time.Second)-1 {
		return errors.New("memory_mib, pids, cpus, and timeout_seconds must be positive and timeout_seconds must fit a duration")
	}
	if d.MemoryMiB > MaxMemoryMiB || d.CPUs > MaxCPUs {
		return fmt.Errorf("checks are limited to %d MiB of memory and %d CPUs", MaxMemoryMiB, MaxCPUs)
	}
	for _, cache := range d.Caches {
		if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache || strings.ContainsAny(cache, ":,") || cache == "/" || slices.ContainsFunc(reservedRoot, func(root string) bool { return cache == root || strings.HasPrefix(cache, root+"/") }) {
			return fmt.Errorf("cache %q must be a clean absolute path outside system paths, /src, and /out", cache)
		}
	}
	return nil
}
