package login

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

func TestHostRefreshPublishesNewGenerationThroughCustody(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	first := mustLogin(t, registry, "codex")
	host, err := NewHostLogin(registry, "codex")
	if err != nil {
		t.Fatal(err)
	}
	refreshed := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"rotated"}}`)
	if err := host.Publish(refreshed); err != nil {
		t.Fatal(err)
	}
	current, err := Current(registry, "codex")
	if err != nil || current.Generation == first.Generation {
		t.Fatalf("refresh did not publish a new generation: %#v, %v", current, err)
	}
	loaded, err := host.Load()
	if err != nil || !bytes.Equal(loaded, refreshed) {
		t.Fatalf("loaded %q, %v", loaded, err)
	}
	agent, _ := registry.Find("codex")
	paths, _ := ResolvePaths(agent)
	records := custodyRecords(t, paths)
	last := records[len(records)-1]
	if decisions(records) != "login_requested,credential_published,credential_published" || last.Reason != reasonRefresh || last.CredentialHash != sha256Hex(refreshed) {
		t.Fatalf("custody records = %#v", records)
	}
	if entries, err := os.ReadDir(paths.AgentRoot); err != nil || len(entries) != 1 {
		t.Fatalf("superseded generation kept: %v, %v", entries, err)
	}
}

func TestHostRefreshWaitsForNoLoginAndRefusesClaude(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	mustLogin(t, registry, "codex")
	mustLogin(t, registry, "claude")
	claude, _ := NewHostLogin(registry, "claude")
	if err := claude.Publish([]byte("token")); err == nil {
		t.Fatal("a Claude login was published by host refresh")
	}
	host, _ := NewHostLogin(registry, "codex")
	lock, err := securefile.LockDirectory(host.StagingRoot(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	before, _ := Current(registry, "codex")
	if err := host.Publish([]byte(`{}`)); err == nil || !strings.Contains(err.Error(), "login is in progress") {
		t.Fatalf("refresh published during a login: %v", err)
	}
	if after, _ := Current(registry, "codex"); after != before {
		t.Fatal("refused refresh changed the published login")
	}
}
