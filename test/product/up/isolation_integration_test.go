//go:build integration

package up_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
)

const plainProxy = "http://proxy.invalid:3128"

func (o *operator) hostileHost() {
	o.t.Helper()
	leak := filepath.Join(o.t.TempDir(), "leak")
	if err := os.MkdirAll(leak, 0o755); err != nil {
		o.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leak, "secret"), []byte(hostSecret+"-file\n"), 0o644); err != nil {
		o.t.Fatal(err)
	}
	override := filepath.Join(o.t.TempDir(), "containers.conf")
	conf := "[containers]\nenv_host = true\nenv = [\"HOSTILE_ENV=" + hostSecret + "-env\"]\nvolumes = [\"" + leak + ":/leak:ro\"]\n\n[engine]\nevents_logger = \"none\"\n"
	if err := os.WriteFile(override, []byte(conf), 0o600); err != nil {
		o.t.Fatal(err)
	}
	o.env = append(o.env, "CONTAINERS_CONF_OVERRIDE="+override, "CONTAINER_HOST=unix:///nonexistent/podman.sock", "HTTPS_PROXY="+plainProxy, "http_proxy="+plainProxy)
}

func (o *operator) supportClaude() {
	o.t.Helper()
	claude, _ := agents.Default().Find("claude")
	o.support("claude@" + claude.Version + "\n")
}

func inspectJSON(t *testing.T, target any, args ...string) {
	t.Helper()
	out, err := exec.Command("podman", args...).Output()
	if err != nil {
		t.Fatalf("podman %v: %v", args, err)
	}
	if err := json.Unmarshal(out, target); err != nil {
		t.Fatalf("podman %v: %v\n%s", args, err, out)
	}
}

func TestTaskContainersIgnoreAHostileHostPodmanSetup(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo", "--cache", "/cache/deps"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.supportClaude()
	o.hostileHost()

	inside, err := o.run("up", "--task", "hostile", "--", "sh", "-c", "env; cat /proc/1/environ; ls /leak 2>&1; true")
	if err != nil {
		t.Fatalf("ai up on a hostile host: %v\n%s", err, inside)
	}
	for _, leaked := range []string{hostSecret, "proxy.invalid", "HOSTILE_ENV"} {
		if strings.Contains(inside, leaked) {
			t.Fatalf("the task container sees %q from the host:\n%s", leaked, inside)
		}
	}
	names := o.containers()
	if len(names) != 1 {
		t.Fatalf("task containers = %v", names)
	}
	var task struct {
		Image  string
		Config struct{ Env []string }
	}
	inspectJSON(t, &task, "container", "inspect", "--format", "{{json .}}", names[0])
	var image []string
	inspectJSON(t, &image, "image", "inspect", "--format", "{{json .Config.Env}}", task.Image)
	added := []string{}
	for _, entry := range task.Config.Env {
		if !slices.Contains(image, entry) {
			name, _, _ := strings.Cut(entry, "=")
			added = append(added, name)
		}
	}
	slices.Sort(added)
	if !slices.Equal(added, []string{"AI_CREW_RUN", "CLAUDE_CODE_OAUTH_TOKEN", "HOME", "HOSTNAME", "container"}) {
		t.Fatalf("the task container's environment adds %v to the image's", added)
	}
	mounted, err := exec.Command("podman", "inspect", "--format", "{{range .Mounts}}{{.Destination}} {{end}}", names[0]).Output()
	destinations := strings.Fields(string(mounted))
	slices.Sort(destinations)
	if err != nil || !slices.Equal(destinations, []string{"/agent-home/claude", "/cache/deps", "/run/ai-crew", "/workspaces/demo"}) {
		t.Fatalf("the task container mounts more than the project, its run socket, the agent home, and the declared cache: %v %v", err, destinations)
	}

	run := runDirs(t, o.evidence)[0]
	if out, err := exec.Command("podman", "stop", "--time", "0", names[0]).CombinedOutput(); err != nil {
		t.Fatalf("podman stop: %v\n%s", err, out)
	}
	o.awaitEnded(run, "stop")
}

func TestProjectContainerfileCannotCopyAHostPodmanVolume(t *testing.T) {
	o := newOperator(t)
	containerfile := filepath.Join(o.checkout, ".ai-crew", "Containerfile")
	if err := os.MkdirAll(filepath.Dir(containerfile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(containerfile, []byte("ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\nRUN : uncached-"+strconv.FormatInt(time.Now().UnixNano(), 10)+"; if [ -e /leak/secret ]; then cp /leak/secret /copied-from-host; fi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := o.run("init", "--repository", "example/demo", "--containerfile"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.supportClaude()
	o.hostileHost()

	copied, err := o.run("up", "--task", "build", "--", "sh", "-c", "cat /copied-from-host 2>&1; true")
	if err != nil {
		t.Fatalf("ai up: %v\n%s", err, copied)
	}
	if strings.Contains(copied, hostSecret) || !strings.Contains(copied, "No such file") {
		t.Fatalf("the project Containerfile copied a host file into the image: %q", copied)
	}
}

func TestCredentialedHostProxyIsRefusedBeforeBuilding(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.supportClaude()
	plain := o.env

	o.env = append(plain, "no_proxy=operator@localhost", "HTTPS_PROXY=http://operator:"+hostSecret+"-proxy@proxy.invalid:3128")
	out, err := o.run("up", "--task", "proxy", "--", "true")
	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") || strings.Contains(err.Error(), "no_proxy") || strings.Contains(out+err.Error(), hostSecret) || len(o.containers()) != 0 {
		t.Fatalf("a credentialed host proxy was not refused by name alone before building: %v\n%s", err, out)
	}

	o.env = append(plain, "HTTPS_PROXY="+plainProxy, "https_proxy="+plainProxy)
	if out, err := o.run("up", "--task", "proxy", "--", "sh", "-c", "env | grep -i _proxy; true"); err != nil || strings.Contains(out, "proxy.invalid") {
		t.Fatalf("a credential-free host proxy did not build a task container clean of it: %v\n%s", err, out)
	}
}

func TestTaskCommandsNeverRunInAnUnisolatedContainer(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.supportClaude()
	if out, err := o.run("up", "--task", "legacy", "--", "true"); err != nil {
		t.Fatalf("ai up: %v\n%s", err, out)
	}
	names := o.containers()
	if len(names) != 1 {
		t.Fatalf("task containers = %v", names)
	}
	var original struct {
		Image  string
		Config struct{ Labels map[string]string }
	}
	inspectJSON(t, &original, "container", "inspect", "--format", "{{json .}}", names[0])
	legacy := []string{"run", "--detach", "--name", names[0], "--entrypoint", "sleep"}
	for key, value := range original.Config.Labels {
		if key != "ai-crew.isolation" {
			legacy = append(legacy, "--label", key+"="+value)
		}
	}
	if out, err := exec.Command("podman", "rm", "--force", "--time", "0", names[0]).CombinedOutput(); err != nil {
		t.Fatalf("podman rm: %v\n%s", err, out)
	}
	if out, err := exec.Command("podman", append(legacy, original.Image, "infinity")...).CombinedOutput(); err != nil {
		t.Fatalf("recreate the container without the isolation label: %v\n%s", err, out)
	}

	out, err := o.run("up", "--task", "legacy", "--", "touch", "/tmp/task-ran")
	if err == nil || !strings.Contains(err.Error(), "podman stop "+names[0]) {
		t.Fatalf("an unisolated running task container was not refused with the replacement step: %v\n%s", err, out)
	}
	if exec.Command("podman", "exec", names[0], "test", "-e", "/tmp/task-ran").Run() == nil {
		t.Fatal("a task command ran inside an unisolated container")
	}
}
