package login

import (
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	refreshLockBudget = 5 * time.Second
	reasonRefresh     = "host_refresh"
)

type HostLogin struct {
	agent agents.Agent
	paths Paths
	arch  string
	now   func() time.Time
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
	journal, err := evidence.Open(h.paths.Evidence)
	if err != nil {
		return Credential{}, err
	}
	record, err := latestPublication(journal, h.agent.Name)
	if err != nil {
		return Credential{}, err
	}
	return verifyPublication(h.agent, h.paths, record, h.arch)
}

func (h *HostLogin) Load() ([]byte, error) {
	credential, err := h.Current()
	if err != nil {
		return nil, err
	}
	data, err := securefile.ReadOwnerOnly(credential.Path, h.agent.CredentialLimit)
	if err != nil {
		return nil, fmt.Errorf("read published %s login: %w", h.agent.Name, err)
	}
	return data, nil
}

func (h *HostLogin) StagingRoot() string { return h.paths.LoginRoot }

func (h *HostLogin) Publish(credential []byte) error {
	if h.agent.Refresh == nil {
		return fmt.Errorf("%s logins are not refreshed on the host", h.agent.Name)
	}
	lock, err := securefile.LockDirectory(h.paths.LoginRoot, refreshLockBudget)
	if errors.Is(err, securefile.ErrBusy) {
		return errors.New("a login is in progress; the refreshed credential was not published")
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	journal, err := evidence.Open(h.paths.Evidence)
	if err != nil {
		return err
	}
	record := custodyRecord{Agent: h.agent.Name, Decision: decisionPublished, Reason: reasonRefresh, BinaryHash: h.agent.Refresh.SHA256[h.arch]}
	_, err = publishCredential(journal, h.agent, h.paths, credential, record, func(record *custodyRecord) { record.Time = h.now().UTC() }, h.arch)
	return err
}
