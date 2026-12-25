package main

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"garmin-openwa-relay/internal/relay"
)

// TestMain lets a test re-run this binary as the command itself, so the
// paths that end in os.Exit can be checked from a parent test.
func TestMain(m *testing.M) {
	if args := os.Getenv("RELAY_MAIN_ARGS"); args != "" {
		os.Args = append([]string{"garmin-openwa-relay"}, strings.Split(args, "|")...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runMain runs the command with args in a child process.
func runMain(t *testing.T, args ...string) (string, int) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self, "-test.run=^$")
	cmd.Env = append(os.Environ(), "RELAY_MAIN_ARGS="+strings.Join(args, "|"))
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return string(out), code
}

func withArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = append([]string{"garmin-openwa-relay"}, args...)
	t.Cleanup(func() { os.Args = old })
}

func TestFlagValue(t *testing.T) {
	withArgs(t, "run", "-config", "a.yaml", "--to", "1@c.us", "-dangling")
	assert.Equal(t, "a.yaml", flagValue("config", "x"))
	assert.Equal(t, "1@c.us", flagValue("to", ""))
	assert.Equal(t, "def", flagValue("dangling", "def"), "no value after the flag")
	assert.Equal(t, "def", flagValue("url", "def"))
}

func TestSessionDir(t *testing.T) {
	assert.Equal(t, "./sessions", sessionDir(&relay.Config{}))
	cfg := relay.Config{}
	cfg.Garmin.SessionDir = "/data/s"
	assert.Equal(t, "/data/s", sessionDir(&cfg))
}

func TestSetupLogger(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old); zerolog.SetGlobalLevel(zerolog.InfoLevel) })
	for _, tc := range []struct {
		level string
		slog  slog.Level
		zero  zerolog.Level
	}{
		{"trace", slog.Level(-8), zerolog.TraceLevel},
		{"DEBUG", slog.LevelDebug, zerolog.DebugLevel},
		{"warn", slog.LevelWarn, zerolog.WarnLevel},
		{"error", slog.LevelError, zerolog.ErrorLevel},
		{"info", slog.LevelInfo, zerolog.InfoLevel},
		{"bogus", slog.LevelInfo, zerolog.InfoLevel},
	} {
		cfg := relay.DefaultConfig()
		cfg.Log.Level = tc.level
		cfg.Log.Pretty = tc.level == "warn"
		setupLogger(&cfg)
		assert.True(t, slog.Default().Enabled(t.Context(), tc.slog), tc.level)
		if tc.slog < slog.LevelInfo {
			// Above that, info records still reach the admin page's buffer.
			assert.False(t, slog.Default().Enabled(t.Context(), tc.slog-1), tc.level)
		}
		assert.Equal(t, tc.zero, zerolog.GlobalLevel(), tc.level)
	}
}

func TestCmdInit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	withArgs(t, "init", "-config", path)
	cmdInit()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, relay.ExampleConfig, string(data))

	out, code := runMain(t, "init", "-config", path)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "already exists")
}

func TestCmdHealthcheck(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	t.Cleanup(ok.Close)
	withArgs(t, "healthcheck", "-url", ok.URL)
	cmdHealthcheck()

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	out, code := runMain(t, "healthcheck", "-url", down.URL)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "unhealthy: HTTP 503")

	out, code = runMain(t, "healthcheck", "-url", "http://127.0.0.1:1/healthz")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "unhealthy:")

	out, code = runMain(t, "healthcheck", "-config", filepath.Join(t.TempDir(), "missing.yaml"))
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "loading config")
}

func TestCommands(t *testing.T) {
	out, code := runMain(t, "version")
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "garmin-openwa-relay dev")

	out, code = runMain(t, "help")
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "Commands:")

	out, code = runMain(t, "frobnicate")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "Unknown command: frobnicate")

	missing := filepath.Join(t.TempDir(), "missing.yaml")
	out, code = runMain(t, "status", "-config", missing)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "Run 'garmin-openwa-relay init'")

	// A saved session for another account than garmin.phone fails the check.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	example := strings.Replace(relay.ExampleConfig, `"http://openwa:2785"`, `"http://127.0.0.1:1"`, 1)
	require.NoError(t, os.WriteFile(cfgPath, []byte(example), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sessions"), 0o700))
	enc := base64.RawURLEncoding.EncodeToString
	tok := enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"sub":"+4799999999"}`)) + ".sig"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sessions", "hermes_credentials.json"),
		[]byte(`{"access_token":"`+tok+`","refresh_token":"r","instance_id":"i","expires_at":9999999999}`), 0o600))
	out, code = runMain(t, "status", "-config", cfgPath)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "the saved session is for +4799999999, but garmin.phone is +4712345678")

	// An invalid config stops "run" when there is no admin page to fix it on.
	bad := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(bad, []byte("garmin:\n  phone: \"\"\n"), 0o600))
	out, code = runMain(t, "run", "-config", bad)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "garmin.phone is required")

	// With the admin page, its own settings are still checked up front.
	open := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(open, []byte("admin:\n  listen: \":0\"\n  disable_auth: true\n"), 0o600))
	out, code = runMain(t, "run", "-config", open)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "admin.allowed_hosts is required")
}

func TestBackupAndRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	path, file := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "backup.json")
	example := strings.Replace(relay.ExampleConfig, "replace-with-a-long-random-secret", "0123456789abcdef-secret", 1)
	require.NoError(t, os.WriteFile(path, []byte(example), 0o600))
	t.Setenv("RELAY_BACKUP_PASSPHRASE", "correct horse")

	out, code := runMain(t, "backup", "-config", path, "-out", file)
	require.Equal(t, 0, code, out)
	out, code = runMain(t, "backup", "-config", path, "-out", file)
	assert.Equal(t, 1, code, "an existing file is not overwritten")
	assert.Contains(t, out, "exists")

	restored := filepath.Join(dir, "new.yaml")
	out, code = runMain(t, "restore", "-config", restored, "-in", file)
	require.Equal(t, 0, code, out)
	data, err := os.ReadFile(restored)
	require.NoError(t, err)
	assert.Equal(t, example, string(data))

	_, code = runMain(t, "restore", "-config", restored)
	assert.Equal(t, 1, code)
}
