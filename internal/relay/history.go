package relay

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const maxHistory = 1000

// Directions and states of a HistoryEntry.
const (
	ToWhatsApp = "whatsapp"
	ToGarmin   = "garmin"

	HistoryWaiting   = "waiting"   // could not be sent yet, is tried again
	HistorySent      = "sent"      // handed over
	HistoryDelivered = "delivered" // Garmin reports it arrived
	HistoryRead      = "read"
	HistoryFailed    = "failed"
	HistoryDropped   = "dropped" // nowhere to send it
)

// HistoryEntry is one message for one chat.
type HistoryEntry struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"` // when the relay got it
	SentAt time.Time `json:"sent_at,omitzero"`
	To     string    `json:"to"` // ToWhatsApp or ToGarmin
	Garmin string    `json:"garmin"`
	Chat   string    `json:"chat,omitempty"`
	Name   string    `json:"name,omitempty"` // who wrote it, if known
	Kind   string    `json:"kind,omitempty"` // image, voice, location, ...; empty for text
	Text   string    `json:"text,omitempty"`
	Status string    `json:"status"`
	Error  string    `json:"error,omitempty"`
}

// History keeps the relayed messages for the admin page, in history.json in
// the session directory. A nil *History keeps nothing.
type History struct {
	mu      sync.Mutex
	path    string
	keep    time.Duration
	log     *slog.Logger
	entries []HistoryEntry // oldest first
}

// histories are the open ones by path: the admin page and the relay must
// share one, or each would write back what the other deleted.
var histories = struct {
	sync.Mutex
	m map[string]*History
}{m: map[string]*History{}}

// OpenHistory reads the history in dir. With days 0 it returns nil and
// deletes what an earlier setting kept.
func OpenHistory(dir string, days int, log *slog.Logger) *History {
	path := filepath.Join(dir, "history.json")
	key, err := filepath.Abs(path)
	if err != nil {
		key = path
	}
	histories.Lock()
	defer histories.Unlock()
	open := histories.m[key]
	if days <= 0 {
		open.Clear()
		delete(histories.m, key)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("Could not delete the message history", "path", path, "error", err)
		}
		return nil
	}
	keep := time.Duration(days) * 24 * time.Hour
	if open != nil {
		open.mu.Lock()
		defer open.mu.Unlock()
		open.keep = keep
		return open
	}
	h := &History{path: path, keep: keep, log: log}
	histories.m[key] = h
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &h.entries)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("Could not read the message history; starting a new one", "path", path, "error", err)
	}
	h.pruneLocked()
	return h
}

func (h *History) pruneLocked() {
	h.entries = slices.DeleteFunc(h.entries, func(e HistoryEntry) bool { return time.Since(e.Time) > h.keep })
	if n := len(h.entries) - maxHistory; n > 0 {
		h.entries = slices.Delete(h.entries, 0, n)
	}
}

func (h *History) saveLocked() {
	h.pruneLocked()
	if err := writeJSONFile(h.path, h.entries); err != nil {
		h.log.Error("Could not save the message history", "path", h.path, "error", err)
	}
}

// Add records a message and returns its ID ("" when no history is kept).
func (h *History) Add(e HistoryEntry) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e.ID, e.Time = uuid.NewString(), time.Now()
	if r := []rune(e.Text); len(r) > 2000 {
		e.Text = string(r[:2000]) + "…"
	}
	h.entries = append(h.entries, e)
	h.saveLocked()
	return e.ID
}

// SetStatus updates a message's status.
func (h *History) SetStatus(id, status string, err error) {
	if h == nil || id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.IndexFunc(h.entries, func(e HistoryEntry) bool { return e.ID == id })
	if i < 0 {
		return
	}
	h.entries[i].Status, h.entries[i].Error = status, ""
	if err != nil {
		h.entries[i].Error = err.Error()
	}
	h.saveLocked()
}

// List returns the messages, newest first.
func (h *History) List() []HistoryEntry {
	if h == nil {
		return []HistoryEntry{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked()
	out := append([]HistoryEntry{}, h.entries...)
	slices.Reverse(out)
	return out
}

// Clear deletes every message.
func (h *History) Clear() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = nil
	h.saveLocked()
}

// history returns the history the relay keeps, running or not.
func (a *Admin) history(w http.ResponseWriter) (h *History, days int, ok bool) {
	cfg, _, err := a.activeConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return nil, 0, false
	}
	if cfg.History.Days <= 0 {
		return nil, 0, true
	}
	return OpenHistory(sessionDirOf(cfg), cfg.History.Days, a.log), cfg.History.Days, true
}

func (a *Admin) handleMessages(w http.ResponseWriter, _ *http.Request) {
	if h, days, ok := a.history(w); ok {
		writeJSON(w, http.StatusOK, map[string]any{"messages": h.List(), "days": days})
	}
}

func (a *Admin) handleClearMessages(w http.ResponseWriter, _ *http.Request) {
	if h, _, ok := a.history(w); ok {
		h.Clear()
		a.log.Info("Message history cleared from the admin page")
		writeJSON(w, http.StatusOK, map[string]bool{"cleared": true})
	}
}
