package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	Dir            = ".ai-crew"
	profileFile    = "project.json"
	Containerfile  = "Containerfile"
	DefaultPrefix  = "ai/"
	profileLimit   = 64 << 10
	containerStart = "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\n"
)

var (
	nameShape       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	repositoryShape = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	remoteShape     = regexp.MustCompile(`github\.com[:/]([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(\.git)?/?$`)
)

type Profile struct {
	Project      string   `json:"project"`
	Repository   string   `json:"repository,omitempty"`
	BranchPrefix string   `json:"branch_prefix"`
	Caches       []string `json:"caches,omitempty"`
}

type Checkout struct {
	Root    string
	Profile Profile
}

func Root(dir string) (string, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("%s is not inside a git checkout", dir)
	}
	return filepath.EvalSymlinks(strings.TrimSpace(string(out)))
}

func Init(dir string, withContainerfile bool) (Checkout, error) {
	root, err := Root(dir)
	if err != nil {
		return Checkout{}, err
	}
	profile := Profile{Project: sanitize(filepath.Base(root)), BranchPrefix: DefaultPrefix}
	if remote, err := exec.Command("git", "-C", root, "remote", "get-url", "origin").Output(); err == nil {
		if match := remoteShape.FindStringSubmatch(strings.TrimSpace(string(remote))); match != nil {
			profile.Repository = match[1]
		}
	}
	if err := os.MkdirAll(filepath.Join(root, Dir), 0o755); err != nil {
		return Checkout{}, err
	}
	data, _ := json.MarshalIndent(profile, "", "  ")
	if err := writeNew(filepath.Join(root, Dir, profileFile), append(data, '\n')); err != nil {
		return Checkout{}, err
	}
	if withContainerfile {
		if err := writeNew(filepath.Join(root, Dir, Containerfile), []byte(containerStart+"\n")); err != nil {
			return Checkout{}, err
		}
	}
	return Checkout{Root: root, Profile: profile}, nil
}

func Load(dir string) (Checkout, error) {
	root, err := Root(dir)
	if err != nil {
		return Checkout{}, err
	}
	path := filepath.Join(root, Dir, profileFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Checkout{}, errors.New("this checkout has no AI Crew profile; run 'ai init' first")
	}
	if err != nil || len(data) > profileLimit {
		return Checkout{}, fmt.Errorf("read %s: %v", path, err)
	}
	var profile Profile
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return Checkout{}, fmt.Errorf("%s: %w", path, err)
	}
	return Checkout{Root: root, Profile: profile}, profile.validate()
}

func (p Profile) validate() error {
	if !nameShape.MatchString(p.Project) {
		return fmt.Errorf("project %q must be 1 to 40 lowercase letters, digits, or hyphens", p.Project)
	}
	if p.Repository != "" && !repositoryShape.MatchString(p.Repository) {
		return fmt.Errorf("repository %q must be owner/name", p.Repository)
	}
	if !strings.HasSuffix(p.BranchPrefix, "/") || strings.ContainsAny(p.BranchPrefix, " ~^:?*[\\") {
		return fmt.Errorf("branch prefix %q must be a ref prefix ending in /", p.BranchPrefix)
	}
	for _, cache := range p.Caches {
		if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache {
			return fmt.Errorf("cache %q must be a clean absolute container path", cache)
		}
	}
	return nil
}

func (c Checkout) ContainerfilePath() (string, bool) {
	path := filepath.Join(c.Root, Dir, Containerfile)
	info, err := os.Stat(path)
	return path, err == nil && info.Mode().IsRegular()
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

func writeNew(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists", path)
	}
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}
