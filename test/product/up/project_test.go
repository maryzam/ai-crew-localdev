package up_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/project"
)

func TestCheckoutThatWouldMountHomeOrHostStateIsRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	checkoutAt := func(parts ...string) string {
		dir := filepath.Join(append([]string{home}, parts...)...)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	ordinary := checkoutAt("code", "demo")
	if _, err := project.Init(ordinary, project.InitOptions{}); err != nil {
		t.Fatalf("an ordinary checkout under home was refused: %v", err)
	}
	if _, err := project.Load(ordinary); err != nil {
		t.Fatalf("an ordinary checkout under home did not load: %v", err)
	}

	checkoutAt()
	folderInDotfilesRepo := filepath.Join(home, "notes")
	if err := os.MkdirAll(folderInDotfilesRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := project.Init(folderInDotfilesRepo, project.InitOptions{}); err == nil {
		t.Fatal("a home directory tracked by git was accepted as the project to mount")
	}

	for _, hostState := range [][]string{
		{".config", "ai-crew", "scratch"},
		{".local", "share", "ai-crew", "scratch"},
		{"run", "ai-crew", "scratch"},
		{".claude"},
		{".config", "gh", "extensions"},
	} {
		if _, err := project.Init(checkoutAt(hostState...), project.InitOptions{}); err == nil {
			t.Fatalf("a checkout inside host state at %v was accepted", hostState)
		}
	}
}

func TestCheckoutInsideAnotherCheckoutIsRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	outer := filepath.Join(home, "code", "demo")
	worktree := filepath.Join(outer, ".claude", "worktrees", "feature")
	for _, dir := range []string{outer, worktree} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := project.Init(worktree, project.InitOptions{}); err != nil {
		t.Fatalf("a worktree was refused before its enclosing checkout had a profile: %v", err)
	}
	if _, err := project.Init(outer, project.InitOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := project.Load(worktree); err == nil {
		t.Fatal("a checkout whose path another task container's agent can replace was accepted for mounting")
	}
	if _, err := project.Load(outer); err != nil {
		t.Fatalf("the enclosing checkout stopped loading: %v", err)
	}
}
