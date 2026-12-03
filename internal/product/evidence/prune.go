package evidence

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

var ErrTelemetryBudgetExceeded = errors.New("telemetry budget exceeded by active runs")

const (
	tombstonePrefix  = ".pruned-"
	recoveredPruning = "completed an interrupted prune"
)

var tombstoneName = regexp.MustCompile(`^\.pruned-([0-9a-f]{32})-(` + regexp.QuoteMeta(TelemetryFile) + `|` + WireDir + `)$`)

type PrunedTelemetry struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Run    string    `json:"run"`
	File   string    `json:"file"`
	Bytes  int64     `json:"bytes"`
	Reason string    `json:"reason"`
}

type prunable struct {
	run      string
	name     string
	path     string
	size     int64
	modified time.Time
}

func (r *Root) PruneTelemetry(budget int64, active map[string]bool) ([]PrunedTelemetry, error) {
	runs := filepath.Join(r.path, RunsDir)
	if err := securefile.EnsureOwnerOnlyDir(runs); err != nil {
		return nil, err
	}
	lock, err := securefile.LockDirectory(runs, runLockBudget)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	recovered, err := r.finishInterruptedPrunes()
	if err != nil {
		return recovered, err
	}
	items, total, err := r.prunables()
	if err != nil {
		return nil, err
	}
	var activeBytes int64
	for _, item := range items {
		if active[item.run] {
			activeBytes += item.size
		}
	}
	if activeBytes > budget {
		return recovered, fmt.Errorf("%w: active runs hold %d bytes against a %d byte budget", ErrTelemetryBudgetExceeded, activeBytes, budget)
	}
	pruned := recovered
	for _, item := range items {
		if total <= budget {
			return pruned, nil
		}
		if active[item.run] {
			continue
		}
		record, err := r.prune(item, total, budget)
		if err != nil {
			return pruned, err
		}
		total -= record.Bytes
		pruned = append(pruned, record)
	}
	return pruned, nil
}

func (r *Root) prune(item prunable, total, budget int64) (PrunedTelemetry, error) {
	runDir := filepath.Dir(item.path)
	lock, err := securefile.LockDirectory(runDir, runLockBudget)
	if err != nil {
		return PrunedTelemetry{}, err
	}
	defer func() { _ = lock.Close() }()
	size, _, err := measure(item.path)
	if err != nil {
		return PrunedTelemetry{}, fmt.Errorf("inspect %s for pruning: %w", item.path, err)
	}
	id, err := pruneID()
	if err != nil {
		return PrunedTelemetry{}, err
	}
	tombstone := filepath.Join(runDir, tombstonePrefix+id+"-"+item.name)
	if err := moveDurably(runDir, item.path, tombstone); err != nil {
		return PrunedTelemetry{}, fmt.Errorf("set aside %s for pruning: %w", item.path, err)
	}
	record := PrunedTelemetry{ID: id, Time: time.Now().UTC(), Run: item.run, File: item.name, Bytes: size, Reason: fmt.Sprintf("telemetry total %d bytes exceeds budget %d", total, budget)}
	if err := r.recordPrune(record); err != nil {
		if restoreErr := moveDurably(runDir, tombstone, item.path); restoreErr != nil {
			return PrunedTelemetry{}, errors.Join(err, fmt.Errorf("restore %s; the next prune will finish it: %w", item.path, restoreErr))
		}
		return PrunedTelemetry{}, err
	}
	return record, removeDurably(runDir, tombstone)
}

func (r *Root) finishInterruptedPrunes() ([]PrunedTelemetry, error) {
	tombstones, err := filepath.Glob(filepath.Join(r.path, RunsDir, "*", tombstonePrefix+"*"))
	if err != nil || len(tombstones) == 0 {
		return nil, err
	}
	recorded, err := r.recordedPrunes()
	if err != nil {
		return nil, err
	}
	var finished []PrunedTelemetry
	for _, tombstone := range tombstones {
		record, err := r.finishPrune(tombstone, recorded)
		if err != nil {
			return finished, err
		}
		if record != nil {
			finished = append(finished, *record)
		}
	}
	return finished, nil
}

func (r *Root) finishPrune(tombstone string, recorded map[string]bool) (*PrunedTelemetry, error) {
	runDir := filepath.Dir(tombstone)
	match := tombstoneName.FindStringSubmatch(filepath.Base(tombstone))
	if match == nil || !runName.MatchString(filepath.Base(runDir)) {
		return nil, fmt.Errorf("unexpected pruning leftover %s", tombstone)
	}
	lock, err := securefile.LockDirectory(runDir, runLockBudget)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	var record *PrunedTelemetry
	if !recorded[match[1]] {
		size, _, err := measure(tombstone)
		if err != nil {
			return nil, fmt.Errorf("inspect %s for pruning: %w", tombstone, err)
		}
		record = &PrunedTelemetry{ID: match[1], Time: time.Now().UTC(), Run: filepath.Base(runDir), File: match[2], Bytes: size, Reason: recoveredPruning}
		if err := r.recordPrune(*record); err != nil {
			return nil, err
		}
	}
	return record, removeDurably(runDir, tombstone)
}

func (r *Root) recordedPrunes() (map[string]bool, error) {
	recorded := map[string]bool{}
	_, err := EachLine(r.PruningPath(), func(line []byte) error {
		var record PrunedTelemetry
		if err := json.Unmarshal(line, &record); err != nil {
			return err
		}
		recorded[record.ID] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read pruning records: %w", err)
	}
	return recorded, nil
}

func (r *Root) recordPrune(record PrunedTelemetry) error {
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := AppendLine(r.PruningPath(), line, true); err != nil {
		return fmt.Errorf("record pruning: %w", err)
	}
	return nil
}

func moveDurably(dir, from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return securefile.SyncDirectory(dir)
}

func removeDurably(dir, path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("prune %s: %w", path, err)
	}
	if err := securefile.SyncDirectory(dir); err != nil {
		return fmt.Errorf("prune %s: %w", path, err)
	}
	return nil
}

func pruneID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("create prune ID: %w", err)
	}
	return hex.EncodeToString(value), nil
}

func (r *Root) prunables() ([]prunable, int64, error) {
	entries, err := os.ReadDir(filepath.Join(r.path, RunsDir))
	if err != nil {
		return nil, 0, fmt.Errorf("list runs: %w", err)
	}
	var items []prunable
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() || !runName.MatchString(entry.Name()) {
			continue
		}
		for _, name := range []string{TelemetryFile, WireDir} {
			path := filepath.Join(r.path, RunsDir, entry.Name(), name)
			size, modified, err := measure(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, 0, err
			}
			items = append(items, prunable{run: entry.Name(), name: name, path: path, size: size, modified: modified})
			total += size
		}
	}
	sortPrunables(items)
	return items, total, nil
}

func sortPrunables(items []prunable) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].modified.Equal(items[j].modified) {
			return items[i].path < items[j].path
		}
		return items[i].modified.Before(items[j].modified)
	})
}

func measure(path string) (int64, time.Time, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	if info.Mode().IsRegular() {
		return info.Size(), info.ModTime(), nil
	}
	if !info.IsDir() {
		return 0, time.Time{}, fmt.Errorf("%s is neither a regular file nor a directory", path)
	}
	var size int64
	modified := info.ModTime()
	err = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		file, err := entry.Info()
		if err != nil {
			return err
		}
		size += file.Size()
		if file.ModTime().After(modified) {
			modified = file.ModTime()
		}
		return nil
	})
	return size, modified, err
}

func Size(path string) (int64, error) {
	size, _, err := measure(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	return size, err
}
