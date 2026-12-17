package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// writeExampleConfig writes the "init" example with a usable webhook secret
// and OpenWA URL, and returns its path.
func writeExampleConfig(t *testing.T, openwaURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	s := strings.Replace(ExampleConfig, `"http://openwa:2785"`, fmt.Sprintf("%q", openwaURL), 1)
	s = strings.Replace(s, "replace-with-a-long-random-secret", "0123456789abcdef-secret", 1)
	require.NoError(t, os.WriteFile(path, []byte(s), 0o600))
	return path
}

type adminClient struct {
	t        *testing.T
	h        http.Handler
	password string
	host     string
}

func (c adminClient) do(method, path string, body any, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(c.t, err)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Host = c.host
	if c.host == "" {
		req.Host = "127.0.0.1:8091"
	}
	if c.password != "" {
		req.SetBasicAuth("admin", c.password)
	}
	if method != http.MethodGet {
		req.Header.Set("X-Relay-Admin", "1")
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec
}

func TestAdminConfigRoundTripKeepsCommentsAndSecrets(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodGet, "/api/config", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		Config     map[string]any  `json:"config"`
		SecretsSet map[string]bool `json:"secrets_set"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.NotContains(t, rec.Body.String(), "0123456789abcdef-secret", "secrets are never sent to the page")
	assert.True(t, got.SecretsSet["openwa.webhook.secret"])
	assert.True(t, got.SecretsSet["openwa.api_key"])
	assert.False(t, got.SecretsSet["admin.password"])

	// Change a value and add a mapping; secrets come back blank.
	cfg := got.Config
	cfg["garmin"].(map[string]any)["phone"] = "+4799999999"
	cfg["mappings"] = append(cfg["mappings"].([]any), map[string]any{"name": "Mom", "garmin": "mom@example.com", "whatsapp": "+47 922 22 222"})
	rec = c.do(http.MethodPut, "/api/config", cfg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	text := string(data)
	assert.Contains(t, text, "# E.164 phone number registered with Garmin Messenger", "comments are kept")
	assert.Contains(t, text, `phone: "+4799999999"`, "quoting is kept")
	assert.Contains(t, text, "0123456789abcdef-secret", "blank secret keeps the stored one")
	assert.Contains(t, text, "replace-with-your-openwa-api-key")

	loaded, err := Load(path)
	require.NoError(t, err)
	require.NoError(t, loaded.Validate())
	require.Len(t, loaded.Mappings, 2)
	assert.Equal(t, "4792222222@c.us", loaded.Mappings[1].WhatsApp)
	assert.Equal(t, "+4799999999", loaded.Garmin.Phone)
}

func TestAdminConfigRejectsInvalidAndUnknown(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodPut, "/api/config", map[string]any{"garmin": map[string]any{"phone": ""}})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "garmin.phone is required")

	rec = c.do(http.MethodPut, "/api/config", map[string]any{"garmin": map[string]any{"phone": "+1", "nope": 1}})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a rejected save leaves the file alone")
}

func TestAdminGuard(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")

	t.Run("password", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{Password: "correct horse"}, "test", nil, discardLog())
		ok := adminClient{t: t, h: a.Handler(), password: "correct horse", host: "relay.example:8091"}
		assert.Equal(t, http.StatusOK, ok.do(http.MethodGet, "/api/logs", nil).Code)

		none := adminClient{t: t, h: a.Handler(), host: "relay.example:8091"}
		rec := none.do(http.MethodGet, "/api/logs", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Basic")
	})

	t.Run("writes need the custom header and same origin", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
		c := adminClient{t: t, h: a.Handler()}
		rec := c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Del("X-Relay-Admin") })
		assert.Equal(t, http.StatusForbidden, rec.Code)
		rec = c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		assert.Equal(t, http.StatusForbidden, rec.Code)
		rec = c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:8091") })
		assert.Equal(t, http.StatusAccepted, rec.Code)
		select {
		case <-a.RestartRequested():
		default:
			t.Fatal("restart was not requested")
		}
	})

	t.Run("no password only answers to localhost", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
		rebound := adminClient{t: t, h: a.Handler(), host: "attacker.example:8091"}
		assert.Equal(t, http.StatusForbidden, rebound.do(http.MethodGet, "/api/config", nil).Code)
		local := adminClient{t: t, h: a.Handler(), host: "localhost:8091"}
		assert.Equal(t, http.StatusOK, local.do(http.MethodGet, "/", nil).Code)
	})
}

func TestAdminStatusProbesOpenWA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sessions":
			fmt.Fprintf(w, `[{"id": %q, "name": "my-session", "status": "ready"}]`, testSessionID)
		case "/api/sessions/" + testSessionID:
			fmt.Fprintf(w, `{"id": %q, "name": "my-session", "status": "ready", "phone": "4790000000"}`, testSessionID)
		case "/api/sessions/" + testSessionID + "/webhooks":
			fmt.Fprint(w, `[{"id": "wh1", "url": "http://relay:8090/webhooks/openwa", "active": true}]`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	path := writeExampleConfig(t, srv.URL)
	a := NewAdmin(path, AdminConfig{}, "v1", nil, discardLog())
	a.SetStopped(errors.New("loading Garmin session: no credentials"))
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodGet, "/api/status", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var st adminStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
	assert.Equal(t, "stopped", st.State)
	assert.Contains(t, st.Error, "no credentials")
	assert.Empty(t, st.ConfigError)
	assert.False(t, st.Garmin.SessionSaved)
	require.NotNil(t, st.OpenWA.Probe)
	assert.True(t, st.OpenWA.Probe.Ready)
	assert.Equal(t, "registered", st.OpenWA.Probe.Webhook)
	assert.Equal(t, "wh1", st.OpenWA.Probe.WebhookID)
	require.Len(t, st.Mappings, 1)
}

type fakeLogin struct{ confirmed string }

func (f *fakeLogin) RequestOTP(_ context.Context, phone, _ string) (*gm.OtpRequest, error) {
	return &gm.OtpRequest{RequestID: "r1", PhoneNumber: phone}, nil
}

func (f *fakeLogin) ConfirmOTP(_ context.Context, req *gm.OtpRequest, code string) error {
	if code != "123456" {
		return errors.New("wrong code")
	}
	f.confirmed = req.PhoneNumber
	return nil
}

func TestAdminGarminLogin(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	fl := &fakeLogin{}
	a.newAuth = func(string) garminLogin { return fl }
	c := adminClient{t: t, h: a.Handler()}

	assert.Equal(t, http.StatusConflict, c.do(http.MethodPost, "/api/garmin/login/confirm", map[string]string{"code": "123456"}).Code)

	rec := c.do(http.MethodPost, "/api/garmin/login/request", map[string]string{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "+4712345678", "defaults to garmin.phone")

	assert.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/api/garmin/login/confirm", map[string]string{"code": "000000"}).Code)
	rec = c.do(http.MethodPost, "/api/garmin/login/confirm", map[string]string{"code": "123456"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "+4712345678", fl.confirmed)
	select {
	case <-a.RestartRequested():
	default:
		t.Fatal("login should restart the relay")
	}
}

func TestMergeNodeSequences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("# top\nroutes: [] # none yet\nlog:\n  level: \"info\" # how much\n"), 0o600))
	cfg := DefaultConfig()
	cfg.Routes = []Route{{Name: "Fam", Garmin: []string{"a@b.c"}, WhatsApp: []string{"1@c.us"}}}
	cfg.Log.Level = "debug"
	require.NoError(t, writeConfigPreserving(path, cfg))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	text := string(data)
	assert.Contains(t, text, "# top")
	assert.Contains(t, text, `level: "debug" # how much`)
	assert.Contains(t, text, "- name: Fam")
	back, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, cfg.Routes, back.Routes)
}

func TestLogBuffer(t *testing.T) {
	buf := NewLogBuffer(3)
	log := slog.New(buf.Handler(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.Debug("hidden", "token", "x")
	l := log.With("chat", "1@c.us").WithGroup("g")
	for i := range 4 {
		l.Info("msg", "n", i)
	}
	got := buf.Entries()
	require.Len(t, got, 3)
	assert.Equal(t, "chat=1@c.us g.n=1", got[0].Attrs)
	assert.Equal(t, "chat=1@c.us g.n=3", got[2].Attrs)
	for _, e := range got {
		assert.NotEqual(t, "hidden", e.Message)
	}
}

func TestAdminValidation(t *testing.T) {
	cfg, err := Load(writeExampleConfig(t, "http://openwa:2785"))
	require.NoError(t, err)
	cfg.Admin = AdminConfig{Listen: "127.0.0.1:8091"}
	assert.NoError(t, cfg.Validate())
	cfg.Admin = AdminConfig{Listen: ":8091"}
	assert.ErrorContains(t, cfg.Validate(), "admin.password")
	cfg.Admin = AdminConfig{Listen: ":8091", Password: "long enough"}
	assert.NoError(t, cfg.Validate())
	cfg.Admin = AdminConfig{Listen: "8091"}
	assert.ErrorContains(t, cfg.Validate(), "host:port")
}

func TestAdminConfigHeadersHiddenAndKept(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	getCfg := func() map[string]any {
		rec := c.do(http.MethodGet, "/api/config", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "tok-123", "header values are never sent to the page")
		var got struct {
			Config map[string]any `json:"config"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		return got.Config
	}

	cfg := getCfg()
	cfg["openwa"].(map[string]any)["headers"] = []any{map[string]any{"name": "X-Proxy-Token", "value": "tok-123"}}
	cfg["openwa"].(map[string]any)["webhook"].(map[string]any)["headers"] = []any{map[string]any{"name": "Authorization", "value": "tok-123-wh"}}
	rec := c.do(http.MethodPut, "/api/config", cfg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Saved again with the value blank (as the page sends it): it is kept.
	cfg = getCfg()
	hs := cfg["openwa"].(map[string]any)["headers"].([]any)
	require.Len(t, hs, 1)
	assert.Equal(t, "X-Proxy-Token", hs[0].(map[string]any)["name"])
	assert.Equal(t, "", hs[0].(map[string]any)["value"])
	rec = c.do(http.MethodPut, "/api/config", cfg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	loaded, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, []Header{{Name: "X-Proxy-Token", Value: "tok-123"}}, loaded.OpenWA.Headers)
	assert.Equal(t, []Header{{Name: "Authorization", Value: "tok-123-wh"}}, loaded.OpenWA.Webhook.Headers)

	// A new header without a value is refused.
	hs = append(hs, map[string]any{"name": "X-Other", "value": ""})
	cfg["openwa"].(map[string]any)["headers"] = hs
	rec = c.do(http.MethodPut, "/api/config", cfg)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "X-Other needs a value")
}

func TestHeaderValidation(t *testing.T) {
	cfg, err := Load(writeExampleConfig(t, "http://openwa:2785"))
	require.NoError(t, err)
	for _, tc := range []struct {
		h   Header
		err string
	}{
		{Header{"X-Ok", "v"}, ""},
		{Header{"Bad Name", "v"}, "not a valid header name"},
		{Header{"host", "v"}, "Host cannot be configured"},
		{Header{"X-Ok", ""}, "needs a value"},
		{Header{"X-Ok", "a\nb"}, "line break"},
	} {
		cfg.OpenWA.Headers = []Header{tc.h}
		if tc.err == "" {
			assert.NoError(t, cfg.Validate())
		} else {
			assert.ErrorContains(t, cfg.Validate(), tc.err)
		}
	}
	cfg.OpenWA.Headers = []Header{{"X-A", "1"}, {"x-a", "2"}}
	assert.ErrorContains(t, cfg.Validate(), "listed twice")

	cfg.OpenWA.Headers = nil
	cfg.OpenWA.Webhook.Headers = []Header{{"Authorization", "Bearer x"}}
	assert.NoError(t, cfg.Validate())
	cfg.OpenWA.Webhook.Headers = []Header{{"X-OpenWA-Event", "x"}}
	assert.ErrorContains(t, cfg.Validate(), "openwa.webhook.headers: X-Openwa-Event cannot be configured")
	cfg.OpenWA.Webhook.Headers = []Header{{"Authorization", "Bearer x"}}
	cfg.OpenWA.Webhook.Register = false
	assert.ErrorContains(t, cfg.Validate(), "turn on openwa.webhook.register")
}
