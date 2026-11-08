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
	refreshed := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"rotated"}}`)
	err = host.Refresh(func(home string) ([]byte, error) {
		staged, err := securefile.ReadOwnerOnly(filepath.Join(home, "auth.json"), 1<<20)
		if err != nil || !bytes.Equal(staged, base) {
			t.Errorf("staged login %q, %v", staged, err)
		}
		return refreshed, nil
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
	if err := claude.Refresh(func(string) ([]byte, error) { return nil, nil }); err == nil {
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
	err = host.Refresh(func(string) ([]byte, error) { rotated = true; return []byte(`{}`), nil })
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
