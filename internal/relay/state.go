package relay

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	gm "garmin-openwa-relay/internal/hermes"
)

// outgoingTTL is how long the delivery of a message sent to Garmin is followed.
const outgoingTTL = 7 * 24 * time.Hour

// Outgoing is a WhatsApp message handed to Garmin, followed until delivered.
type Outgoing struct {
	Chat      string           `json:"chat"`
	WAID      string           `json:"wa_id"`
	Text      string           `json:"text,omitempty"` // its start, for notices
	HistoryID string           `json:"history_id,omitempty"`
	SentAt    time.Time        `json:"sent_at"`
	Status    gm.MessageStatus `json:"status,omitempty"`
	// Pending is a status the chat could not be told about yet.
	Pending gm.MessageStatus `json:"pending,omitempty"`
}

// Position is the last position posted in a chat for one Garmin sender.
type Position struct {
	Name     string          `json:"name"`
	Location gm.UserLocation `json:"location"`
	Time     time.Time       `json:"time"`
}

// State is what the relay remembers across restarts, in relay_state.json in
// the session directory.
type State struct {
	mu   sync.Mutex
	path string
	log  *slog.Logger
	d    stateData
	// early holds statuses that came in before the answer to the send did.
	early map[uuid.UUID]gm.MessageStatus
}

type stateData struct {
	// Account is the Garmin account all of this is about.
	Account string `json:"account"`
	// Baseline is when the relay first ran for this account: older Garmin
	// messages are never relayed.
	Baseline time.Time `json:"baseline"`
	// SyncedAt is up to when missed Garmin messages were last looked for.
	SyncedAt time.Time `json:"synced_at"`
	// Seen are the messages dealt with, by seenSet key.
	Seen        map[string]time.Time           `json:"seen,omitempty"`
	Outgoing    map[uuid.UUID]Outgoing         `json:"outgoing,omitempty"`
	Positions   map[string]map[string]Position `json:"positions,omitempty"` // chat -> Garmin sender
	LastContact map[string]time.Time           `json:"last_contact,omitempty"`
	Alerts      map[AlertType]time.Time        `json:"alerts,omitempty"`
	Traffic     TrafficStats                   `json:"traffic"`
	// FailingSince is when the relay began failing to start, if it does.
	FailingSince time.Time `json:"failing_since,omitzero"`
}

// OpenState reads the state in dir. One that is missing, unreadable or of
// another account starts empty, with now as its baseline.
func OpenState(dir, account string, log *slog.Logger) *State {
	s := &State{path: filepath.Join(dir, "relay_state.json"), log: log, early: map[uuid.UUID]gm.MessageStatus{}}
	data, err := os.ReadFile(s.path)
	if err == nil {
		err = json.Unmarshal(data, &s.d)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("Could not read the relay's state; starting afresh", "path", s.path, "error", err)
	}
	if err != nil || !SamePhone(s.d.Account, account) || s.d.Baseline.IsZero() {
		now := time.Now()
		s.d = stateData{Account: account, Baseline: now, SyncedAt: now, Traffic: TrafficStats{Since: now}, Alerts: s.d.Alerts, FailingSince: s.d.FailingSince}
	}
	mk(&s.d.Seen)
	mk(&s.d.Outgoing)
	mk(&s.d.Positions)
	mk(&s.d.LastContact)
	mk(&s.d.Alerts)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveLocked()
	return s
}

func mk[K comparable, V any](m *map[K]V) {
	if *m == nil {
		*m = map[K]V{}
	}
}

func (s *State) saveLocked() {
	maps.DeleteFunc(s.d.Outgoing, func(_ uuid.UUID, o Outgoing) bool { return time.Since(o.SentAt) > outgoingTTL })
	if err := writeJSONFile(s.path, s.d); err != nil {
		s.log.Error("Could not save the relay's state", "path", s.path, "error", err)
	}
}

// writeJSONFile replaces path with v as JSON, through a temporary file.
func writeJSONFile(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// update changes the state and saves it.
func (s *State) update(f func(d *stateData)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.d)
	s.saveLocked()
}

func (s *State) markSeen(key string, ttl time.Duration) {
	s.update(func(d *stateData) {
		now := time.Now()
		maps.DeleteFunc(d.Seen, func(_ string, t time.Time) bool { return now.Sub(t) > ttl })
		d.Seen[key] = now
	})
}

func (s *State) seen() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.d.Seen)
}

func (s *State) sync() (baseline, syncedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d.Baseline, s.d.SyncedAt
}

// contact records that a Garmin message was posted in chat, and the position
// in it if it has one that is newer than the one known.
func (s *State) contact(chat, from string, at time.Time, pos *Position) {
	s.update(func(d *stateData) {
		if at.After(d.LastContact[chat]) {
			d.LastContact[chat] = at
		}
		key := normalizeGarminAddr(from)
		if pos != nil && pos.Time.After(d.Positions[chat][key].Time) {
			if d.Positions[chat] == nil {
				d.Positions[chat] = map[string]Position{}
			}
			d.Positions[chat][key] = *pos
		}
	})
}

// positions returns the last positions posted in chat, newest first, and when
// a Garmin message was last posted there.
func (s *State) positions(chat string) (list []Position, contact time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list = slices.SortedFunc(maps.Values(s.d.Positions[chat]), func(a, b Position) int { return b.Time.Compare(a.Time) })
	return list, s.d.LastContact[chat]
}

// track follows a message sent to Garmin. It returns the status that came in
// for it already, if any.
func (s *State) track(id uuid.UUID, o Outgoing) (early gm.MessageStatus) {
	s.update(func(d *stateData) {
		d.Outgoing[id] = o
		early = s.early[id]
		delete(s.early, id)
	})
	return early
}

// statusRank orders statuses: a message only moves on to a higher one. Several
// devices report on one message: once one has it, another that does not no
// longer matters, whichever reports first.
func statusRank(st gm.MessageStatus) int {
	switch st {
	case gm.MessageStatusUndeliverable, gm.MessageStatusExpired:
		return 1
	case gm.MessageStatusDelivered:
		return 2
	case gm.MessageStatusRead:
		return 3
	}
	return 0
}

// setStatus records a new status of a followed message. It returns the
// message as it was before, and whether the status is news.
func (s *State) setStatus(id uuid.UUID, st gm.MessageStatus) (before Outgoing, news bool) {
	if statusRank(st) == 0 {
		return Outgoing{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.d.Outgoing[id]
	if !ok {
		if len(s.early) > 100 { // statuses of messages sent by other means
			clear(s.early)
		}
		if statusRank(st) > statusRank(s.early[id]) {
			s.early[id] = st
		}
		return Outgoing{}, false
	}
	if statusRank(st) <= statusRank(o.Status) {
		return o, false
	}
	before = o
	o.Status = st
	s.d.Outgoing[id] = o
	s.saveLocked()
	return before, true
}

// notShown takes back a status the chat could not be told about; pending
// returns it again.
func (s *State) notShown(id uuid.UUID, before, st gm.MessageStatus) {
	s.update(func(d *stateData) {
		if o, ok := d.Outgoing[id]; ok && o.Status == st {
			o.Status, o.Pending = before, st
			d.Outgoing[id] = o
		}
	})
}

// pending returns the statuses still to be shown, and forgets them.
func (s *State) pending() map[uuid.UUID]gm.MessageStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]gm.MessageStatus{}
	for id, o := range s.d.Outgoing {
		if o.Pending != "" {
			out[id] = o.Pending
			o.Pending = ""
			s.d.Outgoing[id] = o
		}
	}
	return out
}

// oldestUndelivered is when the oldest followed message without a final
// status was sent; zero when there is none.
func (s *State) oldestUndelivered() (oldest time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.d.Outgoing {
		if o.Status == "" && (oldest.IsZero() || o.SentAt.Before(oldest)) {
			oldest = o.SentAt
		}
	}
	return oldest
}

// alertDue reports whether an alert of type t may go out, and if so counts it
// as sent. The times survive restarts, so a relay that keeps failing to start
// does not alert every time.
func (s *State) alertDue(t AlertType, cooldown time.Duration) (due bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.d.Alerts[t]; ok && time.Since(last) < cooldown {
		return false
	}
	s.d.Alerts[t] = time.Now()
	s.saveLocked()
	return true
}

func (s *State) alertFailed(t AlertType) {
	s.update(func(d *stateData) { delete(d.Alerts, t) })
}

// failing notes that the relay does not start, and returns since when.
func (s *State) failing() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.d.FailingSince.IsZero() {
		s.d.FailingSince = time.Now()
		s.saveLocked()
	}
	return s.d.FailingSince
}

func (s *State) working() {
	s.update(func(d *stateData) { d.FailingSince = time.Time{} })
}

// snippet returns the first line of s, shortened to n characters.
func snippet(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
