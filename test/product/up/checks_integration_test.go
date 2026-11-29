//go:build integration

package up_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
)

func (o *operator) checkImage(label string) string {
	o.t.Helper()
	context := o.t.TempDir()
	if err := os.WriteFile(filepath.Join(context, "Containerfile"), []byte("FROM scratch\nLABEL ai-crew-check-proof="+label+"\n"), 0o644); err != nil {
		o.t.Fatal(err)
	}
	out, err := exec.Command("podman", "build", "-q", "--pull=never", context).Output()
	if err != nil {
		o.t.Fatalf("build check image: %v", err)
	}
	id := "sha256:" + strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:")
	o.t.Cleanup(func() { _ = exec.Command("podman", "rmi", "--force", id).Run() })
	return id
}

func (o *operator) boundCheckImages(run string) map[string]string {
	o.t.Helper()
	audit, err := os.Open(filepath.Join(o.evidence, "runs", run, "audit.jsonl"))
	if err != nil {
		o.t.Fatal(err)
	}
	defer func() { _ = audit.Close() }()
	images := map[string]string{}
	lines := bufio.NewScanner(audit)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var record struct {
			Event string `json:"event"`
			Data  struct {
				Spec struct {
					Checks map[string]struct {
						Image string `json:"image"`
					} `json:"checks"`
				} `json:"spec"`
			} `json:"data"`
		}
		if json.Unmarshal(lines.Bytes(), &record) == nil && record.Event == "run.bound" {
			for name, check := range record.Data.Spec.Checks {
				images[name] = check.Image
			}
		}
	}
	return images
}

func TestApprovedCheckImagesArePinnedAndEditsNeedApproval(t *testing.T) {
	o := newOperator(t)
	claude, _ := agents.Default().Find("claude")
	o.support("claude@" + claude.Version + "\n")
	reference := "localhost/ai-crew-check-proof-" + filepath.Base(filepath.Dir(o.checkout))
	approved, retagged := o.checkImage("approved"), o.checkImage("retagged")
	if out, err := exec.Command("podman", "tag", approved, reference).CombinedOutput(); err != nil {
		t.Fatalf("tag: %v\n%s", err, out)
	}
	list := filepath.Join(o.checkout, ".ai-crew", "checks.json")
	if err := os.MkdirAll(filepath.Dir(list), 0o755); err != nil {
		t.Fatal(err)
	}
	writeList := func(command string) {
		if err := os.WriteFile(list, []byte(`{"checks":{"verify":{"image":"`+reference+`","command":["`+command+`"]}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeList("scripts/check")
	if out, err := o.run("init", "--repository", "example/demo"); err != nil {
		t.Fatalf("ai init: %v\n%s", err, out)
	}
	if _, err := o.run("up", "--task", "check", "--", "true"); err == nil || !strings.Contains(err.Error(), "not the approved check list") || len(o.containers()) != 0 {
		t.Fatalf("a check list nobody approved was accepted: %v", err)
	}
	out, err := o.run("init", "--checks")
	if err != nil || !strings.Contains(out, "approved check verify with image "+approved) {
		t.Fatalf("ai init --checks did not pin the image ID %s: %v\n%s", approved, err, out)
	}
	var many []string
	for serial := range 350 {
		many = append(many, fmt.Sprintf(`"check-%d":{"image":"%s","command":["scripts/check"]}`, serial, reference))
	}
	if err := os.WriteFile(list, []byte(`{"checks":{`+strings.Join(many, ",")+`}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := o.run("init", "--checks"); err == nil || !strings.Contains(err.Error(), "keep them under") {
		t.Fatalf("an approval too large for the profile and run spec was accepted: %v\n%s", err, out)
	}
	writeList("scripts/check")
	if out, err := exec.Command("podman", "tag", retagged, reference).CombinedOutput(); err != nil {
		t.Fatalf("retag: %v\n%s", err, out)
	}

	if out, err := o.run("up", "--task", "check", "--", "true"); err != nil {
		t.Fatalf("ai up: %v\n%s", err, out)
	}
	first := newest(nil, runDirs(t, o.evidence))
	if bound := o.boundCheckImages(first); bound["verify"] != approved {
		t.Fatalf("the run bound check images %v, not the approved %s, after the reference moved", bound, approved)
	}

	writeList("scripts/other")
	if _, err := o.run("up", "--task", "check", "--", "true"); err == nil || !strings.Contains(err.Error(), "not the approved check list") {
		t.Fatalf("an edited check list was used without approval: %v", err)
	}
	if out, err := o.run("init", "--checks"); err != nil || !strings.Contains(out, retagged) {
		t.Fatalf("re-approval did not pin the image the reference now names: %v\n%s", err, out)
	}
	if _, err := o.run("up", "--task", "check", "--", "true"); err == nil || !strings.Contains(err.Error(), "other checks than the ones approved now") {
		t.Fatalf("the running task kept serving checks that are no longer approved: %v", err)
	}
	name := o.containers()[0]
	if out, err := exec.Command("podman", "stop", "--time", "0", name).CombinedOutput(); err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	o.awaitEnded(first, "stop")
	before := runDirs(t, o.evidence)
	if out, err := o.run("up", "--task", "check", "--", "true"); err != nil {
		t.Fatalf("ai up after re-approval: %v\n%s", err, out)
	}
	if bound := o.boundCheckImages(newest(before, runDirs(t, o.evidence))); bound["verify"] != retagged {
		t.Fatalf("the new run bound check images %v, not the re-approved %s", bound, retagged)
	}
}
