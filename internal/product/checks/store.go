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
	StateAbsent   = "absent"
	StateQueued   = "queued"
	StateRunning  = "running"
	StatePassed   = "passed"
	StateFailed   = "failed"
	StateError    = "error"
	LogFile       = "log"
	resultFile    = "result.json"
	cachesFile    = "caches.json"
	tailFile      = "log.tail"
	outDir        = "out"
	srcDir        = "src"
	sourceTree    = "src/tree"
	workDir       = ".work"
	unfinished    = ".unfinished"
	requestFile   = "request.json"
	recordLimit   = 1 << 20
	timeoutReason = "the check ran longer than its "
)

var (
	commitShape = regexp.MustCompile(`^[0-9a-f]{40}$`)
	outputShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`)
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

type CacheUse struct {
	Path          string `json:"path"`
	Volume        string `json:"volume"`
	LastWriter    string `json:"last_writer,omitempty"`
	UnknownWriter string `json:"unknown_writer,omitempty"`
}

type Result struct {
	Execution        string     `json:"execution"`
	Key              string     `json:"key"`
	Repository       string     `json:"repository"`
	Check            string     `json:"check"`
	DefinitionSHA256 string     `json:"definition_sha256"`
	Definition       Definition `json:"definition"`
	Head             string     `json:"head"`
	Base             string     `json:"base,omitempty"`
	Run              string     `json:"run"`
	State            string     `json:"state"`
	ExitCode         int        `json:"exit_code"`
	Reason           string     `json:"reason,omitempty"`
	Started          time.Time  `json:"started"`
	Finished         time.Time  `json:"finished"`
	Caches           []CacheUse `json:"caches,omitempty"`
	SourceBytes      int64      `json:"source_bytes"`
	OutputBytes      int64      `json:"output_bytes"`
	LogBytes         int64      `json:"log_bytes"`
	LogTruncated     bool       `json:"log_truncated,omitempty"`
	Outputs          []string   `json:"outputs,omitempty"`
}

func (r Result) retryable() bool {
	return r.State == StateError && !strings.HasPrefix(r.Reason, timeoutReason)
}

type Status struct {
	State     string
	Position  int
	Execution string
	Result    *Result
}

type Store struct{ Dir string }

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

func (s Store) Excerpt(repository, key, name string, limit int64) (string, bool, error) {
	if limit <= 0 {
		return "", false, errors.New("excerpt limit must be positive")
	}
	limit = min(limit, TailLimit)
	path := filepath.Join(s.resultDir(repository, key), tailFile)
	if name != LogFile {
		if !outputShape.MatchString(name) {
			return "", false, fmt.Errorf("output %q is not a valid output name", name)
		}
		path = filepath.Join(s.resultDir(repository, key), outDir, name)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false, &os.PathError{Op: "open", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("output %q is not a regular file", name)
	}
	start := max(info.Size()-limit, 0)
	data, err := io.ReadAll(io.NewSectionReader(file, start, limit))
	return strings.ToValidUTF8(string(data), "�"), start > 0, err
}

func (s Store) lastWriters(repository string) (map[string]string, error) {
	writers := map[string]string{}
	err := readJSON(filepath.Join(s.Dir, repository, cachesFile), &writers)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return writers, err
}

func (s Store) recordWriters(repository string, writers map[string]string) error {
	if err := s.ensureRepository(repository); err != nil {
		return err
	}
	return writeJSON(filepath.Join(s.Dir, repository, cachesFile), writers)
}

func (s Store) supersede(repository, key, by string) (string, error) {
	current, now := s.resultDir(repository, key), time.Now().UTC()
	moved := current + ".superseded-" + now.Format("20060102T150405.000000000Z")
	if err := writeJSON(filepath.Join(current, "superseded.json"), map[string]any{"superseded_at": now, "by": by}); err != nil {
		return "", err
	}
	if err := os.Rename(current, moved); err != nil {
		return "", err
	}
	return moved, securefile.SyncDirectory(filepath.Dir(current))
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

func moveAttempt(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return errors.Join(securefile.SyncDirectory(filepath.Dir(to)), securefile.SyncDirectory(filepath.Dir(from)))
}
