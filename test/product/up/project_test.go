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
	if _, err := project.Init(ordinary, false); err != nil {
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
	if _, err := project.Init(folderInDotfilesRepo, false); err == nil {
		t.Fatal("a home directory tracked by git was accepted as the project to mount")
	}

	for _, hostState := range [][]string{
		{".config", "ai-crew", "scratch"},
		{".local", "share", "ai-crew", "scratch"},
		{"run", "ai-crew", "scratch"},
	} {
		if _, err := project.Init(checkoutAt(hostState...), false); err == nil {
			t.Fatalf("a checkout inside AI Crew host state at %v was accepted", hostState)
		}
	}
}
