package checks

import (
	"fmt"
	"path/filepath"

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

type scratchRoot struct {
	Filesystem [2]int32 `json:"filesystem"`
	Device     uint64   `json:"device"`
	Inode      uint64   `json:"inode"`
}

func (r *Runner) scratchPath(j *job) string {
	return filepath.Join(r.options.Scratch, j.execution)
}

func (r *Runner) inspectScratch() (scratchBudget, scratchRoot, error) {
	path := r.options.Scratch
	fd, err := unix.Open(path, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDONLY, 0)
	if err != nil {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("checks need an owner-only scratch filesystem at %s: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var directory unix.Stat_t
	if err := unix.Fstat(fd, &directory); err != nil {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("inspect check scratch directory: %w", err)
	}
	if directory.Uid != uint32(unix.Geteuid()) || directory.Mode&0o777 != 0o700 {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("check scratch %s must be an owner-only directory with mode 0700", path)
	}
	var scratch, evidence unix.Statfs_t
	if err := unix.Fstatfs(fd, &scratch); err != nil {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("inspect check scratch: %w", err)
	}
	if err := unix.Statfs(r.options.Store.Dir, &evidence); err != nil {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("inspect check evidence: %w", err)
	}
	if scratch.Fsid == evidence.Fsid {
		return scratchBudget{}, scratchRoot{}, fmt.Errorf("check scratch %s must be on a separate filesystem from evidence", path)
	}
	budget, err := boundedScratch(path, scratch)
	return budget, scratchRoot{Filesystem: scratch.Fsid.Val, Device: directory.Dev, Inode: directory.Ino}, err
}

func (r *Runner) requireScratch(j *job) error {
	budget, root, err := r.inspectScratch()
	if err != nil {
		return err
	}
	if j.ScratchRoot != nil && (j.Disk == nil || *j.ScratchRoot != root || *j.Disk != budget) {
		return fmt.Errorf("check %s needs its original scratch directory and storage limits at %s", j.execution, r.options.Scratch)
	}
	return nil
}

func boundedScratch(path string, stat unix.Statfs_t) (scratchBudget, error) {
	blockSize := uint64(stat.Frsize)
	if stat.Frsize <= 0 || stat.Blocks == 0 || stat.Blocks > maxScratchBytes/blockSize || stat.Files == 0 || stat.Files > maxScratchInodes || stat.Flags&unix.ST_RDONLY != 0 {
		return scratchBudget{}, fmt.Errorf("check scratch %s needs a writable filesystem with at most %d bytes and %d inodes", path, maxScratchBytes, maxScratchInodes)
	}
	return scratchBudget{Bytes: stat.Blocks * blockSize, Inodes: stat.Files}, nil
}
