package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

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
	server    *http.Server
	recorder  *wirecapture.Recorder
	stopStats context.CancelFunc
	statsDone chan error
	watch     sync.Once
}

func (d *Daemon) openRun(spec RunSpec) (*runServer, error) {
	receiver, err := telemetry.NewReceiver(spec.telemetryContext(), d.root)
	if err != nil {
		return nil, err
	}
	capture, err := wirecapture.LoadSettings(d.configDir)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(d.runtimeDir, "runs", spec.Run)
	socket := filepath.Join(dir, RunSocketName)
	if len(socket) > maxSocketPath {
		return nil, fmt.Errorf("run socket path %s exceeds %d bytes; set a shorter XDG_RUNTIME_DIR", socket, maxSocketPath)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create run socket directory: %w", err)
	}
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
	for agent := range spec.Agents {
		prefix := modelRoutePrefix + agent
		mux.Handle(prefix+"/", http.StripPrefix(prefix, recorder.Middleware(agent, d.modelHandler(spec.Run, agent))))
	}
	statsCtx, stopStats := context.WithCancel(context.Background())
	run := &runServer{spec: spec, dir: dir, recorder: recorder, stopStats: stopStats, statsDone: make(chan error, 1),
		server: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: runSocketHeaderMax}}
	go func() { run.statsDone <- receiver.RecordStats(statsCtx, statsInterval) }()
	go func() { _ = run.server.Serve(listener) }()
	return run, nil
}

func (r *runServer) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	err := r.server.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = r.server.Close()
	}
	r.stopStats()
	return errors.Join(err, <-r.statsDone, r.recorder.Close(), os.RemoveAll(r.dir))
}

func refuseModel(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "permission_error", "message": "ai broker: " + message}})
}
