package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	gm "garmin-openwa-relay/internal/hermes"
	"garmin-openwa-relay/internal/relay"
)

// Version variables set at build time via -ldflags.
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

const defaultConfig = "config.yaml"

func main() {
	if len(os.Args) < 2 {
		cmdRun()
		return
	}
	switch os.Args[1] {
	case "init":
		cmdInit()
	case "login":
		cmdLogin()
	case "logout":
		cmdLogout()
	case "run":
		cmdRun()
	case "status":
		cmdStatus()
	case "test-whatsapp":
		cmdTestWhatsApp()
	case "healthcheck":
		cmdHealthcheck()
	case "version":
		fmt.Printf("garmin-openwa-relay %s (commit %s, built %s)\n", Version, Commit, BuildTime)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`garmin-openwa-relay — relay Garmin Messenger (inReach) to WhatsApp via OpenWA

Usage:
  garmin-openwa-relay <command> [flags]

Commands:
  init           Write an example config.yaml
  login          Authenticate with Garmin Messenger via SMS code
  logout         Remove the saved Garmin session
  run            Start the relay (default command)
  status         Check the Garmin session and the OpenWA session/webhook
  test-whatsapp  Send a test message to every mapped WhatsApp chat
  healthcheck    Exit 0 if the running relay reports healthy (for Docker)
  version        Print version information

Flags:
  -config <path>   Path to config file (default: config.yaml)
  -to <chatId>     (test-whatsapp) send only to this chat
  -url <url>       (healthcheck) health URL (default: from openwa.webhook.listen)
`)
}

// flagValue returns the value after -name/--name in os.Args[2:].
func flagValue(name, def string) string {
	args := os.Args[2:]
	for i, a := range args {
		if (a == "-"+name || a == "--"+name) && i+1 < len(args) {
			return args[i+1]
		}
	}
	return def
}

func loadConfig(validate bool) *relay.Config {
	path := flagValue("config", defaultConfig)
	cfg, err := relay.Load(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n\nRun 'garmin-openwa-relay init' to create one.\n", err)
		os.Exit(1)
	}
	if validate {
		if err := cfg.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
			os.Exit(1)
		}
	}
	setupLogger(cfg)
	return cfg
}

func sessionDir(cfg *relay.Config) string {
	if cfg.Garmin.SessionDir == "" {
		return "./sessions"
	}
	return cfg.Garmin.SessionDir
}

// setupLogger configures zerolog and slog from the log config.
func setupLogger(cfg *relay.Config) {
	level, err := zerolog.ParseLevel(cfg.Log.Level)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(level)
	if cfg.Log.Pretty {
		log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})
	}

	var slogLevel slog.Level
	switch cfg.Log.Level {
	case "trace":
		slogLevel = slog.Level(-8)
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: slogLevel}
	var h slog.Handler = slog.NewJSONHandler(os.Stderr, opts)
	if cfg.Log.Pretty {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(h))
}

func cmdInit() {
	path := flagValue("config", defaultConfig)
	if _, err := os.Stat(path); err == nil {
		fmt.Fprintf(os.Stderr, "Error: %s already exists. Remove it first or pass -config.\n", path)
		os.Exit(1)
	}
	if err := relay.WriteExample(path); err != nil {
		fmt.Fprintf(os.Stderr, "Error writing config: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Example config written to %s\n", path)
	fmt.Println("Edit the Garmin phone, the OpenWA URL/API key/session/webhook secret and the mappings, then run:")
	fmt.Println("  garmin-openwa-relay login")
}

func cmdLogin() {
	cfg := loadConfig(false)
	ctx := context.Background()
	scanner := bufio.NewScanner(os.Stdin)

	phone := cfg.Garmin.Phone
	if phone == "" {
		fmt.Print("Phone number (E.164, e.g. +4712345678): ")
		if !scanner.Scan() {
			os.Exit(1)
		}
		phone = strings.TrimSpace(scanner.Text())
	} else {
		fmt.Printf("Logging in as %s (from config)\n", phone)
	}

	dir := sessionDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating session directory: %v\n", err)
		os.Exit(1)
	}
	auth := gm.NewHermesAuth(gm.WithSessionDir(dir))

	fmt.Printf("Requesting SMS code for %s...\n", phone)
	otpReq, err := auth.RequestOTP(ctx, phone, "Garmin OpenWA Relay")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error requesting code: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("A 6-digit code has been sent to %s.\nEnter code: ", phone)
	if !scanner.Scan() {
		os.Exit(1)
	}
	if err := auth.ConfirmOTP(ctx, otpReq, strings.TrimSpace(scanner.Text())); err != nil {
		fmt.Fprintf(os.Stderr, "Error confirming code: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Login successful! Session saved to", dir)
	fmt.Println("Run 'garmin-openwa-relay run' to start relaying.")
}

func cmdLogout() {
	cfg := loadConfig(false)
	path := filepath.Join(sessionDir(cfg), "hermes_credentials.json")
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			fmt.Println("No active session found.")
			return
		}
		fmt.Fprintf(os.Stderr, "Error removing session: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Session removed. Run 'garmin-openwa-relay login' to re-authenticate.")
}

func cmdStatus() {
	cfg := loadConfig(false)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ok := true

	fmt.Print("Config ............ ")
	if err := cfg.Validate(); err != nil {
		fmt.Printf("FAIL\n  %v\n", err)
		ok = false
	} else {
		fmt.Println("OK")
	}

	fmt.Print("Garmin session .... ")
	auth := gm.NewHermesAuth(gm.WithSessionDir(sessionDir(cfg)))
	if err := auth.Resume(ctx); err != nil {
		fmt.Printf("FAIL\n  %v\n", err)
		ok = false
	} else if _, err := gm.NewHermesAPI(auth).GetConversations(ctx, gm.WithLimit(1)); err != nil {
		fmt.Printf("FAIL\n  %v\n", err)
		ok = false
	} else {
		fmt.Println("OK")
	}

	fmt.Print("OpenWA session .... ")
	ow := relay.NewOpenWA(cfg.OpenWA, slog.Default())
	if ready, detail, err := ow.Health(ctx); err != nil {
		fmt.Printf("FAIL\n  %v\n", err)
		ok = false
	} else if !ready {
		fmt.Printf("NOT READY\n  %s (pair it in the OpenWA dashboard)\n", detail)
		ok = false
	} else {
		fmt.Printf("OK\n  %s\n", detail)
	}

	fmt.Print("OpenWA webhook .... ")
	if hooks, err := ow.ListWebhooks(ctx); err != nil {
		fmt.Printf("FAIL\n  %v\n", err)
		ok = false
	} else {
		found := false
		for _, h := range hooks {
			if h.URL == cfg.OpenWA.Webhook.URL {
				found = true
				fmt.Printf("OK\n  %s active=%v events=%v\n", h.ID, h.Active, h.Events)
			}
		}
		if !found {
			fmt.Printf("NOT REGISTERED\n  no webhook for %s yet; 'run' registers it when openwa.webhook.register is true\n", cfg.OpenWA.Webhook.URL)
		}
	}

	fmt.Println("\nMappings:")
	for _, m := range cfg.Mappings {
		fmt.Printf("  %-20s %-24s <-> %s\n", m.Name, m.Garmin, m.WhatsApp)
	}
	if cfg.Fallback.WhatsApp != "" {
		fmt.Printf("  %-20s %-24s  -> %s\n", "(fallback)", "any other sender", cfg.Fallback.WhatsApp)
	}
	if !ok {
		os.Exit(1)
	}
}

func cmdTestWhatsApp() {
	cfg := loadConfig(true)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var chats []string
	if to := flagValue("to", ""); to != "" {
		chats = []string{to}
	} else {
		for _, m := range cfg.Mappings {
			chats = append(chats, m.WhatsApp)
		}
		if cfg.Fallback.WhatsApp != "" {
			chats = append(chats, cfg.Fallback.WhatsApp)
		}
	}

	ow := relay.NewOpenWA(cfg.OpenWA, slog.Default())
	failed := false
	seen := map[string]bool{}
	for _, chat := range chats {
		if seen[chat] {
			continue
		}
		seen[chat] = true
		fmt.Printf("Sending test message to %s ... ", chat)
		if _, err := ow.SendText(ctx, chat, "✅ garmin-openwa-relay test message. Garmin messages for this chat will appear here."); err != nil {
			fmt.Printf("FAIL\n  %v\n", err)
			failed = true
			continue
		}
		fmt.Println("OK")
	}
	if failed {
		os.Exit(1)
	}
}

func cmdRun() {
	cfg := loadConfig(true)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	r, err := relay.New(cfg, slog.Default())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating relay: %v\n", err)
		os.Exit(1)
	}
	if err := r.Resume(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error loading Garmin session: %v\n\nRun 'garmin-openwa-relay login' to authenticate.\n", err)
		os.Exit(1)
	}

	log.Info().Str("version", Version).Str("phone", cfg.Garmin.Phone).Int("mappings", len(cfg.Mappings)).
		Msg("Starting garmin-openwa-relay")

	err = r.Run(ctx)
	r.Stop()
	if err != nil {
		log.Error().Err(err).Msg("Relay exited with error")
		os.Exit(1)
	}
	log.Info().Msg("Shutdown complete")
}

// cmdHealthcheck queries the running relay's /healthz and exits 0 when it
// answers 200, 1 otherwise. It needs no network access beyond loopback.
func cmdHealthcheck() {
	url := flagValue("url", "")
	if url == "" {
		cfg, err := relay.Load(flagValue("config", defaultConfig))
		if err != nil {
			fmt.Fprintf(os.Stderr, "unhealthy: loading config: %v\n", err)
			os.Exit(1)
		}
		url = relay.HealthURL(cfg.OpenWA.Webhook.Listen)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	fmt.Print(string(body))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "unhealthy: HTTP %d\n", resp.StatusCode)
		os.Exit(1)
	}
}
