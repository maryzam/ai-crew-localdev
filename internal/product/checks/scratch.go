package checks

import (
	"fmt"
	"path/filepath"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

const (
	maxScratchBytes  uint64 = 16 << 30
	maxScratchInodes uint64 = 4 << 20
)

type scratchBudget struct {
	Bytes  uint64 `json:"bytes"`
	Inodes uint64 `json:"inodes"`
}

func (r *Runner) scratchPath(j *job) string {
	return filepath.Join(r.options.Scratch, j.execution)
}

func (r *Runner) scratchCapacity() (scratchBudget, error) {
	path := r.options.Scratch
	if err := securefile.RequireOwnerOnlyDir(path); err != nil {
		return scratchBudget{}, fmt.Errorf("checks need an owner-only scratch filesystem at %s: %w", path, err)
	}
	var scratch, evidence unix.Statfs_t
	if err := unix.Statfs(path, &scratch); err != nil {
		return scratchBudget{}, fmt.Errorf("inspect check scratch: %w", err)
	}
	if err := unix.Statfs(r.options.Store.Dir, &evidence); err != nil {
		return scratchBudget{}, fmt.Errorf("inspect check evidence: %w", err)
	}
	if scratch.Fsid == evidence.Fsid {
		return scratchBudget{}, fmt.Errorf("check scratch %s must be on a separate filesystem from evidence", path)
	}
	return boundedScratch(path, scratch)
}

func boundedScratch(path string, stat unix.Statfs_t) (scratchBudget, error) {
	blockSize := uint64(stat.Frsize)
	if stat.Frsize <= 0 || stat.Blocks == 0 || stat.Blocks > maxScratchBytes/blockSize || stat.Files == 0 || stat.Files > maxScratchInodes || stat.Flags&unix.ST_RDONLY != 0 {
		return scratchBudget{}, fmt.Errorf("check scratch %s needs a writable filesystem with at most %d bytes and %d inodes", path, maxScratchBytes, maxScratchInodes)
	}
	return scratchBudget{Bytes: stat.Blocks * blockSize, Inodes: stat.Files}, nil
}
