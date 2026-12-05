package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/gateway"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/modelproxy"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/phoenix"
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
	eventLog   atomic.Bool
	codexMu    sync.Mutex
	codex      *modelproxy.CodexAuthSource
	githubAPI  *url.URL
	githubMu   sync.Mutex
	github     *github.App
	gateway    *gateway.Gateway
	checks     *checks.Runner
	checksErr  error
	view       phoenix.View
	viewStart  sync.Mutex
}

func Serve(ctx context.Context, registry agents.Registry) (err error) {
	runtimeDir, err := paths.Runtime()
	if err != nil {
		return err
	}
	if err := securefile.EnsureOwnerOnlyDir(runtimeDir); err != nil {
		return err
	}
	lock, err := securefile.LockDirectory(runtimeDir, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return errors.New("another broker is already running")
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	d, err := openDaemon(registry, runtimeDir)
	if err != nil {
		return err
	}
	return d.serveControl(ctx)
}

func openDaemon(registry agents.Registry, runtimeDir string) (*Daemon, error) {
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
	d := &Daemon{registry: registry, root: root, audit: &audit{root: root, runBudget: DefaultRunAuditBudget, spent: map[string]bool{}}, runtimeDir: runtimeDir, configDir: configDir, stateDir: filepath.Join(data, "broker"), upstreams: map[string]*url.URL{}, runs: map[string]*runServer{}}
	for agent, origin := range defaultUpstreams {
		if override := os.Getenv("AI_CREW_" + strings.ToUpper(agent) + "_UPSTREAM"); override != "" {
			origin = override
		}
		if d.upstreams[agent], err = url.Parse(origin); err != nil {
			return nil, fmt.Errorf("%s upstream: %w", agent, err)
		}
	}
	if override, _ := strconv.ParseInt(os.Getenv("AI_CREW_RUN_AUDIT_BYTES"), 10, 64); override > 0 {
		d.audit.runBudget = override
	}
	if d.view, err = phoenix.Local(); err != nil {
		return nil, err
	}
	githubAPI := github.DefaultAPI
	if override := os.Getenv("AI_CREW_GITHUB_API"); override != "" {
		githubAPI = override
	}
	if d.githubAPI, err = url.Parse(githubAPI); err != nil {
		return nil, fmt.Errorf("GitHub API: %w", err)
	}
	for _, dir := range []string{data, d.stateDir} {
		if err := securefile.EnsureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	remote := gateway.DefaultRemote
	if override := os.Getenv("AI_CREW_GITHUB_REMOTE"); override != "" {
		remote = override
	}
	githubRemote, err := url.Parse(remote)
	if err != nil {
		return nil, fmt.Errorf("GitHub remote: %w", err)
	}
	memoryMiB, _ := strconv.Atoi(os.Getenv("AI_CREW_GIT_MEMORY_MIB"))
	cpuSeconds, _ := strconv.Atoi(os.Getenv("AI_CREW_GIT_CPU_SECONDS"))
	if d.gateway, err = gateway.New(gateway.Options{Dir: filepath.Join(d.stateDir, "git"), Remote: githubRemote, MemoryMiB: memoryMiB, CPUSeconds: cpuSeconds}); err != nil {
		return nil, err
	}
	d.openChecks(evidencePath, data)
	return d, nil
}

func (d *Daemon) startView() {
	if !d.viewStart.TryLock() {
		return
	}
	go func() {
		defer d.viewStart.Unlock()
		if err := d.view.Start(context.Background(), os.Stderr); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Phoenix is not available; run evidence is still stored and ai logs shows it: %v\n", err)
		}
	}()
}

func (d *Daemon) serveControl(ctx context.Context) (err error) {
	defer func() {
		if d.checks != nil {
			err = errors.Join(err, d.checks.Close())
		}
		d.closeAll()
	}()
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
	mux.HandleFunc("POST /checks/rerun/{execution}", d.handleCheckRerun)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	if d.checks != nil {
		d.checks.Stop()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	err = server.Shutdown(shutdown)
	if errors.Is(err, context.DeadlineExceeded) {
		err = server.Close()
	}
	<-served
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
		d.startView()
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
		if registration, status, err, live := d.attachLive(spec); live {
			return registration, status, err
		}
		seen = d.observe(evidenceDir)
		defer seen.release()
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
		return d.attached(existing, spec)
	}
	_, err = os.Lstat(evidenceDir)
	switch {
	case !create && errors.Is(err, os.ErrNotExist):
		return Registration{}, http.StatusGone, fmt.Errorf("run %s does not exist; start a new run", spec.Run)
	case !create:
		return d.rebind(spec, dir, evidenceDir, &seen)
	case !errors.Is(err, os.ErrNotExist):
		return Registration{}, http.StatusConflict, errors.Join(fmt.Errorf("run %s already exists; a new run needs a new ID", spec.Run), err)
	}
	return d.serve(spec, dir, evidence.RunBoundEvent, containerBinding{}, nil)
}

func (d *Daemon) attachLive(spec RunSpec) (Registration, int, error, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	existing, ok := d.runs[spec.Run]
	if !ok {
		return Registration{}, 0, nil, false
	}
	registration, status, err := d.attached(existing, spec)
	return registration, status, err, true
}

func (d *Daemon) attached(existing *runServer, spec RunSpec) (Registration, int, error) {
	if !reflect.DeepEqual(existing.spec, spec) {
		return Registration{}, http.StatusConflict, fmt.Errorf("run %s is bound to a different context", spec.Run)
	}
	return d.registration(existing), 0, nil
}

type observation struct {
	past      history
	size      int64
	replayErr error
	current   containerBinding
	running   bool
	err       error
	watch     *containerWatch
}

func (d *Daemon) observe(evidenceDir string) observation {
	past, size, err := replay(evidenceDir)
	if err != nil || past.ended || past.containers != 1 {
		return observation{past: past, size: size, replayErr: err}
	}
	seen := observation{past: past, size: size}
	if seen.watch, seen.err = d.watchContainer(past.container); seen.err == nil {
		seen.current, seen.running, seen.err = inspectContainer(past.container.Container)
	}
	return seen
}

func (o *observation) take() *containerWatch {
	watch := o.watch
	o.watch = nil
	return watch
}

func (o *observation) release() {
	if watch := o.take(); watch != nil {
		watch.stop()
	}
}

func (d *Daemon) rebind(spec RunSpec, dir, evidenceDir string, seen *observation) (Registration, int, error) {
	size, err := auditSize(evidenceDir)
	if seen.replayErr != nil || err != nil || size != seen.size {
		return Registration{}, http.StatusServiceUnavailable, errors.Join(fmt.Errorf("the audit of run %s changed or could not be read; try again", spec.Run), seen.replayErr, err)
	}
	past := seen.past
	if past.ended {
		return Registration{}, http.StatusGone, fmt.Errorf("run %s has ended; start a new run", spec.Run)
	}
	reason := past.refusal(spec, d.registry)
	if reason == "" && seen.err != nil {
		return Registration{}, http.StatusServiceUnavailable, fmt.Errorf("cannot confirm the container of run %s; try again: %v", spec.Run, seen.err)
	}
	if reason == "" && (!seen.running || seen.current != past.container) {
		reason = "container " + past.container.Container + " is no longer the running instance the run was bound to"
	}
	if reason == "" {
		return d.serve(spec, dir, evidence.RunReboundEvent, past.container, seen.take())
	}
	if err := d.audit.run(spec.Run, "run.ended", map[string]string{"reason": reason, "id": past.container.ID}); err != nil {
		return Registration{}, http.StatusServiceUnavailable, err
	}
	return Registration{}, http.StatusGone, fmt.Errorf("run %s has ended because %s; start a new run", spec.Run, reason)
}

func (d *Daemon) serve(spec RunSpec, dir, event string, container containerBinding, watch *containerWatch) (Registration, int, error) {
	run, err := d.openRun(spec, dir, event)
	if err != nil && watch != nil {
		watch.stop()
	}
	if errors.Is(err, ErrAuditStopped) {
		return Registration{}, http.StatusServiceUnavailable, err
	}
	if err != nil {
		return Registration{}, http.StatusInternalServerError, err
	}
	if watch != nil {
		d.follow(run, container, watch)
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
	if err := d.requireEventLog(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	status, err := d.bindContainer(r.PathValue("run"), current)
	if err != nil {
		http.Error(w, err.Error(), status)
	}
}

func (d *Daemon) bindContainer(run string, current containerBinding) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	server, ok := d.runs[run]
	switch {
	case !ok:
		return http.StatusNotFound, errors.New("unknown run")
	case server.container.ID != "" && server.container != current:
		return http.StatusConflict, errors.New("run is bound to another container instance than " + current.Container)
	case server.container.ID != "":
		return 0, nil
	}
	watch, err := d.watchContainer(current)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if err := d.audit.run(run, "run.container_bound", current); err != nil {
		watch.stop()
		return http.StatusServiceUnavailable, err
	}
	d.follow(server, current, watch)
	return 0, nil
}

func (d *Daemon) follow(server *runServer, bound containerBinding, watch *containerWatch) {
	server.container = bound
	server.watch = watch
	go func() {
		end := <-watch.ended
		if end.died {
			d.closeServer(server, "run.ended", "container stopped")
			return
		}
		d.closeServer(server, "run.broker_disconnected", "the container watch was lost: "+end.detail)
	}()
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

func (d *Daemon) modelHandler(run, agent string, admission modelproxy.Admission) (http.Handler, string) {
	handler, bound, err := d.buildModelHandler(run, agent, admission)
	if err != nil {
		message := fmt.Sprintf("%s host login is unavailable (%v); run 'ai login %s' and restart the task", agent, err, agent)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { refuseModel(w, http.StatusServiceUnavailable, message) }), "unavailable"
	}
	return handler, bound
}

func (d *Daemon) buildModelHandler(run, agent string, admission modelproxy.Admission) (http.Handler, string, error) {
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
		handler, err := modelproxy.NewClaude(modelproxy.ClaudeConfig{Upstream: d.upstreams[agent], Placeholder: placeholder, Credential: token, Recorder: recorder, Admission: admission})
		return handler, "generation " + credential.Generation + " sha256 " + credential.SHA256, err
	case "codex":
		source, err := d.codexSource()
		if err != nil {
			return nil, "", err
		}
		handler, err := modelproxy.NewCodex(modelproxy.CodexConfig{Upstream: d.upstreams[agent], Placeholder: placeholder, Auth: source, Recorder: recorder, Admission: admission})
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
