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
	"slices"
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

// recentLogs keeps the latest log records for the admin page.
var recentLogs = relay.NewLogBuffer(300)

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
	case "plan-login":
		cmdPlanLogin()
	case "plan":
		cmdPlan()
	case "backup":
		cmdBackup()
	case "restore":
		cmdRestore()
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
  plan-login     Log in the plan account (plan.phone) via SMS code, in its own session
  plan           Show the inReach service plan of the plan account
  backup         Write a backup of the config, with its secrets if you set a passphrase
  restore        Restore the config from a backup file (-in)
  run            Start the relay (default command)
  status         Check the Garmin session and the OpenWA session/webhook
  test-whatsapp  Send a test message to every mapped WhatsApp chat
  healthcheck    Exit 0 if the running relay reports healthy (for Docker)
  version        Print version information

Flags:
  -config <path>   Path to config file (default: config.yaml)
  -to <chatId>     (test-whatsapp) send only to this chat
  -out <path>      (backup) file to write (default: a dated file next to the config)
  -in <path>       (restore) backup file to read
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
	name := strings.ToLower(strings.TrimSpace(cfg.Log.Level))
	level, err := zerolog.ParseLevel(name)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(level)
	if cfg.Log.Pretty {
		log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})
	}

	var slogLevel slog.Level
	switch name {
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
	slog.SetDefault(slog.New(recentLogs.Handler(h)))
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

// backupPassphrase returns RELAY_BACKUP_PASSPHRASE, or asks for one.
func backupPassphrase(prompt string) string {
	if p, ok := os.LookupEnv("RELAY_BACKUP_PASSPHRASE"); ok {
		return p
	}
	fmt.Print(prompt)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Scan()
	return scanner.Text() // as typed: the admin page does not trim it either
}

func cmdBackup() {
	path := flagValue("config", defaultConfig)
	b, err := relay.BackupConfig(path, backupPassphrase("Passphrase (shown as you type; empty = readable backup without secrets): "))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	out := flagValue("out", filepath.Join(filepath.Dir(path), b.Filename))
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // never overwrites
	if err == nil {
		_, err = f.WriteString(b.Content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error writing the backup: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Backup written to", out)
	if b.Encrypted {
		fmt.Println("It holds the secrets, encrypted. Without the passphrase it cannot be restored.")
	} else {
		fmt.Println("Secrets are left out: restoring it needs a config with the secrets in place.")
	}
}

func cmdRestore() {
	path := flagValue("config", defaultConfig)
	in := flagValue("in", "")
	if in == "" {
		fmt.Fprintln(os.Stderr, "Name the backup file: garmin-openwa-relay restore -in <path>")
		os.Exit(1)
	}
	data, err := os.ReadFile(in)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	pass := ""
	if relay.BackupEncrypted(data) {
		pass = backupPassphrase("Passphrase of the backup (shown as you type): ")
	}
	previous, err := relay.RestoreConfig(path, data, pass)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Config restored to", path)
	if previous != "" {
		fmt.Println("The config it replaced is kept as", previous)
	}
	fmt.Println("Restart the relay to apply it. On a new machine, run 'garmin-openwa-relay login' first.")
}

func cmdLogin() {
	cfg := loadConfig(false)
	ctx := context.Background()
	scanner := bufio.NewScanner(os.Stdin)

	phone := cfg.Garmin.Phone
	if phone == "" {
		fmt.Print("Phone number, with + and country code (e.g. +32470123456): ")
		if !scanner.Scan() {
			os.Exit(1)
		}
		phone = relay.NormalizePhone(scanner.Text())
	} else {
		fmt.Printf("Logging in as %s (from config)\n", phone)
	}
	if err := relay.CheckPhone("phone", phone); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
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

// cmdPlanLogin logs in plan.phone into plan.session_dir. It never touches the
// relay's own session in garmin.session_dir.
func cmdPlanLogin() {
	cfg := loadConfig(false)
	if cfg.Plan.Phone == "" {
		fmt.Fprintln(os.Stderr, "plan.phone is not set in the config")
		os.Exit(1)
	}
	if err := cfg.CheckPlanConfig(); err != nil {
		fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
		os.Exit(1)
	}
	ctx := context.Background()
	dir := cfg.Plan.SessionDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating session directory: %v\n", err)
		os.Exit(1)
	}
	auth := gm.NewHermesAuth(gm.WithSessionDir(dir))
	fmt.Printf("Requesting SMS code for %s (plan account)...\n", cfg.Plan.Phone)
	otpReq, err := auth.RequestOTP(ctx, cfg.Plan.Phone, "Garmin OpenWA Relay (plan)")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error requesting code: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("A 6-digit code has been sent to %s.\nEnter code: ", cfg.Plan.Phone)
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		os.Exit(1)
	}
	if err := auth.ConfirmOTP(ctx, otpReq, strings.TrimSpace(scanner.Text())); err != nil {
		fmt.Fprintf(os.Stderr, "Error confirming code: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Plan login successful! Session saved to", dir)
	fmt.Println("Run 'garmin-openwa-relay plan' to see the plan.")
}

// cmdPlan prints the service plan of the plan account.
func cmdPlan() {
	cfg := loadConfig(false)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := relay.CheckPlan(ctx, cfg, slog.Default())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
		os.Exit(1)
	}
	if !st.Configured {
		fmt.Println("No plan account: set plan.phone in the config.")
		return
	}
	fmt.Println("Plan account ...", st.Phone)
	if st.Error != "" {
		fmt.Println("FAIL\n ", st.Error)
		os.Exit(1)
	}
	if len(st.Devices) == 0 {
		fmt.Println("No inReach device on this account.")
	}
	for _, d := range st.Devices {
		state := d.Status
		if d.Suspended {
			state += ", suspended"
		}
		if d.SOSOnly {
			state += ", SOS only"
		}
		fmt.Printf("%s IMEI %s ... %s\n", d.Type, d.IMEI, state)
	}
	if v, ok := st.Capabilities["PREMIUM_MESSAGING"]; ok {
		fmt.Println("Premium messaging ...", map[bool]string{true: "yes", false: "no"}[v])
	}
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
	} else if p := auth.Phone(); p != "" && !relay.SamePhone(p, cfg.Garmin.Phone) {
		fmt.Printf("FAIL\n  the saved session is for %s, but garmin.phone is %s: run 'garmin-openwa-relay login'\n", p, cfg.Garmin.Phone)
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
	if len(cfg.Routes) > 0 {
		fmt.Println("\nRoutes (by recipient; replies go back to the sender):")
		for _, rt := range cfg.Routes {
			fmt.Printf("  %-20s %-24s  -> %s\n", rt.Name, strings.Join(rt.Garmin, ", "), strings.Join(rt.WhatsApp, ", "))
		}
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
		for _, rt := range cfg.Routes {
			for _, w := range rt.WhatsApp {
				if !slices.Contains(chats, w) {
					chats = append(chats, w)
				}
			}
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
	path := flagValue("config", defaultConfig)
	cfg := loadConfig(false)
	if cfg.Admin.Listen != "" {
		// The Logs tab shows the records from before a restart too.
		if err := recentLogs.Persist(filepath.Join(sessionDir(cfg), "recent_logs.jsonl")); err != nil {
			slog.Warn("Could not keep the logs for the admin page on disk", "error", err)
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Without the admin page the relay runs once, as before. With it, the
	// page stays up across restarts and failed starts, so the config can be
	// fixed and Garmin logged in from the browser.
	if cfg.Admin.Listen == "" {
		if err := cfg.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
			os.Exit(1)
		}
		if err := runRelay(ctx, cfg, nil); err != nil {
			if ctx.Err() == nil {
				relay.ReportFailure(cfg, err, slog.Default())
			}
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		log.Info().Msg("Shutdown complete")
		return
	}

	if err := cfg.Admin.Check(); err != nil {
		fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
		os.Exit(1)
	}
	admin := relay.NewAdmin(path, cfg.Admin, Version, recentLogs, slog.Default())
	if err := admin.Start(ctx, cfg.Admin.Listen); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// failures counts the starts in a row that ended in a passing error
	// (OpenWA or Garmin unreachable), to space out the retries.
	failures := 0
	for ctx.Err() == nil {
		admin.SetStarting()
		startedAt := time.Now()
		runCtx, stopRun := context.WithCancel(ctx)
		done := make(chan error, 1)
		var used *relay.Config // set before done, once the config is valid
		go func() {
			cfg, err := relay.Load(path)
			if err == nil {
				err = cfg.Validate()
			}
			if err != nil {
				done <- fmt.Errorf("config: %w", err)
				return
			}
			used = cfg
			done <- runRelay(runCtx, cfg, admin)
		}()

		var err error
		restart, paused := false, false
		select {
		case err = <-done:
		case <-admin.RestartRequested():
			restart = true
			stopRun()
			err = <-done
		case <-admin.StopRequested():
			paused = true
			stopRun()
			err = <-done
		}
		stopRun()
		if ctx.Err() != nil {
			break
		}
		if restart {
			failures = 0
			slog.Info("Restarting the relay")
			continue
		}
		reported := paused || err == nil || used == nil || relay.ReportFailure(used, err, slog.Default())
		if !paused && relay.Transient(err) {
			// A relay that ran a while before failing starts the count over.
			if time.Since(startedAt) > retryResetAfter {
				failures = 0
			}
			wait := relay.RetryDelay(failures)
			failures++
			slog.Warn("Relay stopped on an error that may pass; retrying", "in", wait.String(), "attempt", failures, "error", err)
			admin.SetRetrying(err, time.Now().Add(wait))
			switch waitRetry(ctx, admin, wait) {
			case retryNow:
				slog.Info("Retrying the relay")
				continue
			case retryCancelled:
				continue // the loop condition sees ctx
			}
			paused, reported = true, true // stopped from the page while waiting
		}
		if paused && used != nil {
			relay.ForgetFailures(used, slog.Default())
		}
		failures = 0
		switch {
		case paused:
			slog.Info("Relay stopped from the admin page; start it again there")
			admin.SetPaused()
		case err != nil:
			slog.Error("Relay stopped; fix it on the admin page, then restart", "error", err)
			admin.SetStopped(err)
		default:
			slog.Warn("Relay stopped; restart it from the admin page")
			admin.SetStopped(nil)
		}
		for waiting := true; waiting; {
			var again <-chan time.Time // tries an alert that did not go out again
			if !reported {
				again = time.After(time.Minute)
			}
			select {
			case <-ctx.Done():
				waiting = false
			case <-admin.RestartRequested():
				slog.Info("Starting the relay")
				waiting = false
			case <-again:
				reported = relay.ReportFailure(used, err, slog.Default())
			}
		}
	}
	log.Info().Msg("Shutdown complete")
}

// retryResetAfter is how long a relay must run for its failure to count as
// the first in a row again.
const retryResetAfter = 5 * time.Minute

type retryOutcome int

const (
	retryNow       retryOutcome = iota // the wait is over, or the page asked to start
	retryStopped                       // the page asked to stop
	retryCancelled                     // shutting down
)

// waitRetry waits d before the relay is started again.
func waitRetry(ctx context.Context, admin *relay.Admin, d time.Duration) retryOutcome {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return retryCancelled
	case <-t.C:
		return retryNow
	case <-admin.RestartRequested():
		return retryNow
	case <-admin.StopRequested():
		return retryStopped
	}
}

// runRelay starts one relay with cfg and blocks until ctx is cancelled or the
// relay fails. admin, if not nil, is told when the relay is running.
func runRelay(ctx context.Context, cfg *relay.Config, admin *relay.Admin) error {
	r, err := relay.New(cfg, slog.Default())
	if err != nil {
		return fmt.Errorf("creating relay: %w", err)
	}
	if err := r.Resume(ctx); err != nil {
		return fmt.Errorf("loading Garmin session: %w\n\nRun 'garmin-openwa-relay login' (or log in on the admin page) to authenticate", err)
	}

	slog.Info("Starting garmin-openwa-relay", "version", Version, "phone", cfg.Garmin.Phone,
		"mappings", len(cfg.Mappings), "routes", len(cfg.Routes))
	if admin != nil {
		admin.SetRunning(r)
	}
	err = r.Run(ctx)
	r.Stop()
	if err != nil {
		// A passing failure is logged where the retry is decided.
		if !relay.Transient(err) {
			slog.Error("Relay exited with error", "error", err)
		}
		return err
	}
	return nil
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
