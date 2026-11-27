package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const checkReplyLimit = 4096
const checkRequestBudget = 20 * time.Second

var checkSHA = regexp.MustCompile("^[a-f0-9]{40}$")
var checkRunnerSHA = regexp.MustCompile("^[a-f0-9]{64}$")
var checkRunID = regexp.MustCompile("^check-[0-9]{4}-[0-9]{6}-[0-9]+$")
var checkDiagnostic = regexp.MustCompile("^[A-Za-z0-9_-]{1,120}$")

type checkApproval struct {
	Repository string `json:"repository"`
	Checkout   string `json:"checkout"`
	Runner     string `json:"runner"`
	RunnerSHA  string `json:"runner_sha256"`
	Artifacts  string `json:"artifacts"`
	SHA        string `json:"sha"`
	Name       string `json:"name"`
}

type checkReply struct {
	RunID      string          `json:"run_id,omitempty"`
	Head       string          `json:"head"`
	State      string          `json:"state"`
	Summary    string          `json:"summary"`
	ExitCode   int             `json:"exit_code"`
	Selection  string          `json:"selection"`
	Diagnostic string          `json:"diagnostic,omitempty"`
	Truncated  bool            `json:"truncated,omitempty"`
	Tests      json.RawMessage `json:"tests,omitempty"`
}

type checkAccess struct {
	daemon *Daemon
	spec   RunSpec
}

func (c checkAccess) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /checks/{name}/{sha}", c.serve)
	mux.HandleFunc("GET /checks/{name}/{sha}/{run}", c.serve)
	mux.HandleFunc("GET /checks/{name}/{sha}/{run}/{diagnostic}", c.serve)
}

func (c checkAccess) serve(w http.ResponseWriter, r *http.Request) {
	name, sha, id, diagnostic := r.PathValue("name"), r.PathValue("sha"), r.PathValue("run"), r.PathValue("diagnostic")
	if name != "jxl" || !checkSHA.MatchString(sha) || (id != "" && !checkRunID.MatchString(id)) || (diagnostic != "" && !checkDiagnostic.MatchString(diagnostic)) {
		http.Error(w, "invalid named check, SHA, run ID or diagnostic", http.StatusBadRequest)
		return
	}
	approval, err := c.approval(name, sha)
	if err != nil {
		http.Error(w, "no host approval for this repository, check and SHA", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), checkRequestBudget)
	defer cancel()
	if err := approval.checkIsolation(ctx, c.daemon.configDir); err != nil {
		http.Error(w, "host could not verify check path isolation", http.StatusForbidden)
		return
	}
	var reply checkReply
	if id == "" {
		reply, err = c.daemon.checkLaunches.request(ctx, approval, func() error {
			return c.daemon.audit.charged(c.spec.Run, "checks.start_authorized", map[string]string{"check": name, "sha": sha})
		})
	} else {
		reply, err = approval.read(ctx, id, diagnostic)
	}
	if err != nil {
		http.Error(w, "host check could not return evidence for the approved revision", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encodeCheckReply(reply))
}

type checkScope struct {
	checkout string
	name     string
	sha      string
}

type checkLaunches struct {
	mu      sync.Mutex
	entries map[checkScope]*checkLaunch
}

type checkLaunch struct {
	gate  chan struct{}
	runID string
}

func (l *checkLaunches) request(ctx context.Context, approval checkApproval, authorize func() error) (checkReply, error) {
	scope := checkScope{checkout: approval.Checkout, name: approval.Name, sha: approval.SHA}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[checkScope]*checkLaunch)
	}
	launch := l.entries[scope]
	if launch == nil {
		launch = &checkLaunch{gate: make(chan struct{}, 1)}
		l.entries[scope] = launch
	}
	l.mu.Unlock()
	select {
	case launch.gate <- struct{}{}:
		defer func() { <-launch.gate }()
	case <-ctx.Done():
		return checkReply{}, ctx.Err()
	}
	if launch.runID != "" {
		current, err := approval.read(ctx, launch.runID, "")
		if err != nil || (current.State != "complete" && current.State != "incomplete") {
			return current, err
		}
		launch.runID = ""
	}
	if err := authorize(); err != nil {
		return checkReply{}, err
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkRequestBudget)
	defer cancel()
	reply, err := approval.start(runCtx)
	if err == nil && (reply.State == "running" || reply.State == "starting" || reply.State == "finalizing") {
		launch.runID = reply.RunID
	}
	return reply, err
}

func (c checkAccess) approval(name, sha string) (checkApproval, error) {
	approvals, err := loadCheckApprovals(c.daemon.configDir)
	if err != nil {
		return checkApproval{}, err
	}
	var match *checkApproval
	for _, approved := range approvals {
		if c.spec.Repository == "" || approved.Repository != c.spec.Repository || approved.Name != name || approved.SHA != sha {
			continue
		}
		if match != nil {
			return checkApproval{}, errors.New("check approval must be unique")
		}
		match = &approved
	}
	if match == nil {
		return checkApproval{}, errors.New("check not approved")
	}
	return *match, nil
}

func loadCheckApprovals(configDir string) ([]checkApproval, error) {
	raw, err := securefile.ReadOwnerOnly(filepath.Join(configDir, "checks.json"), 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var approvals []checkApproval
	err = json.Unmarshal(raw, &approvals)
	return approvals, err
}

func CheckTaskCheckout(ctx context.Context, checkout string) error {
	config, err := paths.Config()
	if err != nil {
		return err
	}
	approvals, err := loadCheckApprovals(config)
	if err != nil || len(approvals) == 0 {
		return err
	}
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return err
	}
	config, err = filepath.EvalSymlinks(config)
	if err != nil {
		return err
	}
	mounts, err := dockerCheckMounts(ctx)
	if err != nil {
		return err
	}
	for _, approval := range approvals {
		protected, err := approval.protectedPaths(ctx, mounts)
		if err != nil {
			return err
		}
		for _, path := range append(protected, config) {
			if pathContains(path, root) || pathContains(root, path) {
				return errors.New("task checkout overlaps host-only named check paths")
			}
		}
	}
	return nil
}

func (a checkApproval) protectedPaths(ctx context.Context, mounts []byte) ([]string, error) {
	paths := []string{a.Checkout, filepath.Dir(a.Runner), a.Artifacts}
	if !filepath.IsAbs(a.Runner) || pathContains(a.Checkout, a.Runner) || pathContains(filepath.Dir(a.Runner), a.Checkout) {
		return nil, errors.New("runner must be installed outside the approved checkout")
	}
	if !checkRunnerSHA.MatchString(a.RunnerSHA) || securefile.RequireOwnerOnlyDir(filepath.Dir(a.Runner)) != nil {
		return nil, errors.New("named runner must be pinned in a private directory")
	}
	digest, err := securefile.HashOwnerOnly(a.Runner, 4<<20)
	if err != nil || digest != a.RunnerSHA {
		return nil, errors.New("named runner differs from its approved SHA-256")
	}
	for _, path := range append(paths, a.Runner) {
		resolved, err := filepath.EvalSymlinks(path)
		if !filepath.IsAbs(path) || err != nil || resolved != path {
			return nil, errors.New("use canonical host paths for isolated checks")
		}
	}
	metadata, err := boundedCheckCommand(ctx, a.Checkout, checkReplyLimit, "git", "rev-parse", "--path-format=absolute", "--git-common-dir", "--absolute-git-dir")
	if err != nil {
		return nil, errors.New("could not locate approved checkout metadata")
	}
	for _, path := range strings.Split(strings.TrimSpace(string(metadata)), "\n") {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || !filepath.IsAbs(resolved) {
			return nil, errors.New("could not resolve approved checkout metadata")
		}
		paths = append(paths, resolved)
	}
	dockerPaths, err := protectedDockerPaths(mounts, a.Artifacts, filepath.Dir(a.Runner))
	if err != nil {
		return nil, err
	}
	return append(paths, dockerPaths...), nil
}

func dockerCheckMounts(ctx context.Context) ([]byte, error) {
	mounts, err := boundedCheckCommand(ctx, "", 64<<10, "docker", "inspect", "--format", "{{json .Mounts}}", "krita-revive-env")
	if err != nil {
		return nil, errors.New("could not verify Docker check mounts")
	}
	return mounts, nil
}

func (a checkApproval) checkIsolation(ctx context.Context, config string) error {
	config, err := filepath.EvalSymlinks(config)
	if err != nil {
		return err
	}
	mounts, err := dockerCheckMounts(ctx)
	if err != nil {
		return err
	}
	paths, err := a.protectedPaths(ctx, mounts)
	if err != nil {
		return err
	}
	listed, err := boundedCheckCommand(ctx, "", 64<<10, "podman", "ps", "--quiet", "--no-trunc")
	if err != nil {
		return err
	}
	ids := strings.Fields(string(listed))
	if len(ids) == 0 {
		return errors.New("no task container could be verified")
	}
	args := append([]string{"container", "inspect", "--format", "{{json .Mounts}}", "--"}, ids...)
	mounted, err := boundedCheckCommand(ctx, "", 1<<20, "podman", args...)
	if err != nil {
		return err
	}
	if lines := bytes.Split(bytes.TrimSpace(mounted), []byte("\n")); len(lines) != len(ids) {
		return errors.New("could not account for container mounts")
	} else {
		for _, line := range lines {
			if err := verifyCheckMounts(line, append(paths, config)); err != nil {
				return err
			}
		}
	}
	return nil
}

func protectedDockerPaths(raw []byte, approved, runnerDir string) ([]string, error) {
	var mounts []struct {
		Source, Destination string
		RW                  bool
	}
	if err := json.Unmarshal(raw, &mounts); err != nil {
		return nil, err
	}
	const persistent = "/home/appimage/persistent"
	artifactTarget := filepath.Join(persistent, "runs", "okbro-check")
	var protected []string
	matching := 0
	runnerTargets := map[string]int{}
	for index, mount := range mounts {
		if !filepath.IsAbs(mount.Destination) {
			return nil, errors.New("could not resolve a Docker mount destination")
		}
		if mount.Destination != persistent &&
			(pathContains(artifactTarget, mount.Destination) || pathContains(mount.Destination, artifactTarget)) {
			return nil, errors.New("nested Docker mount overlaps the check artifact root")
		}
		if mount.Source == "" {
			continue
		}
		source, err := filepath.EvalSymlinks(mount.Source)
		if err != nil || !filepath.IsAbs(source) {
			return nil, errors.New("could not resolve a Docker check mount")
		}
		protected = append(protected, source)
		if mount.RW && (pathContains(source, runnerDir) || pathContains(runnerDir, source)) {
			return nil, errors.New("trusted runner is reachable through a writable Docker mount")
		}
		if pathContains(source, runnerDir) {
			rel, _ := filepath.Rel(source, runnerDir)
			runnerTargets[filepath.Join(mount.Destination, rel)] = index
		}
		if mount.Destination == persistent {
			root, err := filepath.EvalSymlinks(filepath.Join(source, "runs", "okbro-check"))
			if err != nil || root != approved {
				return nil, errors.New("approved artifact root differs from the Docker runner")
			}
			matching++
		}
	}
	if matching != 1 {
		return nil, errors.New("runner artifact root is ambiguous")
	}
	if len(runnerTargets) == 0 {
		return nil, errors.New("trusted runner tools must be mounted read-only into Docker")
	}
	for target, runnerMount := range runnerTargets {
		mountRoot := mounts[runnerMount].Destination
		for index, mount := range mounts {
			destination := mount.Destination
			if index != runnerMount && pathContains(mountRoot, destination) &&
				(pathContains(target, destination) || pathContains(destination, target)) {
				return nil, errors.New("nested Docker mount overlaps trusted runner tools")
			}
		}
	}
	return protected, nil
}

func verifyCheckMounts(raw []byte, protected []string) error {
	var mounts []struct{ Source string }
	if err := json.Unmarshal(raw, &mounts); err != nil {
		return err
	}
	for _, m := range mounts {
		if m.Source == "" {
			continue
		}
		source, err := filepath.EvalSymlinks(m.Source)
		if err != nil {
			return err
		}
		for _, path := range protected {
			if pathContains(path, source) || pathContains(source, path) {
				return errors.New("task container mount overlaps a protected check path")
			}
		}
	}
	return nil
}

func pathContains(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (a checkApproval) start(ctx context.Context) (checkReply, error) {
	head, err := boundedCheckCommand(ctx, a.Checkout, 100, "git", "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != a.SHA {
		return checkReply{}, errors.New("approved revision is unavailable")
	}
	status, err := boundedCheckCommand(ctx, a.Checkout, checkReplyLimit, "git", "--no-optional-locks", "status", "--porcelain")
	if err != nil || len(status) != 0 {
		return checkReply{}, errors.New("approved checkout must be clean")
	}
	return a.run(ctx, "", "", []string{"check", a.Name, "--detach", "--json", "--expected-head", a.SHA})
}

func (a checkApproval) read(ctx context.Context, run, diagnostic string) (checkReply, error) {
	args := []string{"status", run, "--json"}
	if diagnostic != "" {
		args = []string{"excerpt", run, diagnostic, "--json"}
	}
	return a.run(ctx, run, diagnostic, args)
}

func (a checkApproval) run(ctx context.Context, run, diagnostic string, args []string) (checkReply, error) {
	output, err := boundedCheckCommand(ctx, a.Checkout, checkReplyLimit, a.Runner, args...)
	var exited *exec.ExitError
	if err != nil && (!errors.As(err, &exited) || exited.ExitCode() < 0 || exited.ExitCode() > 2) {
		return checkReply{}, err
	}
	var reply checkReply
	var evidence struct {
		checkReply
		Job   string `json:"job"`
		Dirty *bool  `json:"dirty"`
	}
	if err := json.Unmarshal(output, &evidence); err != nil {
		return reply, err
	}
	reply = evidence.checkReply
	if evidence.Job != "check" || evidence.Dirty == nil || *evidence.Dirty || !checkRunID.MatchString(reply.RunID) || (run != "" && reply.RunID != run) || reply.Head != a.SHA || reply.Selection != a.Name {
		return checkReply{}, errors.New("runner evidence does not match the approved check")
	}
	reply.Diagnostic = diagnostic
	for _, path := range []string{a.Checkout, a.Artifacts, "/home/appimage/persistent"} {
		reply.Summary = strings.ReplaceAll(reply.Summary, path, "[host path]")
	}
	return reply, nil
}

func boundedCheckCommand(ctx context.Context, dir string, limit int, command string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	var output checkOutput
	output.remaining = limit
	cmd.Stdout = &output
	err := cmd.Run()
	if output.overflow {
		return nil, errors.New("host check response exceeded its size limit")
	}
	return output.Bytes(), err
}

type checkOutput struct {
	bytes.Buffer
	remaining int
	overflow  bool
}

func (o *checkOutput) Write(p []byte) (int, error) {
	if len(p) > o.remaining {
		o.overflow = true
		return 0, errors.New("host check output exceeded limit")
	}
	o.remaining -= len(p)
	return o.Buffer.Write(p)
}

func encodeCheckReply(reply checkReply) []byte {
	raw, _ := json.Marshal(reply)
	if len(raw) < checkReplyLimit {
		return append(raw, '\n')
	}
	reply.Truncated = true
	summary := []rune(reply.Summary)
	reply.Summary = ""
	raw, _ = json.Marshal(reply)
	if len(raw) >= checkReplyLimit {
		reply.Tests = nil
		raw, _ = json.Marshal(reply)
	}
	best := raw
	low, high := 0, len(summary)
	for low <= high {
		mid := (low + high) / 2
		reply.Summary = string(summary[:mid])
		raw, _ = json.Marshal(reply)
		if len(raw) < checkReplyLimit {
			best = raw
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return append(best, '\n')
}
