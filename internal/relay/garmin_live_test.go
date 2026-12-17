//go:build live

// Live tests against Garmin Messenger (Hermes). They only run with the "live"
// build tag and an existing session created by "garmin-openwa-relay login":
//
//	GARMIN_LIVE_SESSION_DIR   directory holding hermes_credentials.json (required)
//	GARMIN_LIVE_PHONE         your Garmin phone (garmin.phone); marks messages as in/out
//	GARMIN_LIVE_SINCE         how far back to list messages, a Go duration (default 168h)
//	GARMIN_LIVE_LIMIT         messages per conversation (default 20)
//	GARMIN_LIVE_LISTEN        how long to listen for new messages on SignalR, e.g. 3m;
//	                          TestLiveGarminListen is skipped without it
//	GARMIN_LIVE_DEBUG         any value: log raw HTTP requests and responses
//	GARMIN_LIVE_RAW           any value: also print every message and member as JSON
//
//	go test -tags live -run LiveGarmin -v ./internal/relay/
//
// The tests log in with the saved session (refreshing the token if needed),
// list recent conversations and their messages, and connect to the SignalR hub.
// They send nothing and do not mark messages as delivered or read.
package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

func liveGarmin(t *testing.T, ctx context.Context) (*gm.HermesAuth, *gm.HermesAPI, *slog.Logger) {
	t.Helper()
	dir := os.Getenv("GARMIN_LIVE_SESSION_DIR")
	if dir == "" {
		t.Skip("set GARMIN_LIVE_SESSION_DIR to a directory with a saved Garmin session")
	}
	level := slog.LevelInfo
	if os.Getenv("GARMIN_LIVE_DEBUG") != "" {
		level = gm.LevelTrace
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	auth := gm.NewHermesAuth(gm.WithSessionDir(dir), gm.WithLogger(log))
	require.NoError(t, auth.Resume(ctx), "loading the saved session")
	return auth, gm.NewHermesAPI(auth, gm.WithAPILogger(log)), log
}

func envDuration(t *testing.T, name string, def time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	require.NoError(t, err, "%s must be a Go duration such as 72h", name)
	return d
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	require.NoError(t, err, "%s must be a number", name)
	return n
}

// direction labels a sender relative to GARMIN_LIVE_PHONE: "in", "out", or "?" when unknown.
func direction(from *string) string {
	own := os.Getenv("GARMIN_LIVE_PHONE")
	if own == "" || from == nil {
		return "?"
	}
	for _, k := range garminKeys(own) {
		if normalizeGarminAddr(*from) == k {
			return "out"
		}
	}
	return "in"
}

// describeMessage renders the parts of a Hermes message a person cares about.
func describeMessage(from *string, sentAt *time.Time, device *gm.DeviceType, via *gm.SentVia, mtype *gm.HermesMessageType,
	body *string, mediaType *gm.MediaType, loc *gm.UserLocation, mapShare, liveTrack, transcription *string,
	status []gm.StatusReceipt) string {
	var b strings.Builder
	when := "?"
	if sentAt != nil {
		when = sentAt.Local().Format("2006-01-02 15:04:05")
	}
	fmt.Fprintf(&b, "[%s] %-3s %s", when, direction(from), deref(from))
	if device != nil {
		fmt.Fprintf(&b, " (%s)", *device)
	}
	if via != nil {
		fmt.Fprintf(&b, " via=%s", *via)
	}
	if mtype != nil && *mtype != "" {
		fmt.Fprintf(&b, " type=%s", *mtype)
	}
	if body != nil && *body != "" {
		fmt.Fprintf(&b, " %q", *body)
	}
	if mediaType != nil {
		fmt.Fprintf(&b, " media=%s", *mediaType)
	}
	if transcription != nil && *transcription != "" {
		fmt.Fprintf(&b, " transcription=%q", *transcription)
	}
	if loc != nil && loc.LatitudeDegrees != nil && loc.LongitudeDegrees != nil {
		fmt.Fprintf(&b, " 📍%.5f,%.5f", *loc.LatitudeDegrees, *loc.LongitudeDegrees)
	}
	if mapShare != nil && *mapShare != "" {
		fmt.Fprintf(&b, " mapshare=%s", *mapShare)
	}
	if liveTrack != nil && *liveTrack != "" {
		fmt.Fprintf(&b, " livetrack=%s", *liveTrack)
	}
	for _, s := range status {
		fmt.Fprintf(&b, " [%s:%s]", s.UserID, s.MessageStatus)
	}
	return b.String()
}

func deref(s *string) string {
	if s == nil {
		return "<unknown>"
	}
	return *s
}

func TestLiveGarminLogin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	auth, api, log := liveGarmin(t, ctx)

	convs, err := api.GetConversations(ctx, gm.WithLimit(1))
	require.NoError(t, err, "authenticated API call")
	t.Logf("API OK: %d conversation(s) returned", len(convs.Conversations))

	sr := gm.NewHermesSignalR(auth, gm.WithSignalRLogger(log))
	opened := make(chan struct{})
	sr.OnOpen(func() { close(opened) })
	srCtx, srCancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() { errc <- sr.Start(srCtx) }()

	select {
	case <-opened:
		t.Log("SignalR connected")
	case err := <-errc:
		t.Fatalf("SignalR: %v", err)
	case <-ctx.Done():
		t.Fatal("SignalR did not connect in time")
	}
	srCancel()
	sr.Stop()
}

// TestLiveGarminRecentMessages lists the conversations updated within
// GARMIN_LIVE_SINCE and the newest messages in each, so you can see what the
// account has received.
func TestLiveGarminRecentMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	_, api, _ := liveGarmin(t, ctx)
	since := envDuration(t, "GARMIN_LIVE_SINCE", 7*24*time.Hour)
	limit := envInt(t, "GARMIN_LIVE_LIMIT", 20)
	after := time.Now().Add(-since)

	convs, err := api.GetConversations(ctx, gm.WithAfterDate(after), gm.WithLimit(50))
	require.NoError(t, err)
	t.Logf("%d conversation(s) updated since %s", len(convs.Conversations), after.Local().Format(time.RFC3339))
	if len(convs.Conversations) == 0 {
		t.Logf("nothing to show; widen GARMIN_LIVE_SINCE (now %s)", since)
		return
	}

	var received, sent, unknown int
	for _, c := range convs.Conversations {
		names := map[string]string{}
		if members, err := api.GetConversationMembers(ctx, c.ConversationID); err == nil {
			for _, m := range members {
				if m.Address != nil && m.FriendlyName != nil && *m.FriendlyName != "" {
					names[*m.Address] = *m.FriendlyName
				}
			}
		} else {
			t.Logf("members of %s: %v", c.ConversationID, err)
		}

		detail, err := api.GetConversationDetail(ctx, c.ConversationID, gm.WithDetailLimit(limit))
		require.NoError(t, err, "conversation %s", c.ConversationID)

		t.Logf("── conversation %s  members=%v  updated=%s  muted=%v  messages=%d",
			c.ConversationID, c.MemberIDs, c.UpdatedDate.Local().Format(time.RFC3339), c.IsMuted, len(detail.Messages))
		if len(names) > 0 {
			t.Logf("   names: %v", names)
		}
		raw := os.Getenv("GARMIN_LIVE_RAW") != ""
		if raw {
			if members, err := api.GetConversationMembers(ctx, c.ConversationID); err == nil {
				b, _ := json.MarshalIndent(members, "   ", "  ")
				t.Logf("   members (raw):\n   %s", b)
			}
		}
		for _, m := range detail.Messages {
			assert.NotEqual(t, uuid.Nil, m.MessageID, "message without ID")
			switch direction(m.From) {
			case "in":
				received++
			case "out":
				sent++
			default:
				unknown++
			}
			t.Logf("   %s  id=%s", describeMessage(m.From, m.SentAt, m.FromDeviceType, m.SentVia, m.MessageType, m.MessageBody,
				m.MediaType, m.UserLocation, m.MapShareUrl, m.LiveTrackUrl, m.Transcription, m.Status), m.MessageID)
			if raw {
				b, _ := json.MarshalIndent(m, "      ", "  ")
				t.Logf("      %s", b)
			}
		}
	}
	if os.Getenv("GARMIN_LIVE_PHONE") != "" {
		t.Logf("total: %d received, %d sent", received, sent)
	} else {
		t.Logf("total: %d message(s); set GARMIN_LIVE_PHONE to split received from sent", unknown)
	}
}

// TestLiveGarminListen connects to SignalR and prints every message that
// arrives during GARMIN_LIVE_LISTEN. Send one from the inReach or the
// Messenger app while it runs. It fails if nothing arrives.
func TestLiveGarminListen(t *testing.T) {
	wait := envDuration(t, "GARMIN_LIVE_LISTEN", 0)
	if wait <= 0 {
		t.Skip("set GARMIN_LIVE_LISTEN (e.g. 3m) to listen for incoming Garmin messages")
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait+time.Minute)
	defer cancel()
	auth, _, log := liveGarmin(t, ctx)

	sr := gm.NewHermesSignalR(auth, gm.WithSignalRLogger(log))
	msgs := make(chan gm.MessageModel, 32)
	sr.OnMessage(func(m gm.MessageModel) {
		select {
		case msgs <- m:
		default:
		}
	})
	sr.OnReaction(func(m gm.MessageModel) {
		t.Logf("reaction %q from %s on %v", deref(m.MessageBody), deref(m.From), m.ParentMessageID)
	})
	// Check every pushed payload against the models, so fields Garmin adds
	// to live events are noticed too (history is checked by LiveSchema).
	var unknownMu sync.Mutex
	unknown := map[string]bool{}
	models := map[string]any{
		"ReceiveMessage": gm.MessageModel{}, "ReceiveReaction": gm.MessageModel{},
		"ReceiveMessageUpdate": gm.MessageStatusUpdate{}, "ReceiveConversationMuteStatusUpdate": gm.ConversationMuteStatusUpdate{},
		"ReceiveUserBlockStatusUpdate": gm.UserBlockStatusUpdate{}, "ReceiveServerNotification": gm.ServerNotification{},
	}
	sr.OnRaw(func(method string, raw json.RawMessage) {
		t.Logf("raw %s: %s", method, raw)
		model, ok := models[method]
		if !ok {
			return
		}
		unknownMu.Lock()
		defer unknownMu.Unlock()
		for _, f := range gm.UnknownFields(raw, model) {
			unknown[method+": "+f] = true
		}
	})
	sr.OnNonconversationalMessage(func(imei string) {
		t.Logf("non-conversational message for device IMEI %s (no text is pushed for these)", imei)
	})
	defer func() {
		unknownMu.Lock()
		defer unknownMu.Unlock()
		for f := range unknown {
			t.Errorf("field not in the models: %s", f)
		}
	}()
	sr.OnStatusUpdate(func(u gm.MessageStatusUpdate) {
		if u.MessageStatus != nil {
			t.Logf("status update: message %s → %s", u.MessageID.MessageID, *u.MessageStatus)
		}
	})
	opened := make(chan struct{}, 1)
	sr.OnOpen(func() {
		select {
		case opened <- struct{}{}:
		default:
		}
	})
	srCtx, srCancel := context.WithCancel(ctx)
	defer func() { srCancel(); sr.Stop() }()
	go func() { _ = sr.Start(srCtx) }()

	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal("SignalR did not connect in time")
	}
	t.Logf("SignalR connected; listening for %s. Send a Garmin message now.", wait)

	deadline := time.After(wait)
	var n int
	for {
		select {
		case m := <-msgs:
			n++
			t.Logf("received in conversation %s: %s  id=%s", m.ConversationID,
				describeMessage(m.From, m.SentAt, m.FromDeviceType, m.SentVia, m.MessageType, m.MessageBody, m.MediaType,
					m.UserLocation, m.MapShareUrl, m.LiveTrackUrl, m.Transcription, m.Status), m.MessageID)
		case <-deadline:
			t.Logf("%d message(s) received in %s", n, wait)
			assert.Positive(t, n, "no Garmin message arrived while listening")
			return
		}
	}
}
