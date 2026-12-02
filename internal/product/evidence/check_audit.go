package evidence

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

func (r *Root) ReplayCheckAudit(run, event, execution string, data any, budget int64) error {
	dir, err := r.RunDir(run)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, AuditFile)
	match, err := checkAuditContains(path, event, execution, data, budget)
	if err != nil {
		return err
	}
	if match {
		return securefile.SyncDirectory(dir)
	}
	return r.AppendAudit(run, event, data)
}

func checkAuditContains(path, event, execution string, data any, budget int64) (bool, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	if err := requireCompleteOwnerOnlyJournal(file); err != nil {
		return false, err
	}
	want, err := json.Marshal(data)
	if err != nil {
		return false, err
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		budget -= int64(len(line)) + 1
		if budget < -(16 << 20) {
			return false, errors.New("check audit replay exceeded its read budget")
		}
		if !bytes.Contains(line, []byte(execution)) {
			continue
		}
		var recorded RunEvent
		if err := json.Unmarshal(line, &recorded); err != nil {
			return false, err
		}
		if recorded.Event != event {
			continue
		}
		var id struct{ Execution string }
		if err := json.Unmarshal(recorded.Data, &id); err != nil {
			return false, err
		}
		if id.Execution == execution {
			if !bytes.Equal(recorded.Data, want) {
				return false, fmt.Errorf("conflicting %s evidence for check %s", event, execution)
			}
			return true, file.Sync()
		}
	}
	return false, scanner.Err()
}
