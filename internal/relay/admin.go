package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	gm "garmin-openwa-relay/internal/hermes"
)

//go:embed web
var webFS embed.FS

// Admin serves the web admin page: connection status, a config editor,
// Garmin login and test messages. It outlives relay restarts: the run loop
// reports each relay to it with SetRunning and SetStopped.
type Admin struct {
	path         string // config file
	version      string
	password     string
	auth         bool      // the page asks who you are
	oidc         *oidcAuth // nil without admin.oidc; then password counts
	allowedHosts []string  // lower-case host names, see AdminConfig.AllowedHosts
	logs         *LogBuffer
	log          *slog.Logger
	started      time.Time
	restart      chan struct{}
	stop         chan struct{}

	mu      sync.Mutex
	relay   *Relay
	state   string // starting, running, retrying, stopped, paused (stopped from the page)
	lastErr string
	retryAt time.Time // when a retrying relay is started again
	savedAt time.Time // last config save from the page
	probe   *openWAProbe
	// oldHook is the webhook registration a saved config left behind (another
	// OpenWA session, gateway or webhook URL); it is removed once a relay runs
	// with the new settings.
	oldHook   *OpenWAConfig
	probeAt   time.Time
	login     *pendingLogin
	planLogin *pendingLogin // the plan account's login, see PlanConfig
	probeOnce sync.Mutex    // one OpenWA probe at a time
	plan      *planChecker

	// Swappable for tests.
	newAuth func(dir string) garminLogin
}

// garminLogin is the part of gm.HermesAuth the login flow uses.
type garminLogin interface {
	RequestOTP(ctx context.Context, phone, deviceName string) (*gm.OtpRequest, error)
	ConfirmOTP(ctx context.Context, otpReq *gm.OtpRequest, otpCode string) error
}

type pendingLogin struct {
	auth    garminLogin
	req     *gm.OtpRequest
	phone   string
	expires time.Time
}

// NewAdmin returns the admin page for the config file at path.
func NewAdmin(path string, cfg AdminConfig, version string, logs *LogBuffer, log *slog.Logger) *Admin {
	a := &Admin{
		path:     path,
		version:  version,
		password: cfg.Password,
		auth:     cfg.authenticated(),
		allowedHosts: func() []string {
			var hs []string
			for _, h := range cfg.AllowedHosts {
				if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
					hs = append(hs, h)
				}
			}
			return hs
		}(),
		logs:    logs,
		log:     log,
		started: time.Now(),
		restart: make(chan struct{}, 1),
		stop:    make(chan struct{}, 1),
		state:   "starting",
		newAuth: func(dir string) garminLogin {
			return gm.NewHermesAuth(gm.WithSessionDir(dir), gm.WithLogger(log))
		},
		plan: newPlanChecker(log),
	}
	if cfg.OIDC.enabled() {
		cfg.OIDC.normalize()
		a.oidc = newOIDCAuth(cfg.OIDC, log)
	}
	return a
}

// Start listens on listen and serves the page until ctx is cancelled.
func (a *Admin) Start(ctx context.Context, listen string) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("admin listener on %s: %w", listen, err)
	}
	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log.Error("Admin server stopped", "error", err)
		}
	}()
	a.log.Info("Admin page listening", "addr", "http://"+ln.Addr().String()+"/", "password", a.auth && a.oidc == nil, "oidc", a.oidc != nil, "allowed_hosts", a.allowedHosts)
	if a.oidc != nil {
		// Report a wrong issuer now, not at the first sign-in.
		go func() {
			if _, err := a.oidc.getProvider(); err != nil {
				a.log.Warn("The OpenID Connect provider does not answer; trying again at the next sign-in", "issuer", a.oidc.cfg.Issuer, "error", err)
			}
		}()
	}
	if !a.auth && !IsLoopbackListen(listen) {
		a.log.Warn("The admin page has no password: make sure a proxy in front of it authenticates every request")
	}
	return nil
}

// RestartRequested fires when the page asks for the relay to restart, or to
// start again after it stopped.
func (a *Admin) RestartRequested() <-chan struct{} { return a.restart }

// StopRequested fires when the page asks for the relay to stop relaying.
func (a *Admin) StopRequested() <-chan struct{} { return a.stop }

// SetStarting reports that a relay is being started.
func (a *Admin) SetStarting() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relay, a.state, a.lastErr, a.retryAt = nil, "starting", "", time.Time{}
	// A stop asked for while no relay ran must not stop the new one.
	select {
	case <-a.stop:
	default:
	}
}

// SetPaused reports that the relay stopped because the page asked it to; it
// stays stopped until the page starts it again.
func (a *Admin) SetPaused() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relay, a.state, a.lastErr, a.retryAt = nil, "paused", "", time.Time{}
	a.probeAt = time.Time{}
}

// SetRunning reports the relay that is now running.
func (a *Admin) SetRunning(r *Relay) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relay, a.state, a.lastErr = r, "running", ""
	a.probeAt = time.Time{}
	if old := a.oldHook; old != nil && r != nil {
		a.oldHook = nil
		if hookMoved(old, &r.cfg.OpenWA) {
			go a.removeOldWebhook(*old)
		}
	}
}

// hookMoved reports whether the relay's webhook registration under old is
// no longer the one cur registers.
func hookMoved(old, cur *OpenWAConfig) bool {
	if !old.Webhook.Register || old.Webhook.URL == "" {
		return false
	}
	return !cur.Webhook.Register || old.URL != cur.URL || old.Session != cur.Session || old.Webhook.URL != cur.Webhook.URL
}

// removeOldWebhook deletes the relay's webhook from a previous OpenWA session
// so that session stops posting its messages to the relay.
func (a *Admin) removeOldWebhook(old OpenWAConfig) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ow := NewOpenWA(old, a.log)
	n, err := ow.DeleteWebhooksByURL(ctx, old.Webhook.URL)
	if err != nil {
		a.log.Warn("Could not remove the relay's webhook from the previous OpenWA session; remove it in the OpenWA dashboard",
			"session", old.Session, "url", old.Webhook.URL, "error", err)
		return
	}
	if n > 0 {
		a.log.Info("Removed the relay's webhook from the previous OpenWA session", "session", old.Session, "url", old.Webhook.URL)
	}
}

// SetStopped reports that the relay stopped, with the reason if it failed.
func (a *Admin) SetStopped(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relay, a.state, a.lastErr, a.retryAt = nil, "stopped", "", time.Time{}
	if err != nil {
		a.lastErr = err.Error()
	}
	a.probeAt = time.Time{}
}

// SetRetrying reports that the relay stopped with err, a failure that may
// pass on its own, and is started again at at unless the page stops it.
func (a *Admin) SetRetrying(err error, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relay, a.state, a.lastErr, a.retryAt = nil, "retrying", "", at
	if err != nil {
		a.lastErr = err.Error()
	}
	a.probeAt = time.Time{}
}

func (a *Admin) requestRestart() {
	select {
	case a.restart <- struct{}{}:
	default:
	}
}

// Handler returns the page's HTTP handler.
func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/logs", a.handleLogs)
	mux.HandleFunc("GET /api/config", a.handleGetConfig)
	mux.HandleFunc("PUT /api/config", a.handlePutConfig)
	mux.HandleFunc("POST /api/config/backup", a.handleBackup)
	mux.HandleFunc("POST /api/config/restore", a.handleRestore)
	mux.HandleFunc("POST /api/restart", a.handleRestart)
	mux.HandleFunc("POST /api/stop", a.handleStop)
	mux.HandleFunc("POST /api/start", a.handleStart)
	mux.HandleFunc("POST /api/openwa/session/{action}", a.handleOpenWASession)
	mux.HandleFunc("POST /api/traffic/reset-fails", a.handleResetFails)
	mux.HandleFunc("POST /api/garmin/login/request", a.handleLoginRequest)
	mux.HandleFunc("POST /api/garmin/login/confirm", a.handleLoginConfirm)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/plan", a.handlePlan)
	mux.HandleFunc("POST /api/plan/login/request", a.handlePlanLoginRequest)
	mux.HandleFunc("POST /api/plan/login/confirm", a.handlePlanLoginConfirm)
	mux.HandleFunc("POST /api/test-whatsapp", a.handleTestWhatsApp)
	mux.HandleFunc("POST /api/test-alert", a.handleTestAlert)
	mux.HandleFunc("GET /api/messages", a.handleMessages)
	mux.HandleFunc("DELETE /api/messages", a.handleClearMessages)
	return a.guard(mux)
}

// guard adds security headers, checks the password or sign-in and blocks cross-site
// writes. Without a password (none set, or admin.disable_auth) the page is
// only served to loopback host names and admin.allowed_hosts, so a web page
// cannot reach it through DNS rebinding.
func (a *Admin) guard(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(a.password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; form-action 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		} else {
			// Embedded files carry no date or ETag: without this a browser
			// may keep using the page from before an upgrade.
			h.Set("Cache-Control", "no-cache")
		}

		if !a.hostAllowed(r.Host) {
			msg := "the admin page without a password only answers to localhost and admin.allowed_hosts"
			if a.auth {
				msg = "this host name is not in admin.allowed_hosts"
			}
			http.Error(w, fmt.Sprintf("%s (got %q)", msg, hostOnly(r.Host)), http.StatusForbidden)
			return
		}
		switch {
		case a.oidc != nil:
			if a.oidc.serve(w, r) {
				return
			}
			// The sign-in pages use the style sheet too.
			if a.oidc.user(r) == "" && r.URL.Path != "/style.css" {
				if r.URL.Path == "/" && r.Method == http.MethodGet {
					h.Set("Cache-Control", "no-store")
					http.Redirect(w, r, oidcLoginPath, http.StatusFound)
					return
				}
				writeErr(w, http.StatusUnauthorized, "signed out: reload the page to sign in")
				return
			}
		case a.auth:
			_, pw, ok := r.BasicAuth()
			got := sha256.Sum256([]byte(pw))
			if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				if ok {
					time.Sleep(500 * time.Millisecond) // slow down guessing
				}
				h.Set("WWW-Authenticate", `Basic realm="garmin-openwa-relay", charset="UTF-8"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A custom header forces a CORS preflight, which is never answered,
			// so other sites cannot send these requests.
			if r.Header.Get("X-Relay-Admin") != "1" {
				http.Error(w, "missing X-Relay-Admin header", http.StatusForbidden)
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "cross-origin request refused", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hostAllowed applies admin.allowed_hosts. Without auth, loopback names are
// always allowed and others only when listed, against DNS rebinding.
func (a *Admin) hostAllowed(hostport string) bool {
	if a.auth && len(a.allowedHosts) == 0 {
		return true
	}
	if isLoopbackHost(hostport) {
		return true
	}
	host := hostOnly(hostport)
	for _, h := range a.allowedHosts {
		if strings.Trim(h, "[]") == host {
			return true
		}
	}
	return false
}

// hostOnly returns the lower-case host name of a Host header, without port
// or IPv6 brackets.
func hostOnly(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

func isLoopbackHost(hostport string) bool {
	host := hostOnly(hostport)
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, format string, args ...any) {
	writeJSON(w, code, map[string]string{"error": fmt.Sprintf(format, args...)})
}

func readJSON(r *http.Request, w http.ResponseWriter, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	return dec.Decode(v)
}

// ---------------------------------------------------------------------------
// Status
// ---------------------------------------------------------------------------

type openWAProbe struct {
	Reachable  bool   `json:"reachable"`
	Ready      bool   `json:"ready"`
	Status     string `json:"status,omitempty"` // the session's status in OpenWA
	SessionID  string `json:"session_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Phone      string `json:"phone,omitempty"`
	Error      string `json:"error,omitempty"`
	Webhook    string `json:"webhook"` // registered, inactive, missing or unknown
	WebhookID  string `json:"webhook_id,omitempty"`
	WebhookErr string `json:"webhook_error,omitempty"`
	CheckedAt  string `json:"checked_at"`
}

type adminStatus struct {
	Version       string `json:"version"`
	User          string `json:"user,omitempty"` // signed in with OpenID Connect
	UptimeSeconds int    `json:"uptime_seconds"`
	State         string `json:"state"`
	Error         string `json:"error,omitempty"`
	// RetryInSeconds is when a retrying relay is started again.
	RetryInSeconds *int           `json:"retry_in_seconds,omitempty"`
	ConfigError    string         `json:"config_error,omitempty"`
	RestartNeeded  bool           `json:"restart_needed"`
	Relay          *RuntimeStatus `json:"relay,omitempty"`
	Garmin         struct {
		Phone        string `json:"phone"`
		Email        string `json:"email,omitempty"`
		SessionSaved bool   `json:"session_saved"`
		// SessionPhone is the account the saved session belongs to, if known.
		SessionPhone string `json:"session_phone,omitempty"`
		// SessionMismatch is set when that is not garmin.phone: log in again.
		SessionMismatch bool `json:"session_mismatch"`
		LoginPending    bool `json:"login_pending"`
	} `json:"garmin"`
	OpenWA struct {
		URL     string       `json:"url"`
		Session string       `json:"session"`
		Probe   *openWAProbe `json:"probe,omitempty"`
	} `json:"openwa"`
	Webhook struct {
		URL      string `json:"url"`
		Listen   string `json:"listen"`
		Register bool   `json:"register"`
	} `json:"webhook"`
	Mappings []Mapping `json:"mappings"`
	Routes   []Route   `json:"routes"`
	Fallback string    `json:"fallback,omitempty"`
	Alerts   string    `json:"alerts,omitempty"`
}

// activeConfig returns the running relay's config, or the file's when no
// relay is running.
func (a *Admin) activeConfig() (*Config, *Relay, error) {
	a.mu.Lock()
	r := a.relay
	a.mu.Unlock()
	if r != nil {
		return r.cfg, r, nil
	}
	cfg, err := Load(a.path)
	return cfg, nil, err
}

func (a *Admin) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg, rl, err := a.activeConfig()
	a.mu.Lock()
	st := adminStatus{
		Version:       a.version,
		User:          a.signedInUser(r),
		UptimeSeconds: int(time.Since(a.started).Seconds()),
		State:         a.state,
		Error:         a.lastErr,
	}
	if a.state == "retrying" {
		in := max(0, int(time.Until(a.retryAt).Round(time.Second).Seconds()))
		st.RetryInSeconds = &in
	}
	if rl != nil && !a.savedAt.IsZero() && a.savedAt.After(rl.started) {
		st.RestartNeeded = true
	}
	st.Garmin.LoginPending = a.login != nil && time.Now().Before(a.login.expires)
	a.mu.Unlock()
	if err != nil {
		st.ConfigError = err.Error()
		writeJSON(w, http.StatusOK, st)
		return
	}
	if err := cfg.Validate(); err != nil {
		st.ConfigError = err.Error()
	}
	if rl != nil {
		rs := rl.RuntimeStatus()
		st.Relay = &rs
	}
	st.Garmin.Phone, st.Garmin.Email = cfg.Garmin.Phone, cfg.Garmin.Email
	_, statErr := os.Stat(filepath.Join(sessionDirOf(cfg), "hermes_credentials.json"))
	st.Garmin.SessionSaved = statErr == nil
	if st.Garmin.SessionSaved {
		st.Garmin.SessionPhone = gm.SessionPhone(sessionDirOf(cfg))
		st.Garmin.SessionMismatch = st.Garmin.SessionPhone != "" && !SamePhone(st.Garmin.SessionPhone, cfg.Garmin.Phone)
	}
	st.OpenWA.URL, st.OpenWA.Session = cfg.OpenWA.URL, cfg.OpenWA.Session
	st.Webhook.URL, st.Webhook.Listen, st.Webhook.Register = cfg.OpenWA.Webhook.URL, cfg.OpenWA.Webhook.Listen, cfg.OpenWA.Webhook.Register
	st.Mappings, st.Routes = cfg.Mappings, cfg.Routes
	st.Fallback, st.Alerts = cfg.Fallback.WhatsApp, cfg.Alerts.WhatsApp
	if st.Mappings == nil {
		st.Mappings = []Mapping{}
	}
	if st.Routes == nil {
		st.Routes = []Route{}
	}
	if cfg.OpenWA.URL != "" && cfg.OpenWA.Session != "" {
		st.OpenWA.Probe = a.probeOpenWA(r.Context(), cfg, rl, r.URL.Query().Get("refresh") == "1")
	}
	writeJSON(w, http.StatusOK, st)
}

func sessionDirOf(cfg *Config) string {
	if cfg.Garmin.SessionDir == "" {
		return "./sessions"
	}
	return cfg.Garmin.SessionDir
}

// probeOpenWA checks the OpenWA session and webhook, at most every 10 seconds.
func (a *Admin) probeOpenWA(ctx context.Context, cfg *Config, rl *Relay, force bool) *openWAProbe {
	a.probeOnce.Lock()
	defer a.probeOnce.Unlock()
	a.mu.Lock()
	if !force && a.probe != nil && time.Since(a.probeAt) < 10*time.Second {
		p := a.probe
		a.mu.Unlock()
		return p
	}
	a.mu.Unlock()

	ow := NewOpenWA(cfg.OpenWA, a.log)
	if rl != nil && rl.ow != nil {
		ow = rl.ow
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	p := &openWAProbe{Webhook: "unknown", CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	if s, err := ow.GetSession(ctx); err != nil {
		p.Error = err.Error()
		var oe *OpenWAError
		p.Reachable = errors.As(err, &oe)
	} else {
		p.Reachable, p.Ready = true, s.Status == "ready"
		p.Status, p.SessionID, p.Name, p.Phone = s.Status, s.ID, s.Name, s.Phone
		if hooks, err := ow.ListWebhooks(ctx); err != nil {
			p.WebhookErr = err.Error()
		} else {
			p.Webhook = "missing"
			for _, h := range hooks {
				if h.URL == cfg.OpenWA.Webhook.URL {
					p.WebhookID = h.ID
					p.Webhook = "inactive"
					if h.Active {
						p.Webhook = "registered"
						break
					}
				}
			}
		}
	}
	a.mu.Lock()
	a.probe, a.probeAt = p, time.Now()
	a.mu.Unlock()
	return p
}

func (a *Admin) handleLogs(w http.ResponseWriter, _ *http.Request) {
	entries := []LogEntry{}
	if a.logs != nil {
		entries = append(entries, a.logs.Entries()...)
	}
	writeJSON(w, http.StatusOK, entries)
}

func (a *Admin) handleRestart(w http.ResponseWriter, _ *http.Request) {
	a.log.Info("Restart requested from the admin page")
	a.requestRestart()
	writeJSON(w, http.StatusAccepted, map[string]bool{"restarting": true})
}

func (a *Admin) handleStop(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	state := a.state
	a.mu.Unlock()
	if state != "running" && state != "starting" && state != "retrying" {
		writeErr(w, http.StatusConflict, "the relay is not running")
		return
	}
	a.log.Info("Stop requested from the admin page")
	select {
	case a.stop <- struct{}{}:
	default:
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"stopping": true})
}

func (a *Admin) handleStart(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	state := a.state
	a.mu.Unlock()
	if state == "running" || state == "starting" {
		writeErr(w, http.StatusConflict, "the relay is already running")
		return
	}
	a.log.Info("Start requested from the admin page")
	a.requestRestart()
	writeJSON(w, http.StatusAccepted, map[string]bool{"starting": true})
}

// handleOpenWASession starts or stops the WhatsApp session in OpenWA. Stopping
// keeps OpenWA's pairing, so starting it again needs no new QR scan. It does
// not log the device out.
func (a *Admin) handleOpenWASession(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "start" && action != "stop" {
		writeErr(w, http.StatusNotFound, "unknown action %q", action)
		return
	}
	cfg, rl, err := a.activeConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	ow := NewOpenWA(cfg.OpenWA, a.log)
	if rl != nil && rl.ow != nil {
		ow = rl.ow
	}
	// Starting can take a while: OpenWA launches the WhatsApp engine first.
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if action == "start" {
		err = ow.StartSession(ctx)
	} else {
		err = ow.StopSession(ctx)
	}
	a.mu.Lock()
	a.probeAt = time.Time{}
	a.mu.Unlock()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "%v", err)
		return
	}
	a.log.Info("OpenWA session "+action+" requested from the admin page", "session", cfg.OpenWA.Session)
	writeJSON(w, http.StatusOK, map[string]string{"action": action, "session": cfg.OpenWA.Session})
}

func (a *Admin) handleResetFails(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	rl := a.relay
	a.mu.Unlock()
	if rl == nil {
		writeErr(w, http.StatusConflict, "the relay is not running")
		return
	}
	rl.ResetTrafficFails()
	a.log.Info("Failed-delivery counters cleared from the admin page")
	writeJSON(w, http.StatusOK, map[string]bool{"cleared": true})
}

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

// secretFields are blanked when the config is read and kept when a save
// leaves them blank.
var secretFields = []struct {
	name string
	ptr  func(*Config) *string
}{
	{"openwa.api_key", func(c *Config) *string { return &c.OpenWA.APIKey }},
	{"openwa.webhook.secret", func(c *Config) *string { return &c.OpenWA.Webhook.Secret }},
	{"alerts.ntfy.token", func(c *Config) *string { return &c.Alerts.Ntfy.Token }},
	{"alerts.email.password", func(c *Config) *string { return &c.Alerts.Email.Password }},
	{"admin.password", func(c *Config) *string { return &c.Admin.Password }},
	{"admin.oidc.client_secret", func(c *Config) *string { return &c.Admin.OIDC.ClientSecret }},
}

// loadRawConfig reads the config file as written, merged on the defaults but
// without resolving or normalizing anything, so it can be written back.
func loadRawConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing %s: %w", path, err)
	}
	return cfg, nil
}

// configToMap turns a Config into its YAML-shaped form (snake_case keys).
func configToMap(cfg Config) (map[string]any, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	err = yaml.Unmarshal(data, &m)
	return m, err
}

func (a *Admin) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	cfg, err := loadRawConfig(a.path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	set := blankSecrets(&cfg)
	m, err := configToMap(cfg)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": m, "secrets_set": set, "path": a.path})
}

func (a *Admin) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return
	}
	current, err := loadRawConfig(a.path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// JSON -> YAML -> Config, refusing unknown keys.
	data, err := yaml.Marshal(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "%v", err)
		return
	}
	next := DefaultConfig()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&next); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "%v", err)
		return
	}
	// A blank secret is kept, unless the page asks to remove it.
	var clear []func(*Config) *string
	for _, f := range secretFields {
		if slices.Contains(r.URL.Query()["clear_secret"], f.name) && *f.ptr(&next) == "" {
			clear = append(clear, f.ptr)
		}
	}
	fillSecrets(&next, &current)
	for _, ptr := range clear {
		*ptr(&next) = ""
	}

	// Store phone numbers compact: "+32 474 29 48 11" is written as "+32474294811".
	next.Garmin.Phone = NormalizePhone(next.Garmin.Phone)
	next.Plan.Phone = NormalizePhone(next.Plan.Phone)

	// Validate a normalized copy, the way Load would read the file.
	check, err := roundTrip(next)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "%v", err)
		return
	}
	check.normalize()
	if err := check.Validate(); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	before, _ := Load(a.path)
	if err := writeConfigPreserving(a.path, next); err != nil {
		writeErr(w, http.StatusInternalServerError, "writing config: %v", err)
		return
	}
	a.log.Info("Config saved from the admin page", "path", a.path)
	writeJSON(w, http.StatusOK, a.configSaved(before))
}

// configSaved notes that the config file was replaced, before being the one it
// replaced (nil if that could not be read), and returns what to tell the page.
func (a *Admin) configSaved(before *Config) map[string]any {
	a.mu.Lock()
	a.savedAt = time.Now()
	// Remember the registration that is live now; later saves before a
	// restart do not change which one OpenWA has.
	if a.oldHook == nil && before != nil {
		live := before.OpenWA
		if a.relay != nil {
			live = a.relay.cfg.OpenWA
		}
		a.oldHook = &live
	}
	a.mu.Unlock()
	resp := map[string]any{"saved": true, "restart_needed": true}
	// A new garmin.phone needs a Garmin login for that account before the
	// relay can run with it.
	// Load resolves a relative session_dir against the config file.
	if saved, err := Load(a.path); err == nil {
		if sp := gm.SessionPhone(sessionDirOf(saved)); sp != "" && !SamePhone(sp, saved.Garmin.Phone) {
			resp["login_needed"] = true
			resp["session_phone"] = sp
		}
	}
	return resp
}

func roundTrip(cfg Config) (Config, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	var out Config
	err = yaml.Unmarshal(data, &out)
	return out, err
}

// writeConfigPreserving writes cfg to path, keeping the comments and key
// order of the existing file where the keys are unchanged.
func writeConfigPreserving(path string, cfg Config) error {
	var fresh, defaults yaml.Node
	if err := fresh.Encode(cfg); err != nil {
		return err
	}
	if err := defaults.Encode(DefaultConfig()); err != nil {
		return err
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{&fresh}}
	if data, err := os.ReadFile(path); err == nil {
		var old yaml.Node
		if yaml.Unmarshal(data, &old) == nil && old.Kind == yaml.DocumentNode &&
			len(old.Content) == 1 && old.Content[0].Kind == yaml.MappingNode {
			mergeNode(old.Content[0], &fresh, &defaults)
			doc = &old
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return writeFileAtomic(path, spaceSections(buf.Bytes()), 0o600)
}

// spaceSections puts back the blank line before each top-level key (and the
// comment block above it), which the YAML encoder drops.
func spaceSections(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	out := make([]string, 0, len(lines)+16)
	for i, l := range lines {
		top := l != "" && l[0] != ' ' && l[0] != '-'
		if top && i > 0 {
			prev := lines[i-1]
			prevTopComment := strings.HasPrefix(prev, "#")
			if prev != "" && !prevTopComment {
				out = append(out, "")
			}
		}
		out = append(out, l)
	}
	return []byte(strings.Join(out, "\n"))
}

// nodeEqual reports whether two YAML nodes hold the same data.
func nodeEqual(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	var x, y any
	if a.Decode(&x) != nil || b.Decode(&y) != nil {
		return false
	}
	xs, _ := yaml.Marshal(x)
	ys, _ := yaml.Marshal(y)
	return bytes.Equal(xs, ys)
}

// mappingValue returns the value for key in a mapping node, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// mergeNode updates dst in place with the values of src, keeping dst's
// comments, key order and quoting. Keys missing from dst are added unless
// src holds their default value (from def), since Load fills those in anyway.
func mergeNode(dst, src, def *yaml.Node) {
	switch {
	case dst.Kind == yaml.MappingNode && src.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(src.Content); i += 2 {
			k, v := src.Content[i], src.Content[i+1]
			d := mappingValue(def, k.Value)
			j := -1
			for x := 0; x+1 < len(dst.Content); x += 2 {
				if dst.Content[x].Value == k.Value {
					j = x
					break
				}
			}
			if j < 0 {
				if !nodeEqual(v, d) {
					dst.Content = append(dst.Content, k, v)
				}
				continue
			}
			mergeNode(dst.Content[j+1], v, d)
		}
	case dst.Kind == yaml.SequenceNode && src.Kind == yaml.SequenceNode:
		n := min(len(dst.Content), len(src.Content))
		for i := 0; i < n; i++ {
			mergeNode(dst.Content[i], src.Content[i], nil)
		}
		if len(src.Content) > n {
			dst.Content = append(dst.Content, src.Content[n:]...)
		} else {
			dst.Content = dst.Content[:n]
		}
		if len(dst.Content) > 0 && dst.Style == yaml.FlowStyle && src.Style != yaml.FlowStyle {
			dst.Style = src.Style // "[]" grew items: write them as a block list
		}
	case dst.Kind == yaml.ScalarNode && src.Kind == yaml.ScalarNode:
		// Keep the file's quotes on strings; anything else takes the new style.
		quoted := dst.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0
		if !quoted || src.ShortTag() != "!!str" {
			dst.Style = src.Style
		}
		dst.Tag, dst.Value = src.Tag, src.Value
	default:
		head, line, foot := dst.HeadComment, dst.LineComment, dst.FootComment
		*dst = *src
		dst.HeadComment, dst.LineComment, dst.FootComment = head, line, foot
	}
}

// writeFileAtomic replaces path through a temporary file. A config file that
// is bind-mounted on its own cannot be renamed over, so it falls back to
// writing in place.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml")
	if err == nil {
		name := tmp.Name()
		_, werr := tmp.Write(data)
		cerr := tmp.Close()
		if werr == nil && cerr == nil {
			if err := os.Chmod(name, perm); err == nil {
				if err := os.Rename(name, path); err == nil {
					return nil
				}
			}
		}
		_ = os.Remove(name)
	}
	return os.WriteFile(path, data, perm)
}

// ---------------------------------------------------------------------------
// Garmin login and test messages
// ---------------------------------------------------------------------------

func (a *Admin) handleLoginRequest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone string `json:"phone"`
	}
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return
	}
	cfg, err := Load(a.path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	phone := NormalizePhone(body.Phone)
	if phone == "" {
		phone = cfg.Garmin.Phone
	}
	if phone == "" {
		writeErr(w, http.StatusBadRequest, "no phone number: set garmin.phone or enter one")
		return
	}
	if err := CheckPhone("phone", phone); err != nil {
		writeErr(w, http.StatusBadRequest, "%v", err)
		return
	}
	// The relay recognises its own messages by garmin.phone: a session for
	// another number would make it echo what it sends.
	if cfg.Garmin.Phone != "" && !SamePhone(phone, cfg.Garmin.Phone) {
		writeErr(w, http.StatusBadRequest, "%s is not garmin.phone (%s): change garmin.phone on the Config tab first", phone, cfg.Garmin.Phone)
		return
	}
	p := a.requestCode(w, r, phone, sessionDirOf(cfg), "Garmin OpenWA Relay")
	if p == nil {
		return
	}
	a.mu.Lock()
	a.login = p
	a.mu.Unlock()
	a.log.Info("Garmin login: SMS code requested from the admin page", "phone", phone)
	writeJSON(w, http.StatusOK, map[string]string{"phone": phone})
}

// requestCode asks Garmin to send an SMS code to phone for a login whose
// session goes to dir. It writes the error response and returns nil on failure.
func (a *Admin) requestCode(w http.ResponseWriter, r *http.Request, phone, dir, deviceName string) *pendingLogin {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "creating %s: %v", dir, err)
		return nil
	}
	auth := a.newAuth(dir)
	// While an earlier code is still valid RequestOTP waits 30 s and tries again.
	ctx, cancel := context.WithTimeout(r.Context(), 80*time.Second)
	defer cancel()
	req, err := auth.RequestOTP(ctx, phone, deviceName)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "requesting the SMS code: %v", err)
		return nil
	}
	return &pendingLogin{auth: auth, req: req, phone: phone, expires: time.Now().Add(10 * time.Minute)}
}

// confirmCode completes the pending login *slot with the code in the request
// body. It writes the error response and returns nil on failure.
func (a *Admin) confirmCode(w http.ResponseWriter, r *http.Request, slot **pendingLogin) *pendingLogin {
	var body struct {
		Code string `json:"code"`
	}
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return nil
	}
	a.mu.Lock()
	p := *slot
	a.mu.Unlock()
	if p == nil || time.Now().After(p.expires) {
		writeErr(w, http.StatusConflict, "no SMS code pending; request a new one")
		return nil
	}
	// The code works once: closing the page now must not lose the login.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	if err := p.auth.ConfirmOTP(ctx, p.req, strings.TrimSpace(body.Code)); err != nil {
		writeErr(w, http.StatusBadRequest, "confirming the code: %v", err)
		return nil
	}
	a.mu.Lock()
	if *slot == p {
		*slot = nil
	}
	a.mu.Unlock()
	return p
}

func (a *Admin) handleLoginConfirm(w http.ResponseWriter, r *http.Request) {
	p := a.confirmCode(w, r, &a.login)
	if p == nil {
		return
	}
	a.log.Info("Garmin login successful from the admin page; restarting the relay", "phone", p.phone)
	a.requestRestart()
	writeJSON(w, http.StatusOK, map[string]any{"logged_in": true, "restarting": true})
}

// ---------------------------------------------------------------------------
// Service plan of the plan account
// ---------------------------------------------------------------------------

// planConfig loads the config and checks that the plan check can use it.
func (a *Admin) planConfig(w http.ResponseWriter) (*Config, bool) {
	cfg, err := Load(a.path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return nil, false
	}
	if err := cfg.Plan.check(sessionDirOf(cfg)); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "%v", err)
		return nil, false
	}
	return cfg, true
}

func (a *Admin) handlePlan(w http.ResponseWriter, r *http.Request) {
	cfg, ok := a.planConfig(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, a.plan.Status(ctx, cfg.Plan, r.URL.Query().Get("refresh") != ""))
}

func (a *Admin) handlePlanLoginRequest(w http.ResponseWriter, r *http.Request) {
	cfg, ok := a.planConfig(w)
	if !ok {
		return
	}
	if cfg.Plan.Phone == "" {
		writeErr(w, http.StatusBadRequest, "set plan.phone on the Config tab first")
		return
	}
	p := a.requestCode(w, r, cfg.Plan.Phone, cfg.Plan.SessionDir, "Garmin OpenWA Relay (plan)")
	if p == nil {
		return
	}
	a.mu.Lock()
	a.planLogin = p
	a.mu.Unlock()
	a.log.Info("Plan login: SMS code requested from the admin page", "phone", p.phone)
	writeJSON(w, http.StatusOK, map[string]string{"phone": p.phone})
}

func (a *Admin) handlePlanLoginConfirm(w http.ResponseWriter, r *http.Request) {
	p := a.confirmCode(w, r, &a.planLogin)
	if p == nil {
		return
	}
	// The relay keeps running: this login has its own session.
	a.plan.reset()
	a.log.Info("Plan login successful from the admin page", "phone", p.phone)
	writeJSON(w, http.StatusOK, map[string]any{"logged_in": true})
}

func (a *Admin) handleTestWhatsApp(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat string `json:"chat"`
	}
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return
	}
	chat := normalizeChatID(body.Chat)
	if !chatIDRegexp.MatchString(chat) {
		writeErr(w, http.StatusBadRequest, "%q is not a chat ID or phone number", body.Chat)
		return
	}
	cfg, rl, err := a.activeConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	ow := NewOpenWA(cfg.OpenWA, a.log)
	if rl != nil && rl.ow != nil {
		ow = rl.ow
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	id, err := ow.SendText(ctx, chat, "✅ garmin-openwa-relay test message. Garmin messages for this chat will appear here.")
	if err != nil {
		writeErr(w, http.StatusBadGateway, "%v", err)
		return
	}
	a.log.Info("Test message sent from the admin page", "chat", chat)
	writeJSON(w, http.StatusOK, map[string]string{"chat": chat, "message_id": id})
}

// handleTestAlert sends a test alert over every channel of the saved config,
// which need not be the running one.
func (a *Admin) handleTestAlert(w http.ResponseWriter, _ *http.Request) {
	cfg, err := Load(a.path)
	if err == nil {
		err = cfg.Validate()
	}
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	alerter := NewAlerter(cfg.Alerts, NewOpenWA(cfg.OpenWA, a.log), nil, a.log)
	if alerter == nil {
		writeErr(w, http.StatusConflict, "no alert channel is set in the saved config")
		return
	}
	results := alerter.deliver(alerter.channels, "test", "✅ garmin-openwa-relay: this is a test alert.")
	out := make([]map[string]string, 0, len(results))
	for _, c := range alerter.channels {
		r := map[string]string{"channel": c.name()}
		if err := results[c.name()]; err != nil {
			r["error"] = err.Error()
		}
		out = append(out, r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}
