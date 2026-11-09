package broker

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	ControlSocketName   = "broker.sock"
	placeholderKey      = "placeholder.key"
	specLimit           = 64 << 10
	bindBudget          = 2 * time.Minute
	reasonBrokerStopped = "broker stopped"
)

var defaultUpstreams = map[string]string{"claude": "https://api.anthropic.com", "codex": "https://chatgpt.com"}

type Registration struct {
	SocketDir    string            `json:"socket_dir"`
	Placeholders map[string]string `json:"placeholders"`
}

type Daemon struct {
	registry   agents.Registry
	root       *evidence.Root
	audit      *audit
	runtimeDir string
	configDir  string
	stateDir   string
	key        []byte
	upstreams  map[string]*url.URL
	mu         sync.Mutex
	runs       map[string]*runServer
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
	d.key, err = loadOrCreateKey(filepath.Join(d.stateDir, placeholderKey))
	return d, err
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
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	err = server.Serve(listener)
	d.closeAll()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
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
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing, ok := d.runs[spec.Run]; ok {
		if err := checkBinding(spec, &existing.spec, create); err != nil {
			return Registration{}, http.StatusConflict, err
		}
		return d.registration(existing), 0, nil
	}
	past, status, err := d.replay(spec.Run)
	if err != nil {
		return Registration{}, status, err
	}
	if err := checkBinding(spec, past.spec, create); err != nil {
		return Registration{}, http.StatusConflict, err
	}
	if past.ended {
		return Registration{}, http.StatusConflict, fmt.Errorf("run %s has ended; start a new run", spec.Run)
	}
	run, err := d.openRun(spec, dir)
	if errors.Is(err, ErrAuditStopped) {
		return Registration{}, http.StatusServiceUnavailable, err
	}
	if err != nil {
		return Registration{}, http.StatusInternalServerError, err
	}
	run.expected = past.container
	d.runs[spec.Run] = run
	time.AfterFunc(bindBudget, func() { d.closeUnbound(run) })
	return d.registration(run), 0, nil
}

func checkBinding(spec RunSpec, previous *RunSpec, create bool) error {
	switch {
	case create && previous != nil:
		return fmt.Errorf("run %s already exists; a new run needs a new ID", spec.Run)
	case !create && previous == nil:
		return fmt.Errorf("run %s was never registered", spec.Run)
	case previous != nil && !reflect.DeepEqual(*previous, spec):
		return fmt.Errorf("run %s was bound to a different context", spec.Run)
	}
	return nil
}

func (d *Daemon) registration(run *runServer) Registration {
	placeholders := map[string]string{}
	for agent := range run.spec.Agents {
		placeholders[agent] = d.placeholder(run.spec.Run, agent)
	}
	return Registration{SocketDir: run.dir, Placeholders: placeholders}
}

func (d *Daemon) placeholder(run, agent string) string {
	mac := hmac.New(sha256.New, d.key)
	_, _ = mac.Write([]byte(agent + "\x00" + run))
	prefix := "ai-crew-" + agent + "-"
	if agent == "claude" {
		prefix = "sk-ant-oat01-ai-crew-"
	}
	return prefix + hex.EncodeToString(mac.Sum(nil))[:40]
}

func (d *Daemon) handleContainer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Container string `json:"container"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, specLimit)).Decode(&body); err != nil || body.Container == "" || strings.HasPrefix(body.Container, "-") {
		http.Error(w, "invalid container", http.StatusBadRequest)
		return
	}
	id, running := runningContainer(r.Context(), body.Container)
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
	if bound := cmp.Or(server.container, server.expected); bound != "" && bound != id {
		http.Error(w, "run is bound to another container instance than "+body.Container, http.StatusConflict)
		return
	}
	if server.container != "" {
		return
	}
	if err := d.audit.run(server.spec.Run, "run.container_bound", map[string]string{"container": body.Container, "id": id}); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	server.container = id
	go func() {
		reason := "container stopped"
		if err := exec.CommandContext(server.watching, "podman", "wait", server.container).Run(); err != nil {
			reason = "container wait failed: " + err.Error()
		}
		d.closeServer(server, reason)
	}()
}

func runningContainer(ctx context.Context, container string) (string, bool) {
	out, err := exec.CommandContext(ctx, "podman", "container", "inspect", "--format", "{{.Id}} {{.State.Running}}", container).Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) != 2 || fields[1] != "true" {
		return "", false
	}
	return fields[0], true
}

func (d *Daemon) closeUnbound(server *runServer) {
	d.closeWhere(server, "no container was bound within "+bindBudget.String(), func() bool { return server.container == "" })
}

func (d *Daemon) closeServer(server *runServer, reason string) {
	d.closeWhere(server, reason, func() bool { return true })
}

func (d *Daemon) closeWhere(server *runServer, reason string, still func() bool) {
	d.mu.Lock()
	if d.runs[server.spec.Run] != server || !still() {
		d.mu.Unlock()
		return
	}
	delete(d.runs, server.spec.Run)
	server.detach()
	recorded := d.audit.run(server.spec.Run, "run.socket_closed", map[string]string{"reason": reason, "id": server.container})
	d.mu.Unlock()
	if err := errors.Join(recorded, server.drain()); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "close run %s: %v\n", server.spec.Run, err)
	}
}

func (d *Daemon) closeAll() {
	d.mu.Lock()
	servers := make([]*runServer, 0, len(d.runs))
	for _, server := range d.runs {
		servers = append(servers, server)
	}
	d.mu.Unlock()
	for _, server := range servers {
		d.closeServer(server, reasonBrokerStopped)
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
	placeholder := d.placeholder(run, agent)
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

func loadOrCreateKey(path string) ([]byte, error) {
	key, err := securefile.ReadOwnerOnly(path, 64)
	if err == nil && len(key) != 32 {
		err = errors.New("must hold 32 bytes")
	}
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, fmt.Errorf("placeholder key %s: %w", path, err)
		}
		return key, nil
	}
	key = make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return loadOrCreateKey(path)
	}
	if err != nil {
		return nil, err
	}
	_, err = file.Write(key)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return nil, errors.Join(err, os.Remove(path))
	}
	return key, securefile.SyncDirectory(filepath.Dir(path))
}
