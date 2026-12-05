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
	malformed, err := EachLine(filepath.Join(dir, AuditFile), func(line []byte) error {
		if !bytes.Contains(line, []byte(execution)) {
			return nil
		}
		var recorded RunEvent
		var id struct{ Execution string }
		if err := json.Unmarshal(line, &recorded); err != nil || recorded.Event != event {
			return err
		}
		if err := json.Unmarshal(recorded.Data, &id); err != nil || id.Execution != execution {
			return err
		}
		found, conflicting = true, conflicting || !bytes.Equal(recorded.Data, want)
		return nil
	})
	switch {
	case err != nil:
		return err
	case malformed != 0:
		return fmt.Errorf("cannot replay check %s with %d malformed audit records", execution, malformed)
	case conflicting:
		return fmt.Errorf("conflicting %s evidence for check %s", event, execution)
	case found:
		return nil
	}
	return r.AppendAudit(run, event, data)
}
