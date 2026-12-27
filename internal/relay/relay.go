package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	GetConversationMembers(ctx context.Context, conversationID uuid.UUID) ([]gm.UserInfoModel, error)
	GetConversations(ctx context.Context, opts ...gm.GetConversationsOption) (*gm.GetConversationsModel, error)
	GetUpdatedStatuses(ctx context.Context, afterDate time.Time, opts ...gm.GetUpdatedStatusesOption) (*gm.GetUpdatedStatusesResponse, error)
}

// whatsApp is the part of *OpenWA the relay uses (an interface for tests).
type whatsApp interface {
	SendText(ctx context.Context, to, content string) (string, error)
	SendImage(ctx context.Context, to string, data []byte, mime, filename, caption string) (string, error)
	SendVoiceNote(ctx context.Context, to string, data []byte, mime string) (string, error)
	DownloadMedia(ctx context.Context, chatID, messageID string, maxBytes int64) ([]byte, string, error)
	React(ctx context.Context, chatID, messageID, emoji string) error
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
	state    *State
	outbox   *Outbox
	history  *History             // nil when no history is kept
	byGarmin map[string]Mapping   // garminKeys of each mapping's address -> mapping
	byChat   map[string][]Mapping // WhatsApp chat ID -> mappings
	own      map[string]bool      // garminKeys of garmin.phone

	byRecipient map[string][]int // garminKeys of route addresses -> indexes into cfg.Routes
	routeChats  map[string]bool  // WhatsApp chats that belong to a route

	addrMu  sync.Mutex
	addrs   map[string]string                // Hermes user ID -> address, from conversation members
	members map[uuid.UUID][]gm.UserInfoModel // conversation members (fixed per conversation)

	garminQ chan gm.MessageModel
	waQ     chan *WAMessage
	statusQ chan garminStatus
	// gapSince is from when messages may have been missed while the connection
	// was renewed; nil for never.
	gapSince atomic.Pointer[time.Time]
	// catchUpNow asks for a look for missed Garmin messages.
	catchUpNow chan struct{}
	workers    sync.WaitGroup
	seen       *seenSet
	httpSrv    *http.Server
	health     *health
	stats      *stats
	started    time.Time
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
	r.alerter = NewAlerter(cfg.Alerts, ow, r.state, log)
	return r, nil
}

func newRelay(cfg *Config, log *slog.Logger, garmin garminAPI, wa whatsApp, store *MsgStore) *Relay {
	dir := filepath.Dir(store.path)
	// Remember messages for longer than catching up looks back.
	remember := max(24*time.Hour, time.Duration(cfg.Forwarding.CatchUpHours)*time.Hour) + catchUpOverlap
	r := &Relay{
		cfg:           cfg,
		log:           log,
		garmin:        garmin,
		wa:            wa,
		markDelivered: func(uuid.UUID, uuid.UUID) {},
		store:         store,
		state:         OpenState(dir, cfg.Garmin.Phone, log),
		outbox:        OpenOutbox(dir, log),
		history:       OpenHistory(dir, cfg.History.Days, log),
		byGarmin:      map[string]Mapping{},
		byChat:        map[string][]Mapping{},
		own:           map[string]bool{},
		byRecipient:   map[string][]int{},
		routeChats:    map[string]bool{},
		addrs:         map[string]string{},
		members:       map[uuid.UUID][]gm.UserInfoModel{},
		garminQ:       make(chan gm.MessageModel, 100),
		waQ:           make(chan *WAMessage, 100),
		statusQ:       make(chan garminStatus, 100),
		catchUpNow:    make(chan struct{}, 1),
		seen:          newSeenSet(remember),
		health:        newHealth(nil),
		started:       time.Now(),
	}
	r.stats = &stats{r.state}
	for k, t := range r.state.seen() {
		r.seen.ids[k] = t
	}
	for _, m := range cfg.Mappings {
		for _, k := range garminKeys(m.Garmin) {
			r.byGarmin[k] = m
		}
		r.byChat[m.WhatsApp] = append(r.byChat[m.WhatsApp], m)
	}
	for _, k := range garminKeys(cfg.Garmin.Phone) {
		r.own[k] = true
	}
	for i, rt := range cfg.Routes {
		for _, a := range rt.Garmin {
			for _, k := range garminKeys(a) {
				if !slices.Contains(r.byRecipient[k], i) {
					r.byRecipient[k] = append(r.byRecipient[k], i)
				}
			}
		}
		for _, w := range rt.WhatsApp {
			r.routeChats[w] = true
		}
	}
	return r
}

// garminKeys returns the forms a Garmin address can take as a message sender:
// the normalized address itself, and the Hermes user ID Garmin derives from
// it (UUID v5), which is what message history reports in "from".
func garminKeys(addr string) []string {
	n := normalizeGarminAddr(addr)
	if n == "" {
		return nil
	}
	return []string{n, strings.ToLower(gm.PhoneToHermesUserID(n))}
}

// membersOf returns a conversation's members, cached: a Garmin conversation
// is defined by its member set, so members never change.
func (r *Relay) membersOf(ctx context.Context, conv uuid.UUID) ([]gm.UserInfoModel, error) {
	r.addrMu.Lock()
	m, ok := r.members[conv]
	r.addrMu.Unlock()
	if ok {
		return m, nil
	}
	m, err := r.garmin.GetConversationMembers(ctx, conv)
	if err != nil {
		return nil, err
	}
	r.addrMu.Lock()
	defer r.addrMu.Unlock()
	r.members[conv] = m
	for _, u := range m {
		if u.UserIdentifier != nil && u.Address != nil && *u.Address != "" {
			r.addrs[strings.ToLower(*u.UserIdentifier)] = *u.Address
		}
	}
	return m, nil
}

// senderAddress returns a readable, sendable address for a Garmin sender.
// When Garmin reports the sender as a user ID, it is looked up in the
// conversation's members; if that fails the ID is returned unchanged.
func (r *Relay) senderAddress(ctx context.Context, conv uuid.UUID, from string) string {
	id, err := uuid.Parse(from)
	if err != nil {
		return from
	}
	key := strings.ToLower(id.String())
	r.addrMu.Lock()
	addr, ok := r.addrs[key]
	r.addrMu.Unlock()
	if ok {
		return addr
	}
	if m, ok := r.byGarmin[key]; ok {
		return m.Garmin
	}
	if _, err := r.membersOf(ctx, conv); err != nil {
		r.log.Debug("Could not resolve Garmin sender", "from", from, "error", err)
		return from
	}
	r.addrMu.Lock()
	defer r.addrMu.Unlock()
	if addr, ok := r.addrs[key]; ok {
		return addr
	}
	return from
}

// routeChatsFor returns the WhatsApp chats of the routes whose addresses the
// message was also sent to, in config order and without duplicates, and the
// names of those routes. The sender and the relay's own account are not
// recipients.
func (r *Relay) routeChatsFor(ctx context.Context, msg gm.MessageModel, from string) (chats, names []string, err error) {
	if len(r.cfg.Routes) == 0 {
		return nil, nil, nil
	}
	recipients := append([]string(nil), msg.To...)
	if len(recipients) == 0 {
		members, err := r.membersOf(ctx, msg.ConversationID)
		if err != nil {
			r.log.Warn("Could not read conversation members for routing", "conversation", msg.ConversationID, "error", err)
			return nil, nil, err
		}
		for _, m := range members {
			switch {
			case m.Address != nil && *m.Address != "":
				recipients = append(recipients, *m.Address)
			case m.UserIdentifier != nil:
				recipients = append(recipients, *m.UserIdentifier)
			}
		}
	}
	sender := map[string]bool{}
	for _, k := range garminKeys(from) {
		sender[k] = true
	}
	var hit []int
	for _, rcpt := range recipients {
		key := normalizeGarminAddr(rcpt)
		if r.own[key] || sender[key] {
			continue
		}
		// A user ID matches through the address it was derived from.
		for _, i := range r.byRecipient[key] {
			if !slices.Contains(hit, i) {
				hit = append(hit, i)
			}
		}
	}
	slices.Sort(hit)
	for _, i := range hit {
		rt := r.cfg.Routes[i]
		names = append(names, firstNonEmpty(rt.Name, strings.Join(rt.Garmin, ", ")))
		for _, w := range rt.WhatsApp {
			if !slices.Contains(chats, w) {
				chats = append(chats, w)
			}
		}
	}
	return chats, names, nil
}

// senderLabel names a Garmin sender in a shared chat: the name of the
// sender's mapping if there is one, else its address.
func (r *Relay) senderLabel(from string) string {
	if m, ok := r.byGarmin[normalizeGarminAddr(from)]; ok && m.Name != "" {
		return m.Name
	}
	return from
}

// Resume loads the saved Garmin session from disk. That Garmin can't be
// reached is no error: Run waits for it.
func (r *Relay) Resume(ctx context.Context) error {
	if err := r.auth.Resume(ctx); err != nil {
		if !Transient(err) {
			return err
		}
		// The login is loaded; every request refreshes its token if needed.
		r.log.Warn("Could not refresh the Garmin login; trying again when connecting", "error", err)
	}
	return checkSessionAccount(r.auth.Phone(), r.cfg.Garmin.Phone)
}

// checkSessionAccount refuses a saved Garmin session for another account than
// garmin.phone: the relay would run as one account while it recognises its
// own messages by the other. An unknown session account passes.
func checkSessionAccount(session, configured string) error {
	if session == "" || SamePhone(session, configured) {
		return nil
	}
	return fmt.Errorf("the saved Garmin session is for %s, but garmin.phone is %s: log in again with %s", session, configured, configured)
}

// garminSessionAttrs describes the Garmin session for the logs: the account,
// this device's registration and when the current access token expires.
func (r *Relay) garminSessionAttrs() []any {
	phone, id, expires := r.auth.SessionInfo()
	if phone == "" {
		phone = r.cfg.Garmin.Phone
	}
	attrs := []any{"account", phone}
	if id != "" {
		attrs = append(attrs, "device", shortID(id))
	}
	if !expires.IsZero() {
		attrs = append(attrs, "token_expires", expires.Format(time.RFC3339))
	}
	return attrs
}

// shortID keeps the start of a long identifier, enough to tell them apart.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}

// checkGarmin checks that Garmin accepts the login.
func (r *Relay) checkGarmin(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := r.hermes.GetConversations(c, gm.WithLimit(1))
	switch {
	case err == nil:
		return nil
	case Transient(err):
		return fmt.Errorf("connecting to Garmin Messenger: %w", err)
	}
	return fmt.Errorf("connecting to Garmin Messenger: %w\n\nRun 'garmin-openwa-relay login' to authenticate", err)
}

// connectGarmin keeps the Garmin connection up until ctx is cancelled. While
// Garmin can't be reached the rest of the relay goes on, so that messages from
// WhatsApp are taken and kept. It returns an error only when someone has to act.
func (r *Relay) connectGarmin(ctx context.Context, err error) error {
	for failures := 0; ctx.Err() == nil; {
		if err == nil {
			started := time.Now()
			err = r.sr.Start(ctx)
			if ctx.Err() != nil {
				break
			}
			if time.Since(started) > disconnectAlertAfter {
				failures = 0
			}
			if err != nil {
				err = fmt.Errorf("SignalR: %w", err)
			}
		} else if !Transient(err) {
			return err
		}
		wait := RetryDelay(failures)
		failures++
		r.log.Warn("Garmin Messenger can't be reached; trying again", "in", wait.String(), "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		err = r.checkGarmin(ctx)
	}
	return nil
}

// Run connects both sides and blocks until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	// The workers end with Run, also when it ends by itself.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	garminErr := r.checkGarmin(ctx)
	switch {
	case garminErr == nil:
		r.log.Info("Connected to Garmin Messenger", r.garminSessionAttrs()...)
	case !Transient(garminErr):
		return garminErr
	}

	sessionID, err := r.ow.SessionID(ctx)
	if err != nil {
		return fmt.Errorf("finding OpenWA session %q: %w", r.cfg.OpenWA.Session, err)
	}
	if s, err := r.ow.GetSession(ctx); err != nil {
		r.log.Warn("OpenWA session is not ready yet; messages will flow once it connects", "session", r.cfg.OpenWA.Session, "error", err)
	} else {
		attrs := []any{"session", s.Name, "id", s.ID, "status", s.Status, "gateway", r.cfg.OpenWA.URL}
		if s.Phone != "" {
			attrs = append(attrs, "whatsapp", s.Phone)
		}
		if s.PushName != "" {
			attrs = append(attrs, "name", s.PushName)
		}
		if s.Status == "ready" {
			r.log.Info("OpenWA session ready", attrs...)
		} else {
			r.log.Warn("OpenWA session is not ready yet; messages will flow once it connects", attrs...)
		}
	}

	if err := r.startWebhookServer(ctx, sessionID); err != nil {
		return err
	}
	if wh := r.cfg.OpenWA.Webhook; wh.Register {
		id, created, err := r.ow.EnsureWebhook(ctx, wh.URL, wh.Secret, r.inboundChats(), wh.Headers)
		if err != nil {
			return fmt.Errorf("registering the webhook in OpenWA: %w", err)
		}
		r.log.Info("OpenWA webhook registered", "id", id, "url", wh.URL, "created", created, "chats", len(r.inboundChats()))
	}

	r.sr.OnMessage(func(msg gm.MessageModel) {
		select {
		case r.garminQ <- msg:
		default:
			r.log.Error("Garmin queue full; the message is picked up by the next look for missed ones", "msg_id", msg.MessageID)
		}
	})
	r.sr.OnStatusUpdate(r.queueStatus)

	watch := newDisconnectWatch(disconnectAlertAfter, func() bool {
		return r.alerter.Send(AlertSignalRDisconnect, "Garmin Messenger has not been connected for 5 minutes or more. The relay keeps trying.")
	})
	// When Run returns this relay is gone: a pending alert would report a
	// connection that is never coming back, while the next relay (after a
	// restart or config reload) has its own watch.
	defer watch.stop()
	watch.arm()
	r.sr.OnOpen(func() {
		n, downFor := watch.opened()
		attrs := append([]any{"connection", n}, r.garminSessionAttrs()...)
		if downFor > 0 {
			attrs = append(attrs, "down_for", downFor.Round(time.Second).String())
		}
		r.log.Info("SignalR connected", attrs...)
		r.health.setConnected(true)
		r.state.working()
		r.outbox.Kick(ToGarmin)
		r.lookForMissed()
	})
	r.sr.OnRenew(func() {
		r.log.Info("SignalR connection renewed before its token expired", r.garminSessionAttrs()...)
		gap := time.Now().Add(-renewGap)
		r.gapSince.CompareAndSwap(nil, &gap)
		r.lookForMissed() // for what came in between
	})
	r.sr.OnClose(func() {
		r.health.setConnected(false)
		// Restart, config reload and stop cancel ctx before the close.
		planned := ctx.Err() != nil
		n, upFor := watch.closed(planned)
		if planned {
			r.log.Info("SignalR closed: the relay is stopping", "connection", n, "connected_for", upFor.Round(time.Second).String())
			return
		}
		r.log.Warn("SignalR disconnected — will reconnect automatically", "connection", n, "connected_for", upFor.Round(time.Second).String())
	})
	r.sr.OnError(func(err error) { r.log.Error("SignalR error", "error", err) })

	r.log.Info("Relaying", "mappings", len(r.cfg.Mappings), "routes", len(r.cfg.Routes), "fallback", r.cfg.Fallback.WhatsApp != "")
	for _, worker := range []func(context.Context){
		r.garminWorker, r.waWorker, r.statusWorker, r.catchUpWorker, r.watchWhatsApp,
		func(ctx context.Context) { r.outboxWorker(ctx, ToWhatsApp) },
		func(ctx context.Context) { r.outboxWorker(ctx, ToGarmin) },
	} {
		r.workers.Go(func() { worker(ctx) })
	}
	return r.connectGarmin(ctx, garminErr)
}

// Stop shuts down the SignalR connection and the webhook server, and waits
// for the workers: the next relay uses the same files. Run has returned.
func (r *Relay) Stop() {
	r.sr.Stop()
	defer r.drainWhatsApp()
	defer r.workers.Wait()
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
	for chat := range r.routeChats {
		chats = append(chats, chat)
	}
	slices.Sort(chats)
	return chats
}

// drainWhatsApp queues the messages OpenWA has delivered but the worker did
// not get to: OpenWA does not send them again.
func (r *Relay) drainWhatsApp() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for {
		select {
		case m := <-r.waQ:
			r.handleWAMessage(ctx, m)
		default:
			return
		}
	}
}

func (r *Relay) garminWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-r.garminQ:
			if !r.handleGarminMessage(ctx, msg) && ctx.Err() == nil {
				time.AfterFunc(catchUpRetry, r.lookForMissed)
			}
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

// Time limits for the steps of posting a Garmin message. They are apart, so
// that an attachment that hangs leaves time for the text.
const (
	lookupTimeout = time.Minute
	mediaTimeout  = 90 * time.Second
	textTimeout   = 45 * time.Second
)

// handleGarminMessage forwards a message. It reports false when that has to be
// done again by the next look for missed messages.
func (r *Relay) handleGarminMessage(ctx context.Context, msg gm.MessageModel) (handled bool) {
	from := derefStr(msg.From)
	log := r.log.With("garmin_msg", msg.MessageID, "from", from)

	if !r.seen.add("g:" + msg.MessageID.String()) {
		log.Debug("Duplicate Garmin message, skipping")
		return true
	}
	defer func() {
		if handled {
			r.state.markSeen("g:"+msg.MessageID.String(), r.seen.ttl)
		} else {
			r.seen.remove("g:" + msg.MessageID.String())
		}
	}()
	if msg.MessageType.IsReaction() {
		log.Debug("Skipping Garmin reaction")
		return true
	}
	if r.own[normalizeGarminAddr(from)] {
		log.Debug("Skipping message sent by the relay's own Garmin account")
		return true
	}

	// Garmin may report the sender as a user ID. Labels and reply recipients
	// need the address it stands for; mappings match either form.
	lookup, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	if addr := r.senderAddress(lookup, msg.ConversationID, from); addr != from {
		log = log.With("address", addr)
		from = addr
	}
	type target struct{ chat, label string }
	var targets []target
	chats, names, err := r.routeChatsFor(lookup, msg, from)
	if err != nil && r.cfg.Forwarding.CatchUpHours > 0 && retryable(err) {
		log.Warn("Could not find out where a Garmin message goes; the next look for missed messages tries again")
		return false
	}
	if len(chats) > 0 {
		log = log.With("routes", names)
		for _, c := range chats {
			targets = append(targets, target{c, r.senderLabel(from)})
		}
	} else if chat, label := r.chatForGarmin(from); chat != "" {
		targets = append(targets, target{chat, label})
	}
	if len(targets) == 0 {
		log.Warn("No route, mapping or fallback for Garmin message — dropping")
		e := r.garminEntry(msg, from, "")
		e.Status = HistoryDropped
		r.history.Add(e)
		return true
	}

	delivered, waiting := false, false
	for _, t := range targets {
		log := log.With("chat", t.chat)
		r.state.contact(t.chat, from, sentOr(msg.SentAt, messageTime(msg)), r.positionOf(msg, from))
		e := r.garminEntry(msg, from, t.chat)
		e.Status = HistoryWaiting
		job := Job{To: ToWhatsApp, Chat: t.chat, Garmin: from, Label: t.label, Msg: &msg, HistoryID: r.history.Add(e)}
		if r.outbox.AddBehind(job) {
			log.Info("Garmin message queued behind others that wait for this chat")
			waiting = true
			continue
		}
		res := r.postGarminMessage(ctx, log, msg, from, t.chat, t.label, WholeMessage)
		delivered = delivered || res.posted
		switch {
		case res.again != nil:
			waiting = true
			log.Warn("Could not deliver everything to WhatsApp; the rest is queued and tried again", "error", res.again)
			r.history.SetStatus(job.HistoryID, HistoryWaiting, res.again)
			job.Part = res.left
			r.outbox.Add(job, res.again)
		case res.posted:
			r.history.SetStatus(job.HistoryID, HistorySent, res.err)
		default:
			r.history.SetStatus(job.HistoryID, HistoryFailed, res.err)
		}
	}
	if delivered {
		r.markDelivered(msg.ConversationID, msg.MessageID)
		r.outbox.Kick(ToWhatsApp) // WhatsApp works: no need for the others to wait
	} else if !waiting {
		if errors.Is(ctx.Err(), context.Canceled) {
			return false // the relay is stopping: the next one catches up on it
		}
		log.Warn("Nothing was delivered to WhatsApp")
	}
	if delivered || !waiting {
		r.stats.garminToWA(delivered)
	}
	return true
}

// garminEntry describes a Garmin message for the history.
func (r *Relay) garminEntry(msg gm.MessageModel, from, chat string) HistoryEntry {
	e := HistoryEntry{To: ToWhatsApp, Garmin: from, Chat: chat, Text: r.formatGarminText(msg)}
	if l := r.senderLabel(from); l != from {
		e.Name = l
	}
	if at := sentOr(msg.SentAt, messageTime(msg)); !at.IsZero() {
		e.SentAt = at.Local() // the page shows times in the relay's zone
	}
	switch {
	case msg.MediaID == nil || msg.MediaType == nil:
	case *msg.MediaType == gm.MediaTypeAudioOgg:
		e.Kind = "voice"
	default:
		e.Kind = "image"
	}
	return e
}

// sentOr returns sentAt, or got when that is not known.
func sentOr(sentAt *time.Time, got time.Time) time.Time {
	if sentAt != nil {
		return *sentAt
	}
	return got
}

// positionOf returns the position a message was sent from, or nil when it has
// none or positions are not forwarded.
func (r *Relay) positionOf(msg gm.MessageModel, from string) *Position {
	if !r.cfg.Forwarding.ForwardLocation || formatLocation("", msg.UserLocation) == "" {
		return nil
	}
	at := sentOr(msg.SentAt, messageTime(msg))
	if t := msg.UserLocation.LocationUpdatedTime; t != nil && !t.IsZero() {
		at = *t
	}
	if at.IsZero() {
		at = time.Now()
	}
	return &Position{Name: r.senderLabel(from), Location: *msg.UserLocation, Time: at}
}

// postResult is how posting a Garmin message went.
type postResult struct {
	posted bool  // the message, or what there was to post of it, is in the chat
	again  error // set when what is left is worth trying again later
	left   Part  // what is left then
	err    error // what went wrong for good
}

// postGarminMessage posts one Garmin message, or the part of it that is left,
// in one WhatsApp chat and records it for reply routing. An attachment that
// can't be posted now does not hold up the text.
func (r *Relay) postGarminMessage(ctx context.Context, log *slog.Logger, msg gm.MessageModel, from, chat, label string, part Part) (res postResult) {
	res.left = part
	text := ""
	if part != OnlyMedia {
		text = r.formatGarminText(msg)
	}
	if note := lateNote(msg); note != "" {
		text = appendLine(text, note)
	}
	if label != "" {
		if text == "" {
			text = "*" + label + "*"
		} else {
			text = "*" + label + "*: " + text
		}
	}

	posted := func(id string) {
		res.posted = true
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

	var mediaErr error // of an attachment that is tried again
	if msg.MediaID != nil && msg.MediaType != nil && part != OnlyText {
		if r.cfg.Forwarding.ForwardMedia {
			c, cancel := context.WithTimeout(ctx, mediaTimeout)
			ids, captioned, err := r.forwardGarminMedia(c, chat, msg, text)
			cancel()
			for _, id := range ids {
				posted(id)
			}
			switch {
			case r.willRetry(err) && (part == OnlyMedia || ctx.Err() != nil):
				res.again = err
				return res
			case r.willRetry(err):
				mediaErr = err
				text = appendLine(text, "_[the attachment follows when it can be fetched and posted]_")
			case err != nil:
				log.Error("Forwarding Garmin media failed", "error", err)
				res.err = err
				if part == OnlyMedia {
					text = "" // no second label: only the note
				}
				text = appendLine(text, "_[attachment could not be forwarded]_")
			default:
				res.left = OnlyText
				if captioned || part == OnlyMedia {
					text = ""
				}
			}
		} else {
			text = appendLine(text, "_[attachment not forwarded]_")
		}
	}

	if strings.TrimSpace(text) != "" {
		c, cancel := context.WithTimeout(ctx, textTimeout)
		id, err := r.wa.SendText(c, chat, text)
		cancel()
		switch {
		case r.willRetry(err):
			res.again, res.posted = err, false
			return res
		case err != nil:
			log.Error("Sending to WhatsApp failed", "error", err)
			res.err = err
		default:
			posted(id)
		}
	}
	res.posted = res.posted || part == OnlyText
	if mediaErr != nil {
		res.again, res.left = mediaErr, OnlyMedia
	}
	if res.posted {
		log.Info("Forwarded Garmin message to WhatsApp")
	}
	return res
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
	if r.cfg.Forwarding.MarkSatellite && msg.SentVia != nil && *msg.SentVia == gm.SentViaSatellite && len(lines) > 0 {
		lines[0] = "🛰️ " + lines[0]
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
			return nil, false, stopping(ctx, fmt.Errorf("converting AVIF to JPEG: %w", err))
		}
		id, err := r.wa.SendImage(ctx, chat, jpg, "image/jpeg", "inreach.jpg", caption)
		if err != nil && caption != "" && !r.willRetry(err) {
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
		// WhatsApp on iPhone drops a voice note labelled plain audio/ogg; the
		// codec parameter makes it arrive.
		id, err := r.wa.SendVoiceNote(ctx, chat, data, "audio/ogg; codecs=opus")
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

	if m.ID != "" {
		defer r.state.markSeen("w:"+chat+":"+m.ID, r.seen.ttl)
	}
	if r.command(ctx, m) {
		return
	}

	target, hint := r.routeWA(m)
	if target == "" {
		if hint != "" {
			_ = r.notify(ctx, chat, hint)
		} else {
			log.Debug("Message from an unmapped chat, ignoring")
		}
		return
	}
	log = log.With("garmin_to", target)

	kind := m.Type
	if kind == "text" {
		kind = ""
	}
	e := HistoryEntry{To: ToGarmin, Garmin: target, Chat: chat, Name: m.SenderName(), Kind: kind, Text: m.Text(), Status: HistoryWaiting}
	if m.Location != nil {
		e.Text = strings.TrimSpace(fmt.Sprintf("📍 %.5f, %.5f %s", m.Location.Latitude, m.Location.Longitude, e.Text))
	}
	e.SentAt = m.SentTime()
	histID := r.history.Add(e)

	ids, err := gm.NewMessageIDs()
	if err == nil {
		job := Job{To: ToGarmin, Chat: chat, Garmin: target, WA: m, IDs: &ids, HistoryID: histID}
		if r.outbox.AddBehind(job) {
			log.Info("WhatsApp message queued behind others that wait for Garmin")
			return
		}
		err = r.sendToGarmin(ctx, []string{target}, m, ids, histID)
	}
	if !r.willRetry(err) {
		r.finishToGarmin(ctx, log, m, histID, err)
		return
	}
	log.Warn("Could not reach Garmin; the message is queued and tried again", "error", err)
	r.history.SetStatus(histID, HistoryWaiting, err)
	stopped := errors.Is(ctx.Err(), context.Canceled)
	r.outbox.Add(Job{To: ToGarmin, Chat: chat, Garmin: target, WA: m, IDs: &ids, HistoryID: histID, Told: !stopped}, err)
	if !stopped {
		r.tellWaiting(ctx, m)
	}
}

// finishToGarmin records and reports how sending m to Garmin ended.
func (r *Relay) finishToGarmin(ctx context.Context, log *slog.Logger, m *WAMessage, histID string, err error) {
	r.stats.waToGarmin(err == nil)
	switch {
	case errors.Is(err, errUnsupported):
		r.history.SetStatus(histID, HistoryFailed, err)
		_ = r.notify(ctx, m.Chat(), fmt.Sprintf("%s messages can't be sent to Garmin; only text, photos, voice notes and locations are relayed.", m.Type))
	case err != nil:
		log.Error("Sending to Garmin failed", "error", err)
		r.history.SetStatus(histID, HistoryFailed, err)
		_ = r.notify(ctx, m.Chat(), "Could not deliver to Garmin: "+err.Error())
	default:
		log.Info("Forwarded WhatsApp message to Garmin")
		r.outbox.Kick(ToGarmin) // Garmin works: no need for the others to wait
	}
}

// routeWA picks the Garmin recipient for a WhatsApp message. A quoted reply to
// a forwarded message wins; otherwise a route chat answers the latest Garmin
// sender posted in it, and a mapped chat its single mapping. When
// the chat is ambiguous (fallback, or shared by several mappings) hint tells
// the user to quote. Chats the relay doesn't know return no target and no hint.
func (r *Relay) routeWA(m *WAMessage) (target, hint string) {
	chat := m.Chat()
	if stanza := m.QuotedStanza(); stanza != "" {
		if f, ok := r.store.Lookup(stanza); ok && f.ChatID == chat {
			return f.GarminFrom, ""
		}
	}
	if r.routeChats[chat] {
		// Route chats answer whoever last wrote into them from Garmin.
		if f, ok := r.store.Latest(chat); ok {
			return f.GarminFrom, ""
		}
		return "", "There is no recent Garmin message in this chat to reply to."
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

// sendToGarmin sends m with the given IDs, which a retry reuses, and follows
// its delivery.
func (r *Relay) sendToGarmin(ctx context.Context, to []string, m *WAMessage, ids gm.MessageIDs, histID string) error {
	text := m.Text()
	sent := func(res *gm.SendMessageV2Response, err error) error {
		if err != nil {
			return err
		}
		r.history.SetStatus(histID, HistorySent, nil)
		if res.MessageID == uuid.Nil {
			return nil
		}
		o := Outgoing{Chat: m.Chat(), WAID: m.ID, Text: m.Summary(), HistoryID: histID, SentAt: time.Now()}
		if early := r.state.track(res.MessageID, o); early != "" {
			r.applyStatus(ctx, res.MessageID, early)
		}
		return nil
	}
	withIDs := gm.WithMessageIDs(ids)
	late := ""
	if at := m.SentTime(); !at.IsZero() && time.Since(at) >= lateAfter {
		late = " (sent " + shortTime(at) + ")"
	}
	prefix := func(s string) string {
		s = strings.TrimSpace(s + late)
		// Group chats and route chats are shared, so the Garmin user needs
		// to know who wrote.
		if !r.cfg.Forwarding.PrefixSenderName || (!m.IsGroupChat() && !r.routeChats[m.Chat()]) {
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
		return sent(r.garmin.SendMessage(ctx, to, prefix(text), withIDs))

	case "location":
		if m.Location == nil {
			return errUnsupported
		}
		body := fmt.Sprintf("📍 %.5f, %.5f", m.Location.Latitude, m.Location.Longitude)
		if text != "" {
			body += " " + text
		}
		return sent(r.garmin.SendMessage(ctx, to, prefix(body), withIDs))

	case "image":
		data, err := r.downloadWAMedia(ctx, m)
		if err != nil {
			return err
		}
		avif, err := transcodeImageToAVIF(ctx, data)
		if err != nil {
			return stopping(ctx, fmt.Errorf("converting image: %w", err))
		}
		return sent(r.garmin.SendMediaMessage(ctx, to, prefix(text), avif, gm.MediaTypeImageAvif, withIDs))

	case "voice", "audio":
		data, err := r.downloadWAMedia(ctx, m)
		if err != nil {
			return err
		}
		ogg, err := transcodeAudioToOGG(ctx, data)
		if err != nil {
			return stopping(ctx, fmt.Errorf("converting audio: %w", err))
		}
		opts := []gm.SendMessageOption{withIDs}
		if ms := getAudioDurationMs(ctx, ogg); ms > 0 {
			opts = append(opts, gm.WithMediaMetadata(gm.MediaMetadata{DurationMs: &ms}))
		}
		return sent(r.garmin.SendMediaMessage(ctx, to, prefix(text), ogg, gm.MediaTypeAudioOgg, opts...))

	default:
		// Video, documents, stickers, ... : relay the caption if there is one.
		if text != "" {
			if err := sent(r.garmin.SendMessage(ctx, to, prefix(text), withIDs)); err != nil {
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
func (r *Relay) notify(ctx context.Context, chat, text string) error {
	// The delivery it is about may have used up its time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, err := r.wa.SendText(ctx, chat, "⚠️ "+text)
	if err != nil {
		r.log.Warn("Could not post notice to WhatsApp", "chat", chat, "error", err)
	}
	return err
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

func (s *seenSet) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ids[id]
	return ok
}

func (s *seenSet) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

// errConversion marks a conversion that was cut short.
var errConversion = errors.New("the conversion did not finish")

// stopping adds why ctx ended to an error of a converter, which only reports
// that it was killed. Trying again later is worth it then.
func stopping(ctx context.Context, err error) error {
	if c := ctx.Err(); c != nil {
		return fmt.Errorf("%w: %w (%w)", errConversion, c, err)
	}
	return err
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
