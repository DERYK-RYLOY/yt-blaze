package fastdl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Settings are the user-adjustable preferences persisted between launches.
// Everything here is safe to edit while downloads are running; the backend
// applies new values to downloads that start afterwards.
type Settings struct {
	OutputDir      string `json:"output_dir"`
	Connections    int    `json:"connections"`     // connections per file (1-16, aria2's hard cap)
	MaxParallel    int    `json:"max_parallel"`    // simultaneous downloads (1-6)
	ClipboardWatch bool   `json:"clipboard_watch"` // auto-fill a YouTube link copied elsewhere
	FinishSound    bool   `json:"finish_sound"`    // chime when a download completes
	Accent         string `json:"accent"`          // blaze | ice | violet | emerald
}

// accent values the UI knows how to render.
var accents = map[string]bool{
	"blaze":   true,
	"ice":     true,
	"violet":  true,
	"emerald": true,
}

// SettingsPath is the on-disk location of settings.json, inside the user's
// roaming config directory so it survives app updates.
func SettingsPath() (string, error) {
	dir, err := appDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "settings.json"), nil
}

// appDataDir returns %APPDATA%\YTBlaze (or the platform equivalent),
// creating it if needed. History and settings live here - never inside the
// downloads folder, where they would clutter the user's files.
func appDataDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			base = filepath.Join(home, ".config")
		} else {
			return "", err
		}
	}
	dir := filepath.Join(base, "YTBlaze")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}

// DefaultSettings returns the defaults for a fresh install.
func DefaultSettings() Settings {
	return Settings{
		OutputDir:      filepath.Join(userHomeDir(), "Downloads", "YT Blaze"),
		Connections:    16,
		MaxParallel:    3,
		ClipboardWatch: true,
		FinishSound:    true,
		Accent:         "blaze",
	}
}

// LoadSettings reads settings.json, falling back to defaults for missing or
// invalid values. It never fails: a corrupt file simply yields defaults.
func LoadSettings() Settings {
	s := DefaultSettings()
	path, err := SettingsPath()
	if err != nil {
		return s
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(data, &s)
	return s.normalized()
}

// normalized clamps every field into a safe, renderable range.
func (s Settings) normalized() Settings {
	d := DefaultSettings()
	if strings.TrimSpace(s.OutputDir) == "" {
		s.OutputDir = d.OutputDir
	}
	s.OutputDir = filepath.Clean(s.OutputDir)
	s.Connections = clampInt(s.Connections, 1, maxConnections)
	s.MaxParallel = clampInt(s.MaxParallel, 1, 6)
	if !accents[s.Accent] {
		s.Accent = d.Accent
	}
	return s
}

// SaveSettings validates and atomically writes settings to disk.
func SaveSettings(s Settings) (Settings, error) {
	s = s.normalized()
	path, err := SettingsPath()
	if err != nil {
		return s, err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return s, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return s, fmt.Errorf("write settings: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return s, fmt.Errorf("commit settings: %w", err)
	}
	return s, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// maxConnections is aria2's documented ceiling for --max-connection-per-server
// and --split. Anything above it makes addUri reject the whole download.
const maxConnections = 16

// clampConnections keeps engine options inside aria2's accepted range.
func clampConnections(n int) int {
	return clampInt(n, 1, maxConnections)
}
