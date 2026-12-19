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
	"reflect"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/checks"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/phoenix"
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
	GitHubUser  string            `json:"github_user,omitempty"`
	Branch      string            `json:"branch,omitempty"`
	ImageDigest string            `json:"image_digest,omitempty"`
	AWSRole     string            `json:"aws_role,omitempty"`
	AWSProfile  string            `json:"aws_profile,omitempty"`
	EgressMode  string            `json:"egress_mode"`
	Agents      map[string]string `json:"agents"`
	Checks      checks.Set        `json:"checks,omitempty"`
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
	viewDone  chan error
	watch     *containerWatch
	container containerBinding
}

type containerBinding struct {
	Container string `json:"container"`
	ID        string `json:"id"`
	Started   string `json:"started"`
}

type binding struct {
	Spec          RunSpec           `json:"spec"`
	Upstreams     map[string]string `json:"upstreams"`
	Credentials   map[string]string `json:"credentials"`
	RequestBudget int64             `json:"request_budget"`
}

func (d *Daemon) socketDir(spec RunSpec) (string, error) {
	dir := filepath.Join(d.runtimeDir, "runs", spec.Run)
	if socket := filepath.Join(dir, RunSocketName); len(socket) > maxSocketPath {
		return "", fmt.Errorf("run socket path %s exceeds %d bytes; set a shorter XDG_RUNTIME_DIR", socket, maxSocketPath)
	}
	if spec.GitHubUser != "" {
		if err := errors.Join(github.ValidateUser(spec.GitHubUser), github.ValidateRepository(spec.Repository)); err != nil {
			return "", err
		}
	}
	return dir, errors.Join(spec.telemetryContext().Validate(), spec.Checks.Validate())
}

func (d *Daemon) openRun(spec RunSpec, dir, event string) (*runServer, error) {
	receiver, err := telemetry.NewReceiver(spec.telemetryContext(), d.root)
	if err != nil {
		return nil, err
	}
	telemetryPath, err := d.root.TelemetryPath(spec.Run)
	if err != nil {
		return nil, err
	}
	capture, err := wirecapture.LoadSettings(d.configDir)
	if err != nil {
		return nil, err
	}
	budget, err := d.restoreRequestBudget(spec.Run)
	if err != nil {
		return nil, err
	}
	bound := binding{Spec: spec, Upstreams: map[string]string{}, Credentials: map[string]string{}, RequestBudget: budget.limit}
	handlers := map[string]http.Handler{}
	for agent := range spec.Agents {
		bound.Upstreams[agent] = d.upstreams[agent].String()
		handlers[agent], bound.Credentials[agent] = d.modelHandler(spec.Run, agent, budget)
	}
	if err := d.audit.run(spec.Run, event, bound); err != nil {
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
	(&githubAccess{daemon: d, spec: spec, job: make(chan struct{}, 1)}).routes(mux)
	mux.Handle(awsCredentialsRoute, &awsAccess{daemon: d, spec: spec})
	for agent, handler := range handlers {
		prefix := modelRoutePrefix + agent
		mux.Handle(prefix+"/", http.StripPrefix(prefix, recorder.Middleware(agent, d.watchLimits(spec.Run, agent, handler))))
	}
	statsCtx, stopStats := context.WithCancel(context.Background())
	run := &runServer{spec: spec, dir: dir, listener: listener, recorder: recorder, stopStats: stopStats, statsDone: make(chan error, 1), viewDone: make(chan error, 1),
		server: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: runSocketHeaderMax}}
	go func() { run.statsDone <- receiver.RecordStats(statsCtx, statsInterval) }()
	go func() {
		run.viewDone <- d.root.AppendRunEvent(spec.Run, phoenix.ForwardedEvent, d.view.Follow(statsCtx, telemetryPath))
	}()
	go func() { _ = run.server.Serve(listener) }()
	return run, nil
}

func (r *runServer) detach() {
	if r.watch != nil {
		r.watch.stop()
	}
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
	return errors.Join(err, <-r.statsDone, <-r.viewDone, r.recorder.Close())
}

type history struct {
	spec       RunSpec
	bindings   int
	containers int
	container  containerBinding
	ended      bool
	malformed  int
}

func replay(dir string) (history, int64, error) {
	var past history
	before, err := auditSize(dir)
	if err != nil {
		return past, 0, err
	}
	past.malformed, err = evidence.EachLine(filepath.Join(dir, evidence.AuditFile), past.apply)
	after, sizeErr := auditSize(dir)
	if err == nil && sizeErr == nil && after != before {
		err = errors.New("the audit changed while it was read")
	}
	return past, after, errors.Join(err, sizeErr)
}

func auditSize(dir string) (int64, error) {
	info, err := os.Stat(filepath.Join(dir, evidence.AuditFile))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (h *history) apply(line []byte) error {
	var event evidence.RunEvent
	if err := json.Unmarshal(line, &event); err != nil {
		return err
	}
	switch event.Event {
	case evidence.RunBoundEvent:
		var bound binding
		if err := json.Unmarshal(event.Data, &bound); err != nil {
			return err
		}
		h.bindings++
		h.spec = bound.Spec
	case "run.container_bound":
		var bound containerBinding
		if err := json.Unmarshal(event.Data, &bound); err != nil || bound.Container == "" || strings.HasPrefix(bound.Container, "-") || bound.ID == "" || bound.Started == "" {
			return errors.New("unreadable container binding")
		}
		h.containers++
		h.container = bound
	case "run.ended":
		h.ended = true
	}
	return nil
}

func (h history) refusal(spec RunSpec, registry agents.Registry) string {
	switch {
	case h.malformed > 0:
		return fmt.Sprintf("its audit has %d unreadable records", h.malformed)
	case h.bindings != 1 || h.containers != 1:
		return "its audit does not hold exactly one run binding and one container binding"
	case !reflect.DeepEqual(h.spec, spec):
		return "the requested context differs from the recorded binding"
	}
	for agent, version := range spec.Agents {
		if known, ok := registry.Find(agent); !ok || known.Version != version {
			return agent + " " + version + " is no longer the accepted version"
		}
	}
	return ""
}

func refuseModel(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "permission_error", "message": "ai broker: " + message}})
}
