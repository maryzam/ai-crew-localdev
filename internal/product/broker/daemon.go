package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	ControlSocketName = "broker.sock"
	specLimit         = 64 << 10
	bindBudget        = 2 * time.Minute
	inspectBudget     = 10 * time.Second
)

var defaultUpstreams = map[string]string{"claude": "https://api.anthropic.com", "codex": "https://chatgpt.com"}

type Registration struct {
	SocketDir string `json:"socket_dir"`
}

func Placeholder(agent string) string {
	if agent == "claude" {
		return "sk-ant-oat01-ai-crew-placeholder-not-a-credential"
	}
	return "ai-crew-" + agent + "-placeholder-not-a-credential"
}

type Daemon struct {
	registry   agents.Registry
	root       *evidence.Root
	audit      *audit
	runtimeDir string
	configDir  string
	stateDir   string
	upstreams  map[string]*url.URL
	mu         sync.Mutex
	runs       map[string]*runServer
	stopping   bool
	codexMu    sync.Mutex
	codex      *modelproxy.CodexAuthSource
}

func New(registry agents.Registry) (*Daemon, error) {
	runtimeDir, err := paths.Runtime()
	if err != nil {
		return nil, err
	}
	configDir, err := paths.Config()
	if err != nil {
		return nil, err
	}
	data, err := paths.Data()
	if err != nil {
		return nil, err
	}
	evidencePath, err := paths.Evidence()
	if err != nil {
		return nil, err
	}
	root, err := evidence.Open(evidencePath)
	if err != nil {
		return nil, err
	}
	d := &Daemon{registry: registry, root: root, audit: &audit{root: root}, runtimeDir: runtimeDir, configDir: configDir, stateDir: filepath.Join(data, "broker"), upstreams: map[string]*url.URL{}, runs: map[string]*runServer{}}
	for agent, origin := range defaultUpstreams {
		if override := os.Getenv("AI_CREW_" + strings.ToUpper(agent) + "_UPSTREAM"); override != "" {
			origin = override
		}
		if d.upstreams[agent], err = url.Parse(origin); err != nil {
			return nil, fmt.Errorf("%s upstream: %w", agent, err)
		}
	}
	for _, dir := range []string{data, d.stateDir, runtimeDir} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (d *Daemon) Serve(ctx context.Context) error {
	lock, err := securefile.LockDirectory(d.runtimeDir, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return errors.New("another broker is already running")
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	socket := filepath.Join(d.runtimeDir, ControlSocketName)
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("listen on broker socket: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs", d.handleRegister(true))
	mux.HandleFunc("POST /runs/{run}/attach", d.handleRegister(false))
	mux.HandleFunc("POST /runs/{run}/container", d.handleContainer)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		d.closeAll()
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	err = server.Shutdown(shutdown)
	if errors.Is(err, context.DeadlineExceeded) {
		err = server.Close()
	}
	<-served
	d.closeAll()
	return err
}

func (d *Daemon) handleRegister(create bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var spec RunSpec
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, specLimit)).Decode(&spec); err != nil {
			http.Error(w, "invalid run spec: "+err.Error(), http.StatusBadRequest)
			return
		}
		if !create && r.PathValue("run") != spec.Run {
			http.Error(w, "run spec does not name the run being attached", http.StatusBadRequest)
			return
		}
		registration, status, err := d.register(spec, create)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(registration)
	}
}

func (d *Daemon) register(spec RunSpec, create bool) (Registration, int, error) {
	for agent := range spec.Agents {
		if _, ok := d.registry.Find(agent); !ok {
			return Registration{}, http.StatusBadRequest, fmt.Errorf("unsupported agent %q", agent)
		}
	}
	dir, err := d.socketDir(spec)
	if err != nil {
		return Registration{}, http.StatusBadRequest, err
	}
	evidenceDir, err := d.root.RunDir(spec.Run)
	if err != nil {
		return Registration{}, http.StatusBadRequest, err
	}
	var seen observation
	if !create {
		seen = d.observe(evidenceDir)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopping {
		return Registration{}, http.StatusServiceUnavailable, errors.New("the broker is stopping")
	}
	if existing, ok := d.runs[spec.Run]; ok {
		if create {
			return Registration{}, http.StatusConflict, fmt.Errorf("run %s already exists; a new run needs a new ID", spec.Run)
		}
		if !reflect.DeepEqual(existing.spec, spec) {
			return Registration{}, http.StatusConflict, fmt.Errorf("run %s is bound to a different context", spec.Run)
		}
		return d.registration(existing), 0, nil
	}
	_, err = os.Lstat(evidenceDir)
	switch {
	case !create && errors.Is(err, os.ErrNotExist):
		return Registration{}, http.StatusGone, fmt.Errorf("run %s does not exist; start a new run", spec.Run)
	case !create:
		return d.rebind(spec, dir, evidenceDir, seen)
	case !errors.Is(err, os.ErrNotExist):
		return Registration{}, http.StatusConflict, errors.Join(fmt.Errorf("run %s already exists; a new run needs a new ID", spec.Run), err)
	}
	return d.serve(spec, dir, "run.bound", containerBinding{})
}

type observation struct {
	recorded containerBinding
	current  containerBinding
	running  bool
	err      error
}

func (d *Daemon) observe(evidenceDir string) observation {
	past, err := replay(evidenceDir)
	if err != nil || past.containers != 1 {
		return observation{err: errors.Join(err, errors.New("no single container binding"))}
	}
	current, running, err := inspectContainer(past.container.Container)
	return observation{recorded: past.container, current: current, running: running, err: err}
}

func (d *Daemon) rebind(spec RunSpec, dir, evidenceDir string, seen observation) (Registration, int, error) {
	d.audit.mu.Lock()
	past, err := replay(evidenceDir)
	d.audit.mu.Unlock()
	if err != nil {
		return Registration{}, http.StatusInternalServerError, err
	}
	if past.ended {
		return Registration{}, http.StatusGone, fmt.Errorf("run %s has ended; start a new run", spec.Run)
	}
	reason := past.refusal(spec, d.registry)
	if reason == "" && (seen.err != nil || seen.recorded != past.container) {
		return Registration{}, http.StatusServiceUnavailable, fmt.Errorf("cannot confirm the container of run %s; try again: %v", spec.Run, seen.err)
	}
	if reason == "" && (!seen.running || seen.current != past.container) {
		reason = "container " + past.container.Container + " is no longer the running instance the run was bound to"
	}
	if reason == "" {
		return d.serve(spec, dir, "run.broker_rebound", past.container)
	}
	if err := d.audit.run(spec.Run, "run.ended", map[string]string{"reason": reason, "id": past.container.ID}); err != nil {
		return Registration{}, http.StatusServiceUnavailable, err
	}
	return Registration{}, http.StatusGone, fmt.Errorf("run %s has ended because %s; start a new run", spec.Run, reason)
}

func (d *Daemon) serve(spec RunSpec, dir, event string, container containerBinding) (Registration, int, error) {
	run, err := d.openRun(spec, dir, event)
	if errors.Is(err, ErrAuditStopped) {
		return Registration{}, http.StatusServiceUnavailable, err
	}
	if err != nil {
		return Registration{}, http.StatusInternalServerError, err
	}
	if container.ID != "" {
		d.watch(run, container)
	}
	d.runs[spec.Run] = run
	time.AfterFunc(bindBudget, func() { d.closeUnbound(run) })
	return d.registration(run), 0, nil
}

func (d *Daemon) registration(run *runServer) Registration {
	return Registration{SocketDir: run.dir}
}

func (d *Daemon) handleContainer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Container string `json:"container"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, specLimit)).Decode(&body); err != nil || body.Container == "" || strings.HasPrefix(body.Container, "-") {
		http.Error(w, "invalid container", http.StatusBadRequest)
		return
	}
	current, running, err := inspectContainer(body.Container)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if !running {
		http.Error(w, "container "+body.Container+" is not running", http.StatusConflict)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	server, ok := d.runs[r.PathValue("run")]
	if !ok {
		http.Error(w, "unknown run", http.StatusNotFound)
		return
	}
	if server.container.ID != "" {
		if server.container != current {
			http.Error(w, "run is bound to another container instance than "+body.Container, http.StatusConflict)
		}
		return
	}
	if err := d.audit.run(server.spec.Run, "run.container_bound", current); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	d.watch(server, current)
}

func (d *Daemon) watch(server *runServer, bound containerBinding) {
	server.container = bound
	go func() {
		_ = exec.CommandContext(server.watching, "podman", "wait", bound.ID).Run()
		if server.watching.Err() != nil {
			return
		}
		if current, running, err := inspectContainer(bound.Container); err != nil || (running && current == bound) {
			d.closeServer(server, "run.broker_disconnected", "the container watch failed while the container still runs")
			return
		}
		d.closeServer(server, "run.ended", "container stopped")
	}()
}

func inspectContainer(container string) (containerBinding, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), inspectBudget)
	defer cancel()
	var stderr bytes.Buffer
	inspect := exec.CommandContext(ctx, "podman", "container", "inspect", "--format", "{{.Id}} {{.State.Running}} {{.State.StartedAt.UnixNano}}", "--", container)
	inspect.Stderr = &stderr
	out, err := inspect.Output()
	if err != nil && strings.Contains(stderr.String(), "no such container") {
		return containerBinding{}, false, nil
	}
	fields := strings.Fields(string(out))
	if err != nil || len(fields) != 3 {
		return containerBinding{}, false, fmt.Errorf("inspect container %s: %v %s", container, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return containerBinding{Container: container, ID: fields[0], Started: fields[2]}, fields[1] == "true", nil
}

func (d *Daemon) closeUnbound(server *runServer) {
	d.closeWhere(server, "run.ended", "no container was bound within "+bindBudget.String(), func() bool { return server.container.ID == "" })
}

func (d *Daemon) closeServer(server *runServer, event, reason string) {
	d.closeWhere(server, event, reason, func() bool { return true })
}

func (d *Daemon) closeWhere(server *runServer, event, reason string, still func() bool) {
	d.mu.Lock()
	if d.runs[server.spec.Run] != server || !still() {
		d.mu.Unlock()
		return
	}
	delete(d.runs, server.spec.Run)
	server.detach()
	recorded := d.audit.run(server.spec.Run, event, map[string]string{"reason": reason, "id": server.container.ID})
	d.mu.Unlock()
	if err := errors.Join(recorded, server.drain()); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "close run %s: %v\n", server.spec.Run, err)
	}
}

func (d *Daemon) closeAll() {
	d.mu.Lock()
	d.stopping = true
	servers := make([]*runServer, 0, len(d.runs))
	for _, server := range d.runs {
		servers = append(servers, server)
	}
	d.mu.Unlock()
	for _, server := range servers {
		d.closeServer(server, "run.broker_disconnected", "broker stopped")
	}
}

func (d *Daemon) modelHandler(run, agent string) (http.Handler, string) {
	handler, bound, err := d.buildModelHandler(run, agent)
	if err != nil {
		message := fmt.Sprintf("%s host login is unavailable (%v); run 'ai login %s' and restart the task", agent, err, agent)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { refuseModel(w, http.StatusServiceUnavailable, message) }), "unavailable"
	}
	return handler, bound
}

func (d *Daemon) buildModelHandler(run, agent string) (http.Handler, string, error) {
	recorder := modelAudit{audit: d.audit, run: run, agent: agent}
	placeholder := Placeholder(agent)
	switch agent {
	case "claude":
		credential, err := login.Current(d.registry, agent)
		if err != nil {
			return nil, "", err
		}
		token, err := modelproxy.LoadClaudeSetupToken(credential.Path)
		if err != nil {
			return nil, "", err
		}
		handler, err := modelproxy.NewClaude(modelproxy.ClaudeConfig{Upstream: d.upstreams[agent], Placeholder: placeholder, Credential: token, Recorder: recorder})
		return handler, "generation " + credential.Generation + " sha256 " + credential.SHA256, err
	case "codex":
		source, err := d.codexSource()
		if err != nil {
			return nil, "", err
		}
		handler, err := modelproxy.NewCodex(modelproxy.CodexConfig{Upstream: d.upstreams[agent], Placeholder: placeholder, Auth: source, Recorder: recorder})
		return handler, "host refresh source", err
	}
	return nil, "", fmt.Errorf("%s has no model proxy", agent)
}

func (d *Daemon) codexSource() (*modelproxy.CodexAuthSource, error) {
	d.codexMu.Lock()
	defer d.codexMu.Unlock()
	if d.codex != nil {
		return d.codex, nil
	}
	host, err := login.NewHostLogin(d.registry, "codex")
	if err != nil {
		return nil, err
	}
	source, err := modelproxy.NewCodexAuthSource(host, refreshAudit{audit: d.audit, agent: "codex"})
	if err == nil {
		d.codex = source
	}
	return source, err
}
