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
	var items []prunable
	var total int64
	for _, parent := range []string{"[A-Za-z0-9]*/*/*", ".unfinished/*"} {
		for _, name := range []string{"log", "log.tail", "out"} {
			matches, err := fs.Glob(root.FS(), parent+"/"+name)
			if err != nil {
				return err
			}
			for _, artifact := range matches {
				if err := ctx.Err(); err != nil {
					return err
				}
				path := filepath.Join(directory, artifact)
				size, modified, err := measure(path)
				if err != nil {
					return err
				}
				items = append(items, prunable{name: artifact, path: path, size: size, modified: modified})
				total += size
			}
		}
	}
	if total <= budget {
		return nil
	}
	sortPrunables(items)
	if err := r.Append(checkPruningJournal, map[string]any{"time": time.Now().UTC(), "artifact_bytes": total, "budget_bytes": budget}); err != nil {
		return err
	}
	for _, item := range items {
		if total <= budget {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.Append(checkPruningJournal, map[string]any{"time": time.Now().UTC(), "planned_removal": item.name, "bytes": item.size}); err != nil {
			return err
		}
		if err := root.RemoveAll(item.name); err != nil {
			return err
		}
		if err := securefile.SyncDirectory(filepath.Dir(item.path)); err != nil {
			return err
		}
		total -= item.size
	}
	return nil
}
