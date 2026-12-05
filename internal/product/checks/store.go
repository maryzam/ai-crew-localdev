package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	StateAbsent    = "absent"
	StatePreparing = "preparing"
	StateBusy      = "busy"
	StateRunning   = "running"
	StatePassed    = "passed"
	StateFailed    = "failed"
	StateError     = "error"
	LogFile        = "log"
	SummaryLimit   = 1 << 10
	summaryFile    = "summary"
	resultFile     = "result.json"
	tailFile       = "log.tail"
	outDir         = "out"
	srcDir         = "src"
	sourceTree     = "src/tree"
	workDir        = ".work"
	unfinished     = ".unfinished"
	executionsDir  = ".executions"
	recordLimit    = 1 << 20
)

var (
	commitShape    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	executionShape = regexp.MustCompile(`^[0-9a-f]{16}$`)
	keyShape       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	outputShape    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`)
)

type Request struct {
	Repository string
	Check      string
	Definition Definition
	Head       string
	Base       string
	Run        string
}

func (r Request) Key() string {
	digest := sha256.Sum256([]byte(r.Repository + "\n" + r.Check + "\n" + r.Definition.Digest() + "\n" + r.Head + "\n" + r.Base))
	return hex.EncodeToString(digest[:])
}

func (r Request) validate() error {
	err := github.ValidateRepository(r.Repository)
	switch {
	case err != nil:
	case !commitShape.MatchString(r.Head) || (r.Base != "" && !commitShape.MatchString(r.Base)):
		err = errors.New("head and base must be full 40-character commit SHAs")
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
	Execution        string         `json:"execution"`
	Key              string         `json:"key"`
	Repository       string         `json:"repository"`
	Check            string         `json:"check"`
	DefinitionSHA256 string         `json:"definition_sha256"`
	Definition       Definition     `json:"definition"`
	Head             string         `json:"head"`
	Base             string         `json:"base,omitempty"`
	Run              string         `json:"run"`
	State            string         `json:"state"`
	ExitCode         int            `json:"exit_code"`
	Reason           string         `json:"reason,omitempty"`
	Retryable        bool           `json:"retryable,omitempty"`
	Started          time.Time      `json:"started"`
	Finished         time.Time      `json:"finished"`
	Disk             *scratchBudget `json:"disk,omitempty"`
	SourceBytes      int64          `json:"source_bytes"`
	OutputBytes      int64          `json:"output_bytes"`
	LogBytes         int64          `json:"log_bytes"`
	LogTruncated     bool           `json:"log_truncated,omitempty"`
	Outputs          []string       `json:"outputs,omitempty"`
	Summary          string         `json:"summary,omitempty"`
}

func (r Result) retryable() bool {
	return r.State == StateError && r.Retryable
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

func (s Status) canStart() bool {
	return s.State == StateAbsent || s.Result != nil && s.Result.retryable()
}

type Store struct{ Dir string }

type executionResult struct {
	Repository string `json:"repository"`
	Key        string `json:"key"`
}

func (s Store) index(result Result) error {
	return writeJSON(filepath.Join(s.Dir, executionsDir, result.Execution), executionResult{Repository: result.Repository, Key: result.Key})
}

func (s Store) currentExecution(execution string) (Result, error) {
	missing := Refusal{Reason: "execution " + execution + " has no current stored result"}
	var index executionResult
	if err := readJSON(filepath.Join(s.Dir, executionsDir, execution), &index); errors.Is(err, os.ErrNotExist) {
		return Result{}, missing
	} else if err != nil {
		return Result{}, err
	}
	if err := github.ValidateRepository(index.Repository); err != nil || !keyShape.MatchString(index.Key) {
		return Result{}, errors.New("invalid check execution index")
	}
	result, found, err := s.Result(index.Repository, index.Key)
	if err != nil {
		return Result{}, err
	}
	if !found || result.Execution != execution || result.Repository != index.Repository || result.Key != index.Key {
		return Result{}, missing
	}
	return result, nil
}

func (s Store) resultDir(repository, key string) string {
	return filepath.Join(s.Dir, repository, key)
}

func (s Store) Result(repository, key string) (Result, bool, error) {
	var result Result
	err := readJSON(filepath.Join(s.resultDir(repository, key), resultFile), &result)
	if errors.Is(err, os.ErrNotExist) {
		return result, false, nil
	}
	return result, err == nil, err
}

func (s Store) excerpt(repository, key, name string, limit int64) (string, bool, error) {
	if limit <= 0 {
		return "", false, errors.New("excerpt limit must be positive")
	}
	path, maximum := filepath.Join(s.resultDir(repository, key), tailFile), int64(TailLimit)
	if name != LogFile {
		path = filepath.Join(s.resultDir(repository, key), outDir, name)
		maximum = OutputLimit
	}
	data, err := securefile.ReadOwnerOnly(path, maximum)
	start := max(int64(len(data))-min(limit, TailLimit), 0)
	return strings.ToValidUTF8(string(data[start:]), "�"), start > 0, err
}

func (s Store) supersede(repository, key, by string) error {
	current, now := s.resultDir(repository, key), time.Now().UTC()
	moved := current + ".superseded-" + now.Format("20060102T150405.000000000Z")
	if err := os.Rename(current, moved); err != nil {
		return err
	}
	err := writeJSON(filepath.Join(moved, "superseded.json"), map[string]any{"superseded_at": now, "by": by})
	return errors.Join(err, securefile.SyncDirectory(filepath.Dir(current)))
}

func (s Store) ensureRepository(repository string) error {
	owner, _, _ := strings.Cut(repository, "/")
	ownerDir := filepath.Join(s.Dir, owner)
	if err := securefile.EnsureOwnerOnlyDir(ownerDir); err != nil {
		return err
	}
	return errors.Join(securefile.EnsureOwnerOnlyDir(filepath.Join(s.Dir, repository)), securefile.SyncDirectory(s.Dir), securefile.SyncDirectory(ownerDir))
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
