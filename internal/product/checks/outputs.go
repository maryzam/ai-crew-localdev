package checks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

const (
	rawDir          = "raw"
	rawOutDir       = "raw/out"
	outputScanLimit = 4096
)

func measureSource(ctx context.Context, work string) (int64, error) {
	var total int64
	err := filepath.WalkDir(filepath.Join(work, srcDir), func(_ string, entry fs.DirEntry, err error) error {
		if err := errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func collectOutputs(scratch, work string, result *Result) error {
	raw := filepath.Join(scratch, rawOutDir)
	if _, err := os.Lstat(raw); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), podmanBudget)
	defer cancel()
	if _, err := podmanOutput(ctx, "unshare", "chown", "-hR", "0:0", "--", raw); err != nil {
		return err
	}
	input, err := os.Open(raw)
	if err != nil {
		return fmt.Errorf("open check outputs: %w", err)
	}
	defer func() { _ = input.Close() }()
	target := filepath.Join(work, outDir)
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}
	entries, err := input.ReadDir(outputScanLimit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(entries) > outputScanLimit {
		return fmt.Errorf("output scan exceeded %d entries", outputScanLimit)
	}
	defer func() { slices.Sort(result.Outputs) }()
	for _, entry := range entries {
		if len(result.Outputs) == OutputFiles {
			break
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || !outputShape.MatchString(name) {
			continue
		}
		data, save, err := readOutput(input, name, OutputLimit-result.OutputBytes)
		if err != nil {
			return err
		}
		if !save {
			continue
		}
		if err := securefile.WriteOwnerOnly(filepath.Join(target, name), data); err != nil {
			return err
		}
		result.Outputs, result.OutputBytes = append(result.Outputs, name), result.OutputBytes+int64(len(data))
		if name == summaryFile {
			result.Summary = strings.ToValidUTF8(string(data[:min(len(data), SummaryLimit)]), "�")
		}
	}
	return nil
}

func readOutput(dir *os.File, name string, limit int64) ([]byte, bool, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, fmt.Errorf("open check output %q: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false, err
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	return data, int64(len(data)) <= limit, err
}
