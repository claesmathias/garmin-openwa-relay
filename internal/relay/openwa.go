package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// OpenWA is a minimal client for the OpenWA gateway REST API
// (github.com/rmyndharis/OpenWA).
//
// Routes live under /api, authenticate with the X-API-Key header and answer
// the bare resource (no envelope). Errors use the NestJS shape
// {"statusCode": 404, "message": "...", "error": "Not Found"}.
// Incoming messages arrive by webhook; see WebhookHandler.
type OpenWA struct {
	baseURL string
	apiKey  string
	session string // name or UUID as configured
	headers []Header
	http    *http.Client
	log     *slog.Logger

	mu        sync.Mutex
	sessionID string // resolved UUID
}

// NewOpenWA creates a client for the gateway described by cfg.
func NewOpenWA(cfg OpenWAConfig, log *slog.Logger) *OpenWA {
	return &OpenWA{
		baseURL: strings.TrimRight(cfg.URL, "/"),
		apiKey:  cfg.APIKey,
		session: cfg.Session,
		headers: cfg.Headers,
		http:    &http.Client{Timeout: 120 * time.Second, CheckRedirect: keepCredentialsOnHost},
		log:     log,
	}
}

// OpenWAError is a non-2xx answer from the gateway.
type OpenWAError struct {
	Method string
	Path   string
	Status int
	Code   string // machine-readable code, when the gateway sends one
	Msg    string
}

func (e *OpenWAError) Error() string {
	s := fmt.Sprintf("OpenWA %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Msg != "" {
		s += ": " + e.Msg
	}
	return s
}

// do sends a JSON request and decodes a JSON answer into out (out may be nil).
func (c *OpenWA) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding %s body: %w", path, err)
		}
		rd = bytes.NewReader(payload)
	}
	resp, err := c.request(ctx, method, path, rd)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("OpenWA %s %s: reading response: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errorFromBody(method, path, resp.StatusCode, raw)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			if hint := notJSONHint(resp); hint != "" {
				return fmt.Errorf("OpenWA %s %s: %s", method, path, hint)
			}
			return fmt.Errorf("OpenWA %s %s: decoding response: %w", method, path, err)
		}
	}
	return nil
}

func (c *OpenWA) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
	for _, h := range c.headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OpenWA %s %s: %w", method, path, err)
	}
	return resp, nil
}

// keepCredentialsOnHost follows redirects, but drops the API key and the
// configured headers (often tokens) when one leads to another host: Go itself
// only drops Authorization and Cookie.
func keepCredentialsOnHost(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Host != via[0].URL.Host {
		for name := range via[0].Header {
			if name != "Accept" && name != "Content-Type" {
				req.Header.Del(name)
			}
		}
	}
	return nil
}

func headerMap(hs []Header) map[string]string {
	m := make(map[string]string, len(hs))
	for _, h := range hs {
		m[h.Name] = h.Value
	}
	return m
}

// notJSONHint explains a 2xx answer that is a web page rather than the API:
// typically a login page in front of the gateway (Cloudflare Access, an auth
// proxy) or a URL that points at the dashboard instead of the API.
func notJSONHint(resp *http.Response) string {
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if ct == "" || strings.Contains(ct, "json") {
		return ""
	}
	where := ""
	if resp.Request != nil && resp.Request.URL != nil {
		where = " from " + resp.Request.URL.Host
	}
	hint := fmt.Sprintf("got %s%s instead of JSON; check openwa.url points at the OpenWA API", ct, where)
	if resp.Request != nil && strings.HasSuffix(resp.Request.URL.Host, ".cloudflareaccess.com") {
		hint += " (the gateway is behind Cloudflare Access, which redirected the relay to its login page: add a service token's CF-Access-Client-Id and CF-Access-Client-Secret to openwa.headers)"
	} else if ct == "text/html" {
		hint += " and is not behind a login page"
	}
	return hint
}

// errorFromBody parses a NestJS error body; message may be a string or an
// array of validation messages.
func errorFromBody(method, path string, status int, raw []byte) *OpenWAError {
	e := &OpenWAError{Method: method, Path: path, Status: status}
	var body struct {
		Message json.RawMessage `json:"message"`
		Code    string          `json:"code"`
	}
	if json.Unmarshal(raw, &body) == nil {
		e.Code = body.Code
		var s string
		var list []string
		switch {
		case json.Unmarshal(body.Message, &s) == nil:
			e.Msg = s
		case json.Unmarshal(body.Message, &list) == nil:
			e.Msg = strings.Join(list, "; ")
		}
	}
	if e.Msg == "" && e.Code == "" {
		e.Msg = truncate(strings.TrimSpace(string(raw)), 500)
	}
	return e
}

// Session is the part of an OpenWA session record the relay reads.
type Session struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Phone    string `json:"phone"`
	PushName string `json:"pushName"`
}

var uuidRegexp = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// SessionID resolves the configured session (a name or a UUID) to its UUID.
// The result is cached.
func (c *OpenWA) SessionID(ctx context.Context) (string, error) {
	c.mu.Lock()
	id := c.sessionID
	c.mu.Unlock()
	if id != "" {
		return id, nil
	}
	if c.session == "" {
		return "", errors.New("no OpenWA session configured (openwa.session)")
	}

	if uuidRegexp.MatchString(c.session) {
		id = c.session
	} else {
		var list []Session
		if err := c.do(ctx, http.MethodGet, "/api/sessions?name="+url.QueryEscape(c.session), nil, &list); err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "", fmt.Errorf("OpenWA has no session named %q (or the API key cannot access it)", c.session)
		}
		id = list[0].ID
	}
	c.mu.Lock()
	c.sessionID = id
	c.mu.Unlock()
	return id, nil
}

// sessionPath returns /api/sessions/<uuid><suffix>.
func (c *OpenWA) sessionPath(ctx context.Context, suffix string) (string, error) {
	id, err := c.SessionID(ctx)
	if err != nil {
		return "", err
	}
	return "/api/sessions/" + url.PathEscape(id) + suffix, nil
}

// GetSession returns the configured session's record.
func (c *OpenWA) GetSession(ctx context.Context) (*Session, error) {
	p, err := c.sessionPath(ctx, "")
	if err != nil {
		return nil, err
	}
	var s Session
	if err := c.do(ctx, http.MethodGet, p, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Health reports whether the configured session is connected ("ready").
func (c *OpenWA) Health(ctx context.Context) (ready bool, detail string, err error) {
	s, err := c.GetSession(ctx)
	if err != nil {
		return false, "", err
	}
	detail = fmt.Sprintf("session %q (%s) status=%s", s.Name, s.ID, s.Status)
	return s.Status == "ready", detail, nil
}

type sendResponse struct {
	MessageID string `json:"messageId"`
	Timestamp int64  `json:"timestamp"`
}

func (c *OpenWA) send(ctx context.Context, route string, body map[string]any) (string, error) {
	p, err := c.sessionPath(ctx, "/messages/"+route)
	if err != nil {
		return "", err
	}
	var out sendResponse
	if err := c.do(ctx, http.MethodPost, p, body, &out); err != nil {
		return "", err
	}
	return out.MessageID, nil
}

// SendText sends a text message and returns the new WhatsApp message ID.
func (c *OpenWA) SendText(ctx context.Context, chatID, text string) (string, error) {
	return c.send(ctx, "send-text", map[string]any{"chatId": chatID, "text": text})
}

// SendImage sends an image with an optional caption and returns its message ID.
func (c *OpenWA) SendImage(ctx context.Context, chatID string, data []byte, mimetype, filename, caption string) (string, error) {
	body := map[string]any{
		"chatId":   chatID,
		"base64":   base64.StdEncoding.EncodeToString(data),
		"mimetype": mimetype,
		"filename": filename,
	}
	if caption != "" {
		body["caption"] = caption
	}
	return c.send(ctx, "send-image", body)
}

// SendVoiceNote sends Ogg Opus audio as a WhatsApp voice note and returns its message ID.
func (c *OpenWA) SendVoiceNote(ctx context.Context, chatID string, data []byte, mimetype string) (string, error) {
	return c.send(ctx, "send-audio", map[string]any{
		"chatId":   chatID,
		"base64":   base64.StdEncoding.EncodeToString(data),
		"mimetype": mimetype,
		"ptt":      true,
	})
}

// React puts a reaction on a message, replacing the session's previous one.
func (c *OpenWA) React(ctx context.Context, chatID, messageID, emoji string) error {
	_, err := c.send(ctx, "react", map[string]any{"chatId": chatID, "messageId": messageID, "emoji": emoji})
	return err
}

var errMediaTooLarge = errors.New("media too large")

// DownloadMedia fetches the stored media of a message. It is used when the
// webhook payload did not inline the media (it was over OpenWA's inline cap).
// More than maxBytes (if > 0) returns errMediaTooLarge.
func (c *OpenWA) DownloadMedia(ctx context.Context, chatID, messageID string, maxBytes int64) ([]byte, string, error) {
	p, err := c.sessionPath(ctx, "/messages/"+url.PathEscape(chatID)+"/"+url.PathEscape(messageID)+"/media")
	if err != nil {
		return nil, "", err
	}
	resp, err := c.request(ctx, http.MethodGet, p, nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, "", errorFromBody(http.MethodGet, p, resp.StatusCode, raw)
	}
	r := io.Reader(resp.Body)
	if maxBytes > 0 {
		r = io.LimitReader(resp.Body, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, "", fmt.Errorf("OpenWA media download: %w", err)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, "", errMediaTooLarge
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return data, mt, nil
}

// Webhook is an OpenWA webhook registration (secret and headers are never returned).
type Webhook struct {
	ID      string          `json:"id"`
	URL     string          `json:"url"`
	Events  []string        `json:"events"`
	Filters *WebhookFilters `json:"filters"`
	Active  bool            `json:"active"`
}

// WebhookFilters are OpenWA's pre-dispatch conditions (all must match).
type WebhookFilters struct {
	Conditions []WebhookCondition `json:"conditions"`
}

// WebhookCondition is one filter condition.
type WebhookCondition struct {
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    any    `json:"value"`
}

// ListWebhooks returns the configured session's webhooks.
func (c *OpenWA) ListWebhooks(ctx context.Context) ([]Webhook, error) {
	p, err := c.sessionPath(ctx, "/webhooks")
	if err != nil {
		return nil, err
	}
	var out []Webhook
	err = c.do(ctx, http.MethodGet, p, nil, &out)
	return out, err
}

// EnsureWebhook creates the webhook, or updates the existing one with the
// same URL, so that OpenWA posts message.received events for chats (all chats
// when empty) to hookURL, signed with secret. It returns the webhook ID and
// whether it was newly created.
func (c *OpenWA) EnsureWebhook(ctx context.Context, hookURL, secret string, chats []string, headers []Header) (id string, created bool, err error) {
	existing, err := c.ListWebhooks(ctx)
	if err != nil {
		return "", false, err
	}
	body := map[string]any{
		"url":        hookURL,
		"events":     []string{"message.received"},
		"secret":     secret,
		"retryCount": 5,
		"filters":    chatFilter(chats),
	}
	if len(headers) > 0 {
		body["headers"] = headerMap(headers)
	}
	for _, w := range existing {
		if w.URL != hookURL {
			continue
		}
		body["active"] = true
		p, err := c.sessionPath(ctx, "/webhooks/"+url.PathEscape(w.ID))
		if err != nil {
			return "", false, err
		}
		// An update replaces the stored headers, so send an empty map too:
		// removing them from the config removes them in OpenWA. A gateway
		// without webhook headers refuses the field; retry without it then.
		if len(headers) == 0 {
			body["headers"] = map[string]string{}
		}
		err = c.do(ctx, http.MethodPut, p, body, nil)
		var oe *OpenWAError
		if err != nil && len(headers) == 0 && errors.As(err, &oe) && oe.Status == http.StatusBadRequest &&
			strings.Contains(oe.Msg, "headers") {
			delete(body, "headers")
			err = c.do(ctx, http.MethodPut, p, body, nil)
		}
		if err != nil {
			return "", false, err
		}
		return w.ID, false, nil
	}
	p, err := c.sessionPath(ctx, "/webhooks")
	if err != nil {
		return "", false, err
	}
	var w Webhook
	if err := c.do(ctx, http.MethodPost, p, body, &w); err != nil {
		return "", false, err
	}
	return w.ID, true, nil
}

// DeleteWebhook removes a webhook of the configured session.
func (c *OpenWA) DeleteWebhook(ctx context.Context, id string) error {
	p, err := c.sessionPath(ctx, "/webhooks/"+url.PathEscape(id))
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, p, nil, nil)
}

// StartSession asks OpenWA to connect the configured session to WhatsApp.
func (c *OpenWA) StartSession(ctx context.Context) error { return c.sessionAction(ctx, "/start") }

// StopSession disconnects the configured session from WhatsApp. OpenWA keeps
// the pairing, so StartSession reconnects it without a new QR scan; this is
// not a logout.
func (c *OpenWA) StopSession(ctx context.Context) error { return c.sessionAction(ctx, "/stop") }

func (c *OpenWA) sessionAction(ctx context.Context, suffix string) error {
	p, err := c.sessionPath(ctx, suffix)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, p, nil, nil)
}

// DeleteWebhooksByURL removes the configured session's webhooks that post to
// hookURL, and returns how many it removed.
func (c *OpenWA) DeleteWebhooksByURL(ctx context.Context, hookURL string) (int, error) {
	hooks, err := c.ListWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range hooks {
		if h.URL != hookURL {
			continue
		}
		if err := c.DeleteWebhook(ctx, h.ID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// chatFilter limits deliveries to the given chats; nil means no filter.
func chatFilter(chats []string) *WebhookFilters {
	if len(chats) == 0 {
		return nil
	}
	return &WebhookFilters{Conditions: []WebhookCondition{
		{Field: "chatId", Operator: "is", Value: chats},
	}}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
