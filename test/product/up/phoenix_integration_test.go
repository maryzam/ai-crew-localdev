//go:build integration

package up_test

import (
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

var spanCount = regexp.MustCompile(`(\d+) spans`)

func (o *operator) spansInPhoenix() string {
	response, err := http.Get(o.phoenix + "/v1/projects/demo/spans?limit=1000")
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		return ""
	}
	return string(body)
}

func (o *operator) awaitSpans(more int, budget time.Duration) int {
	o.t.Helper()
	deadline := time.Now().Add(budget)
	for {
		if found := strings.Count(o.spansInPhoenix(), `"span_id"`); found > more {
			return found
		}
		if time.Now().After(deadline) {
			o.t.Fatalf("Phoenix does not show more than %d spans of the run: %q", more, o.spansInPhoenix())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestRunAppearsInPhoenixAndStaysReadableWithoutIt(t *testing.T) {
	o := newOperator(t)
	if _, err := o.run("init"); err != nil {
		t.Fatal(err)
	}
	o.support("claude@2.1.302\n")
	turn := []string{"up", "--task", "check", "--", "claude", "-p", "Reply with the marker.", "--output-format", "text"}
	if out, err := o.run(turn...); err != nil {
		t.Fatalf("ai up: %v\n%s", err, out)
	}
	first := o.awaitSpans(0, 6*time.Minute)
	for _, name := range o.viewContainers() {
		ports, err := exec.Command("podman", "port", name).Output()
		for _, published := range strings.Split(strings.TrimSpace(string(ports)), "\n") {
			if err != nil || !strings.Contains(published, "-> 127.0.0.1:") {
				t.Fatalf("%s is published beyond localhost: %v %q", name, err, ports)
			}
		}
		stopped, _ := exec.Command("podman", "stop", "--time", "0", name).CombinedOutput()
		if state, err := exec.Command("podman", "inspect", "--format", "{{.State.Running}}", name).Output(); err != nil || strings.TrimSpace(string(state)) != "false" {
			t.Fatalf("%s did not stop: %v %s", name, err, stopped)
		}
	}
	logs, err := o.run("logs")
	stored := spanCount.FindStringSubmatch(logs)
	if err != nil || stored == nil || stored[1] == "0" {
		t.Fatalf("the run is not readable locally while Phoenix is down: %v %q", err, logs)
	}
	if out, err := o.run(turn...); err != nil {
		t.Fatalf("a turn failed while Phoenix was down: %v\n%s", err, out)
	}
	o.awaitSpans(first, 3*time.Minute)
}
