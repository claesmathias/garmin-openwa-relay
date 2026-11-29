package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// maxWebhookBody bounds a webhook delivery. OpenWA inlines media up to
// WEBHOOK_MEDIA_INLINE_MAX_BYTES (1 MiB by default) as base64, and caps the
// whole payload with WEBHOOK_MAX_PAYLOAD_BYTES; 32 MiB leaves room for raised caps.
const maxWebhookBody = 32 << 20

// WebhookDelivery is the envelope OpenWA posts to a webhook.
type WebhookDelivery struct {
	Event          string          `json:"event"`
	Timestamp      string          `json:"timestamp"`
	SessionID      string          `json:"sessionId"`
	IdempotencyKey string          `json:"idempotencyKey"`
	DeliveryID     string          `json:"deliveryId"`
	Data           json.RawMessage `json:"data"`
}

// WebhookResult tells the handler how to answer a delivery.
type WebhookResult int

const (
	// WebhookAccepted: processed or deliberately ignored; answer 200.
	WebhookAccepted WebhookResult = iota
	// WebhookBusy: could not take it now; answer 503 so OpenWA retries.
	WebhookBusy
)

// WebhookHandler verifies and decodes OpenWA webhook deliveries and passes
// them to deliver.
type WebhookHandler struct {
	Secret string
	// SessionID, if set, returns the session the relay uses; deliveries for
	// other sessions are acknowledged and ignored.
	SessionID func() string
	Deliver   func(WebhookDelivery) WebhookResult
	Log       *slog.Logger
}

// verifySignature checks "sha256=<hex>" against HMAC-SHA256(secret, body) in constant time.
func verifySignature(secret string, body []byte, header string) bool {
	got, ok := strings.CutPrefix(strings.TrimSpace(header), "sha256=")
	if !ok {
		return false
	}
	sig, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

// SignWebhook returns the X-OpenWA-Signature value for body (used by tests).
func SignWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.Log.Warn("Webhook delivery too large, rejecting", "limit", maxWebhookBody)
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if !verifySignature(h.Secret, body, r.Header.Get("X-OpenWA-Signature")) {
		h.Log.Warn("Webhook delivery with a missing or bad signature, rejecting", "remote", r.RemoteAddr)
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}

	var d WebhookDelivery
	if err := json.Unmarshal(body, &d); err != nil {
		h.Log.Warn("Webhook delivery is not valid JSON", "error", err)
		http.Error(w, "bad JSON", http.StatusBadRequest)
		return
	}
	if h.SessionID != nil {
		if want := h.SessionID(); want != "" && d.SessionID != want {
			h.Log.Debug("Webhook delivery for another session, ignoring", "session", d.SessionID)
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	if h.Deliver(d) == WebhookBusy {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}
