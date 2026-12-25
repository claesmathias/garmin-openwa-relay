package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

// TestRunTakesMessagesWhileGarminIsDown runs a whole relay against a Garmin
// that answers 503: messages from WhatsApp must be taken and kept.
func TestRunTakesMessagesWhileGarminIsDown(t *testing.T) {
	garmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer garmin.Close()
	gw := fakeGateway(t, http.StatusOK)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	cfg := baseConfig()
	cfg.Garmin.SessionDir = t.TempDir()
	cfg.OpenWA.URL, cfg.OpenWA.APIKey, cfg.OpenWA.Session = gw.URL, "k", "my-session"
	cfg.OpenWA.Webhook.Listen, cfg.OpenWA.Webhook.Register = addr, false
	cfg.normalize()
	require.NoError(t, cfg.Validate())
	r, err := New(&cfg, discardLog())
	require.NoError(t, err)
	r.auth.HermesBase, r.auth.AccessToken = garmin.URL, "t"
	r.auth.ExpiresAt = float64(time.Now().Add(time.Hour).Unix())
	api := gm.NewHermesAPI(r.auth, gm.WithAPILogger(discardLog()))
	r.hermes, r.garmin = api, api

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	body := fmt.Sprintf(`{"event": "message.received", "sessionId": %q, "data": %s}`, testSessionID, textFrom(dadChat, "A1", "Turn back"))
	require.Eventually(t, func() bool {
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+cfg.OpenWA.Webhook.Path, bytes.NewReader([]byte(body)))
		req.Header.Set("X-OpenWA-Signature", SignWebhook(cfg.OpenWA.Webhook.Secret, []byte(body)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode < 300
	}, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return r.outbox.Count(dadChat) == 1 }, 10*time.Second, 50*time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("the relay ended: %v", err)
	default:
	}
	cancel()
	assert.NoError(t, <-done)
	r.Stop()
	assert.Equal(t, 1, OpenOutbox(cfg.Garmin.SessionDir, discardLog()).Count(dadChat), "kept on disk")
}

func TestAdminRemovesASecretOnlyWhenAsked(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	cfg, err := loadRawConfig(path)
	require.NoError(t, err)
	cfg.Alerts.Ntfy = NtfyConfig{URL: "https://ntfy.example/t", Token: "tk_old"}
	require.NoError(t, writeConfigPreserving(path, cfg))
	c := adminClient{t: t, h: NewAdmin(path, AdminConfig{}, "test", nil, discardLog()).Handler()}
	token := func() string {
		cfg, err := loadRawConfig(path)
		require.NoError(t, err)
		return cfg.Alerts.Ntfy.Token
	}
	rec := c.do(http.MethodGet, "/api/config", nil)
	var got struct {
		Config json.RawMessage `json:"config"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	next := got.Config // with blank secrets
	rec = c.do(http.MethodPut, "/api/config", next)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "tk_old", token())
	rec = c.do(http.MethodPut, "/api/config?clear_secret=alerts.ntfy.token", next)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, token())
}
