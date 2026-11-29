package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OpenWA is a minimal client for the open-wa/wa-automate v5 EASY API.
//
// Method calls are POST /api/<namespace>/<method> with a flat JSON body and
// the X-API-Key header. Successful calls answer {"success": true, "data": ...};
// failures answer a non-2xx status with {"error": "..."}.
// Incoming events are read from the Server-Sent Events stream at /api/events.
type OpenWA struct {
	baseURL string
	apiKey  string
	http    *http.Client // bounded timeout, for method calls
	stream  *http.Client // no timeout, for the SSE stream
	log     *slog.Logger
}

// NewOpenWA creates a client for the EASY API described by cfg.
func NewOpenWA(cfg OpenWAConfig, log *slog.Logger) *OpenWA {
	return &OpenWA{
		baseURL: strings.TrimRight(cfg.URL, "/"),
		apiKey:  cfg.APIKey,
		http:    &http.Client{Timeout: 120 * time.Second},
		stream:  &http.Client{},
		log:     log,
	}
}

// OpenWAError is a non-2xx answer from the EASY API.
type OpenWAError struct {
	Path   string
	Status int
	Msg    string
}

func (e *OpenWAError) Error() string {
	return fmt.Sprintf("open-wa %s: HTTP %d: %s", e.Path, e.Status, e.Msg)
}

// call POSTs body to path and decodes the "data" field of the answer into out
// (out may be nil).
func (c *OpenWA) call(ctx context.Context, path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encoding %s body: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("open-wa %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("open-wa %s: reading response: %w", path, err)
	}

	var env struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)

	if resp.StatusCode < 200 || resp.StatusCode > 299 || (env.Success != nil && !*env.Success) {
		msg := errorText(env.Error)
		if msg == "" {
			msg = truncate(string(raw), 500)
		}
		return &OpenWAError{Path: path, Status: resp.StatusCode, Msg: msg}
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("open-wa %s: decoding data: %w", path, err)
		}
	}
	return nil
}

// errorText renders the "error" field, which may be a string or an object.
func errorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		if obj.Code != "" {
			return obj.Code + ": " + obj.Message
		}
		return obj.Message
	}
	return string(raw)
}

// SendText sends a text message and returns the new WhatsApp message ID.
func (c *OpenWA) SendText(ctx context.Context, to, content string) (string, error) {
	var id string
	err := c.call(ctx, "/api/messages/sendText", map[string]any{"to": to, "content": content}, &id)
	return id, err
}

// SendImage sends an image with an optional caption and returns its message ID.
func (c *OpenWA) SendImage(ctx context.Context, to string, data []byte, mime, filename, caption string) (string, error) {
	body := map[string]any{"to": to, "file": dataURL(mime, data), "filename": filename}
	if caption != "" {
		body["options"] = map[string]any{"caption": caption}
	}
	var id string
	err := c.call(ctx, "/api/messages/sendImage", body, &id)
	return id, err
}

// SendVoiceNote sends audio as a WhatsApp voice note (PTT) and returns its message ID.
func (c *OpenWA) SendVoiceNote(ctx context.Context, to string, data []byte, mime string) (string, error) {
	var id string
	err := c.call(ctx, "/api/messages/sendPtt", map[string]any{"to": to, "file": dataURL(mime, data)}, &id)
	return id, err
}

// DecryptMedia downloads and decrypts the media of an incoming message.
// raw must be the complete message object as received from the event stream.
func (c *OpenWA) DecryptMedia(ctx context.Context, raw json.RawMessage) (data []byte, mime string, err error) {
	var du string
	if err := c.call(ctx, "/api/media/decrypt", map[string]any{"message": raw}, &du); err != nil {
		return nil, "", err
	}
	return parseDataURL(du)
}

// Health reports whether the EASY API session is connected and ready.
// /health needs no API key.
func (c *OpenWA) Health(ctx context.Context) (ready bool, detail string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return false, "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("open-wa /health: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var h struct {
		Connected *bool `json:"connected"`
		Session   *struct {
			Ready *bool `json:"ready"`
		} `json:"session"`
	}
	_ = json.Unmarshal(raw, &h)
	connected := h.Connected != nil && *h.Connected
	sessionReady := h.Session != nil && h.Session.Ready != nil && *h.Session.Ready
	ready = resp.StatusCode == http.StatusOK && connected && sessionReady
	detail = fmt.Sprintf("HTTP %d, connected=%v, session.ready=%v", resp.StatusCode, connected, sessionReady)
	return ready, detail, nil
}

// EventEnvelope is one event from the /api/events SSE stream.
type EventEnvelope struct {
	ID        string          `json:"id"`
	Event     string          `json:"event"`
	SessionID string          `json:"sessionId"`
	Payload   json.RawMessage `json:"payload"`
	TS        int64           `json:"ts"`
}

// Message extracts payload.message, if present.
func (e EventEnvelope) Message() (json.RawMessage, bool) {
	var p struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(e.Payload, &p) != nil || len(p.Message) == 0 || string(p.Message) == "null" {
		return nil, false
	}
	return p.Message, true
}

// Subscribe reads the SSE stream for the given topics and calls handle for
// each event, reconnecting with backoff until ctx is cancelled. The stream
// does not replay events missed while disconnected.
func (c *OpenWA) Subscribe(ctx context.Context, topics []string, handle func(EventEnvelope)) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := c.streamOnce(ctx, topics, handle)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second // the connection was healthy for a while
		}
		c.log.Warn("open-wa event stream ended, reconnecting", "error", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (c *OpenWA) streamOnce(ctx context.Context, topics []string, handle func(EventEnvelope)) error {
	u := c.baseURL + "/api/events?topics=" + url.QueryEscape(strings.Join(topics, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}

	resp, err := c.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &OpenWAError{Path: "/api/events", Status: resp.StatusCode, Msg: truncate(string(raw), 500)}
	}
	c.log.Info("open-wa event stream connected", "topics", topics)
	return readSSE(resp.Body, func(eventName, data string) {
		var env EventEnvelope
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			c.log.Debug("Ignoring non-JSON SSE event", "event", eventName, "error", err)
			return
		}
		if env.Event == "" {
			env.Event = eventName
		}
		handle(env)
	})
}

// readSSE parses a text/event-stream body, calling emit once per event with
// its "event:" name and the joined "data:" lines.
func readSSE(r io.Reader, emit func(eventName, data string)) error {
	sc := bufio.NewScanner(r)
	// Message payloads can carry inline base64 thumbnails; allow large lines.
	sc.Buffer(make([]byte, 64*1024), 32<<20)

	var name string
	var data []string
	flush := func() {
		if len(data) > 0 {
			emit(name, strings.Join(data, "\n"))
		}
		name, data = "", nil
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
			// comment / keep-alive
		default:
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				name = value
			case "data":
				data = append(data, value)
			}
		}
	}
	flush()
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

func dataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func parseDataURL(s string) ([]byte, string, error) {
	rest, ok := strings.CutPrefix(s, "data:")
	if !ok {
		return nil, "", errors.New("not a data URL")
	}
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, "", errors.New("malformed data URL")
	}
	mime, isB64 := strings.CutSuffix(meta, ";base64")
	if i := strings.Index(mime, ";"); i >= 0 {
		mime = mime[:i]
	}
	if !isB64 {
		decoded, err := url.PathUnescape(payload)
		return []byte(decoded), mime, err
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", fmt.Errorf("decoding data URL: %w", err)
	}
	return data, mime, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
