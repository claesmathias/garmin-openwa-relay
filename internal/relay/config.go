package relay

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the top-level configuration for garmin-openwa-relay.
type Config struct {
	Garmin     GarminConfig     `yaml:"garmin"`
	OpenWA     OpenWAConfig     `yaml:"openwa"`
	Mappings   []Mapping        `yaml:"mappings"`
	Fallback   FallbackConfig   `yaml:"fallback"`
	Forwarding ForwardingConfig `yaml:"forwarding"`
	Alerts     AlertsConfig     `yaml:"alerts"`
	Log        LogConfig        `yaml:"log"`
}

// GarminConfig holds Garmin Messenger credentials and session storage.
type GarminConfig struct {
	// Phone is the E.164 phone number registered with Garmin Messenger, e.g. "+4712345678".
	Phone string `yaml:"phone"`
	// SessionDir is the directory where hermes_credentials.json is stored.
	// Defaults to "./sessions".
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
}

// Mapping pairs one Garmin sender with one WhatsApp chat. Traffic flows both
// ways: messages from Garmin go to the chat, and messages in the chat go back
// to the Garmin sender.
type Mapping struct {
	// Name labels the Garmin side in WhatsApp, e.g. "Dad (inReach)".
	Name string `yaml:"name"`
	// Garmin is the sender address as Garmin reports it: an E.164 phone number
	// for app users, or the inReach address/IMEI for devices.
	Garmin string `yaml:"garmin"`
	// WhatsApp is the chat ID: "<digits>@c.us" for a person, "<id>@g.us" for a group.
	WhatsApp string `yaml:"whatsapp"`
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
}

// LogConfig controls logging output.
type LogConfig struct {
	// Level is the minimum log level: "trace", "debug", "info", "warn", "error".
	Level string `yaml:"level"`
	// Pretty enables human-readable log output instead of JSON.
	Pretty bool `yaml:"pretty"`
}

// AlertsConfig controls WhatsApp notifications for operational issues.
type AlertsConfig struct {
	// WhatsApp is the chat ID that receives alerts. Empty disables alerts.
	WhatsApp string `yaml:"whatsapp"`
	// CooldownMinutes is the minimum time between repeated alerts of the same type.
	CooldownMinutes int `yaml:"cooldown_minutes"`
}

var chatIDRegexp = regexp.MustCompile(`^(\d+(-\d+)?@(c|g)\.us|\d+@lid)$`)

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Garmin: GarminConfig{SessionDir: "./sessions"},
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
		},
		Alerts: AlertsConfig{CooldownMinutes: 30},
		Log:    LogConfig{Level: "info"},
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

	// Resolve relative session_dir against the config file's directory.
	if cfg.Garmin.SessionDir != "" && !filepath.IsAbs(cfg.Garmin.SessionDir) {
		cfg.Garmin.SessionDir = filepath.Join(filepath.Dir(path), cfg.Garmin.SessionDir)
	}
	cfg.normalize()
	return &cfg, nil
}

func (c *Config) normalize() {
	c.OpenWA.URL = strings.TrimRight(strings.TrimSpace(c.OpenWA.URL), "/")
	c.OpenWA.Session = strings.TrimSpace(c.OpenWA.Session)
	c.OpenWA.Webhook.URL = strings.TrimSpace(c.OpenWA.Webhook.URL)
	if c.OpenWA.Webhook.Path == "" {
		c.OpenWA.Webhook.Path = "/webhooks/openwa"
	}
	if !strings.HasPrefix(c.OpenWA.Webhook.Path, "/") {
		c.OpenWA.Webhook.Path = "/" + c.OpenWA.Webhook.Path
	}
	for i := range c.Mappings {
		c.Mappings[i].Garmin = normalizeGarminAddr(c.Mappings[i].Garmin)
		c.Mappings[i].WhatsApp = strings.TrimSpace(c.Mappings[i].WhatsApp)
	}
	c.Fallback.WhatsApp = strings.TrimSpace(c.Fallback.WhatsApp)
	c.Alerts.WhatsApp = strings.TrimSpace(c.Alerts.WhatsApp)
}

// Validate checks that required config fields are present and consistent.
func (c *Config) Validate() error {
	if c.Garmin.Phone == "" {
		return fmt.Errorf("garmin.phone is required")
	}
	if c.OpenWA.URL == "" {
		return fmt.Errorf("openwa.url is required")
	}
	if c.OpenWA.Session == "" {
		return fmt.Errorf("openwa.session is required (the session name or ID in OpenWA)")
	}
	if wh := c.OpenWA.Webhook; wh.Listen == "" {
		return fmt.Errorf("openwa.webhook.listen is required")
	} else if len(wh.Secret) < 16 {
		return fmt.Errorf("openwa.webhook.secret must be at least 16 characters")
	} else if wh.Register && wh.URL == "" {
		return fmt.Errorf("openwa.webhook.url is required when openwa.webhook.register is true")
	}
	if len(c.Mappings) == 0 && c.Fallback.WhatsApp == "" {
		return fmt.Errorf("configure at least one entry in mappings, or fallback.whatsapp")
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
	return nil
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
  # E.164 phone number registered with Garmin Messenger (the relay's own account).
  phone: "+4712345678"
  # Directory where the Garmin session token is stored.
  session_dir: "./sessions"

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

log:
  # level: trace | debug | info | warn | error
  level: "info"
  pretty: true

# Optional: WhatsApp alerts for operational issues (Garmin disconnected, session expired).
# alerts:
#   whatsapp: "4791234567@c.us"
#   cooldown_minutes: 30
`
