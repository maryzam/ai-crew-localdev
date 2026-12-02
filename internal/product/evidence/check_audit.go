package evidence

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
)

func (r *Root) ReplayCheckAudit(run, event, execution string, data any) error {
	dir, err := r.RunDir(run)
	if err != nil {
		return err
	}
	want, err := json.Marshal(data)
	if err != nil {
		return err
	}
	found, conflicting := false, false
	if _, err := EachLine(filepath.Join(dir, AuditFile), func(line []byte) error {
		if !bytes.Contains(line, []byte(execution)) {
			return nil
		}
		var recorded RunEvent
		var id struct{ Execution string }
		if err := json.Unmarshal(line, &recorded); err != nil || recorded.Event != event || json.Unmarshal(recorded.Data, &id) != nil || id.Execution != execution {
			return err
		}
		found, conflicting = true, conflicting || !bytes.Equal(recorded.Data, want)
		return nil
	}); err != nil {
		return err
	}
	switch {
	case conflicting:
		return fmt.Errorf("conflicting %s evidence for check %s", event, execution)
	case found:
		return nil
	}
	return r.AppendAudit(run, event, data)
}
