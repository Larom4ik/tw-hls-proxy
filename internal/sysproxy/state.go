package sysproxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BackupState stores the original Windows AutoConfigURL value before tw-hls-proxy modifies it.
type BackupState struct {
	Active                bool      `json:"active"`
	PACURL                string    `json:"pac_url"`
	HadAutoConfigURL      bool      `json:"had_auto_config_url"`
	PreviousAutoConfigURL string    `json:"previous_auto_config_url"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// Manager safely applies and restores Windows system PAC proxy settings.
type Manager struct {
	statePath string
}

// NewManager creates a system proxy manager storing backup state at statePath (e.g., state.json).
func NewManager(statePath string) *Manager {
	return &Manager{statePath: statePath}
}

// StatePath returns the path to state.json.
func (m *Manager) StatePath() string {
	return m.statePath
}

// LoadState reads the saved backup state if present.
func (m *Manager) LoadState() (*BackupState, error) {
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var st BackupState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (m *Manager) saveState(st BackupState) error {
	if err := os.MkdirAll(filepath.Dir(m.statePath), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.statePath); err != nil {
		// Fallback on Windows if target exists
		_ = os.Remove(m.statePath)
		return os.Rename(tmp, m.statePath)
	}
	return nil
}

func (m *Manager) removeState() {
	_ = os.Remove(m.statePath)
}

// IsOwnPACURL returns true if a registry AutoConfigURL was created by tw-hls-proxy.
func IsOwnPACURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return (strings.HasPrefix(s, "http://127.0.0.1:") || strings.HasPrefix(s, "http://localhost:")) &&
		strings.Contains(s, "/proxy.pac")
}
