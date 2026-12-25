package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LogEntry is one log record kept for the admin page.
type LogEntry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	Attrs   string    `json:"attrs,omitempty"`
}

// LogBuffer keeps the most recent info-and-above log records, in memory and,
// after Persist, in a file.
type LogBuffer struct {
	mu      sync.Mutex
	path    string
	file    *os.File
	lines   int // in the file
	entries []LogEntry
	next    int
	full    bool
}

// NewLogBuffer returns a buffer that holds up to size records.
func NewLogBuffer(size int) *LogBuffer {
	if size < 1 {
		size = 1
	}
	return &LogBuffer{entries: make([]LogEntry, size)}
}

// Persist loads the records an earlier run left in path, and keeps them there
// from now on, one JSON object per line.
func (b *LogBuffer) Persist(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	fresh := b.entriesLocked()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b.next, b.full = 0, false
	for line := range bytes.Lines(data) {
		var e LogEntry
		if json.Unmarshal(line, &e) == nil && !e.Time.IsZero() { // else half a line of a crash
			b.putLocked(e)
		}
	}
	for _, e := range fresh {
		b.putLocked(e)
	}
	b.path = path
	return b.rewriteLocked()
}

// rewriteLocked writes the file anew with only the records in the buffer.
func (b *LogBuffer) rewriteLocked() error {
	if b.file != nil {
		_ = b.file.Close()
		b.file = nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	entries := b.entriesLocked()
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(b.path+".tmp", buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(b.path+".tmp", b.path); err != nil {
		return err
	}
	f, err := os.OpenFile(b.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b.file, b.lines = f, len(entries)
	return nil
}

func (b *LogBuffer) add(e LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.putLocked(e)
	if b.file == nil {
		return
	}
	// Errors are not logged: that would end up here again.
	if line, err := json.Marshal(e); err == nil {
		_, _ = b.file.Write(append(line, '\n'))
		b.lines++
	}
	if b.lines >= 3*len(b.entries) {
		_ = b.rewriteLocked()
	}
}

func (b *LogBuffer) putLocked(e LogEntry) {
	b.entries[b.next] = e
	b.next = (b.next + 1) % len(b.entries)
	if b.next == 0 {
		b.full = true
	}
}

// Entries returns the buffered records, oldest first.
func (b *LogBuffer) Entries() []LogEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entriesLocked()
}

func (b *LogBuffer) entriesLocked() []LogEntry {
	if !b.full {
		return append([]LogEntry(nil), b.entries[:b.next]...)
	}
	out := make([]LogEntry, 0, len(b.entries))
	out = append(out, b.entries[b.next:]...)
	return append(out, b.entries[:b.next]...)
}

// Handler wraps inner so that every record it handles at info level or
// above is also kept in the buffer. Debug and trace records are not kept:
// they can hold message bodies and tokens.
func (b *LogBuffer) Handler(inner slog.Handler) slog.Handler {
	return &teeHandler{inner: inner, buf: b}
}

type teeHandler struct {
	inner  slog.Handler
	buf    *LogBuffer
	attrs  []string // pre-rendered "key=value" from WithAttrs
	prefix string   // group prefix, e.g. "req."
}

func (h *teeHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelInfo || h.inner.Enabled(ctx, l)
}

func (h *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelInfo {
		parts := append([]string(nil), h.attrs...)
		r.Attrs(func(a slog.Attr) bool {
			parts = appendAttr(parts, h.prefix, a)
			return true
		})
		h.buf.add(LogEntry{Time: r.Time, Level: r.Level.String(), Message: r.Message, Attrs: strings.Join(parts, " ")})
	}
	if h.inner.Enabled(ctx, r.Level) {
		return h.inner.Handle(ctx, r)
	}
	return nil
}

func (h *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.inner = h.inner.WithAttrs(attrs)
	c.attrs = append([]string(nil), h.attrs...)
	for _, a := range attrs {
		c.attrs = appendAttr(c.attrs, h.prefix, a)
	}
	return &c
}

func (h *teeHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.inner = h.inner.WithGroup(name)
	if name != "" {
		c.prefix = h.prefix + name + "."
	}
	return &c
}

func appendAttr(parts []string, prefix string, a slog.Attr) []string {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return parts
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			parts = appendAttr(parts, p, g)
		}
		return parts
	}
	v := a.Value.String()
	if strings.ContainsAny(v, " \t\n\"") {
		v = fmt.Sprintf("%q", v)
	}
	return append(parts, prefix+a.Key+"="+v)
}
