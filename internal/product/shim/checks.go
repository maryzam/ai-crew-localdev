package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
)

const retryLater = 75

var checkExit = map[string]int{"passed": 0, "running": retryLater, "busy": retryLater}

func (s Shim) Check(ctx context.Context, name, revision string) int {
	resolved, err := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--end-of-options", revision+"^{commit}").Output()
	if err != nil {
		return s.fail(fmt.Errorf("%s is not a commit in this checkout", revision))
	}
	_, answer, err := s.do(ctx, http.MethodPost, "/checks/"+url.PathEscape(name)+"?head="+strings.TrimSpace(string(resolved)), "", nil, requestBudget)
	var reply struct {
		State string `json:"state"`
	}
	if err == nil && json.Unmarshal(answer, &reply) != nil {
		err = errors.New(string(bytes.TrimSpace(answer)))
	}
	if err != nil {
		return s.fail(err)
	}
	_, _ = s.Out.Write(answer)
	if code, known := checkExit[reply.State]; known {
		return code
	}
	return 1
}
