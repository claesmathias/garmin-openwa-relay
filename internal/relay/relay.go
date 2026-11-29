package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	gm "garmin-openwa-relay/internal/hermes"
)

// garminAPI is the part of gm.HermesAPI the relay uses (an interface for tests).
type garminAPI interface {
	SendMessage(ctx context.Context, to []string, body string, opts ...gm.SendMessageOption) (*gm.SendMessageV2Response, error)
	SendMediaMessage(ctx context.Context, to []string, body string, fileData []byte, mediaType gm.MediaType, opts ...gm.SendMessageOption) (*gm.SendMessageV2Response, error)
	DownloadMedia(ctx context.Context, msgUUID, mediaID, messageID, conversationID uuid.UUID, mediaType gm.MediaType) ([]byte, error)
	GetConversationDetail(ctx context.Context, conversationID uuid.UUID, opts ...gm.GetConversationDetailOption) (*gm.ConversationDetailModel, error)
}

// whatsApp is the part of *OpenWA the relay uses (an interface for tests).
type whatsApp interface {
	SendText(ctx context.Context, to, content string) (string, error)
	SendImage(ctx context.Context, to string, data []byte, mime, filename, caption string) (string, error)
	SendVoiceNote(ctx context.Context, to string, data []byte, mime string) (string, error)
	DownloadMedia(ctx context.Context, chatID, messageID string, maxBytes int64) ([]byte, string, error)
}

// Relay bridges Garmin Messenger and WhatsApp (via OpenWA) using a
// per-sender mapping table.
type Relay struct {
	cfg     *Config
	auth    *gm.HermesAuth
	hermes  *gm.HermesAPI
	sr      *gm.HermesSignalR
	ow      *OpenWA
	alerter *Alerter
	log     *slog.Logger

	// Swappable for tests.
	garmin        garminAPI
	wa            whatsApp
	markDelivered func(conversationID, messageID uuid.UUID)

	store    *MsgStore
	byGarmin map[string]Mapping   // normalized Garmin address -> mapping
	byChat   map[string][]Mapping // WhatsApp chat ID -> mappings
	ownAddr  string               // normalized garmin.phone

	garminQ chan gm.MessageModel
	waQ     chan *WAMessage
	seen    *seenSet
	httpSrv *http.Server
	health  *health
}

// New creates a Relay. Call Resume, then Run.
func New(cfg *Config, log *slog.Logger) (*Relay, error) {
	sessDir := cfg.Garmin.SessionDir
	if sessDir == "" {
		sessDir = "./sessions"
	}
	auth := gm.NewHermesAuth(gm.WithSessionDir(sessDir), gm.WithLogger(log))
	api := gm.NewHermesAPI(auth, gm.WithAPILogger(log))
	sr := gm.NewHermesSignalR(auth, gm.WithSignalRLogger(log))
	ow := NewOpenWA(cfg.OpenWA, log)

	store, err := NewMsgStore(sessDir, cfg.Forwarding.ReplyWindowDays)
	if err != nil {
		return nil, err
	}

	r := newRelay(cfg, log, api, ow, store)
	r.auth, r.hermes, r.sr, r.ow = auth, api, sr, ow
	r.markDelivered = sr.MarkAsDelivered
	r.alerter = NewAlerter(cfg.Alerts, ow, log)
	return r, nil
}

func newRelay(cfg *Config, log *slog.Logger, garmin garminAPI, wa whatsApp, store *MsgStore) *Relay {
	r := &Relay{
		cfg:           cfg,
		log:           log,
		garmin:        garmin,
		wa:            wa,
		markDelivered: func(uuid.UUID, uuid.UUID) {},
		store:         store,
		byGarmin:      map[string]Mapping{},
		byChat:        map[string][]Mapping{},
		ownAddr:       normalizeGarminAddr(cfg.Garmin.Phone),
		garminQ:       make(chan gm.MessageModel, 100),
		waQ:           make(chan *WAMessage, 100),
		seen:          newSeenSet(24 * time.Hour),
		health:        newHealth(nil),
	}
	for _, m := range cfg.Mappings {
		r.byGarmin[m.Garmin] = m
		r.byChat[m.WhatsApp] = append(r.byChat[m.WhatsApp], m)
	}
	return r
}

// Resume loads the saved Garmin session from disk.
func (r *Relay) Resume(ctx context.Context) error {
	return r.auth.Resume(ctx)
}

// Run connects both sides and blocks until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	if _, err := r.hermes.GetConversations(ctx, gm.WithLimit(1)); err != nil {
		r.alerter.Send(AlertSessionExpired, fmt.Sprintf("Garmin session invalid (%v). Run 'garmin-openwa-relay login'.", err))
		return fmt.Errorf("connecting to Garmin Messenger: %w\n\nRun 'garmin-openwa-relay login' to authenticate", err)
	}
	r.log.Info("Connected to Garmin Messenger", "phone", r.cfg.Garmin.Phone)

	sessionID, err := r.ow.SessionID(ctx)
	if err != nil {
		return fmt.Errorf("finding OpenWA session %q: %w", r.cfg.OpenWA.Session, err)
	}
	if ready, detail, err := r.ow.Health(ctx); err != nil || !ready {
		r.log.Warn("OpenWA session is not ready yet; messages will flow once it connects", "detail", detail, "error", err)
	} else {
		r.log.Info("OpenWA session ready", "detail", detail)
	}

	if err := r.startWebhookServer(ctx, sessionID); err != nil {
		return err
	}
	if wh := r.cfg.OpenWA.Webhook; wh.Register {
		id, created, err := r.ow.EnsureWebhook(ctx, wh.URL, wh.Secret, r.inboundChats())
		if err != nil {
			return fmt.Errorf("registering the webhook in OpenWA: %w", err)
		}
		r.log.Info("OpenWA webhook registered", "id", id, "url", wh.URL, "created", created, "chats", len(r.inboundChats()))
	}

	go r.garminWorker(ctx)
	go r.waWorker(ctx)

	r.sr.OnMessage(func(msg gm.MessageModel) {
		select {
		case r.garminQ <- msg:
		default:
			r.log.Error("Garmin queue full, dropping message", "msg_id", msg.MessageID)
		}
	})

	var disconnectMu sync.Mutex
	var disconnectTimer *time.Timer
	r.sr.OnOpen(func() {
		r.log.Info("SignalR connected")
		r.health.setConnected(true)
		disconnectMu.Lock()
		if disconnectTimer != nil {
			disconnectTimer.Stop()
			disconnectTimer = nil
		}
		disconnectMu.Unlock()
	})
	r.sr.OnClose(func() {
		r.log.Warn("SignalR disconnected — will reconnect automatically")
		r.health.setConnected(false)
		disconnectMu.Lock()
		if disconnectTimer == nil {
			disconnectTimer = time.AfterFunc(5*time.Minute, func() {
				r.alerter.Send(AlertSignalRDisconnect, "Garmin SignalR has been disconnected for 5+ minutes.")
			})
		}
		disconnectMu.Unlock()
	})
	r.sr.OnError(func(err error) { r.log.Error("SignalR error", "error", err) })

	r.log.Info("Relaying", "mappings", len(r.cfg.Mappings), "fallback", r.cfg.Fallback.WhatsApp != "")
	if err := r.sr.Start(ctx); err != nil && ctx.Err() == nil {
		return fmt.Errorf("SignalR: %w", err)
	}
	return nil
}

// Stop shuts down the SignalR connection and the webhook server.
func (r *Relay) Stop() {
	r.sr.Stop()
	if r.httpSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.httpSrv.Shutdown(ctx)
	}
}

// startWebhookServer listens for OpenWA webhook deliveries.
func (r *Relay) startWebhookServer(ctx context.Context, sessionID string) error {
	wh := r.cfg.OpenWA.Webhook
	mux := http.NewServeMux()
	mux.Handle(wh.Path, &WebhookHandler{
		Secret:    wh.Secret,
		SessionID: func() string { return sessionID },
		Deliver:   r.onWebhook,
		Log:       r.log,
	})
	// /healthz: 200 while Garmin is connected or has been down for less than
	// garminUnhealthyAfter, 503 after that. Used by the Docker healthcheck.
	mux.Handle("/healthz", r.health)

	ln, err := net.Listen("tcp", wh.Listen)
	if err != nil {
		return fmt.Errorf("webhook listener on %s: %w", wh.Listen, err)
	}
	r.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := r.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.log.Error("Webhook server stopped", "error", err)
		}
	}()
	r.log.Info("Listening for OpenWA webhooks", "addr", ln.Addr().String(), "path", wh.Path)
	return nil
}

// inboundChats lists the chats that may send to Garmin; the webhook is
// filtered to them so OpenWA does not deliver any other chat's messages.
func (r *Relay) inboundChats() []string {
	var chats []string
	for chat := range r.byChat {
		chats = append(chats, chat)
	}
	if fb := r.cfg.Fallback.WhatsApp; fb != "" && len(r.byChat[fb]) == 0 {
		chats = append(chats, fb)
	}
	slices.Sort(chats)
	return chats
}

func (r *Relay) garminWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-r.garminQ:
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			r.handleGarminMessage(c, msg)
			cancel()
		}
	}
}

func (r *Relay) waWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-r.waQ:
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			r.handleWAMessage(c, m)
			cancel()
		}
	}
}

// onWebhook queues an incoming WhatsApp message. When the queue is full it
// answers busy, so OpenWA retries the delivery later.
func (r *Relay) onWebhook(d WebhookDelivery) WebhookResult {
	if d.Event != "message.received" {
		return WebhookAccepted
	}
	m, err := ParseWAMessage(d.Data)
	if err != nil {
		r.log.Error("Could not parse WhatsApp message", "error", err)
		return WebhookAccepted // a retry would not parse either
	}
	select {
	case r.waQ <- m:
		return WebhookAccepted
	default:
		r.log.Warn("WhatsApp queue full, asking OpenWA to retry", "id", m.ID)
		return WebhookBusy
	}
}

// ---------------------------------------------------------------------------
// Garmin -> WhatsApp
// ---------------------------------------------------------------------------

func (r *Relay) handleGarminMessage(ctx context.Context, msg gm.MessageModel) {
	from := derefStr(msg.From)
	log := r.log.With("garmin_msg", msg.MessageID, "from", from)

	if !r.seen.add("g:" + msg.MessageID.String()) {
		log.Debug("Duplicate Garmin message, skipping")
		return
	}
	if msg.MessageType.IsReaction() {
		log.Debug("Skipping Garmin reaction")
		return
	}
	if normalizeGarminAddr(from) == r.ownAddr {
		log.Debug("Skipping message sent by the relay's own Garmin account")
		return
	}

	chat, label := r.chatForGarmin(from)
	if chat == "" {
		log.Warn("No mapping or fallback for Garmin sender — dropping")
		return
	}
	log = log.With("chat", chat)

	text := r.formatGarminText(msg)
	if label != "" {
		if text == "" {
			text = "*" + label + "*"
		} else {
			text = "*" + label + "*: " + text
		}
	}

	var sentIDs []string
	textSent := false

	if msg.MediaID != nil && msg.MediaType != nil {
		if r.cfg.Forwarding.ForwardMedia {
			ids, captioned, err := r.forwardGarminMedia(ctx, chat, msg, text)
			sentIDs = append(sentIDs, ids...)
			textSent = captioned
			if err != nil {
				log.Error("Forwarding Garmin media failed", "error", err)
				text = appendLine(text, "_[attachment could not be forwarded]_")
			}
		} else {
			text = appendLine(text, "_[attachment not forwarded]_")
		}
	}

	if !textSent && strings.TrimSpace(text) != "" {
		id, err := r.wa.SendText(ctx, chat, text)
		if err != nil {
			log.Error("Sending to WhatsApp failed", "error", err)
		} else {
			sentIDs = append(sentIDs, id)
		}
	}

	if len(sentIDs) == 0 {
		log.Warn("Nothing was delivered to WhatsApp")
		return
	}
	for _, id := range sentIDs {
		if err := r.store.Add(Forwarded{
			Stanza:         stanzaID(id),
			ChatID:         chat,
			GarminFrom:     from,
			ConversationID: msg.ConversationID,
			SentAt:         time.Now(),
		}); err != nil {
			log.Warn("Could not record forwarded message", "error", err)
		}
	}
	r.markDelivered(msg.ConversationID, msg.MessageID)
	log.Info("Forwarded Garmin message to WhatsApp", "parts", len(sentIDs))
}

// chatForGarmin returns the WhatsApp chat for a Garmin sender and, when the
// chat may hold more than this sender's traffic (fallback or group), the
// label to prefix messages with.
func (r *Relay) chatForGarmin(from string) (chat, label string) {
	if m, ok := r.byGarmin[normalizeGarminAddr(from)]; ok {
		if strings.HasSuffix(m.WhatsApp, "@g.us") || len(r.byChat[m.WhatsApp]) > 1 {
			return m.WhatsApp, firstNonEmpty(m.Name, from)
		}
		return m.WhatsApp, ""
	}
	if r.cfg.Fallback.WhatsApp != "" {
		return r.cfg.Fallback.WhatsApp, firstNonEmpty(from, "unknown Garmin sender")
	}
	return "", ""
}

// formatGarminText renders the text, location and links of a Garmin message.
func (r *Relay) formatGarminText(msg gm.MessageModel) string {
	var lines []string
	if r.cfg.Forwarding.ForwardText {
		if b := strings.TrimSpace(derefStr(msg.MessageBody)); b != "" {
			lines = append(lines, b)
		}
		if t := strings.TrimSpace(derefStr(msg.Transcription)); t != "" {
			lines = append(lines, "🎙️ "+t)
		}
	}
	if r.cfg.Forwarding.ForwardLocation {
		if l := formatLocation("📍", msg.UserLocation); l != "" {
			lines = append(lines, l)
		}
		if l := formatLocation("📌 Waypoint", msg.ReferencePoint); l != "" {
			lines = append(lines, l)
		}
		if u := derefStr(msg.MapShareUrl); u != "" {
			line := "🗺️ MapShare: " + u
			if p := derefStr(msg.MapSharePassword); p != "" {
				line += " (password: " + p + ")"
			}
			lines = append(lines, line)
		}
		if u := derefStr(msg.LiveTrackUrl); u != "" {
			lines = append(lines, "🛰️ LiveTrack: "+u)
		}
	}
	return strings.Join(lines, "\n")
}

func formatLocation(prefix string, loc *gm.UserLocation) string {
	if loc == nil || loc.LatitudeDegrees == nil || loc.LongitudeDegrees == nil {
		return ""
	}
	lat, lon := *loc.LatitudeDegrees, *loc.LongitudeDegrees
	if lat == 0 && lon == 0 {
		return ""
	}
	s := fmt.Sprintf("%s %.5f, %.5f", prefix, lat, lon)
	if loc.ElevationMeters != nil && *loc.ElevationMeters != 0 {
		s += fmt.Sprintf(" · %.0f m", *loc.ElevationMeters)
	}
	return s + fmt.Sprintf("\nhttps://www.google.com/maps?q=%.6f,%.6f", lat, lon)
}

// forwardGarminMedia downloads a Garmin attachment and posts it to chat.
// It reports whether text went out as the image caption.
func (r *Relay) forwardGarminMedia(ctx context.Context, chat string, msg gm.MessageModel, caption string) (ids []string, captioned bool, err error) {
	msgUUID := r.resolveMediaUUID(ctx, msg)
	data, err := r.garmin.DownloadMedia(ctx, msgUUID, *msg.MediaID, msg.MessageID, msg.ConversationID, *msg.MediaType)
	if err != nil {
		return nil, false, fmt.Errorf("downloading media: %w", err)
	}

	switch *msg.MediaType {
	case gm.MediaTypeImageAvif:
		jpg, err := transcodeImageToJPEG(ctx, data)
		if err != nil {
			return nil, false, fmt.Errorf("converting AVIF to JPEG: %w", err)
		}
		id, err := r.wa.SendImage(ctx, chat, jpg, "image/jpeg", "inreach.jpg", caption)
		if err != nil && caption != "" {
			// The caption option is the least certain part of the API; retry bare.
			r.log.Warn("sendImage with caption failed, retrying without", "error", err)
			id, err = r.wa.SendImage(ctx, chat, jpg, "image/jpeg", "inreach.jpg", "")
			if err == nil {
				return []string{id}, false, nil
			}
		}
		if err != nil {
			return nil, false, err
		}
		return []string{id}, caption != "", nil

	case gm.MediaTypeAudioOgg:
		id, err := r.wa.SendVoiceNote(ctx, chat, data, "audio/ogg")
		if err != nil {
			return nil, false, err
		}
		return []string{id}, false, nil

	default:
		return nil, false, fmt.Errorf("unsupported Garmin media type %q", *msg.MediaType)
	}
}

// resolveMediaUUID finds the message UUID that the Garmin media download API needs.
func (r *Relay) resolveMediaUUID(ctx context.Context, msg gm.MessageModel) uuid.UUID {
	if msg.UUID != nil {
		return *msg.UUID
	}
	if detail, err := r.garmin.GetConversationDetail(ctx, msg.ConversationID, gm.WithDetailLimit(100)); err == nil {
		for _, m := range detail.Messages {
			if m.MessageID == msg.MessageID && m.UUID != nil {
				return *m.UUID
			}
		}
	}
	return msg.MessageID // best effort
}

// ---------------------------------------------------------------------------
// WhatsApp -> Garmin
// ---------------------------------------------------------------------------

var errUnsupported = errors.New("unsupported message type")

func (r *Relay) handleWAMessage(ctx context.Context, m *WAMessage) {
	chat := m.Chat()
	log := r.log.With("wa_msg", m.ID, "chat", chat, "type", m.Type)

	if m.FromMe {
		return
	}
	if m.ID != "" && !r.seen.add("w:"+chat+":"+m.ID) {
		log.Debug("Duplicate WhatsApp message, skipping")
		return
	}

	target, hint := r.routeWA(m)
	if target == "" {
		if hint != "" {
			r.notify(ctx, chat, hint)
		} else {
			log.Debug("Message from an unmapped chat, ignoring")
		}
		return
	}
	log = log.With("garmin_to", target)

	err := r.sendToGarmin(ctx, []string{target}, m)
	switch {
	case errors.Is(err, errUnsupported):
		r.notify(ctx, chat, fmt.Sprintf("%s messages can't be sent to Garmin; only text, photos, voice notes and locations are relayed.", m.Type))
	case err != nil:
		log.Error("Sending to Garmin failed", "error", err)
		r.notify(ctx, chat, "Could not deliver to Garmin: "+err.Error())
	default:
		log.Info("Forwarded WhatsApp message to Garmin")
	}
}

// routeWA picks the Garmin recipient for a WhatsApp message. A quoted reply to
// a forwarded message wins; otherwise the chat's single mapping is used. When
// the chat is ambiguous (fallback, or shared by several mappings) hint tells
// the user to quote. Chats the relay doesn't know return no target and no hint.
func (r *Relay) routeWA(m *WAMessage) (target, hint string) {
	chat := m.Chat()
	if stanza := m.QuotedStanza(); stanza != "" {
		if f, ok := r.store.Lookup(stanza); ok && f.ChatID == chat {
			return f.GarminFrom, ""
		}
	}
	mappings := r.byChat[chat]
	if len(mappings) == 1 {
		return mappings[0].Garmin, ""
	}
	if len(mappings) > 1 || (chat != "" && chat == r.cfg.Fallback.WhatsApp) {
		return "", "Reply to (quote) a forwarded Garmin message so I know who to send this to."
	}
	return "", ""
}

func (r *Relay) sendToGarmin(ctx context.Context, to []string, m *WAMessage) error {
	text := m.Text()
	prefix := func(s string) string {
		if !r.cfg.Forwarding.PrefixSenderName || !m.IsGroupChat() {
			return s
		}
		if s == "" {
			return m.SenderName()
		}
		return m.SenderName() + ": " + s
	}

	switch m.Type {
	case "text":
		if text == "" {
			return nil
		}
		_, err := r.garmin.SendMessage(ctx, to, prefix(text))
		return err

	case "location":
		if m.Location == nil {
			return errUnsupported
		}
		body := fmt.Sprintf("📍 %.5f, %.5f", m.Location.Latitude, m.Location.Longitude)
		if text != "" {
			body += " " + text
		}
		_, err := r.garmin.SendMessage(ctx, to, prefix(body))
		return err

	case "image":
		data, err := r.downloadWAMedia(ctx, m)
		if err != nil {
			return err
		}
		avif, err := transcodeImageToAVIF(ctx, data)
		if err != nil {
			return fmt.Errorf("converting image: %w", err)
		}
		_, err = r.garmin.SendMediaMessage(ctx, to, prefix(text), avif, gm.MediaTypeImageAvif)
		return err

	case "voice", "audio":
		data, err := r.downloadWAMedia(ctx, m)
		if err != nil {
			return err
		}
		ogg, err := transcodeAudioToOGG(ctx, data)
		if err != nil {
			return fmt.Errorf("converting audio: %w", err)
		}
		var opts []gm.SendMessageOption
		if ms := getAudioDurationMs(ctx, ogg); ms > 0 {
			opts = append(opts, gm.WithMediaMetadata(gm.MediaMetadata{DurationMs: &ms}))
		}
		_, err = r.garmin.SendMediaMessage(ctx, to, prefix(text), ogg, gm.MediaTypeAudioOgg, opts...)
		return err

	default:
		// Video, documents, stickers, ... : relay the caption if there is one.
		if text != "" {
			if _, err := r.garmin.SendMessage(ctx, to, prefix(text)); err != nil {
				return err
			}
		}
		return errUnsupported
	}
}

func (r *Relay) downloadWAMedia(ctx context.Context, m *WAMessage) ([]byte, error) {
	limit := int64(r.cfg.OpenWA.MaxMediaMB) << 20
	tooBig := func(n int64) error {
		return fmt.Errorf("attachment is %.1f MB, limit is %d MB", float64(n)/(1<<20), r.cfg.OpenWA.MaxMediaMB)
	}
	if m.Media != nil && limit > 0 && m.Media.SizeBytes > limit {
		return nil, tooBig(m.Media.SizeBytes)
	}
	data, ok := m.InlineMedia()
	if !ok {
		var err error
		data, _, err = r.wa.DownloadMedia(ctx, m.Chat(), m.ID, limit)
		if errors.Is(err, errMediaTooLarge) {
			return nil, fmt.Errorf("attachment is over the %d MB limit", r.cfg.OpenWA.MaxMediaMB)
		}
		if err != nil {
			return nil, fmt.Errorf("downloading WhatsApp media: %w", err)
		}
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, tooBig(int64(len(data)))
	}
	return data, nil
}

// notify posts a short relay notice in a WhatsApp chat.
func (r *Relay) notify(ctx context.Context, chat, text string) {
	if _, err := r.wa.SendText(ctx, chat, "⚠️ "+text); err != nil {
		r.log.Warn("Could not post notice to WhatsApp", "chat", chat, "error", err)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// seenSet remembers IDs for a while to drop duplicate deliveries.
type seenSet struct {
	mu   sync.Mutex
	ttl  time.Duration
	ids  map[string]time.Time
	next time.Time
}

func newSeenSet(ttl time.Duration) *seenSet {
	return &seenSet{ttl: ttl, ids: map[string]time.Time{}}
}

// add records id and reports whether it was new.
func (s *seenSet) add(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.After(s.next) {
		for k, t := range s.ids {
			if now.Sub(t) > s.ttl {
				delete(s.ids, k)
			}
		}
		s.next = now.Add(time.Hour)
	}
	if _, ok := s.ids[id]; ok {
		return false
	}
	s.ids[id] = now
	return true
}

func appendLine(s, line string) string {
	if s == "" {
		return line
	}
	return s + "\n" + line
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
