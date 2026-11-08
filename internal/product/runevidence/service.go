package runevidence

import (
	"fmt"
	"slices"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/paths"
	"github.com/maryzam/ai-crew-localdev/internal/product/telemetry"
	"github.com/maryzam/ai-crew-localdev/internal/product/wirecapture"
)

type Exchange = wirecapture.Exchange

type Logs struct {
	Telemetry telemetry.Summary
	Wire      wirecapture.Summary
}

type Service struct{}

func New() Service { return Service{} }

func (Service) Logs(run string) (Logs, error) {
	root, run, err := openRun(run)
	if err != nil {
		return Logs{}, err
	}
	collected, err := telemetry.Summarize(root, run)
	if err != nil {
		return Logs{}, err
	}
	wire, err := wirecapture.Summarize(root, run)
	if err != nil {
		return Logs{}, err
	}
	return Logs{Telemetry: collected, Wire: wire}, nil
}

func (Service) Export(run string, visit func(Exchange, []byte, []byte) error) error {
	root, run, err := openRun(run)
	if err != nil {
		return err
	}
	return wirecapture.Each(root, run, visit)
}

func (Service) CaptureEnabled() (bool, error) {
	config, err := paths.Config()
	if err != nil {
		return false, err
	}
	settings, err := wirecapture.LoadSettings(config)
	return settings.Enabled, err
}

func (Service) SetCapture(enabled bool) error {
	config, err := paths.Config()
	if err != nil {
		return err
	}
	return wirecapture.SaveSettings(config, wirecapture.Settings{Enabled: enabled})
}

func openRun(run string) (*evidence.Root, string, error) {
	path, err := paths.Evidence()
	if err != nil {
		return nil, "", err
	}
	root, err := evidence.Open(path)
	if err != nil {
		return nil, "", err
	}
	if run == "" {
		run, err = root.LatestRun()
		return root, run, err
	}
	runs, err := root.Runs()
	if err != nil {
		return nil, "", err
	}
	if !slices.Contains(runs, run) {
		return nil, "", fmt.Errorf("no evidence for run %q", run)
	}
	return root, run, nil
}
