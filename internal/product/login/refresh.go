package login

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
	"golang.org/x/sys/unix"
)

const (
	reasonRefresh       = "host_refresh"
	decisionPruneFailed = "prune_failed"
	refreshStaging      = ".refresh-"
)

var ErrLoginBusy = errors.New("a login is in progress; the host refresh was deferred")

type HostLogin struct {
	agent  agents.Agent
	paths  Paths
	arch   string
	now    func() time.Time
	mu     sync.Mutex
	cached journalIdentity
	data   []byte
}

type journalIdentity struct {
	dev, ino uint64
	size     int64
	mtime    int64
}

func NewHostLogin(registry agents.Registry, name string) (*HostLogin, error) {
	agent, ok := registry.Find(name)
	if !ok {
		return nil, fmt.Errorf("unsupported agent %q", name)
	}
	paths, err := ResolvePaths(agent)
	if err != nil {
		return nil, err
	}
	return &HostLogin{agent: agent, paths: paths, arch: runtime.GOARCH, now: time.Now}, nil
}

func (h *HostLogin) Current() (Credential, error) {
	record, err := h.latest()
	if err != nil {
		return Credential{}, err
	}
	return verifyPublication(h.agent, h.paths, record, h.arch)
}

func (h *HostLogin) RefreshBinary() (string, string, error) {
	current, err := h.Current()
	if err == nil && current.RefreshBinary == "" {
		err = fmt.Errorf("%s logins have no host refresh binary", h.agent.Name)
	}
	return current.RefreshBinary, current.RefreshBinarySHA256, err
}

func (h *HostLogin) Load() ([]byte, error) {
	identity, err := h.journalIdentity()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.data != nil && identity == h.cached {
		return bytes.Clone(h.data), nil
	}
	record, err := h.latest()
	if err != nil {
		return nil, err
	}
	data, err := h.readGeneration(record)
	if err != nil {
		return nil, err
	}
	h.cached, h.data = identity, data
	return bytes.Clone(data), nil
}

func (h *HostLogin) Refresh(rotate func(home string) error) error {
	if h.agent.Refresh == nil {
		return fmt.Errorf("%s logins are not refreshed on the host", h.agent.Name)
	}
	lock, err := securefile.LockDirectory(h.paths.LoginRoot, 0)
	if errors.Is(err, securefile.ErrBusy) {
		return ErrLoginBusy
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := h.sweepStaging(); err != nil {
		return err
	}
	record, err := h.latest()
	if err != nil {
		return err
	}
	base, err := h.readGeneration(record)
	if err != nil {
		return err
	}
	home, err := os.MkdirTemp(h.paths.LoginRoot, refreshStaging+h.agent.Name+"-")
	if err != nil {
		return fmt.Errorf("create %s refresh staging: %w", h.agent.Name, err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	if err := securefile.WriteOwnerOnly(filepath.Join(home, h.agent.CredentialFile), base); err != nil {
		return fmt.Errorf("stage %s login for refresh: %w", h.agent.Name, err)
	}
	if err := rotate(home); err != nil {
		return err
	}
	next, err := codexCredential(filepath.Join(home, h.agent.CredentialFile), h.agent.CredentialLimit, h.now())
	if err != nil {
		return fmt.Errorf("refreshed %s login is incomplete: %w", h.agent.Name, err)
	}
	journal, err := evidence.Open(h.paths.Evidence)
	if err != nil {
		return err
	}
	publication := custodyRecord{Agent: h.agent.Name, Decision: decisionPublished, Reason: reasonRefresh, BinaryHash: h.agent.Refresh.SHA256[h.arch]}
	published, err := publishCredential(journal, h.agent, h.paths, next, publication, func(record *custodyRecord) { record.Time = h.now().UTC() }, h.arch)
	if published.Generation != "" && err != nil {
		_ = journal.Append(custodyJournal, custodyRecord{Time: h.now().UTC(), Agent: h.agent.Name, Decision: decisionPruneFailed, Generation: published.Generation, Reason: err.Error()})
		return nil
	}
	return err
}

func (h *HostLogin) latest() (custodyRecord, error) {
	journal, err := evidence.Open(h.paths.Evidence)
	if err != nil {
		return custodyRecord{}, err
	}
	return latestPublication(journal, h.agent.Name)
}

func (h *HostLogin) readGeneration(record custodyRecord) ([]byte, error) {
	if !generationName.MatchString(record.Generation) {
		return nil, fmt.Errorf("published %s generation %q is invalid", h.agent.Name, record.Generation)
	}
	if err := securefile.RequireOwnerOnlyDir(filepath.Join(h.paths.AgentRoot, record.Generation)); err != nil {
		return nil, fmt.Errorf("published %s generation: %w", h.agent.Name, err)
	}
	data, err := securefile.ReadOwnerOnly(filepath.Join(h.paths.AgentRoot, record.Generation, h.agent.CredentialFile), h.agent.CredentialLimit)
	if err != nil {
		return nil, fmt.Errorf("read published %s login: %w", h.agent.Name, err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != record.CredentialHash {
		return nil, fmt.Errorf("published %s credential is not authoritative: content does not match the recorded SHA-256", h.agent.Name)
	}
	return data, nil
}

func (h *HostLogin) journalIdentity() (journalIdentity, error) {
	path := filepath.Join(h.paths.Evidence, custodyJournal)
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return journalIdentity{}, fmt.Errorf("custody journal: %w", err)
	}
	return journalIdentity{dev: stat.Dev, ino: stat.Ino, size: stat.Size, mtime: stat.Mtim.Nano()}, nil
}

func (h *HostLogin) sweepStaging() error {
	entries, err := os.ReadDir(h.paths.LoginRoot)
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), refreshStaging) {
			failures = append(failures, os.RemoveAll(filepath.Join(h.paths.LoginRoot, entry.Name())))
		}
	}
	return errors.Join(failures...)
}
