//go:build integration

package up_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
)

func TestTaskCommandsNeverRunInAContainerThatCarriesHostProxyVariables(t *testing.T) {
	o := newOperator(t)
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	claude, _ := agents.Default().Find("claude")
	o.support("claude@" + claude.Version + "\n")
	proxy := "http://operator:" + hostSecret + "-proxy@proxy.invalid:3128"
	conf := filepath.Join(t.TempDir(), "containers.conf")
	if err := os.WriteFile(conf, []byte("[containers]\nenv = [\"HTTPS_PROXY="+proxy+"\", \"no_proxy=localhost\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := o.env
	o.env = append(plain, "CONTAINERS_CONF_OVERRIDE="+conf)
	ran := filepath.Join(o.checkout, "task-ran")

	out, err := o.run("up", "--task", "proxy", "--", "touch", "task-ran")
	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") || strings.Contains(err.Error(), "no_proxy") || strings.Contains(out+err.Error(), hostSecret) {
		t.Fatalf("a new task container carrying a configured host proxy was not refused by name alone: %v\n%s", err, out)
	}
	o.env = plain
	out, err = o.run("up", "--task", "proxy", "--", "touch", "task-ran")
	names := o.containers()
	if err == nil || len(names) != 1 || !strings.Contains(err.Error(), "podman stop "+names[0]) {
		t.Fatalf("attaching to a running container that carries a host proxy was not refused with the replacement step: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(ran); !os.IsNotExist(statErr) {
		t.Fatal("a task command ran inside a container that carries a host proxy")
	}
	run := newest(nil, runDirs(t, o.evidence))
	events, readErr := os.ReadFile(filepath.Join(o.evidence, "runs", run, "run.jsonl"))
	if readErr != nil || strings.Count(string(events), `"event":"run.isolation_refused"`) != 2 || strings.Contains(string(events), hostSecret) {
		t.Fatalf("the run log does not record both refusals by variable name: %v", readErr)
	}

	o.stopBroker()
	if stopped, err := exec.Command("podman", "stop", "--time", "0", names[0]).CombinedOutput(); err != nil {
		t.Fatalf("podman stop: %v\n%s", err, stopped)
	}
	inside, err := o.run("up", "--task", "proxy", "--", "sh", "-c", "touch task-ran; env; cat /proc/1/environ; true")
	if err != nil || strings.Contains(inside, hostSecret) || strings.Contains(inside, "proxy.invalid") {
		t.Fatalf("the replacement container did not start clean of the host proxy: %v\n%s", err, inside)
	}
	if _, statErr := os.Stat(ran); statErr != nil {
		t.Fatalf("the task command did not run in the replacement container: %v", statErr)
	}
}
