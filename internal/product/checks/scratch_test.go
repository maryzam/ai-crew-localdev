package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestScratchCapacityEnforcesBothBudgets(t *testing.T) {
	good := unix.Statfs_t{Blocks: maxScratchBytes / 4096, Frsize: 4096, Files: maxScratchInodes}
	budget, err := boundedScratch("scratch", good)
	if err != nil || budget.Bytes != maxScratchBytes || budget.Inodes != maxScratchInodes {
		t.Fatalf("the filesystem budget was not recorded: %+v, %v", budget, err)
	}
	for name, change := range map[string]func(*unix.Statfs_t){
		"too many bytes":   func(stat *unix.Statfs_t) { stat.Blocks++ },
		"too many inodes":  func(stat *unix.Statfs_t) { stat.Files++ },
		"no inode count":   func(stat *unix.Statfs_t) { stat.Files = 0 },
		"no fragment size": func(stat *unix.Statfs_t) { stat.Frsize = 0 },
		"read-only":        func(stat *unix.Statfs_t) { stat.Flags = unix.ST_RDONLY },
	} {
		t.Run(name, func(t *testing.T) {
			stat := good
			change(&stat)
			if _, err := boundedScratch("scratch", stat); err == nil {
				t.Fatal("scratch accepted an unusable filesystem")
			}
		})
	}
}

func TestScratchFilesystemEnforcesByteAndInodeLimits(t *testing.T) {
	scratch := os.Getenv("AI_CREW_TEST_TINY_CHECK_SCRATCH")
	if scratch == "" {
		t.Skip("requires a private small filesystem fixture")
	}
	runner := Runner{options: Options{Scratch: scratch, Store: Store{Dir: t.TempDir()}}}
	budget, _, err := runner.inspectScratch()
	if err != nil || budget.Bytes > 4<<20 || budget.Inodes > 128 {
		t.Fatalf("expected a filesystem fixture capped at 4 MiB and 128 inodes: %+v, %v", budget, err)
	}
	dir, err := os.MkdirTemp(scratch, "budget-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	assertEvidence := func(name string) {
		t.Helper()
		if err := writeJSON(filepath.Join(runner.options.Store.Dir, name+".json"), map[string]string{"state": "scratch exhausted"}); err != nil {
			t.Fatalf("scratch exhaustion stopped durable evidence writes: %v", err)
		}
	}
	large := filepath.Join(dir, "large")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	block := make([]byte, 4096)
	var written uint64
	for {
		n, err := file.Write(block)
		written += uint64(n)
		if errors.Is(err, unix.ENOSPC) {
			if written == 0 || written > budget.Bytes {
				t.Fatalf("written bytes %d did not match the enforced limit %d", written, budget.Bytes)
			}
			break
		}
		if err != nil || written > budget.Bytes {
			t.Fatalf("scratch writes exceeded the byte limit: %d bytes, %v", written, err)
		}
	}
	assertEvidence("byte-budget")
	if err := errors.Join(file.Close(), os.Remove(large)); err != nil {
		t.Fatal(err)
	}
	for index := uint64(0); index < budget.Inodes; index++ {
		err := os.WriteFile(filepath.Join(dir, strconv.FormatUint(index, 10)), nil, 0o600)
		if errors.Is(err, unix.ENOSPC) {
			assertEvidence("inode-budget")
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("the filesystem allowed writes through its inode limit")
}

func TestCheckApprovalRejectsPersistentCachesBeforeInspectingTheImage(t *testing.T) {
	proposed := []byte(`{"checks":{"verify":{"image":"fixture","command":["true"],"caches":["/cache/build"]}}}`)
	_, err := Approve(context.Background(), proposed, func(context.Context, string) (string, error) {
		t.Fatal("approval inspected an image for a definition with persistent caches")
		return "", nil
	})
	if err == nil || !strings.Contains(err.Error(), persistentCachesDisabled) {
		t.Fatalf("approval accepted persistent caches: %v", err)
	}
}
