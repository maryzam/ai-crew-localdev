package broker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
	"github.com/maryzam/ai-crew-localdev/internal/product/wirecapture"
)

const (
	RunSocketName      = "run.sock"
	maxSocketPath      = 107
	statsInterval      = 5 * time.Second
	shutdownBudget     = 10 * time.Second
	modelRoutePrefix   = "/model/"
	runSocketHeaderMax = 64 << 10
)

type RunSpec struct {
	Run         string            `json:"run"`
	Task        string            `json:"task"`
	Project     string            `json:"project"`
	Repository  string            `json:"repository,omitempty"`
	Branch      string            `json:"branch,omitempty"`
	ImageDigest string            `json:"image_digest,omitempty"`
	EgressMode  string            `json:"egress_mode"`
	Agents      map[string]string `json:"agents"`
}

func (s RunSpec) telemetryContext() telemetry.Context {
	return telemetry.Context{RunID: s.Run, Task: s.Task, Project: s.Project, Repository: s.Repository, Branch: s.Branch, ImageDigest: s.ImageDigest, EgressMode: s.EgressMode, Agents: s.Agents}
}

type runServer struct {
	spec      RunSpec
	dir       string
	listener  net.Listener
	server    *http.Server
	recorder  *wirecapture.Recorder
	stopStats context.CancelFunc
	statsDone chan error
	watching  context.Context
	stopWatch context.CancelFunc
	container string
	expected  string
}

type binding struct {
	Spec        RunSpec           `json:"spec"`
	Upstreams   map[string]string `json:"upstreams"`
	Credentials map[string]string `json:"credentials"`
}

func (d *Daemon) socketDir(spec RunSpec) (string, error) {
	dir := filepath.Join(d.runtimeDir, "runs", spec.Run)
	if socket := filepath.Join(dir, RunSocketName); len(socket) > maxSocketPath {
		return "", fmt.Errorf("run socket path %s exceeds %d bytes; set a shorter XDG_RUNTIME_DIR", socket, maxSocketPath)
	}
	return dir, spec.telemetryContext().Validate()
}

func (d *Daemon) openRun(spec RunSpec, dir string) (*runServer, error) {
	receiver, err := telemetry.NewReceiver(spec.telemetryContext(), d.root)
	if err != nil {
		return nil, err
	}
	capture, err := wirecapture.LoadSettings(d.configDir)
	if err != nil {
		return nil, err
	}
	bound := binding{Spec: spec, Upstreams: map[string]string{}, Credentials: map[string]string{}}
	handlers := map[string]http.Handler{}
	for agent := range spec.Agents {
		bound.Upstreams[agent] = d.upstreams[agent].String()
		handlers[agent], bound.Credentials[agent] = d.modelHandler(spec.Run, agent)
	}
	if err := d.audit.run(spec.Run, "run.bound", bound); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create run socket directory: %w", err)
	}
	socket := filepath.Join(dir, RunSocketName)
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen on run socket: %w", err)
	}
	recorder, err := wirecapture.Open(d.root, spec.Run, capture, wirecapture.DefaultLimits)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/otlp/", receiver)
	for agent, handler := range handlers {
		prefix := modelRoutePrefix + agent
		mux.Handle(prefix+"/", http.StripPrefix(prefix, recorder.Middleware(agent, handler)))
	}
	statsCtx, stopStats := context.WithCancel(context.Background())
	watching, stopWatch := context.WithCancel(context.Background())
	run := &runServer{spec: spec, dir: dir, listener: listener, recorder: recorder, stopStats: stopStats, statsDone: make(chan error, 1), watching: watching, stopWatch: stopWatch,
		server: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: runSocketHeaderMax}}
	go func() { run.statsDone <- receiver.RecordStats(statsCtx, statsInterval) }()
	go func() { _ = run.server.Serve(listener) }()
	return run, nil
}

func (r *runServer) detach() {
	r.stopWatch()
	_ = r.listener.Close()
}

func (r *runServer) drain() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	err := r.server.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = r.server.Close()
	}
	r.stopStats()
	return errors.Join(err, <-r.statsDone, r.recorder.Close())
}

type history struct {
	spec      *RunSpec
	container string
	ended     bool
}

func (d *Daemon) replay(run string) (history, int, error) {
	var past history
	dir, err := d.root.RunDir(run)
	if err != nil {
		return past, http.StatusBadRequest, err
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return past, 0, nil
	} else if err != nil {
		return past, http.StatusInternalServerError, err
	}
	d.audit.mu.Lock()
	defer d.audit.mu.Unlock()
	malformed, err := evidence.EachLine(filepath.Join(dir, evidence.AuditFile), func(line []byte) error {
		var event evidence.RunEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		return past.apply(event)
	})
	if err != nil {
		return past, http.StatusInternalServerError, err
	}
	if malformed > 0 || past.spec == nil {
		return past, http.StatusConflict, fmt.Errorf("run %s has evidence but %d unreadable audit records or no readable binding; refusing to bind it", run, malformed)
	}
	return past, 0, nil
}

func (h *history) apply(event evidence.RunEvent) error {
	switch event.Event {
	case "run.bound":
		var bound binding
		if err := json.Unmarshal(event.Data, &bound); err != nil {
			return err
		}
		h.spec = &bound.Spec
	case "run.container_bound", "run.socket_closed":
		var closed struct {
			Container string `json:"container"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(event.Data, &closed); err != nil || (closed.Container == "" && event.Event == "run.container_bound") {
			return errors.New("unreadable container record")
		}
		h.container = cmp.Or(closed.Container, h.container)
		h.ended = h.ended || (event.Event == "run.socket_closed" && closed.Reason != reasonBrokerStopped)
	}
	return nil
}

func refuseModel(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "permission_error", "message": "ai broker: " + message}})
}
