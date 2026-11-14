package phoenix

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	Image                = "docker.io/arizephoenix/phoenix:version-20.23.0@sha256:c542e7de1dc1fdd0f938de337d44ebefa7266e91391eed6e7978523d7f6e1f2f"
	CollectorImage       = "docker.io/otel/opentelemetry-collector-contrib:0.161.0@sha256:fd328de2552466ad78385e1b1289c3f2402b1c45f265b252aab1955b42845ac1"
	PortEnv              = "AI_CREW_PHOENIX_PORT"
	CollectorPortEnv     = "AI_CREW_PHOENIX_COLLECTOR_PORT"
	defaultPort          = 6006
	defaultCollectorPort = 4319
	loopback             = "127.0.0.1"
	specLabel            = "ai-crew.spec"
	collectorConfigName  = "collector.yaml"
	collectorConfigMount = "/etc/otelcol-contrib/collector.yaml"
	pullBudget           = 5 * time.Minute
	startBudget          = 90 * time.Second
	probeInterval        = 200 * time.Millisecond
)

//go:embed collector.yaml
var collectorConfig []byte

type View struct {
	name          string
	configDir     string
	port          int
	collectorPort int
}

func Local() (View, error) {
	data, err := paths.Data()
	if err != nil {
		return View{}, err
	}
	digest := sha256.Sum256([]byte(data))
	view := View{name: "ai-crew-" + hex.EncodeToString(digest[:4]) + "-phoenix", configDir: filepath.Join(data, "phoenix"), port: defaultPort, collectorPort: defaultCollectorPort}
	for variable, port := range map[string]*int{PortEnv: &view.port, CollectorPortEnv: &view.collectorPort} {
		if value := os.Getenv(variable); value != "" {
			if *port, err = strconv.Atoi(value); err != nil || *port < 1 || *port > 65535 {
				return View{}, fmt.Errorf("%s must be a TCP port", variable)
			}
		}
	}
	return view, nil
}

func (v View) URL() string { return "http://" + loopback + ":" + strconv.Itoa(v.port) }

func (v View) Containers() []string { return []string{v.name + "-collector", v.name} }

func (v View) collector() string { return "http://" + loopback + ":" + strconv.Itoa(v.collectorPort) }

func (v View) Start(ctx context.Context, progress io.Writer) error {
	if err := securefile.EnsureOwnerOnlyDir(v.configDir); err != nil {
		return err
	}
	config := filepath.Join(v.configDir, collectorConfigName)
	if err := os.WriteFile(config, collectorConfig, 0o600); err != nil {
		return err
	}
	pulling, cancelPull := context.WithTimeout(ctx, pullBudget)
	defer cancelPull()
	for _, image := range []string{Image, CollectorImage} {
		if podman(pulling, io.Discard, "image", "exists", image) == nil {
			continue
		}
		if err := podman(pulling, progress, "pull", image); err != nil {
			return fmt.Errorf("pull %s: %w", image, err)
		}
	}
	starting, cancelStart := context.WithTimeout(ctx, startBudget)
	defer cancelStart()
	for _, kind := range []string{"network", "volume"} {
		if podman(starting, io.Discard, kind, "exists", v.name) == nil {
			continue
		}
		if err := podman(starting, progress, kind, "create", v.name); err != nil {
			return fmt.Errorf("create the Phoenix %s: %w", kind, err)
		}
	}
	phoenix := []string{"--network", v.name, "--network-alias", "phoenix", "--restart", "unless-stopped", "--publish", loopback + ":" + strconv.Itoa(v.port) + ":6006",
		"--env", "PHOENIX_WORKING_DIR=/data", "--volume", v.name + ":/data", Image}
	if err := v.ensure(starting, progress, v.name, phoenix, nil, v.URL()+"/healthz", ""); err != nil {
		return fmt.Errorf("start Phoenix: %w", err)
	}
	collector := []string{"--user", "0:0", "--network", v.name, "--restart", "unless-stopped", "--publish", loopback + ":" + strconv.Itoa(v.collectorPort) + ":4318",
		"--volume", config + ":" + collectorConfigMount + ":ro,Z", CollectorImage, "--config=" + collectorConfigMount}
	if err := v.ensure(starting, progress, v.name+"-collector", collector, collectorConfig, v.collector()+tracesPath, emptyTraces); err != nil {
		return fmt.Errorf("start the Phoenix Collector: %w", err)
	}
	return nil
}

func (v View) ensure(ctx context.Context, progress io.Writer, name string, spec []string, input []byte, probe, body string) error {
	hash := sha256.New()
	hash.Write([]byte(strings.Join(spec, "\x00")))
	hash.Write(input)
	digest := hex.EncodeToString(hash.Sum(nil))
	var state bytes.Buffer
	inspect := []string{"container", "inspect", "--format", `{{.State.Running}} {{index .Config.Labels "` + specLabel + `"}}`, name}
	if podman(ctx, &state, inspect...) != nil || strings.TrimSpace(state.String()) != "true "+digest {
		run := append([]string{"run", "--detach", "--replace", "--pull=never", "--name", name, "--label", specLabel + "=" + digest}, spec...)
		if err := podman(ctx, io.Discard, run...); err != nil {
			return err
		}
	}
	client := &http.Client{Timeout: time.Second}
	for {
		if answers(ctx, client, probe, body) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not answer on %s within %s", name, probe, startBudget)
		case <-time.After(probeInterval):
		}
	}
}

func answers(ctx context.Context, client *http.Client, address, body string) bool {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	request, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusOK
}

func podman(ctx context.Context, out io.Writer, args ...string) error {
	var complaint bytes.Buffer
	command := exec.CommandContext(ctx, "podman", args...)
	command.Stdout, command.Stderr = out, &complaint
	if err := command.Run(); err != nil {
		return fmt.Errorf("podman %s: %w: %s", args[0], err, strings.TrimSpace(complaint.String()))
	}
	return nil
}
