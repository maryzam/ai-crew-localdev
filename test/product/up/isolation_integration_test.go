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
)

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

func TestTaskContainersAndBuildsIgnoreAHostileHostPodmanSetup(t *testing.T) {
	o := newOperator(t)
	leak := filepath.Join(t.TempDir(), "leak")
	override := filepath.Join(t.TempDir(), "containers.conf")
	containerfile := filepath.Join(o.checkout, ".ai-crew", "Containerfile")
	copyLeak := "ARG AI_CREW_BASE\nFROM ${AI_CREW_BASE}\nRUN : uncached-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "; if [ -e /leak/secret ]; then cp /leak/secret /copied-from-host; fi\n"
	conf := "[containers]\nenv_host = true\nenv = [\"HOSTILE_ENV=" + hostSecret + "-env\"]\nvolumes = [\"" + leak + ":/leak:ro\"]\n\n[engine]\nevents_logger = \"none\"\n"
	for _, dir := range []string{leak, filepath.Dir(containerfile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(leak, "secret"): hostSecret + "-file\n", override: conf, containerfile: copyLeak} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := o.run("init", "--repository", "example/demo", "--cache", "/cache/deps", "--containerfile"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.support("claude@2.1.302\n")
	o.env = append(o.env, "CONTAINERS_CONF_OVERRIDE="+override, "CONTAINER_HOST=unix:///nonexistent/podman.sock", "HTTPS_PROXY=http://proxy.invalid:3128", "http_proxy=http://proxy.invalid:3128")

	inside, err := o.run("up", "--task", "hostile", "--", "sh", "-c", "env; cat /proc/1/environ; ls /leak 2>&1; cat /copied-from-host 2>&1; true")
	if err != nil {
		t.Fatalf("ai up on a hostile host: %v\n%s", err, inside)
	}
	for _, leaked := range []string{hostSecret, "proxy.invalid", "HOSTILE_ENV"} {
		if strings.Contains(inside, leaked) {
			t.Fatalf("the task container or its image holds %q from the host:\n%s", leaked, inside)
		}
	}
	names := o.containers()
	if len(names) != 1 {
		t.Fatalf("task containers = %v", names)
	}
	var task struct {
		Image  string
		Config struct{ Env []string }
		Mounts []struct{ Destination string }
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
	destinations := []string{}
	for _, mount := range task.Mounts {
		destinations = append(destinations, mount.Destination)
	}
	slices.Sort(destinations)
	if !slices.Equal(destinations, []string{"/agent-home/claude", "/cache/deps", "/run/ai-crew", "/workspaces/demo"}) {
		t.Fatalf("the task container mounts more than the project, its run socket, the agent home, and the declared cache: %v", destinations)
	}

	run := runDirs(t, o.evidence)[0]
	if out, err := exec.Command("podman", "stop", "--time", "0", names[0]).CombinedOutput(); err != nil {
		t.Fatalf("podman stop: %v\n%s", err, out)
	}
	o.awaitEnded(run, "stop")
}

func TestCredentialedHostProxyIsRefusedBeforeBuilding(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.support("claude@2.1.302\n")
	o.env = append(o.env, "no_proxy=operator@localhost", "HTTPS_PROXY=http://operator:"+hostSecret+"-proxy@proxy.invalid:3128")
	out, err := o.run("up", "--task", "proxy", "--", "true")
	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") || strings.Contains(err.Error(), "no_proxy") || strings.Contains(out+err.Error(), hostSecret) || len(o.containers()) != 0 {
		t.Fatalf("a credentialed host proxy was not refused by name alone before building: %v\n%s", err, out)
	}
}

func TestTaskCommandsNeverRunInAnUnisolatedContainer(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	o.support("claude@2.1.302\n")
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
