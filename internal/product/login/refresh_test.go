package login

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
	base, err := host.Load()
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(host.paths.LoginRoot, refreshStaging+"codex-crashed")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	refreshed := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"x.eyJleHAiOjQxMDI0NDQ4MDB9.y","refresh_token":"rotated","account_id":"account"}}`)
	err = host.Refresh(func(home string) error {
		staged, err := securefile.ReadOwnerOnly(filepath.Join(home, "auth.json"), 1<<20)
		if err != nil || !bytes.Equal(staged, base) {
			t.Errorf("staged login %q, %v", staged, err)
		}
		return os.WriteFile(filepath.Join(home, "auth.json"), refreshed, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := Current(registry, "codex")
	if err != nil || current.Generation == first.Generation {
		t.Fatalf("refresh did not publish a new generation: %#v, %v", current, err)
	}
	if loaded, err := host.Load(); err != nil || !bytes.Equal(loaded, refreshed) {
		t.Fatalf("loaded %q, %v", loaded, err)
	}
	records := custodyRecords(t, host.paths)
	last := records[len(records)-1]
	if decisions(records) != "login_requested,credential_published,credential_published" || last.Reason != reasonRefresh || last.CredentialHash != sha256Hex(refreshed) || last.BinaryHash != sha256Hex(podman.refreshBinary) {
		t.Fatalf("custody records = %#v", records)
	}
	entries, err := os.ReadDir(host.paths.LoginRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "codex" {
			t.Fatalf("refresh left %s in the login root", entry.Name())
		}
	}
}

func TestHostRefreshDefersDuringLoginWithoutRotating(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	mustLogin(t, registry, "codex")
	mustLogin(t, registry, "claude")
	claude, _ := NewHostLogin(registry, "claude")
	if err := claude.Refresh(func(string) error { return nil }); err == nil {
		t.Fatal("a Claude login was refreshed on the host")
	}
	host, _ := NewHostLogin(registry, "codex")
	lock, err := securefile.LockDirectory(host.paths.LoginRoot, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	before, _ := Current(registry, "codex")
	rotated := false
	err = host.Refresh(func(string) error { rotated = true; return nil })
	if !errors.Is(err, ErrLoginBusy) || rotated {
		t.Fatalf("refresh ran during a login: %v, rotated %t", err, rotated)
	}
	if after, _ := Current(registry, "codex"); after != before {
		t.Fatal("deferred refresh changed the published login")
	}
}

func TestHostLoadRefusesBytesThatDoNotMatchCustody(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	current := mustLogin(t, registry, "codex")
	if err := os.WriteFile(current.Path, []byte(`{"auth_mode":"chatgpt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	host, _ := NewHostLogin(registry, "codex")
	if _, err := host.Load(); err == nil {
		t.Fatal("rewritten credential bytes were loaded")
	}
}

func TestHostRefreshPublishesOnlyACheckedLogin(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	before := mustLogin(t, registry, "codex")
	host, _ := NewHostLogin(registry, "codex")
	err := host.Refresh(func(home string) error {
		return os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"chatgpt","tokens":{}}`), 0o600)
	})
	if err == nil {
		t.Fatal("an incomplete refreshed login was published")
	}
	if after, _ := Current(registry, "codex"); after != before {
		t.Fatal("rejected refresh changed the published login")
	}
}

func TestHostRefreshKeepsPublicationWhenPruneFails(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	mustLogin(t, registry, "codex")
	host, _ := NewHostLogin(registry, "codex")
	stuck := filepath.Join(host.paths.AgentRoot, "stuck")
	if err := os.Mkdir(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "held"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	refreshed := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"x.eyJleHAiOjQxMDI0NDQ4MDB9.y","refresh_token":"rotated","account_id":"account"}}`)
	err := host.Refresh(func(home string) error {
		return os.WriteFile(filepath.Join(home, "auth.json"), refreshed, 0o600)
	})
	if err != nil {
		t.Fatalf("a published refresh failed because pruning failed: %v", err)
	}
	current, err := Current(registry, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if loaded, err := host.Load(); err != nil || !bytes.Equal(loaded, refreshed) {
		t.Fatalf("loaded %q, %v", loaded, err)
	}
	records := custodyRecords(t, host.paths)
	last := records[len(records)-1]
	if last.Decision != decisionPruneFailed || last.Generation != current.Generation {
		t.Fatalf("prune failure evidence = %#v", last)
	}
}

func TestHostLoadRefusesASharedGenerationDirectory(t *testing.T) {
	podman := installFakePodman(t)
	registry := pinnedRegistry(podman.refreshBinary)
	current := mustLogin(t, registry, "codex")
	if err := os.Chmod(filepath.Dir(current.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	host, _ := NewHostLogin(registry, "codex")
	if _, err := host.Load(); err == nil {
		t.Fatal("a login in a shared directory was loaded")
	}
}
