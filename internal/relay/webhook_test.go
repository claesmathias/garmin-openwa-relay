package relay

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hookSecret = "0123456789abcdef0123"

func postHook(t *testing.T, h http.Handler, body, sig string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/openwa", strings.NewReader(body))
	if sig != "" {
		req.Header.Set("X-OpenWA-Signature", sig)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestWebhookHandler(t *testing.T) {
	var got []WebhookDelivery
	result := WebhookAccepted
	h := &WebhookHandler{
		Secret:    hookSecret,
		SessionID: func() string { return "sess-1" },
		Deliver: func(d WebhookDelivery) WebhookResult {
			got = append(got, d)
			return result
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	body := `{"event":"message.received","timestamp":"2026-11-29T10:00:00.000Z","sessionId":"sess-1",` +
		`"idempotencyKey":"msg_sess-1_3EB0","deliveryId":"dlv_1","data":{"id":"3EB0","type":"text","body":"hi","chatId":"1@c.us"}}`

	assert.Equal(t, http.StatusUnauthorized, postHook(t, h, body, ""), "unsigned")
	assert.Equal(t, http.StatusUnauthorized, postHook(t, h, body, SignWebhook("wrong-secret-xxxxxxx", []byte(body))), "wrong secret")
	assert.Equal(t, http.StatusUnauthorized, postHook(t, h, body+" ", SignWebhook(hookSecret, []byte(body))), "body changed after signing")
	assert.Empty(t, got)

	require.Equal(t, http.StatusOK, postHook(t, h, body, SignWebhook(hookSecret, []byte(body))))
	require.Len(t, got, 1)
	assert.Equal(t, "message.received", got[0].Event)
	m, err := ParseWAMessage(got[0].Data)
	require.NoError(t, err)
	assert.Equal(t, "hi", m.Text())

	result = WebhookBusy
	assert.Equal(t, http.StatusServiceUnavailable, postHook(t, h, body, SignWebhook(hookSecret, []byte(body))))

	other := strings.Replace(body, `"sessionId":"sess-1"`, `"sessionId":"sess-2"`, 1)
	got = nil
	assert.Equal(t, http.StatusOK, postHook(t, h, other, SignWebhook(hookSecret, []byte(other))))
	assert.Empty(t, got, "deliveries for another session are acknowledged but ignored")

	req := httptest.NewRequest(http.MethodGet, "/webhooks/openwa", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestVerifySignatureFormats(t *testing.T) {
	body := []byte(`{}`)
	sig := SignWebhook(hookSecret, body)
	assert.True(t, strings.HasPrefix(sig, "sha256="))
	assert.True(t, verifySignature(hookSecret, body, sig))
	assert.False(t, verifySignature(hookSecret, body, strings.TrimPrefix(sig, "sha256=")), "prefix required")
	assert.False(t, verifySignature(hookSecret, body, "sha256=zz"))
}
