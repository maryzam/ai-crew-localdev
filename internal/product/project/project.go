package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/awssts"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

const (
	Dir            = ".ai-crew"
	Containerfile  = "Containerfile"
	ChecksFile     = "checks.json"
	BranchPrefix   = "ai/"
	profileLimit   = 64 << 10
	fileLimit      = 64 << 10
	containerStart = "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\n"
)

var (
	hostLoginState      = []string{".ssh", ".aws", ".gnupg", ".claude", ".codex", filepath.Join(".config", "gh")}
	relocatedLoginState = []string{"GH_CONFIG_DIR", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GNUPGHOME", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"}
)

func hostLoginPaths(home string) []string {
	var located []string
	for _, name := range hostLoginState {
		located = append(located, filepath.Join(home, name))
	}
	if config := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(config) {
		located = append(located, filepath.Join(config, "gh"))
	}
	for _, variable := range relocatedLoginState {
		if path, err := filepath.Abs(os.Getenv(variable)); err == nil && os.Getenv(variable) != "" {
			located = append(located, path)
		}
	}
	return located
}

var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

type Profile struct {
	Project             string     `json:"project"`
	Repository          string     `json:"repository,omitempty"`
	GitHubUser          string     `json:"github_user,omitempty"`
	AWSRole             string     `json:"aws_role,omitempty"`
	AWSProfile          string     `json:"aws_profile,omitempty"`
	AWSRegion           string     `json:"aws_region,omitempty"`
	Caches              []string   `json:"caches,omitempty"`
	ContainerfileSHA256 string     `json:"containerfile_sha256,omitempty"`
	Checks              checks.Set `json:"checks,omitempty"`
	ChecksSHA256        string     `json:"checks_sha256,omitempty"`
}

type Checkout struct {
	Root          string
	ID            string
	Profile       Profile
	Containerfile []byte
}

type InitOptions struct {
	ApproveContainerfile bool
	ApproveChecks        bool
	Repository           string
	GitHubUser           *string
	AWSRole              string
	AWSProfile           string
	AWSRegion            string
	Caches               []string
}

func (o InitOptions) changesProfile() bool {
	return o.ApproveContainerfile || o.ApproveChecks || o.Repository != "" || o.GitHubUser != nil || o.AWSRole != "" || o.AWSProfile != "" || o.AWSRegion != "" || len(o.Caches) > 0
}

func Init(dir string, options InitOptions) (Checkout, error) {
	root, err := gitRoot(dir)
	if err != nil {
		return Checkout{}, err
	}
	if err := refuseHostState(root); err != nil {
		return Checkout{}, err
	}
	checkout := at(root)
	path, err := checkout.profilePath()
	if err != nil {
		return Checkout{}, err
	}
	existing, err := checkout.readProfile(path)
	switch {
	case err == nil && !options.changesProfile():
		return Checkout{}, fmt.Errorf("this checkout already has a profile at %s", path)
	case err == nil:
		checkout.Profile = existing
	case errors.Is(err, os.ErrNotExist):
		checkout.Profile = Profile{Project: sanitize(filepath.Base(root))}
	default:
		return Checkout{}, err
	}
	for _, change := range []struct {
		given string
		field *string
	}{{options.Repository, &checkout.Profile.Repository}, {options.AWSRole, &checkout.Profile.AWSRole}, {options.AWSProfile, &checkout.Profile.AWSProfile}, {options.AWSRegion, &checkout.Profile.AWSRegion}} {
		if change.given != "" {
			*change.field = change.given
		}
	}
	if len(options.Caches) > 0 {
		checkout.Profile.Caches = options.Caches
	}
	if options.GitHubUser != nil {
		checkout.Profile.GitHubUser = *options.GitHubUser
	}
	if err := checkout.Profile.validate(); err != nil {
		return Checkout{}, err
	}
	if options.ApproveContainerfile {
		if err := writeContainerfile(root); err != nil {
			return Checkout{}, err
		}
		content, err := readProjectFile(root, Containerfile)
		if err != nil {
			return Checkout{}, err
		}
		digest := sha256.Sum256(content)
		checkout.Profile.ContainerfileSHA256 = hex.EncodeToString(digest[:])
	}
	if options.ApproveChecks {
		if err := checkout.approveChecks(); err != nil {
			return Checkout{}, err
		}
	}
	data, _ := json.MarshalIndent(checkout.Profile, "", "  ")
	if len(data) >= profileLimit {
		return Checkout{}, fmt.Errorf("the profile would take %d bytes, more than the %d that 'ai up' reads; the previous profile is unchanged", len(data), profileLimit)
	}
	return checkout, securefile.WriteOwnerOnly(path, append(data, '\n'))
}

func Load(dir string) (Checkout, error) {
	current, err := resolve(dir)
	if err != nil {
		return Checkout{}, err
	}
	for {
		checkout := at(current)
		path, err := checkout.profilePath()
		if err != nil {
			return Checkout{}, err
		}
		profile, err := checkout.readProfile(path)
		if err == nil {
			if err := refuseHostState(current); err != nil {
				return Checkout{}, err
			}
			checkout.Profile = profile
			err := errors.Join(checkout.verifyContainerfile(), checkout.verifyChecks())
			return checkout, err
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Checkout{}, err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return Checkout{}, errors.New("this checkout has no AI Crew profile; run 'ai init' at its root first")
		}
		current = parent
	}
}

func gitRoot(dir string) (string, error) {
	current, err := resolve(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("%s is not inside a git checkout", dir)
		}
		current = parent
	}
}

func refuseHostState(root string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	if contains(root, home) {
		return fmt.Errorf("%s contains your home directory and cannot be mounted as a project", root)
	}
	for _, hostState := range []func() (string, error){paths.Config, paths.Data, paths.Runtime} {
		dir, err := hostState()
		if err != nil {
			return err
		}
		if overlaps(root, dir) {
			return fmt.Errorf("%s overlaps AI Crew host state at %s and cannot be mounted as a project", root, dir)
		}
	}
	for _, login := range hostLoginPaths(home) {
		if overlaps(root, login) {
			return fmt.Errorf("%s overlaps host login state at %s and cannot be mounted as a project", root, login)
		}
	}
	return refuseEnclosingCheckout(root)
}

func refuseEnclosingCheckout(root string) error {
	for dir := filepath.Dir(root); ; dir = filepath.Dir(dir) {
		path, err := at(dir).profilePath()
		if err != nil {
			return err
		}
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s is inside the AI Crew checkout %s, whose agent can replace it; use a clone or worktree outside that checkout", root, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

func overlaps(a, b string) bool {
	return contains(a, b) || contains(b, a)
}

func contains(outer, inner string) bool {
	relative, err := filepath.Rel(existing(outer), existing(inner))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func existing(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func resolve(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(absolute)
}

func at(root string) Checkout {
	digest := sha256.Sum256([]byte(root))
	return Checkout{Root: root, ID: hex.EncodeToString(digest[:6])}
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

func (c Checkout) readProfile(path string) (Profile, error) {
	var profile Profile
	data, err := securefile.ReadOwnerOnly(path, profileLimit)
	if err != nil {
		return profile, err
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		return profile, fmt.Errorf("project profile %s: %w", path, err)
	}
	if strings.Contains(c.Root, ":") {
		return profile, fmt.Errorf("checkout path %s must not contain ':'", c.Root)
	}
	return profile, profile.validate()
}

func (c *Checkout) verifyContainerfile() error {
	content, err := readProjectFile(c.Root, Containerfile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	digest := sha256.Sum256(content)
	if c.Profile.ContainerfileSHA256 != hex.EncodeToString(digest[:]) {
		return fmt.Errorf("%s is not the approved project Containerfile; review it and run 'ai init --containerfile' to approve it", filepath.Join(c.Root, Dir, Containerfile))
	}
	c.Containerfile = content
	return nil
}

func (c *Checkout) approveChecks() error {
	content, err := readProjectFile(c.Root, ChecksFile)
	if errors.Is(err, os.ErrNotExist) {
		c.Profile.Checks, c.Profile.ChecksSHA256 = nil, ""
		return nil
	}
	if err != nil {
		return err
	}
	approved, err := checks.Approve(context.Background(), content, checks.InspectImage)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(content)
	c.Profile.Checks, c.Profile.ChecksSHA256 = approved, hex.EncodeToString(digest[:])
	return nil
}

func (c Checkout) verifyChecks() error {
	content, err := readProjectFile(c.Root, ChecksFile)
	found := ""
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		digest := sha256.Sum256(content)
		found = hex.EncodeToString(digest[:])
	}
	if found != c.Profile.ChecksSHA256 {
		return fmt.Errorf("%s is not the approved check list; review it and run 'ai init --checks' to approve it", filepath.Join(c.Root, Dir, ChecksFile))
	}
	return nil
}

func (p Profile) validate() error {
	if p.GitHubUser != "" {
		if err := errors.Join(github.ValidateUser(p.GitHubUser), github.ValidateRepository(p.Repository)); err != nil {
			return err
		}
	}
	if !nameShape.MatchString(p.Project) {
		return fmt.Errorf("project %q must be 1 to 40 lowercase letters, digits, or hyphens", p.Project)
	}
	for _, check := range []struct {
		value    string
		validate func(string) error
	}{{p.Repository, github.ValidateRepository}, {p.AWSRole, awssts.ValidateRole}, {p.AWSProfile, awssts.ValidateProfile}, {p.AWSRegion, awssts.ValidateRegion}} {
		if check.value != "" {
			if err := check.validate(check.value); err != nil {
				return err
			}
		}
	}
	if p.AWSRole == "" && (p.AWSProfile != "" || p.AWSRegion != "") {
		return errors.New("an AWS profile or region needs an AWS role; set it with 'ai init --aws-role <role ARN>'")
	}
	for _, cache := range p.Caches {
		if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache || strings.Contains(cache, ":") || reserved(cache) {
			return fmt.Errorf("cache %q must be a clean absolute container path outside system and AI Crew paths", cache)
		}
	}
	return p.Checks.Validate()
}

func reserved(path string) bool {
	if path == "/" {
		return true
	}
	for _, prefix := range []string{"/etc", "/usr", "/run", "/agent-home", "/workspaces", "/proc", "/sys", "/dev"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func openProjectFile(root, name string, flags int) (*os.File, error) {
	path := filepath.Join(root, Dir, name)
	dir, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Dir(path), Err: err}
	}
	defer func() { _ = unix.Close(dir) }()
	fd, err := unix.Openat(dir, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readProjectFile(root, name string) ([]byte, error) {
	file, err := openProjectFile(root, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > fileLimit {
		return nil, fmt.Errorf("%s must be a regular file of at most %d bytes", file.Name(), fileLimit)
	}
	return io.ReadAll(io.LimitReader(file, fileLimit))
}

func writeContainerfile(root string) error {
	if err := os.Mkdir(filepath.Join(root, Dir), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	file, err := openProjectFile(root, Containerfile, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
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
