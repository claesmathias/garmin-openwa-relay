package relay

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// AlertType identifies a category of operational alert.
type AlertType string

const (
	AlertSignalRDisconnect AlertType = "signalr_disconnect"
	AlertSessionExpired    AlertType = "session_expired"
)

// Alerter posts operational alerts to a WhatsApp chat, with a per-type
// cooldown. A nil *Alerter is valid and does nothing.
type Alerter struct {
	wa       *OpenWA
	to       string
	cooldown time.Duration
	log      *slog.Logger

	mu       sync.Mutex
	lastSent map[AlertType]time.Time
}

// NewAlerter returns nil when alerts are not configured.
func NewAlerter(cfg AlertsConfig, wa *OpenWA, log *slog.Logger) *Alerter {
	if cfg.WhatsApp == "" {
		return nil
	}
	cooldown := time.Duration(cfg.CooldownMinutes) * time.Minute
	if cooldown <= 0 {
		cooldown = 30 * time.Minute
	}
	return &Alerter{wa: wa, to: cfg.WhatsApp, cooldown: cooldown, log: log, lastSent: map[AlertType]time.Time{}}
}

// Send posts an alert unless one of the same type was sent within the cooldown.
func (a *Alerter) Send(t AlertType, text string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if last, ok := a.lastSent[t]; ok && time.Since(last) < a.cooldown {
		a.mu.Unlock()
		a.log.Debug("Alert suppressed (cooldown)", "type", t)
		return
	}
	a.lastSent[t] = time.Now()
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := a.wa.SendText(ctx, a.to, "⚠️ garmin-openwa-relay: "+text); err != nil {
		a.log.Error("Failed to send WhatsApp alert", "type", t, "error", err)
		return
	}
	a.log.Info("Alert sent", "type", t, "to", a.to)
}
