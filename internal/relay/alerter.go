package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// AlertType identifies a category of operational alert.
type AlertType string

const (
	AlertSignalRDisconnect AlertType = "signalr_disconnect"
	AlertWhatsAppDown      AlertType = "whatsapp_down"
	AlertGivenUp           AlertType = "delivery_failed"
	AlertNotRunning        AlertType = "relay_not_running"  // someone has to act
	AlertNotStarting       AlertType = "relay_not_starting" // may pass on its own
)

// failingAlertAfter is how long the relay may fail to start on errors that
// can pass before an alert.
const failingAlertAfter = 15 * time.Minute

// alertChannel is one way to send an alert.
type alertChannel interface {
	name() string
	send(ctx context.Context, t AlertType, text string) error
}

// Alerter sends operational alerts over every configured channel, with a
// per-type cooldown. A nil *Alerter is valid and does nothing.
type Alerter struct {
	channels []alertChannel
	cooldown time.Duration
	state    *State
	log      *slog.Logger
}

// NewAlerter returns nil when alerts are not configured.
func NewAlerter(cfg AlertsConfig, wa *OpenWA, state *State, log *slog.Logger) *Alerter {
	a := &Alerter{cooldown: time.Duration(cfg.CooldownMinutes) * time.Minute, state: state, log: log}
	if a.cooldown <= 0 {
		a.cooldown = 30 * time.Minute
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: followAsPost}
	if cfg.WhatsApp != "" {
		a.channels = append(a.channels, waAlerts{wa, cfg.WhatsApp})
	}
	if cfg.Ntfy.URL != "" {
		a.channels = append(a.channels, ntfyAlerts{cfg.Ntfy, client})
	}
	if cfg.Webhook.URL != "" {
		a.channels = append(a.channels, webhookAlerts{cfg.Webhook, client})
	}
	if cfg.Email.Host != "" {
		a.channels = append(a.channels, emailAlerts{cfg.Email})
	}
	if len(a.channels) == 0 {
		return nil
	}
	return a
}

// Send sends an alert unless one of the same type was sent within the
// cooldown. It reports false when nothing was sent, so that a caller whose
// problem lasts can try again later.
func (a *Alerter) Send(t AlertType, text string) (done bool) {
	if a == nil {
		return true
	}
	channels := a.channels
	if t == AlertWhatsAppDown {
		// WhatsApp cannot tell that WhatsApp is down.
		channels = nil
		for _, c := range a.channels {
			if _, ok := c.(waAlerts); !ok {
				channels = append(channels, c)
			}
		}
	}
	if len(channels) == 0 {
		return true
	}
	if !a.state.alertDue(t, a.cooldown) {
		a.log.Debug("Alert held back (cooldown)", "type", t)
		return false
	}
	sent := false
	for name, err := range a.deliver(channels, t, "⚠️ garmin-openwa-relay: "+text) {
		if err != nil {
			a.log.Error("Could not send an alert", "type", t, "channel", name, "error", err)
			continue
		}
		sent = true
		a.log.Info("Alert sent", "type", t, "channel", name)
	}
	if !sent {
		a.state.alertFailed(t)
	}
	return sent
}

// ReportFailure sends an alert that the relay did not start, or stopped, with
// err: at once when someone has to act, else once it has lasted a while. It
// reports false when the alert is due but could not go out yet. No relay may be
// running: it opens the relay's state.
func ReportFailure(cfg *Config, err error, log *slog.Logger) (done bool) {
	state := OpenState(sessionDirOf(cfg), cfg.Garmin.Phone, log)
	return reportFailure(NewAlerter(cfg.Alerts, NewOpenWA(cfg.OpenWA, log), state, log), state, err)
}

// ForgetFailures ends the time that the relay is taken to be failing, when
// someone stops it on purpose.
func ForgetFailures(cfg *Config, log *slog.Logger) {
	OpenState(sessionDirOf(cfg), cfg.Garmin.Phone, log).working()
}

func reportFailure(a *Alerter, state *State, err error) (done bool) {
	since := state.failing()
	if !Transient(err) {
		return a.Send(AlertNotRunning, "The relay is not running: "+err.Error())
	}
	if d := time.Since(since); d >= failingAlertAfter {
		return a.Send(AlertNotStarting, "The relay has not been able to start for "+roughDuration(d)+": "+err.Error())
	}
	return true
}

// deliver sends text over channels at the same time, and returns the outcome
// by channel name.
func (a *Alerter) deliver(channels []alertChannel, t AlertType, text string) map[string]error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]error{}
	)
	for _, c := range channels {
		wg.Go(func() {
			err := c.send(ctx, t, text)
			mu.Lock()
			defer mu.Unlock()
			out[c.name()] = err
		})
	}
	wg.Wait()
	return out
}

type waAlerts struct {
	wa *OpenWA
	to string
}

func (c waAlerts) name() string { return "whatsapp" }

func (c waAlerts) send(ctx context.Context, _ AlertType, text string) error {
	_, err := c.wa.SendText(ctx, c.to, text)
	return err
}

type ntfyAlerts struct {
	cfg    NtfyConfig
	client *http.Client
}

func (c ntfyAlerts) name() string { return "ntfy" }

func (c ntfyAlerts) send(ctx context.Context, _ AlertType, text string) error {
	h := http.Header{"Title": {"Garmin WhatsApp relay"}, "Priority": {"high"}}
	if c.cfg.Token != "" {
		h.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	return postAlert(ctx, c.client, c.cfg.URL, h, []byte(text))
}

type webhookAlerts struct {
	cfg    AlertWebhookConfig
	client *http.Client
}

func (c webhookAlerts) name() string { return "webhook" }

func (c webhookAlerts) send(ctx context.Context, t AlertType, text string) error {
	body, err := json.Marshal(map[string]string{"type": string(t), "message": text, "time": time.Now().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	h := http.Header{"Content-Type": {"application/json"}}
	for _, x := range c.cfg.Headers {
		h.Set(x.Name, x.Value)
	}
	return postAlert(ctx, c.client, c.cfg.URL, h, body)
}

// followAsPost refuses redirects that turn the POST into a GET (http to https,
// or to a login page): that answers 200 and the alert is gone.
func followAsPost(req *http.Request, via []*http.Request) error {
	if req.Method != http.MethodPost {
		return fmt.Errorf("the server redirects to %s://%s instead of taking the alert: use the final address, and let it in without the proxy's login page", req.URL.Scheme, req.URL.Host)
	}
	return keepCredentialsOnHost(req, via)
}

func postAlert(ctx context.Context, client *http.Client, to string, h http.Header, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = h
	resp, err := client.Do(req)
	if err != nil {
		// Without the address: it often holds a secret, and this is logged.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

type emailAlerts struct{ cfg EmailConfig }

func (c emailAlerts) name() string { return "email" }

func (c emailAlerts) send(ctx context.Context, _ AlertType, text string) error {
	addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))
	tlsCfg := &tls.Config{ServerName: c.cfg.Host}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if t, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(t)
	}
	if c.cfg.Port == 465 {
		conn = tls.Client(conn, tlsCfg)
	}
	cl, err := smtp.NewClient(conn, c.cfg.Host)
	if err != nil {
		return err
	}
	if ok, _ := cl.Extension("STARTTLS"); ok && c.cfg.Port != 465 {
		if err := cl.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if c.cfg.Username != "" {
		// PlainAuth refuses to send the password over an unencrypted connection.
		if err := cl.Auth(smtp.PlainAuth("", c.cfg.Username, c.cfg.Password, c.cfg.Host)); err != nil {
			return fmt.Errorf("logging in: %w", err)
		}
	}
	from := c.cfg.sender()
	if err := cl.Mail(from); err != nil {
		return err
	}
	for _, to := range c.cfg.To {
		if err := cl.Rcpt(to); err != nil {
			return fmt.Errorf("%s: %w", to, err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	_, domain, _ := strings.Cut(from, "@")
	msg := "From: " + from + "\r\nTo: " + strings.Join(c.cfg.To, ", ") +
		"\r\nSubject: " + mime.QEncoding.Encode("utf-8", "Garmin WhatsApp relay alert") +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nMessage-ID: <" + uuid.NewString() + "@" + domain + ">" +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" +
		strings.ReplaceAll(text, "\n", "\r\n") + "\r\n"
	if _, err := io.WriteString(w, msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = cl.Quit() // the message is accepted
	return nil
}

// ---------------------------------------------------------------------------
// WhatsApp connection
// ---------------------------------------------------------------------------

const (
	waCheckInterval = time.Minute
	waDownAlert     = 5 * time.Minute
)

// watchWhatsApp checks the OpenWA session: when it is back the waiting
// messages go out at once, and when it stays away an alert does.
func (r *Relay) watchWhatsApp(ctx context.Context) {
	then := "Garmin messages wait until it is back."
	if r.cfg.Forwarding.RetryHours <= 0 {
		then = "Garmin messages are lost until it is back."
	}
	w := waWatch{alert: func(d time.Duration, why string) bool {
		return r.alerter.Send(AlertWhatsAppDown, "WhatsApp has not been connected for "+roughDuration(d)+" ("+why+"). "+then)
	}, back: func() {
		r.outbox.Kick(ToWhatsApp)
		r.showPending(ctx)
	}}
	tick := time.NewTicker(waCheckInterval)
	defer tick.Stop()
	for {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		ready, detail, err := r.ow.Health(c)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			detail = err.Error()
		}
		if w.checked(ready, detail, time.Now()) {
			r.log.Info("WhatsApp is connected")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// waWatch turns checks of the WhatsApp connection into events.
type waWatch struct {
	alert func(downFor time.Duration, why string) (done bool)
	back  func()

	up      bool
	since   time.Time // when it was first seen down
	alerted bool
}

// checked takes the result of one check, and reports whether WhatsApp is back.
func (w *waWatch) checked(ready bool, detail string, now time.Time) (back bool) {
	if ready {
		back = !w.up
		*w = waWatch{alert: w.alert, back: w.back, up: true}
		if back {
			w.back()
		}
		return back
	}
	if w.up || w.since.IsZero() {
		w.up, w.since = false, now
	}
	if d := now.Sub(w.since); d >= waDownAlert && !w.alerted {
		w.alerted = w.alert(d, detail) // else at the next check
	}
	return false
}
