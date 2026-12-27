package garminmessenger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/philippseith/signalr"
)

// HermesSignalROption configures HermesSignalR.
type HermesSignalROption func(*HermesSignalR)

// WithSignalRLogger sets a custom logger.
func WithSignalRLogger(logger *slog.Logger) HermesSignalROption {
	return func(sr *HermesSignalR) {
		sr.logger = logger
	}
}

// HermesSignalR is the real-time WebSocket client for Hermes events.
type HermesSignalR struct {
	auth   *HermesAuth
	client signalr.Client
	logger *slog.Logger

	onMessage                  func(MessageModel)
	onStatusUpdate             func(MessageStatusUpdate)
	onMuteUpdate               func(ConversationMuteStatusUpdate)
	onBlockUpdate              func(UserBlockStatusUpdate)
	onNotification             func(ServerNotification)
	onNonconversationalMessage func(string)
	// onReaction is called for dedicated reaction hub method invocations
	// (ReceiveReaction), if Garmin uses a separate hub method for reactions.
	onReaction func(MessageModel)
	onOpen     func()
	onClose    func()
	onRenew    func()
	onError    func(error)
	onRaw      func(method string, raw json.RawMessage)

	// attempts counts connection attempts, to notice a reconnect that is over
	// before the state was looked at.
	attempts atomic.Int64

	mu      sync.Mutex // guards the fields below, and client
	stopped bool
	open    bool // onOpen was called, and onClose not since
	cancel  context.CancelFunc
	// drop ends the current WebSocket, after which the library connects
	// again. The token it was opened with expires at expires.
	drop    context.CancelFunc
	renewAt time.Time
	expires time.Time
}

// ErrConnectionLost is returned by Start when the SignalR library gave up
// reconnecting. Starting again with a new client may work.
var ErrConnectionLost = errors.New("the SignalR connection was lost and could not be restored")

// stateCheckInterval is how often Start looks whether the connection changed.
// A variable for tests.
var stateCheckInterval = time.Second

// NewHermesSignalR creates a new SignalR client.
func NewHermesSignalR(auth *HermesAuth, opts ...HermesSignalROption) *HermesSignalR {
	sr := &HermesSignalR{
		auth:   auth,
		logger: slog.Default(),
	}
	for _, opt := range opts {
		opt(sr)
	}
	return sr
}

// Handler registration

func (sr *HermesSignalR) OnMessage(handler func(MessageModel)) { sr.onMessage = handler }
func (sr *HermesSignalR) OnStatusUpdate(handler func(MessageStatusUpdate)) {
	sr.onStatusUpdate = handler
}
func (sr *HermesSignalR) OnMuteUpdate(handler func(ConversationMuteStatusUpdate)) {
	sr.onMuteUpdate = handler
}
func (sr *HermesSignalR) OnBlockUpdate(handler func(UserBlockStatusUpdate)) {
	sr.onBlockUpdate = handler
}
func (sr *HermesSignalR) OnNotification(handler func(ServerNotification)) {
	sr.onNotification = handler
}
func (sr *HermesSignalR) OnNonconversationalMessage(handler func(string)) {
	sr.onNonconversationalMessage = handler
}
func (sr *HermesSignalR) OnReaction(handler func(MessageModel)) { sr.onReaction = handler }
func (sr *HermesSignalR) OnOpen(handler func())                 { sr.onOpen = handler }
func (sr *HermesSignalR) OnClose(handler func())                { sr.onClose = handler }

// OnRenew is called when the connection was replaced because its token was
// about to expire. OnClose and OnOpen are not called for that.
func (sr *HermesSignalR) OnRenew(handler func())      { sr.onRenew = handler }
func (sr *HermesSignalR) OnError(handler func(error)) { sr.onError = handler }

// OnRaw is called with every server-to-client invocation before it is parsed.
// It is meant for diagnostics, e.g. checking payloads for unknown fields.
func (sr *HermesSignalR) OnRaw(handler func(method string, raw json.RawMessage)) { sr.onRaw = handler }

// Start builds and starts the SignalR connection. It blocks until ctx is
// cancelled (nil) or the connection is permanently lost (ErrConnectionLost).
// Meanwhile the SignalR library reconnects on its own; every loss and every
// new connection is reported to OnClose and OnOpen. Before the token that the
// connection was opened with expires, it is replaced: the server may end it
// then, or keep it open and send nothing more.
func (sr *HermesSignalR) Start(ctx context.Context) error {
	sr.mu.Lock()
	sr.stopped = false
	ctx, cancel := context.WithCancel(ctx)
	sr.cancel = cancel
	sr.mu.Unlock()

	receiver := &hermesReceiver{sr: sr}

	hubURL := sr.auth.HermesBase + "/messaging"
	sr.logger.Debug("Building SignalR hub", "url", hubURL)

	client, err := signalr.NewClient(ctx,
		signalr.WithConnector(func() (signalr.Connection, error) {
			return sr.connect(ctx, hubURL)
		}),
		signalr.WithReceiver(receiver),
		signalr.Logger(&slogAdapter{logger: sr.logger}, false),
		signalr.KeepAliveInterval(15*time.Second),
		signalr.TimeoutInterval(30*time.Second),
	)
	if err != nil {
		cancel()
		return fmt.Errorf("creating SignalR client: %w", err)
	}

	sr.mu.Lock()
	sr.client = client
	sr.mu.Unlock()

	// Start is non-blocking — wait for actual connection.
	client.Start()

	waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
	defer waitCancel()
	if err := <-client.WaitForState(waitCtx, signalr.ClientConnected); err != nil {
		cancel()
		return fmt.Errorf("waiting for SignalR connection: %w", err)
	}

	sr.logger.Debug("SignalR connected")
	attempt := sr.attempts.Load()
	sr.setOpen(true)

	// The state is polled: the library's ObserveStateChanged holds the
	// client's lock while it waits for the observer.
	var renewing time.Time // until when a missing connection is only being renewed
	up := time.Now()       // when the connection was last seen up
	lost := func() {
		if time.Now().After(renewing) {
			sr.setOpen(false)
		}
	}
	tick := time.NewTicker(stateCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		// First the attempts: the library holds the lock State needs for as
		// long as it is connecting.
		n := sr.attempts.Load()
		if n != attempt {
			lost()
		}
		state := client.State()
		if state != signalr.ClientConnected {
			lost()
		}
		switch state {
		case signalr.ClientConnected:
			up = time.Now()
			if n != attempt && !renewing.IsZero() {
				renewing = time.Time{}
				if sr.isOpen() && sr.onRenew != nil {
					sr.onRenew()
				}
			}
			attempt = n
			sr.setOpen(true)
			if sr.renew(ctx) {
				renewing = time.Now().Add(connectTimeout)
			}
		case signalr.ClientClosed:
			if ctx.Err() != nil {
				return nil
			}
			cancel()
			sr.setOpen(false) // also during a renewal
			return fmt.Errorf("%w: %v", ErrConnectionLost, client.Err())
		default:
			if time.Since(up) > giveUpAfter && ctx.Err() == nil {
				cancel()
				sr.setOpen(false)
				return fmt.Errorf("%w: not connected for %s", ErrConnectionLost, giveUpAfter)
			}
		}
	}
}

// giveUpAfter is how long the library may try to reconnect before Start gives
// up on it. Once a handshake fails, the library goes on with that same dead
// connection for 15 minutes; a new client does better. A variable for tests.
var giveUpAfter = 2 * time.Minute

// minRenewInterval keeps a token that is short-lived, or a clock that is
// wrong, from renewing the connection all the time. A variable for tests.
var minRenewInterval = 5 * time.Minute

// renew ends the current connection when its token is about to expire, and
// reports whether it did. As long as the token is valid and no new one can be
// had, the connection stays.
func (sr *HermesSignalR) renew(ctx context.Context) bool {
	sr.mu.Lock()
	drop, renewAt, expires := sr.drop, sr.renewAt, sr.expires
	sr.mu.Unlock()
	if drop == nil || time.Now().Before(renewAt) {
		return false
	}
	c, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if _, err := sr.auth.AccessTokenFactory(c); err != nil && time.Now().Before(expires) {
		sr.logger.Warn("Could not get a new Garmin token to renew the connection; trying again", "error", err)
		sr.mu.Lock()
		sr.renewAt = time.Now().Add(15 * time.Second)
		sr.mu.Unlock()
		return false
	}
	sr.mu.Lock()
	sr.drop = nil // once
	sr.mu.Unlock()
	drop()
	return true
}

func (sr *HermesSignalR) isOpen() bool {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.open
}

// setOpen records whether the connection is up and calls the handler when
// that changed.
func (sr *HermesSignalR) setOpen(open bool) {
	sr.mu.Lock()
	if sr.open == open {
		sr.mu.Unlock()
		return
	}
	sr.open = open
	sr.mu.Unlock()
	switch {
	case open && sr.onOpen != nil:
		sr.onOpen()
	case !open && sr.onClose != nil:
		sr.onClose()
	}
}

// connectTimeout limits the negotiation and, separately, opening the
// WebSocket. A variable for tests.
var connectTimeout = 30 * time.Second

// connect performs SignalR negotiate and creates a WebSocket connection.
// This mirrors the Python signalrcore approach: negotiate to get connectionId,
// then open a WebSocket directly (ignoring the server's availableTransports list).
func (sr *HermesSignalR) connect(ctx context.Context, hubURL string) (signalr.Connection, error) {
	sr.attempts.Add(1)
	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: requesting access token")
	negCtx, negCancel := context.WithTimeout(ctx, connectTimeout)
	defer negCancel()
	token, err := sr.auth.AccessTokenFactory(negCtx)
	if err != nil {
		return nil, fmt.Errorf("getting access token: %w", err)
	}
	expires := sr.auth.TokenExpires()
	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: token obtained", "length", len(token))

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)

	// 1. Negotiate
	negotiateURL := hubURL + "/negotiate"
	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: negotiate", "url", negotiateURL)

	negReq, err := http.NewRequestWithContext(negCtx, "POST", negotiateURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating negotiate request: %w", err)
	}
	negReq.Header = headers.Clone()

	resp, err := http.DefaultClient.Do(negReq)
	if err != nil {
		return nil, fmt.Errorf("negotiate request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading the negotiate response: %w", err)
	}
	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: negotiate response",
		"status", resp.StatusCode, "body", truncate(string(body), 2000))

	if resp.StatusCode == http.StatusUnauthorized {
		sr.auth.rejectToken(token) // the next attempt gets a new one
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("negotiate failed: %s %s", resp.Status, truncate(string(body), 500))
	}

	var negResp struct {
		ConnectionID string `json:"connectionId"`
		URL          string `json:"url"`
		AccessToken  string `json:"accessToken"`
	}
	if err := json.Unmarshal(body, &negResp); err != nil {
		return nil, fmt.Errorf("parsing negotiate response: %w", err)
	}

	// 2. Build WebSocket URL.
	// Azure SignalR Service: negotiate returns a redirect URL + new access token.
	// Standard SignalR: negotiate returns connectionId, connect back to same host.
	var wsURL *url.URL
	if negResp.URL != "" && negResp.AccessToken != "" {
		sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: Azure redirect",
			"url", negResp.URL, "tokenLength", len(negResp.AccessToken))
		wsURL, err = url.Parse(negResp.URL)
		if err != nil {
			return nil, fmt.Errorf("parsing Azure redirect URL: %w", err)
		}
		// Use the Azure-issued token instead of our Hermes token
		headers.Set("Authorization", "Bearer "+negResp.AccessToken)
	} else {
		sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: standard negotiate", "connectionId", negResp.ConnectionID)
		wsURL, _ = url.Parse(hubURL)
		q := wsURL.Query()
		q.Set("id", negResp.ConnectionID)
		wsURL.RawQuery = q.Encode()
	}

	switch wsURL.Scheme {
	case "https":
		wsURL.Scheme = "wss"
	case "http":
		wsURL.Scheme = "ws"
	}

	connID := negResp.ConnectionID
	if connID == "" {
		connID = "azure"
	}

	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: opening WebSocket", "url", wsURL.String())
	// The connection lives as long as its context, so no plain timeout: that
	// would end it.
	wsCtx, wsCancel := context.WithCancel(ctx)
	timer := time.AfterFunc(connectTimeout, wsCancel)
	conn, err := signalr.NewWebSocketConnection(wsCtx, wsURL, connID, headers)
	if !timer.Stop() && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		wsCancel()
		return nil, fmt.Errorf("WebSocket dial: %w", err)
	}
	renewAt := expires.Add(-tokenExpiryBuffer * time.Second)
	if first := time.Now().Add(minRenewInterval); renewAt.Before(first) {
		renewAt = first
	}
	sr.mu.Lock()
	previous := sr.drop
	sr.drop, sr.renewAt, sr.expires = wsCancel, renewAt, expires
	sr.mu.Unlock()
	if previous != nil {
		previous()
	}
	sr.logger.Log(context.TODO(), LevelTrace, "SignalR connector: connected", "connectionId", conn.ConnectionID())
	return conn, nil
}

// Stop disconnects the SignalR client.
func (sr *HermesSignalR) Stop() {
	sr.mu.Lock()
	sr.stopped = true
	cancel := sr.cancel
	sr.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	sr.logger.Debug("SignalR disconnected")
	sr.setOpen(false)
}

func (sr *HermesSignalR) currentClient() signalr.Client {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.client
}

// Client-to-server invocations

// MarkAsDelivered invokes MarkAsDelivered on the server.
func (sr *HermesSignalR) MarkAsDelivered(conversationID, messageID uuid.UUID) {
	if client := sr.currentClient(); client != nil {
		sr.logger.Debug("SignalR Send", "method", "MarkAsDelivered", "conversationId", conversationID, "messageId", messageID)
		client.Send("MarkAsDelivered", conversationID.String(), messageID.String())
	}
}

// MarkAsRead invokes MarkAsRead on the server.
func (sr *HermesSignalR) MarkAsRead(conversationID, messageID uuid.UUID) {
	if client := sr.currentClient(); client != nil {
		sr.logger.Debug("SignalR Send", "method", "MarkAsRead", "conversationId", conversationID, "messageId", messageID)
		client.Send("MarkAsRead", conversationID.String(), messageID.String())
	}
}

// QueryNetworkProperties invokes NetworkProperties on the server
// and returns a channel that will receive the result.
func (sr *HermesSignalR) QueryNetworkProperties() <-chan *NetworkPropertiesResponse {
	ch := make(chan *NetworkPropertiesResponse, 1)
	if client := sr.currentClient(); client != nil {
		sr.logger.Debug("SignalR Invoke", "method", "NetworkProperties")
		result := <-client.Invoke("NetworkProperties")
		if result.Error != nil {
			sr.logger.Error("NetworkProperties invocation error", "error", result.Error)
			close(ch)
		} else {
			data, err := json.Marshal(result.Value)
			if err != nil {
				sr.logger.Error("Error marshaling NetworkProperties result", "error", err)
				close(ch)
			} else {
				var resp NetworkPropertiesResponse
				if err := json.Unmarshal(data, &resp); err != nil {
					sr.logger.Error("Error parsing NetworkProperties response", "error", err)
					close(ch)
				} else {
					ch <- &resp
				}
			}
		}
	} else {
		close(ch)
	}
	return ch
}

// hermesReceiver implements the receiver interface for the SignalR library.
// Method names match the SignalR hub method names exactly.
type hermesReceiver struct {
	sr *HermesSignalR
}

func (r *hermesReceiver) raw(method string, raw json.RawMessage) {
	if r.sr.onRaw != nil {
		r.sr.onRaw(method, raw)
	}
}

func (r *hermesReceiver) ReceiveMessage(raw json.RawMessage) {
	r.raw("ReceiveMessage", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveMessage raw", "json", truncate(string(raw), 10000))
	var msg MessageModel
	if err := json.Unmarshal(raw, &msg); err != nil {
		r.sr.logger.Error("Error parsing ReceiveMessage", "error", err)
		return
	}
	r.sr.logger.Debug("ReceiveMessage", "messageId", msg.MessageID)
	if r.sr.onMessage != nil {
		r.sr.onMessage(msg)
	}
}

func (r *hermesReceiver) ReceiveMessageUpdate(raw json.RawMessage) {
	r.raw("ReceiveMessageUpdate", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveMessageUpdate raw", "json", truncate(string(raw), 10000))
	var update MessageStatusUpdate
	if err := json.Unmarshal(raw, &update); err != nil {
		r.sr.logger.Error("Error parsing ReceiveMessageUpdate", "error", err)
		return
	}
	r.sr.logger.Debug("ReceiveMessageUpdate", "messageId", update.MessageID)
	if r.sr.onStatusUpdate != nil {
		r.sr.onStatusUpdate(update)
	}
}

func (r *hermesReceiver) ReceiveConversationMuteStatusUpdate(raw json.RawMessage) {
	r.raw("ReceiveConversationMuteStatusUpdate", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveConversationMuteStatusUpdate raw", "json", truncate(string(raw), 10000))
	var update ConversationMuteStatusUpdate
	if err := json.Unmarshal(raw, &update); err != nil {
		r.sr.logger.Error("Error parsing ReceiveConversationMuteStatusUpdate", "error", err)
		return
	}
	if r.sr.onMuteUpdate != nil {
		r.sr.onMuteUpdate(update)
	}
}

func (r *hermesReceiver) ReceiveUserBlockStatusUpdate(raw json.RawMessage) {
	r.raw("ReceiveUserBlockStatusUpdate", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveUserBlockStatusUpdate raw", "json", truncate(string(raw), 10000))
	var update UserBlockStatusUpdate
	if err := json.Unmarshal(raw, &update); err != nil {
		r.sr.logger.Error("Error parsing ReceiveUserBlockStatusUpdate", "error", err)
		return
	}
	if r.sr.onBlockUpdate != nil {
		r.sr.onBlockUpdate(update)
	}
}

func (r *hermesReceiver) ReceiveServerNotification(raw json.RawMessage) {
	r.raw("ReceiveServerNotification", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveServerNotification raw", "json", truncate(string(raw), 10000))
	var notif ServerNotification
	if err := json.Unmarshal(raw, &notif); err != nil {
		r.sr.logger.Error("Error parsing ReceiveServerNotification", "error", err)
		return
	}
	r.sr.logger.Debug("ServerNotification", "notification", notif)
	if r.sr.onNotification != nil {
		r.sr.onNotification(notif)
	}
}

// ReceiveReaction handles a dedicated reaction push from the Garmin SignalR hub.
// Garmin may send reactions via this separate hub method rather than (or in addition
// to) the regular ReceiveMessage handler. The payload uses the same MessageModel
// shape but with messageType="Reaction" and parentMessageId set.
func (r *hermesReceiver) ReceiveReaction(raw json.RawMessage) {
	r.raw("ReceiveReaction", raw)
	r.sr.logger.Log(context.TODO(), LevelTrace, "ReceiveReaction raw", "json", truncate(string(raw), 10000))
	var msg MessageModel
	if err := json.Unmarshal(raw, &msg); err != nil {
		r.sr.logger.Error("Error parsing ReceiveReaction", "error", err)
		return
	}
	reactionType := HermesMessageTypeReaction
	msg.MessageType = &reactionType
	r.sr.logger.Debug("ReceiveReaction", "messageId", msg.MessageID, "parentMessageId", msg.ParentMessageID)
	if r.sr.onReaction != nil {
		r.sr.onReaction(msg)
	} else if r.sr.onMessage != nil {
		// Fall back to the regular message handler if no dedicated reaction handler
		// is registered, so reactions aren't silently lost.
		r.sr.onMessage(msg)
	}
}

func (r *hermesReceiver) ReceiveNonconversationalMessage(raw json.RawMessage) {
	r.raw("ReceiveNonconversationalMessage", raw)
	var imei string
	// The raw value might be a string or a number (IMEI)
	if err := json.Unmarshal(raw, &imei); err != nil {
		// Try as a number
		var numIMEI int64
		if err2 := json.Unmarshal(raw, &numIMEI); err2 != nil {
			r.sr.logger.Error("Error parsing ReceiveNonconversationalMessage", "error", err, "raw", string(raw))
			return
		}
		imei = fmt.Sprintf("%d", numIMEI)
	}
	r.sr.logger.Debug("ReceiveNonconversationalMessage", "imei", imei)
	if r.sr.onNonconversationalMessage != nil {
		r.sr.onNonconversationalMessage(imei)
	}
}

// slogAdapter adapts slog.Logger to the SignalR library's go-kit/log interface.
// The library emits flat key-value pairs: "level", "debug", "ts", "...", "state", 1
type slogAdapter struct {
	logger *slog.Logger
}

func (a *slogAdapter) Log(keyVals ...interface{}) error {
	if len(keyVals) == 0 {
		return nil
	}
	// go-kit/log: all elements are key-value pairs.
	// Skip keys slog already manages (level, ts, caller).
	var attrs []any
	for i := 0; i+1 < len(keyVals); i += 2 {
		key := fmt.Sprint(keyVals[i])
		if key == "level" || key == "ts" || key == "caller" {
			continue
		}
		attrs = append(attrs, key, keyVals[i+1])
	}
	a.logger.Debug("signalr", attrs...)
	return nil
}
