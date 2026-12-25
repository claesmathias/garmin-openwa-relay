package relay

import (
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	gm "garmin-openwa-relay/internal/hermes"
)

// Config is the top-level configuration for garmin-openwa-relay.
type Config struct {
	Garmin     GarminConfig     `yaml:"garmin"`
	Plan       PlanConfig       `yaml:"plan"`
	OpenWA     OpenWAConfig     `yaml:"openwa"`
	Mappings   []Mapping        `yaml:"mappings"`
	Routes     []Route          `yaml:"routes"`
	Fallback   FallbackConfig   `yaml:"fallback"`
	Forwarding ForwardingConfig `yaml:"forwarding"`
	History    HistoryConfig    `yaml:"history"`
	Alerts     AlertsConfig     `yaml:"alerts"`
	Log        LogConfig        `yaml:"log"`
	Admin      AdminConfig      `yaml:"admin"`
}

// GarminConfig holds Garmin Messenger credentials and session storage.
type GarminConfig struct {
	// Phone is the relay account's Garmin Messenger number with + and country code, e.g. "+4712345678".
	Phone string `yaml:"phone"`
	// Email is the Garmin account's email address. Optional, and only shown on
	// the admin page: Garmin Messenger itself knows the account by its phone.
	Email string `yaml:"email"`
	// SessionDir is the directory where hermes_credentials.json is stored.
	// Defaults to "./sessions".
	SessionDir string `yaml:"session_dir"`
}

// PlanConfig names the Garmin account whose inReach service plan the admin
// page shows: usually the account of the inReach that writes to the relay.
// It has its own login and session, kept apart from the relay's.
type PlanConfig struct {
	// Phone is that Garmin account's number with + and country code. Empty turns the
	// plan check off.
	Phone string `yaml:"phone"`
	// SessionDir is where its login is stored. It must differ from
	// garmin.session_dir. Defaults to "./plan-session".
	SessionDir string `yaml:"session_dir"`
}

// OpenWAConfig points at an OpenWA gateway (github.com/rmyndharis/OpenWA).
type OpenWAConfig struct {
	// URL is the base URL of the gateway, e.g. "http://openwa:2785".
	URL string `yaml:"url"`
	// APIKey is sent as the X-API-Key header. It needs the operator role to
	// send messages and register the webhook.
	APIKey string `yaml:"api_key"`
	// Session is the OpenWA session to use, by name (as shown in the
	// dashboard) or by its UUID.
	Session string `yaml:"session"`
	// MaxMediaMB is the largest WhatsApp media file forwarded to Garmin. Defaults to 5.
	MaxMediaMB int `yaml:"max_media_mb"`
	// Webhook is where OpenWA delivers incoming messages.
	Webhook WebhookConfig `yaml:"webhook"`
	// Headers are extra HTTP headers sent with every request to the gateway,
	// e.g. a Cloudflare Access service token (CF-Access-Client-Id and
	// CF-Access-Client-Secret) or a token for another auth proxy.
	Headers []Header `yaml:"headers"`
}

// Header is one extra HTTP header.
type Header struct {
	Name  string `yaml:"name" json:"name"`
	Value string `yaml:"value" json:"value"`
}

// headerNameRe matches an HTTP header name (an RFC 9110 token).
var headerNameRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// requestReserved are headers the relay's HTTP client sets itself.
func requestReserved(canon string) bool {
	switch canon {
	case "Host", "Content-Length", "Content-Type", "Transfer-Encoding", "Connection":
		return true
	}
	return false
}

// webhookReserved are headers OpenWA drops from a webhook's custom headers.
func webhookReserved(canon string) bool {
	switch canon {
	case "Content-Type", "User-Agent", "Connection", "Content-Length", "Expect",
		"Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return strings.HasPrefix(canon, "X-Openwa-")
}

func trimHeaders(hs []Header) {
	for i := range hs {
		hs[i].Name = strings.TrimSpace(hs[i].Name)
		hs[i].Value = strings.TrimSpace(hs[i].Value)
	}
}

// validateHeaders checks a header list; reserved names the sender sets
// itself.
func validateHeaders(field string, hs []Header, reserved func(string) bool) error {
	seen := map[string]bool{}
	for _, h := range hs {
		canon := http.CanonicalHeaderKey(h.Name)
		switch {
		case !headerNameRe.MatchString(h.Name):
			return fmt.Errorf("%s: %q is not a valid header name", field, h.Name)
		case reserved(canon):
			return fmt.Errorf("%s: %s cannot be configured", field, canon)
		case seen[canon]:
			return fmt.Errorf("%s: %s is listed twice", field, canon)
		case h.Value == "":
			return fmt.Errorf("%s: %s needs a value", field, canon)
		case strings.ContainsAny(h.Value, "\r\n\x00"):
			return fmt.Errorf("%s: the value of %s contains a line break", field, canon)
		}
		seen[canon] = true
	}
	return nil
}

// WebhookConfig configures the relay's webhook receiver.
type WebhookConfig struct {
	// Listen is the address the receiver binds, e.g. ":8090".
	Listen string `yaml:"listen"`
	// Path is the URL path of the receiver. Defaults to "/webhooks/openwa".
	Path string `yaml:"path"`
	// URL is the address OpenWA posts to, e.g. "http://relay:8090/webhooks/openwa".
	// Its host must be allowed by OpenWA's SSRF_ALLOWED_HOSTS when it is a private address.
	URL string `yaml:"url"`
	// Secret is the HMAC-SHA256 signing secret (at least 16 characters).
	Secret string `yaml:"secret"`
	// Register makes the relay create or update its webhook in OpenWA at
	// startup, filtered to the configured chats. Defaults to true.
	Register bool `yaml:"register"`
	// Headers are extra HTTP headers OpenWA sends with each delivery, e.g.
	// for an auth proxy in front of the relay. They are set when the relay
	// registers the webhook.
	Headers []Header `yaml:"headers"`
}

// Mapping pairs one Garmin sender with one WhatsApp chat. Traffic flows both
// ways: messages from Garmin go to the chat, and messages in the chat go back
// to the Garmin sender.
type Mapping struct {
	// Name labels the Garmin side in WhatsApp, e.g. "Dad (inReach)".
	Name string `yaml:"name" json:"name"`
	// Garmin is the sender's address: an E.164 phone number or an e-mail
	// address. Garmin may report senders by the user ID it derives from the
	// address; both forms match.
	Garmin string `yaml:"garmin" json:"garmin"`
	// WhatsApp is the chat ID: "<digits>@c.us" for a person, "<id>@g.us" for a group.
	WhatsApp string `yaml:"whatsapp" json:"whatsapp"`
}

// Route sends Garmin messages by recipient: a message the inReach user sends
// to the relay and also to one of the Garmin addresses is posted in every
// WhatsApp chat of the route. Replies in those chats go back to the sender.
type Route struct {
	// Name describes the route in logs, e.g. "Mom".
	Name string `yaml:"name" json:"name"`
	// Garmin lists recipient addresses: phone numbers or e-mail addresses.
	Garmin []string `yaml:"garmin" json:"garmin"`
	// WhatsApp lists chats to post in: chat IDs, or phone numbers (turned into "<digits>@c.us").
	WhatsApp []string `yaml:"whatsapp" json:"whatsapp"`
}

// FallbackConfig is an optional catch-all chat for Garmin senders with no mapping.
type FallbackConfig struct {
	// WhatsApp is the chat that receives messages from unmapped senders.
	// Replies in this chat must quote the forwarded message. Empty = drop.
	WhatsApp string `yaml:"whatsapp"`
}

// ForwardingConfig controls what is forwarded.
type ForwardingConfig struct {
	ForwardText     bool `yaml:"forward_text"`
	ForwardMedia    bool `yaml:"forward_media"`
	ForwardLocation bool `yaml:"forward_location"`
	// ReplyWindowDays is how long a forwarded message can still be quoted to
	// route a reply. Defaults to 7.
	ReplyWindowDays int `yaml:"reply_window_days"`
	// PrefixSenderName adds "Name: " to WhatsApp→Garmin text coming from a
	// group chat, so the inReach user can tell participants apart. Defaults to true.
	PrefixSenderName bool `yaml:"prefix_sender_name"`
	// MarkSatellite starts Garmin messages that were sent over satellite (not
	// over the internet) with 🛰️. Defaults to true.
	MarkSatellite bool `yaml:"mark_satellite"`
	// CatchUpHours is how far back Garmin messages that came in while the
	// relay was not connected are still forwarded. 0 turns it off. Defaults to 24.
	CatchUpHours int `yaml:"catch_up_hours"`
	// RetryHours is how long a delivery that failed because the other side
	// was unreachable is tried again. 0 turns it off. Defaults to 24.
	RetryHours int `yaml:"retry_hours"`
	// DeliveryStatus puts a ✅ on a WhatsApp message once Garmin reports that
	// the inReach user has it. Defaults to true.
	DeliveryStatus bool `yaml:"delivery_status"`
	// Commands answers /last, /status and /help in the configured chats
	// instead of sending them to Garmin. Defaults to true.
	Commands bool `yaml:"commands"`
}

// HistoryConfig controls the message history on the admin page.
type HistoryConfig struct {
	// Days is how long relayed messages are kept, text and positions included,
	// in history.json in garmin.session_dir. 0 keeps none. Defaults to 7.
	Days int `yaml:"days"`
}

// LogConfig controls logging output.
type LogConfig struct {
	// Level is the minimum log level: "trace", "debug", "info", "warn", "error".
	Level string `yaml:"level"`
	// Pretty enables human-readable log output instead of JSON.
	Pretty bool `yaml:"pretty"`
}

// AlertsConfig controls notifications for operational issues. They go to every
// channel that is set.
type AlertsConfig struct {
	// WhatsApp is the chat ID that receives alerts. Empty turns this channel off.
	WhatsApp string `yaml:"whatsapp"`
	// CooldownMinutes is the minimum time between repeated alerts of the same type.
	CooldownMinutes int `yaml:"cooldown_minutes"`
	// Ntfy sends alerts as push notifications.
	Ntfy NtfyConfig `yaml:"ntfy"`
	// Webhook posts alerts as JSON.
	Webhook AlertWebhookConfig `yaml:"webhook"`
	// Email sends alerts by email.
	Email EmailConfig `yaml:"email"`
}

// NtfyConfig is a topic on ntfy.sh or another ntfy server.
type NtfyConfig struct {
	// URL is the topic's address, e.g. "https://ntfy.sh/my-secret-topic".
	URL string `yaml:"url"`
	// Token is an access token, for a protected topic.
	Token string `yaml:"token"`
}

// AlertWebhookConfig is an address that gets {"type", "message", "time"}.
type AlertWebhookConfig struct {
	URL string `yaml:"url"`
	// Headers are extra HTTP headers, e.g. for a token.
	Headers []Header `yaml:"headers"`
}

// EmailConfig is an SMTP server and who to write to.
type EmailConfig struct {
	// Host is the SMTP server. Empty turns email off.
	Host string `yaml:"host"`
	// Port is 465 for TLS from the start; on others STARTTLS is used when the
	// server offers it. Defaults to 587.
	Port int `yaml:"port"`
	// Username and Password log in to the server; empty = no login.
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// From is the sender address. Defaults to Username.
	From string `yaml:"from"`
	// To lists who gets the alerts.
	To []string `yaml:"to"`
}

// check validates the alert channels.
func (a AlertsConfig) check() error {
	for _, u := range []struct{ field, url string }{{"alerts.ntfy.url", a.Ntfy.URL}, {"alerts.webhook.url", a.Webhook.URL}} {
		if u.url == "" {
			continue
		}
		p, err := url.Parse(u.url)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return fmt.Errorf("%s is not an http(s) address", u.field)
		}
		if u.field == "alerts.ntfy.url" && strings.Trim(p.Path, "/") == "" {
			return fmt.Errorf("alerts.ntfy.url needs the topic, e.g. https://ntfy.sh/my-topic")
		}
	}
	if err := validateHeaders("alerts.webhook.headers", a.Webhook.Headers, requestReserved); err != nil {
		return err
	}
	e := a.Email
	if e.Host == "" {
		return nil
	}
	if e.Port < 1 || e.Port > 65535 {
		return fmt.Errorf("alerts.email.port %d is not a port", e.Port)
	}
	if len(e.To) == 0 {
		return fmt.Errorf("alerts.email.to needs at least one address")
	}
	if e.sender() == "" {
		return fmt.Errorf("alerts.email.from is required")
	}
	for _, addr := range append([]string{e.sender()}, e.To...) {
		if p, err := mail.ParseAddress(addr); err != nil || p.Address != addr {
			return fmt.Errorf("alerts.email: %q is not an email address", addr)
		}
	}
	return nil
}

func (e EmailConfig) sender() string { return firstNonEmpty(e.From, e.Username) }

// AdminConfig enables the web admin page (status, config, Garmin login).
type AdminConfig struct {
	// Listen is the address the admin page binds, e.g. "127.0.0.1:8091".
	// Empty disables it.
	Listen string `yaml:"listen"`
	// Password protects the page (HTTP basic auth, any user name). Required
	// unless Listen is a loopback address or DisableAuth is set.
	Password string `yaml:"password"`
	// DisableAuth turns basic auth off, for a page behind a proxy that
	// authenticates (Cloudflare Access, Authelia, ...) or on a trusted
	// network. Password is then ignored.
	DisableAuth bool `yaml:"disable_auth"`
	// AllowedHosts are the host names the page answers to, without port.
	// Without auth it always answers to localhost and loopback addresses,
	// and to these; this guards against DNS rebinding. With a password, an
	// empty list allows any host.
	AllowedHosts []string `yaml:"allowed_hosts"`
	// OIDC replaces the password with a sign-in at an OpenID Connect provider.
	OIDC OIDCConfig `yaml:"oidc"`
}

// authenticated reports whether the page asks for a password or a sign-in.
func (a AdminConfig) authenticated() bool {
	return a.OIDC.enabled() || !a.DisableAuth && a.Password != ""
}

// Check validates the admin settings.
func (a AdminConfig) Check() error {
	if a.Listen == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(a.Listen); err != nil {
		return fmt.Errorf("admin.listen %q is not a host:port address", a.Listen)
	}
	for _, h := range a.AllowedHosts {
		if h == "" || strings.ContainsAny(h, ":/ ") && net.ParseIP(strings.Trim(h, "[]")) == nil {
			return fmt.Errorf("admin.allowed_hosts: %q is not a host name (leave out the scheme and port)", h)
		}
	}
	if a.OIDC.enabled() {
		if a.DisableAuth {
			return fmt.Errorf("admin.disable_auth and admin.oidc exclude each other: turn one off")
		}
		return a.OIDC.check()
	}
	if IsLoopbackListen(a.Listen) {
		return nil
	}
	if a.DisableAuth {
		if len(a.AllowedHosts) == 0 {
			return fmt.Errorf("admin.allowed_hosts is required with admin.disable_auth when admin.listen is not a loopback address: list the host names you open the page with")
		}
		return nil
	}
	if len(a.Password) < 8 {
		return fmt.Errorf("admin.password (8+ characters) is required when admin.listen is not a loopback address, unless admin.oidc or admin.disable_auth is set")
	}
	return nil
}

// SamePhone reports whether two phone numbers are the same, ignoring spaces,
// dashes and the leading "+".
func SamePhone(a, b string) bool { return gm.SamePhone(a, b) }

// IsLoopbackListen reports whether a listen address only accepts local connections.
func IsLoopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var chatIDRegexp = regexp.MustCompile(`^(\d+(-\d+)?@(c|g)\.us|\d+@lid)$`)

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Garmin: GarminConfig{SessionDir: "./sessions"},
		Plan:   PlanConfig{SessionDir: "./plan-session"},
		OpenWA: OpenWAConfig{
			URL:        "http://127.0.0.1:2785",
			MaxMediaMB: 5,
			Webhook:    WebhookConfig{Listen: ":8090", Path: "/webhooks/openwa", Register: true},
		},
		Forwarding: ForwardingConfig{
			ForwardText:      true,
			ForwardMedia:     true,
			ForwardLocation:  true,
			ReplyWindowDays:  7,
			PrefixSenderName: true,
			MarkSatellite:    true,
			CatchUpHours:     24,
			RetryHours:       24,
			DeliveryStatus:   true,
			Commands:         true,
		},
		History: HistoryConfig{Days: 7},
		Alerts: AlertsConfig{
			CooldownMinutes: 30,
			Webhook:         AlertWebhookConfig{Headers: []Header{}},
			Email:           EmailConfig{Port: 587, To: []string{}},
		},
		Log: LogConfig{Level: "info"},
		// Not nil, so that saving an empty list from the page adds nothing.
		Admin: AdminConfig{OIDC: OIDCConfig{AllowedUsers: []string{}}},
	}
}

// Load reads a YAML config file and merges it with defaults.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file %s: %w", path, err)
	}

	// Resolve relative session directories against the config file's directory.
	for _, dir := range []*string{&cfg.Garmin.SessionDir, &cfg.Plan.SessionDir} {
		if *dir != "" && !filepath.IsAbs(*dir) {
			*dir = filepath.Join(filepath.Dir(path), *dir)
		}
	}
	cfg.normalize()
	return &cfg, nil
}

func (c *Config) normalize() {
	c.Garmin.Phone = NormalizePhone(c.Garmin.Phone)
	c.Plan.Phone = NormalizePhone(c.Plan.Phone)
	c.OpenWA.URL = strings.TrimRight(strings.TrimSpace(c.OpenWA.URL), "/")
	c.OpenWA.Session = strings.TrimSpace(c.OpenWA.Session)
	c.OpenWA.Webhook.URL = strings.TrimSpace(c.OpenWA.Webhook.URL)
	trimHeaders(c.OpenWA.Headers)
	trimHeaders(c.OpenWA.Webhook.Headers)
	if c.OpenWA.Webhook.Path == "" {
		c.OpenWA.Webhook.Path = "/webhooks/openwa"
	}
	if !strings.HasPrefix(c.OpenWA.Webhook.Path, "/") {
		c.OpenWA.Webhook.Path = "/" + c.OpenWA.Webhook.Path
	}
	for i := range c.Mappings {
		c.Mappings[i].Garmin = normalizeGarminAddr(c.Mappings[i].Garmin)
		c.Mappings[i].WhatsApp = normalizeChatID(c.Mappings[i].WhatsApp)
	}
	for i := range c.Routes {
		for j, a := range c.Routes[i].Garmin {
			c.Routes[i].Garmin[j] = normalizeGarminAddr(a)
		}
		for j, w := range c.Routes[i].WhatsApp {
			c.Routes[i].WhatsApp[j] = normalizeChatID(w)
		}
	}
	c.Fallback.WhatsApp = strings.TrimSpace(c.Fallback.WhatsApp)
	c.Alerts.WhatsApp = strings.TrimSpace(c.Alerts.WhatsApp)
	c.Alerts.Ntfy.URL = strings.TrimSpace(c.Alerts.Ntfy.URL)
	c.Alerts.Webhook.URL = strings.TrimSpace(c.Alerts.Webhook.URL)
	trimHeaders(c.Alerts.Webhook.Headers)
	c.Alerts.Email.Host = strings.TrimSpace(c.Alerts.Email.Host)
	c.Admin.Listen = strings.TrimSpace(c.Admin.Listen)
	hosts := c.Admin.AllowedHosts[:0:0]
	for _, h := range c.Admin.AllowedHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts = append(hosts, h)
		}
	}
	c.Admin.AllowedHosts = hosts
	c.Admin.OIDC.normalize()
}

// Validate checks that required config fields are present and consistent.
func (c *Config) Validate() error {
	if c.Garmin.Phone == "" {
		return fmt.Errorf("garmin.phone is required")
	}
	if err := CheckPhone("garmin.phone", c.Garmin.Phone); err != nil {
		return err
	}
	if e := c.Garmin.Email; e != "" && (!strings.Contains(e, "@") || strings.ContainsAny(e, " \t\r\n")) {
		return fmt.Errorf("garmin.email %q is not an email address", e)
	}
	if err := c.Plan.check(c.Garmin.SessionDir); err != nil {
		return err
	}
	if c.OpenWA.URL == "" {
		return fmt.Errorf("openwa.url is required")
	}
	if c.OpenWA.Session == "" {
		return fmt.Errorf("openwa.session is required (the session name or ID in OpenWA)")
	}
	if err := validateHeaders("openwa.headers", c.OpenWA.Headers, requestReserved); err != nil {
		return err
	}
	if err := validateHeaders("openwa.webhook.headers", c.OpenWA.Webhook.Headers, webhookReserved); err != nil {
		return err
	}
	if len(c.OpenWA.Webhook.Headers) > 0 && !c.OpenWA.Webhook.Register {
		return fmt.Errorf("openwa.webhook.headers are set when the relay registers the webhook: turn on openwa.webhook.register, or set them in OpenWA")
	}
	if wh := c.OpenWA.Webhook; wh.Listen == "" {
		return fmt.Errorf("openwa.webhook.listen is required")
	} else if len(wh.Secret) < 16 {
		return fmt.Errorf("openwa.webhook.secret must be at least 16 characters")
	} else if wh.Register && wh.URL == "" {
		return fmt.Errorf("openwa.webhook.url is required when openwa.webhook.register is true")
	}
	if len(c.Mappings) == 0 && len(c.Routes) == 0 && c.Fallback.WhatsApp == "" {
		return fmt.Errorf("configure at least one entry in mappings or routes, or fallback.whatsapp")
	}
	mappedChats := map[string]bool{c.Fallback.WhatsApp: c.Fallback.WhatsApp != ""}
	for _, m := range c.Mappings {
		mappedChats[m.WhatsApp] = true
	}
	for i, rt := range c.Routes {
		if len(rt.Garmin) == 0 {
			return fmt.Errorf("routes[%d] (%s) needs at least one garmin address", i, rt.Name)
		}
		if len(rt.WhatsApp) == 0 {
			return fmt.Errorf("routes[%d] (%s) needs at least one whatsapp chat", i, rt.Name)
		}
		for _, a := range rt.Garmin {
			if a == "" {
				return fmt.Errorf("routes[%d] (%s) has an empty garmin address", i, rt.Name)
			}
		}
		for _, w := range rt.WhatsApp {
			if !chatIDRegexp.MatchString(w) {
				return fmt.Errorf("routes[%d] (%s): whatsapp %q is not a chat ID or phone number", i, rt.Name, w)
			}
			// A chat answers either one mapped Garmin user or the senders of
			// its route; it cannot do both.
			if mappedChats[w] {
				return fmt.Errorf("routes[%d] (%s): chat %s is also a mapping or the fallback chat", i, rt.Name, w)
			}
		}
	}
	seen := map[string]bool{}
	for i, m := range c.Mappings {
		if m.Garmin == "" {
			return fmt.Errorf("mappings[%d].garmin is required", i)
		}
		if !chatIDRegexp.MatchString(m.WhatsApp) {
			return fmt.Errorf("mappings[%d].whatsapp %q is not a chat ID (want e.g. 4712345678@c.us or ...@g.us)", i, m.WhatsApp)
		}
		if seen[m.Garmin] {
			return fmt.Errorf("mappings[%d].garmin %q is mapped more than once", i, m.Garmin)
		}
		seen[m.Garmin] = true
	}
	if id := c.Fallback.WhatsApp; id != "" && !chatIDRegexp.MatchString(id) {
		return fmt.Errorf("fallback.whatsapp %q is not a chat ID", id)
	}
	if id := c.Alerts.WhatsApp; id != "" && !chatIDRegexp.MatchString(id) {
		return fmt.Errorf("alerts.whatsapp %q is not a chat ID", id)
	}
	for _, n := range []struct {
		field      string
		value, max int
	}{
		{"forwarding.catch_up_hours", c.Forwarding.CatchUpHours, 30 * 24},
		{"forwarding.retry_hours", c.Forwarding.RetryHours, 30 * 24},
		{"history.days", c.History.Days, 365},
	} {
		if n.value < 0 || n.value > n.max {
			return fmt.Errorf("%s must be between 0 and %d", n.field, n.max)
		}
	}
	if err := c.Alerts.check(); err != nil {
		return err
	}
	return c.Admin.Check()
}

// check validates the plan section. relayDir is garmin.session_dir: the two
// logins must never share a session file.
func (p PlanConfig) check(relayDir string) error {
	if p.Phone == "" {
		return nil
	}
	if err := CheckPhone("plan.phone", p.Phone); err != nil {
		return err
	}
	if p.SessionDir == "" {
		return fmt.Errorf("plan.session_dir is required when plan.phone is set")
	}
	if samePath(p.SessionDir, relayDir) {
		return fmt.Errorf("plan.session_dir must differ from garmin.session_dir: the relay and the plan check keep separate sessions")
	}
	return nil
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// e164 is an international phone number: "+", a country code that does not
// start with 0, and 7 to 15 digits in all.
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// NormalizePhone trims a phone number and drops the spaces, dashes, dots and
// parentheses people type for readability: "+32 474 29-48-11" becomes
// "+32474294811". Anything else is left for CheckPhone to reject.
func NormalizePhone(s string) string {
	return strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "", "\t", "").Replace(strings.TrimSpace(s))
}

// CheckPhone reports whether s (after NormalizePhone) is an international
// number with "+" and country code. field names the setting in the error.
func CheckPhone(field, s string) error {
	n := NormalizePhone(s)
	switch {
	case n == "":
		return fmt.Errorf("%s is empty: enter the number with + and country code, e.g. +32470123456", field)
	case strings.HasPrefix(n, "00"):
		return fmt.Errorf("%s %q: write + instead of 00, e.g. +%s", field, s, n[2:])
	case !strings.HasPrefix(n, "+"):
		return fmt.Errorf("%s %q has no country code: start with + and the country code, e.g. +32470123456", field, s)
	case !e164.MatchString(n):
		return fmt.Errorf("%s %q is not a valid international number: + followed by the country code and number, 7 to 15 digits, e.g. +32470123456", field, s)
	}
	return nil
}

var phoneLike = regexp.MustCompile(`^\+?[0-9][0-9 ()-]{5,}$`)

// normalizeChatID accepts a WhatsApp chat ID, or a phone number with or
// without "+", spaces and dashes, which becomes "<digits>@c.us".
func normalizeChatID(s string) string {
	s = strings.TrimSpace(s)
	if phoneLike.MatchString(s) {
		return strings.NewReplacer("+", "", " ", "", "-", "", "(", "", ")", "").Replace(s) + "@c.us"
	}
	return s
}

// normalizeGarminAddr makes Garmin addresses comparable: phone numbers lose
// spaces, dashes and parentheses; anything else (e.g. inReach email-style
// addresses) is lowercased.
func normalizeGarminAddr(s string) string {
	s = strings.TrimSpace(s)
	stripped := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(s)
	if strings.HasPrefix(stripped, "+") || isDigits(stripped) {
		return stripped
	}
	return strings.ToLower(s)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// WriteExample writes an example config file to path.
func WriteExample(path string) error {
	return os.WriteFile(path, []byte(ExampleConfig), 0o600)
}

// ExampleConfig is the annotated example written by "init".
const ExampleConfig = `# garmin-openwa-relay configuration
# Run "garmin-openwa-relay login" to authenticate with Garmin after editing this file.

garmin:
  # The relay's own Garmin Messenger account: + and country code, e.g. +32470123456.
  phone: "+4712345678"
  # The account's email address (optional, only shown on the admin page).
  email: ""
  # Directory where the Garmin session token is stored.
  session_dir: "./sessions"

# Optional: show the inReach service plan of a Garmin account on the admin page's
# Plan tab (active or suspended, SOS only, premium messaging). Usually the account
# of the inReach that writes to the relay, not the relay's own. It has its own
# login ("garmin-openwa-relay plan-login" or the Plan tab) and session directory.
# plan:
#   phone: "+4798765432"
#   session_dir: "./plan-session"

openwa:
  # OpenWA gateway (github.com/rmyndharis/OpenWA).
  url: "http://openwa:2785"
  # An OpenWA API key with the operator role (Dashboard → API keys).
  api_key: "replace-with-your-openwa-api-key"
  # The OpenWA session (WhatsApp account) to relay through: its name or UUID.
  session: "my-session"
  # Largest WhatsApp media file (MB) forwarded to Garmin. Satellite data is expensive.
  max_media_mb: 5
  webhook:
    # Where the relay listens for OpenWA's webhook deliveries.
    listen: ":8090"
    path: "/webhooks/openwa"
    # The URL OpenWA posts to. If its host is a private/Docker name, add it to
    # OpenWA's SSRF_ALLOWED_HOSTS (e.g. SSRF_ALLOWED_HOSTS=relay).
    url: "http://relay:8090/webhooks/openwa"
    # HMAC signing secret, 16+ characters (e.g. openssl rand -hex 24).
    secret: "replace-with-a-long-random-secret"
    # Create/update the webhook in OpenWA at startup, filtered to the chats below.
    register: true
    # Optional: extra HTTP headers OpenWA sends with each delivery, e.g. when
    # the relay is behind an auth proxy.
    # headers:
    #   - name: "CF-Access-Client-Id"
    #     value: "..."
  # Optional: extra HTTP headers sent with every request to the gateway, e.g. a
  # Cloudflare Access service token when the gateway is published behind it.
  # headers:
  #   - name: "CF-Access-Client-Id"
  #     value: "xxxxxxxx.access"
  #   - name: "CF-Access-Client-Secret"
  #     value: "..."

# One entry per Garmin sender. Messages flow both ways between the pair.
#   garmin:   the sender as Garmin reports it (phone for app users, inReach address for devices)
#   whatsapp: chat ID — "<country code + number>@c.us" for a person, "<id>@g.us" for a group
# Only chats listed here (and the fallback) can send to Garmin.
mappings:
  - name: "Dad (inReach)"
    garmin: "+4798765432"
    whatsapp: "4791234567@c.us"
  # - name: "Expedition"
  #   garmin: "+4711112222"
  #   whatsapp: "120363012345678901@g.us"

# Optional catch-all chat for Garmin senders without a mapping. Replies there
# must quote (reply to) the forwarded message so the relay knows where to send them.
fallback:
  whatsapp: ""

forwarding:
  forward_text: true
  forward_media: true
  forward_location: true
  # How long a forwarded message can be quoted to route a reply.
  reply_window_days: 7
  # Prefix group-chat messages sent to Garmin with the WhatsApp sender's name.
  prefix_sender_name: true
  # Forward Garmin messages that came in while the relay was not connected, up
  # to this many hours back. 0 = off.
  catch_up_hours: 24
  # Keep trying a delivery while WhatsApp or Garmin can't be reached. 0 = off.
  retry_hours: 24
  # React with a ✅ to a WhatsApp message once the inReach user has it.
  delivery_status: true
  # Answer /last (last known position), /status and /help in the chats above.
  commands: true

# Messages shown on the admin page. They are stored, text and positions included,
# in history.json in garmin.session_dir. 0 = keep none.
history:
  days: 7

log:
  # level: trace | debug | info | warn | error
  level: "info"
  pretty: true

# Optional: alerts when Garmin or WhatsApp stays disconnected, a message is given
# up on or the relay can't run. They go to every channel set here; have one besides
# WhatsApp, which can't tell you that WhatsApp is down.
# alerts:
#   whatsapp: "4791234567@c.us"
#   cooldown_minutes: 30
#   ntfy:
#     # Anyone who knows the topic can read it: pick one that can't be guessed.
#     url: "https://ntfy.sh/my-secret-topic"
#     token: ""
#   # Gets a JSON POST: {"type": "...", "message": "...", "time": "..."}
#   webhook:
#     url: "https://example.com/hook"
#   email:
#     host: "smtp.example.com"
#     port: 587
#     username: "me@example.com"
#     password: "..."
#     to: ["me@example.com"]

# Optional: web admin page with connection status, config editor, Garmin login
# and test messages. Off while listen is empty. In Docker use ":8091" and publish
# it on the host's loopback only (ports: "127.0.0.1:8091:8091").
# admin:
#   listen: "127.0.0.1:8091"
#   # HTTP basic auth password (any user name); required unless listen is loopback.
#   password: "replace-with-a-long-password"
#   # Behind a proxy that authenticates (Cloudflare Access, Authelia, ...): turn basic
#   # auth off and list the host names you open the page with.
#   # disable_auth: true
#   # allowed_hosts: ["relay.example.com"]
#   # Sign in with an OpenID Connect provider (Authelia, Authentik, Keycloak, Google, ...)
#   # instead of the password.
#   # oidc:
#   #   issuer: "https://auth.example.com"
#   #   client_id: "garmin-openwa-relay"
#   #   client_secret: "..."
#   #   # The page's address + /oidc/callback, as registered at the provider.
#   #   redirect_url: "https://relay.example.com/oidc/callback"
#   #   # Verified email addresses or user IDs; "*" = everyone the provider lets in.
#   #   allowed_users: ["you@example.com"]
`
