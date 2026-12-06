package fastdl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// HistoryEntry is one completed download shown in the HISTORY panel.
// Entries are rich enough to re-download a link or open the finished file
// without asking the engine anything.
type HistoryEntry struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Title     string    `json:"title,omitempty"`
	Thumb     string    `json:"thumb,omitempty"`
	Path      string    `json:"path,omitempty"`
	SizeBytes int64     `json:"size_bytes,omitempty"`
	Container string    `json:"container,omitempty"`
	AudioOnly bool      `json:"audio_only,omitempty"`
	At        time.Time `json:"at"`
}

const historyLimit = 300

// History persists download history across restarts in the app data folder.
// A legacy history file found inside the downloads folder is migrated once.
type History struct {
	mu      sync.RWMutex
	path    string
	entries []HistoryEntry
}

// legacyHistoryEntry is the v1.4 on-disk shape (URL + timestamp only).
type legacyHistoryEntry struct {
	URL string    `json:"url"`
	At  time.Time `json:"at"`
}

// LoadHistory reads (or initializes) the history file in %APPDATA%\YTBlaze.
// legacyDir is scanned once for the old downloads-folder history file.
func LoadHistory(legacyDir string) *History {
	h := &History{}
	if dir, err := appDataDir(); err == nil {
		h.path = filepath.Join(dir, "history.json")
	}

	if h.path != "" {
		if data, err := os.ReadFile(h.path); err == nil {
			_ = json.Unmarshal(data, &h.entries)
			h.normalizeLocked()
			return h
		}
	}

	// One-time migration from the old location inside the downloads folder.
	if legacyDir != "" {
		legacy := filepath.Join(legacyDir, "ytblaze-history.json")
		if data, err := os.ReadFile(legacy); err == nil {
			var old []legacyHistoryEntry
			if json.Unmarshal(data, &old) == nil && len(old) > 0 {
				for i, e := range old {
					h.entries = append(h.entries, HistoryEntry{
						ID:  fmt.Sprintf("legacy-%d-%d", e.At.Unix(), i),
						URL: e.URL,
						At:  e.At,
					})
				}
				h.normalizeLocked()
				h.saveLocked()
				_ = os.Remove(legacy)
				return h
			}
		}
	}
	return h
}

// Add appends a finished download and saves immediately.
func (h *History) Add(e HistoryEntry) {
	if e.ID == "" {
		e.ID = fmt.Sprintf("h-%d", time.Now().UnixNano())
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(h.entries, e)
	h.normalizeLocked()
	h.saveLocked()
}

// List returns entries newest first.
func (h *History) List() []HistoryEntry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]HistoryEntry, 0, len(h.entries))
	for i := len(h.entries) - 1; i >= 0; i-- {
		out = append(out, h.entries[i])
	}
	return out
}

// Remove deletes one entry by ID.
func (h *History) Remove(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.entries) - 1; i >= 0; i-- {
		if h.entries[i].ID == id {
			h.entries = append(h.entries[:i], h.entries[i+1:]...)
			h.saveLocked()
			return true
		}
	}
	return false
}

// Clear wipes history (RESET CLEAR button).
func (h *History) Clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = nil
	h.saveLocked()
}

// normalizeLocked keeps the list bounded and fills in missing IDs served
// from older files.
func (h *History) normalizeLocked() {
	if len(h.entries) > historyLimit {
		h.entries = h.entries[len(h.entries)-historyLimit:]
	}
	for i := range h.entries {
		if h.entries[i].ID == "" {
			h.entries[i].ID = fmt.Sprintf("h-%d-%d", time.Now().UnixNano(), i)
		}
	}
}

func (h *History) saveLocked() {
	if h.path == "" {
		return
	}
	if len(h.entries) == 0 {
		_ = os.Remove(h.path)
		return
	}
	data, err := json.MarshalIndent(h.entries, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(h.path, data, 0644)
}
