package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

const (
	StateAbsent    = "absent"
	StateBusy      = "busy"
	StateRunning   = "running"
	StatePassed    = "passed"
	StateFailed    = "failed"
	StateTimeout   = "timeout"
	StateError     = "error"
	StateAbandoned = "abandoned"
	SummaryLimit   = 1 << 10
	executionsDir  = "executions"
	attemptFile    = "attempt.json"
	resultFile     = "result.json"
	supersededFile = "superseded.json"
	logFile        = "log"
	tailFile       = "log.tail"
	srcDir         = "src"
	sourceTree     = "src/tree"
	rawDir         = "raw"
	rawOutDir      = "raw/out"
	summaryFile    = "summary"
	recordLimit    = 1 << 20
)

var (
	commitShape    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	executionShape = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

type Request struct {
	Repository string     `json:"repository"`
	Check      string     `json:"check"`
	Definition Definition `json:"definition"`
	Head       string     `json:"head"`
	Run        string     `json:"run"`
	Prefix     string     `json:"prefix"`
}

func (r Request) Key() string {
	digest := sha256.Sum256([]byte(r.Repository + "\n" + r.Check + "\n" + r.Definition.Digest() + "\n" + r.Head))
	return hex.EncodeToString(digest[:])
}

func (r Request) validate() error {
	err := github.ValidateRepository(r.Repository)
	switch {
	case err != nil:
	case !commitShape.MatchString(r.Head):
		err = errors.New("the head must be a full 40-character commit SHA")
	case r.Run == "":
		err = errors.New("a check request needs the requesting run")
	default:
		err = Set{r.Check: r.Definition}.Validate()
	}
	if err != nil {
		return Refusal{Reason: err.Error()}
	}
	return nil
}

type Result struct {
	Execution        string     `json:"execution"`
	Key              string     `json:"key"`
	Repository       string     `json:"repository"`
	Check            string     `json:"check"`
	DefinitionSHA256 string     `json:"definition_sha256"`
	Definition       Definition `json:"definition"`
	Head             string     `json:"head"`
	Run              string     `json:"run"`
	State            string     `json:"state"`
	ExitCode         int        `json:"exit_code"`
	Reason           string     `json:"reason,omitempty"`
	Started          time.Time  `json:"started"`
	Finished         time.Time  `json:"finished"`
	LogTruncated     bool       `json:"log_truncated,omitempty"`
	Summary          string     `json:"summary,omitempty"`
}

func (r Result) Final() bool {
	return r.State == StatePassed || r.State == StateFailed || r.State == StateTimeout
}

type checkTimeout struct{ budget time.Duration }

func (t checkTimeout) Error() string {
	return fmt.Sprintf("the check ran longer than its %s budget and was stopped", t.budget)
}

type Status struct {
	State     string
	Execution string
	Result    *Result
}

func (r *Runner) executionDir(execution string) string {
	return filepath.Join(r.options.Dir, executionsDir, execution)
}

func (r *Runner) Tail(execution string, limit int64) (string, bool, error) {
	if !executionShape.MatchString(execution) {
		return "", false, Refusal{Reason: "an execution ID is 16 lowercase hexadecimal characters"}
	}
	path := filepath.Join(r.executionDir(execution), tailFile)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("the log tail of %s is not a regular file", execution)
	}
	limit = min(limit, TailLimit)
	start := max(info.Size()-limit, 0)
	data, err := io.ReadAll(io.NewSectionReader(file, start, limit))
	return strings.ToValidUTF8(string(data), "�"), start > 0, err
}

func readJSON(path string, target any) error {
	data, err := securefile.ReadOwnerOnly(path, recordLimit)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return securefile.WriteOwnerOnly(path, append(data, '\n'))
}
