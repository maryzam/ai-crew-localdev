package evidence

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	CheckArtifactBudget = 5 << 30
	checkPruningJournal = "checks-pruning.jsonl"
)

type plannedRemoval struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

func (r *Root) PruneCheckArtifacts(directory string, budget int64) error {
	r.checkPruning.Lock()
	defer r.checkPruning.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	finished, err := fs.Glob(root.FS(), "executions/*/result.json")
	if err != nil {
		return err
	}
	var items []prunable
	var total int64
	for _, result := range finished {
		for _, name := range []string{"log", "log.tail"} {
			if err := ctx.Err(); err != nil {
				return err
			}
			artifact := filepath.Join(filepath.Dir(result), name)
			path := filepath.Join(directory, artifact)
			size, modified, err := measure(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			items = append(items, prunable{name: artifact, path: path, size: size, modified: modified})
			total += size
		}
	}
	if total <= budget {
		return nil
	}
	sortPrunables(items)
	var planned []plannedRemoval
	for excess := total - budget; excess > 0 && len(planned) < len(items); {
		item := items[len(planned)]
		planned, excess = append(planned, plannedRemoval{Name: item.name, Bytes: item.size}), excess-item.size
	}
	if err := r.Append(checkPruningJournal, map[string]any{"time": time.Now().UTC(), "artifact_bytes": total, "budget_bytes": budget, "removals": planned}); err != nil {
		return err
	}
	for _, removal := range planned {
		if err := root.RemoveAll(removal.Name); err != nil {
			return err
		}
		if err := securefile.SyncDirectory(filepath.Join(directory, filepath.Dir(removal.Name))); err != nil {
			return err
		}
	}
	return nil
}
