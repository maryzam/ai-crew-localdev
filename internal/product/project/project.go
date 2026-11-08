package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	Dir            = ".ai-crew"
	Containerfile  = "Containerfile"
	BranchPrefix   = "ai/"
	profileLimit   = 64 << 10
	containerStart = "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\n"
)

var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

type Profile struct {
	Project string   `json:"project"`
	Caches  []string `json:"caches,omitempty"`
}

type Checkout struct {
	Root    string
	ID      string
	Profile Profile
}

func Root(dir string) (string, error) {
	current, err := filepath.Abs(dir)
	if err == nil {
		current, err = filepath.EvalSymlinks(current)
	}
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			if strings.Contains(current, ":") {
				return "", fmt.Errorf("checkout path %s must not contain ':'", current)
			}
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("%s is not inside a git checkout", dir)
		}
		current = parent
	}
}

func Init(dir string, withContainerfile bool) (Checkout, error) {
	checkout, err := locate(dir)
	if err != nil {
		return Checkout{}, err
	}
	checkout.Profile = Profile{Project: sanitize(filepath.Base(checkout.Root))}
	path, err := checkout.profilePath()
	if err != nil {
		return Checkout{}, err
	}
	if _, err := os.Lstat(path); err == nil {
		return Checkout{}, fmt.Errorf("this checkout already has a profile at %s", path)
	}
	data, _ := json.MarshalIndent(checkout.Profile, "", "  ")
	if err := securefile.WriteOwnerOnly(path, append(data, '\n')); err != nil {
		return Checkout{}, err
	}
	if withContainerfile {
		return checkout, writeContainerfile(checkout.Root)
	}
	return checkout, nil
}

func Load(dir string) (Checkout, error) {
	checkout, err := locate(dir)
	if err != nil {
		return Checkout{}, err
	}
	path, err := checkout.profilePath()
	if err != nil {
		return Checkout{}, err
	}
	data, err := securefile.ReadOwnerOnly(path, profileLimit)
	if errors.Is(err, os.ErrNotExist) {
		return Checkout{}, errors.New("this checkout has no AI Crew profile; run 'ai init' first")
	}
	if err != nil {
		return Checkout{}, fmt.Errorf("project profile %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &checkout.Profile); err != nil {
		return Checkout{}, fmt.Errorf("project profile %s: %w", path, err)
	}
	return checkout, checkout.Profile.validate()
}

func locate(dir string) (Checkout, error) {
	root, err := Root(dir)
	if err != nil {
		return Checkout{}, err
	}
	digest := sha256.Sum256([]byte(root))
	return Checkout{Root: root, ID: hex.EncodeToString(digest[:6])}, nil
}

func (c Checkout) profilePath() (string, error) {
	config, err := paths.Config()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(config, "projects")
	for _, private := range []string{config, dir} {
		if err := securefile.EnsureOwnerOnlyDir(private); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, c.ID+".json"), nil
}

func (p Profile) validate() error {
	if !nameShape.MatchString(p.Project) {
		return fmt.Errorf("project %q must be 1 to 40 lowercase letters, digits, or hyphens", p.Project)
	}
	for _, cache := range p.Caches {
		if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache || strings.Contains(cache, ":") {
			return fmt.Errorf("cache %q must be a clean absolute container path", cache)
		}
	}
	return nil
}

func (c Checkout) ContainerfilePath() (string, bool) {
	path := filepath.Join(c.Root, Dir, Containerfile)
	info, err := os.Lstat(path)
	return path, err == nil && info.Mode().IsRegular()
}

func writeContainerfile(root string) error {
	dir := filepath.Join(root, Dir)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s must be a directory", dir)
	}
	file, err := os.OpenFile(filepath.Join(dir, Containerfile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.WriteString(containerStart + "\n")
	return errors.Join(err, file.Close())
}

func sanitize(name string) string {
	name = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(name) > 40 {
		name = strings.Trim(name[:40], "-")
	}
	if name == "" {
		return "project"
	}
	return name
}
