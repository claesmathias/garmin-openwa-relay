//go:build live

// Live tests against a real OpenWA gateway. They only run with the "live"
// build tag and the environment below; see README "Live tests".
//
//	OPENWA_LIVE_URL       gateway base URL, e.g. http://127.0.0.1:2785   (required)
//	OPENWA_LIVE_API_KEY   API key (operator role for the send/webhook tests) (required)
//	OPENWA_LIVE_SESSION   session name or UUID                            (required)
//	OPENWA_LIVE_CHAT      chat ID to send test messages to; send tests are skipped without it
//	OPENWA_LIVE_WEBHOOK_LISTEN, OPENWA_LIVE_WEBHOOK_URL
//	                      enable the webhook round trip: the test listens on LISTEN, registers
//	                      URL (which must reach LISTEN from OpenWA) for OPENWA_LIVE_CHAT, waits
//	                      for you to send a message in that chat, then deletes the webhook.
//
//	go test -tags live -run 'Live(Session|ListWebhooks|Send|Webhook)' -v ./internal/relay/
package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func liveOpenWA(t *testing.T) *OpenWA {
	t.Helper()
	cfg := OpenWAConfig{
		URL:     os.Getenv("OPENWA_LIVE_URL"),
		APIKey:  os.Getenv("OPENWA_LIVE_API_KEY"),
		Session: os.Getenv("OPENWA_LIVE_SESSION"),
	}
	if cfg.URL == "" || cfg.APIKey == "" || cfg.Session == "" {
		t.Skip("set OPENWA_LIVE_URL, OPENWA_LIVE_API_KEY and OPENWA_LIVE_SESSION")
	}
	return NewOpenWA(cfg, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

func liveChat(t *testing.T) string {
	t.Helper()
	chat := os.Getenv("OPENWA_LIVE_CHAT")
	if chat == "" {
		t.Skip("set OPENWA_LIVE_CHAT to run tests that send WhatsApp messages")
	}
	require.Regexp(t, chatIDRegexp, chat)
	return chat
}

func liveCtx(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestLiveSessionIsReady(t *testing.T) {
	ow := liveOpenWA(t)
	ctx := liveCtx(t, 30*time.Second)

	id, err := ow.SessionID(ctx)
	require.NoError(t, err)
	t.Logf("session %q resolved to %s", os.Getenv("OPENWA_LIVE_SESSION"), id)

	ready, detail, err := ow.Health(ctx)
	require.NoError(t, err)
	t.Log(detail)
	assert.True(t, ready, "session should be ready")
}

func TestLiveListWebhooks(t *testing.T) {
	ow := liveOpenWA(t)
	hooks, err := ow.ListWebhooks(liveCtx(t, 30*time.Second))
	require.NoError(t, err, "listing webhooks needs an operator key")
	for _, h := range hooks {
		t.Logf("webhook %s active=%v events=%v url=%s", h.ID, h.Active, h.Events, h.URL)
	}
}

func TestLiveSendText(t *testing.T) {
	ow, chat := liveOpenWA(t), liveChat(t)
	id, err := ow.SendText(liveCtx(t, time.Minute), chat, "🧪 garmin-openwa-relay live test: text")
	require.NoError(t, err)
	assert.NotEmpty(t, id)
	t.Logf("message ID %s (stanza %s)", id, stanzaID(id))
}

func TestLiveSendImageAndDownload(t *testing.T) {
	ow, chat := liveOpenWA(t), liveChat(t)
	ctx := liveCtx(t, 2*time.Minute)

	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for x := range 64 {
		for y := range 64 {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 4), 128, 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, nil))

	id, err := ow.SendImage(ctx, chat, buf.Bytes(), "image/jpeg", "live-test.jpg", "🧪 garmin-openwa-relay live test: image")
	require.NoError(t, err)
	assert.NotEmpty(t, id)

	// OpenWA keeps an inline copy of media sent through it, so the download
	// route can be exercised on our own message.
	data, mt, err := ow.DownloadMedia(ctx, chat, id, 5<<20)
	if err != nil {
		t.Logf("download of own image failed (media storage may be disabled): %v", err)
		return
	}
	t.Logf("downloaded %d bytes, %s", len(data), mt)
	assert.NotEmpty(t, data)
}

func TestLiveSendVoiceNote(t *testing.T) {
	ow, chat := liveOpenWA(t), liveChat(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg needed to generate the test clip")
	}
	ctx := liveCtx(t, 2*time.Minute)
	tone, err := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "wav", "pipe:1").Output()
	require.NoError(t, err)
	ogg, err := transcodeAudioToOGG(ctx, tone)
	require.NoError(t, err)

	id, err := ow.SendVoiceNote(ctx, chat, ogg, "audio/ogg; codecs=opus")
	require.NoError(t, err)
	assert.NotEmpty(t, id)
}

func TestLiveWebhookRoundTrip(t *testing.T) {
	ow, chat := liveOpenWA(t), liveChat(t)
	listen, hookURL := os.Getenv("OPENWA_LIVE_WEBHOOK_LISTEN"), os.Getenv("OPENWA_LIVE_WEBHOOK_URL")
	if listen == "" || hookURL == "" {
		t.Skip("set OPENWA_LIVE_WEBHOOK_LISTEN and OPENWA_LIVE_WEBHOOK_URL for the webhook round trip")
	}
	ctx := liveCtx(t, 4*time.Minute)

	sessionID, err := ow.SessionID(ctx)
	require.NoError(t, err)
	secretBytes := make([]byte, 24)
	_, _ = rand.Read(secretBytes)
	secret := hex.EncodeToString(secretBytes)

	got := make(chan *WAMessage, 1)
	ln, err := net.Listen("tcp", listen)
	require.NoError(t, err)
	srv := &http.Server{Handler: &WebhookHandler{
		Secret:    secret,
		SessionID: func() string { return sessionID },
		Log:       ow.log,
		Deliver: func(d WebhookDelivery) WebhookResult {
			t.Logf("delivery %s event=%s key=%s", d.DeliveryID, d.Event, d.IdempotencyKey)
			if d.Event == "message.received" {
				if m, err := ParseWAMessage(d.Data); err == nil {
					select {
					case got <- m:
					default:
					}
				}
			}
			return WebhookAccepted
		},
	}}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	id, created, err := ow.EnsureWebhook(ctx, hookURL, secret, []string{chat}, nil)
	require.NoError(t, err, "registering the webhook (is its host in OpenWA's SSRF_ALLOWED_HOSTS?)")
	t.Cleanup(func() {
		if created {
			assert.NoError(t, ow.DeleteWebhook(context.Background(), id))
		}
	})
	if !created {
		t.Logf("updated the existing webhook %s for %s; it is left in place", id, hookURL)
	}

	_, err = ow.SendText(ctx, chat, "🧪 garmin-openwa-relay live test: reply to this chat within 3 minutes to test the webhook")
	require.NoError(t, err)
	t.Logf("waiting for a message in %s ...", chat)

	select {
	case m := <-got:
		t.Logf("received %s message %s from %s: %q", m.Type, m.ID, m.SenderName(), m.Text())
		assert.Equal(t, chat, m.Chat())
	case <-ctx.Done():
		t.Fatal("no webhook delivery received; check OPENWA_LIVE_WEBHOOK_URL reaches this machine")
	}
}
