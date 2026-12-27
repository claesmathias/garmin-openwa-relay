package relay

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Forwarded records a WhatsApp message the relay posted on behalf of a
// Garmin message, so that a WhatsApp reply quoting it can be routed back.
type Forwarded struct {
	// Stanza is the WhatsApp stanza ID of the posted message.
	Stanza string `json:"stanza"`
	// ChatID is the WhatsApp chat the message was posted in.
	ChatID string `json:"chat_id"`
	// GarminFrom is the Garmin sender address exactly as Garmin reported it;
	// it is used as the recipient of the reply.
	GarminFrom string `json:"garmin_from"`
	// ConversationID is the Garmin conversation UUID.
	ConversationID uuid.UUID `json:"conversation_id"`
	SentAt         time.Time `json:"sent_at"`
}

// MsgStore persists Forwarded records across restarts.
type MsgStore struct {
	mu       sync.RWMutex
	path     string
	window   time.Duration
	messages map[string]Forwarded // keyed by Stanza
}

// NewMsgStore creates or loads the store in sessionDir. Records older than
// windowDays are dropped.
func NewMsgStore(sessionDir string, windowDays int) (*MsgStore, error) {
	if windowDays <= 0 {
		windowDays = 7
	}
	s := &MsgStore{
		path:     filepath.Join(sessionDir, "forwarded_messages.json"),
		window:   time.Duration(windowDays) * 24 * time.Hour,
		messages: make(map[string]Forwarded),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Add records a forwarded message.
func (s *MsgStore) Add(f Forwarded) error {
	if f.Stanza == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages[f.Stanza] = f
	return s.save()
}

// Lookup returns the record for a stanza ID if it exists and is within the window.
func (s *MsgStore) Lookup(stanza string) (Forwarded, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.messages[stanza]
	if !ok || time.Since(f.SentAt) > s.window {
		return Forwarded{}, false
	}
	return f, true
}

// Latest returns the most recent record for a chat within the window.
func (s *MsgStore) Latest(chat string) (Forwarded, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best Forwarded
	found := false
	for _, f := range s.messages {
		if f.ChatID != chat || time.Since(f.SentAt) > s.window {
			continue
		}
		if !found || f.SentAt.After(best.SentAt) {
			best, found = f, true
		}
	}
	return best, found
}

func (s *MsgStore) load() error {
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("loading message store: %w", err)
	}
	var list []Forwarded
	if err := json.Unmarshal(data, &list); err != nil {
		// It only says whom a reply goes to: no reason not to start.
		slog.Warn("Could not read which messages were forwarded; replies to earlier ones need a new Garmin message", "path", s.path, "error", err)
		return nil
	}
	for _, f := range list {
		if time.Since(f.SentAt) <= s.window {
			s.messages[f.Stanza] = f
		}
	}
	return nil
}

// save writes the store atomically. Caller holds s.mu.
func (s *MsgStore) save() error {
	list := make([]Forwarded, 0, len(s.messages))
	for k, f := range s.messages {
		if time.Since(f.SentAt) > s.window {
			delete(s.messages, k)
			continue
		}
		list = append(list, f)
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
