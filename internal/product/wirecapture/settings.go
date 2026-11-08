package wirecapture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

const (
	settingsFile  = "wire-capture.json"
	settingsLimit = 4 << 10
)

type Settings struct {
	Enabled bool `json:"enabled"`
}

func LoadSettings(configDir string) (Settings, error) {
	path := filepath.Join(configDir, settingsFile)
	data, err := securefile.ReadOwnerOnly(path, settingsLimit)
	if errors.Is(err, os.ErrNotExist) {
		return Settings{Enabled: true}, nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("wire capture settings %s: %w", path, err)
	}
	enabled, ok := decodeEnabled(data)
	if !ok {
		return Settings{}, fmt.Errorf("wire capture settings %s must hold only {\"enabled\": true|false}; fix it or run 'ai capture on'", path)
	}
	return Settings{Enabled: enabled}, nil
}

func decodeEnabled(data []byte) (bool, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decoder.Decode(&stored); err != nil || stored.Enabled == nil {
		return false, false
	}
	var trailing json.RawMessage
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return false, false
	}
	return *stored.Enabled, true
}

func SaveSettings(configDir string, settings Settings) error {
	if err := securefile.EnsureOwnerOnlyDir(configDir); err != nil {
		return err
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return securefile.WriteOwnerOnly(filepath.Join(configDir, settingsFile), append(data, '\n'))
}
