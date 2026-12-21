package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

// fakeGateway answers the OpenWA routes the admin page uses.
func fakeGateway(t *testing.T, sendStatus int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/sessions":
			fmt.Fprintf(w, `[{"id": %q, "name": "my-session", "status": "ready"}]`, testSessionID)
		case r.URL.Path == "/api/sessions/"+testSessionID:
			fmt.Fprintf(w, `{"id": %q, "name": "my-session", "status": "ready"}`, testSessionID)
		case strings.HasSuffix(r.URL.Path, "/messages/send-text"):
			w.WriteHeader(sendStatus)
			if sendStatus == http.StatusOK {
				fmt.Fprint(w, `{"messageId": "m-1"}`)
			} else {
				fmt.Fprint(w, `{"statusCode": 500, "message": "engine down"}`)
			}
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAdminStartServesAndStops(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "v-test", nil, discardLog())

	// Grab a free port, then let Start listen on it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, a.Start(ctx, addr))
	resp, err := http.Get("http://" + addr + "/")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "<html")
	assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"), "pages are revalidated after an upgrade")

	assert.Error(t, a.Start(ctx, addr), "the port is taken")
	cancel()
	require.Eventually(t, func() bool {
		_, err := http.Get("http://" + addr + "/")
		return err != nil
	}, 5*time.Second, 50*time.Millisecond, "the server stops with its context")
}

func TestAdminStatusLifecycle(t *testing.T) {
	gw := fakeGateway(t, http.StatusOK)
	path := writeExampleConfig(t, gw.URL)
	a := NewAdmin(path, AdminConfig{}, "v-test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	status := func() adminStatus {
		rec := c.do(http.MethodGet, "/api/status?refresh=1", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var st adminStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		return st
	}

	a.SetStarting()
	assert.Equal(t, "starting", status().State)

	a.SetRetrying(errors.New("openwa unreachable"), time.Now().Add(30*time.Second))
	st := status()
	assert.Equal(t, "retrying", st.State)
	assert.Equal(t, "openwa unreachable", st.Error)
	require.NotNil(t, st.RetryInSeconds)
	assert.InDelta(t, 30, *st.RetryInSeconds, 2)
	// A retrying relay can be stopped from the page.
	assert.Equal(t, http.StatusAccepted, c.do(http.MethodPost, "/api/stop", nil).Code)

	a.SetStopped(errors.New("boom"))
	st = status()
	assert.Equal(t, "stopped", st.State)
	assert.Equal(t, "boom", st.Error)
	assert.Nil(t, st.RetryInSeconds)

	cfg, err := Load(path)
	require.NoError(t, err)
	rl, _, _ := testRelay(t, *cfg)
	rl.stats.garminToWA(true)
	rl.stats.garminToWA(false)
	rl.stats.waToGarmin(true)
	rl.stats.waToGarmin(false)
	rl.health.setConnected(true)
	a.SetRunning(rl)
	st = status()
	assert.Equal(t, "running", st.State)
	require.NotNil(t, st.Relay)
	assert.True(t, st.Relay.GarminConnected)
	assert.Equal(t, "ok", st.Relay.Health)
	assert.Equal(t, 1, st.Relay.Traffic.GarminToWhatsApp)
	assert.Equal(t, 1, st.Relay.Traffic.GarminToWhatsAppFails)
	assert.Equal(t, 1, st.Relay.Traffic.WhatsAppToGarmin)
	assert.Equal(t, 1, st.Relay.Traffic.WhatsAppToGarminFails)
	assert.NotNil(t, st.Relay.Traffic.LastGarminToWhatsApp)
	assert.False(t, st.RestartNeeded)

	// A save after the relay started asks for a restart.
	rec := c.do(http.MethodGet, "/api/config", nil)
	var got struct {
		Config map[string]any `json:"config"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, http.StatusOK, c.do(http.MethodPut, "/api/config", got.Config).Code)
	assert.True(t, status().RestartNeeded)

	// A broken config file is reported, not fatal.
	a.SetStopped(nil)
	require.NoError(t, os.WriteFile(path, []byte("garmin: ["), 0o600))
	assert.NotEmpty(t, status().ConfigError)
}

func TestAdminTestWhatsApp(t *testing.T) {
	gw := fakeGateway(t, http.StatusOK)
	a := NewAdmin(writeExampleConfig(t, gw.URL), AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodPost, "/api/test-whatsapp", map[string]string{"chat": "not a chat"})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = c.do(http.MethodPost, "/api/test-whatsapp", map[string]string{"chat": "+47 912 34 567"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"chat":"4791234567@c.us"`)
	assert.Contains(t, rec.Body.String(), `"message_id":"m-1"`)

	bad := fakeGateway(t, http.StatusInternalServerError)
	a = NewAdmin(writeExampleConfig(t, bad.URL), AdminConfig{}, "test", nil, discardLog())
	c = adminClient{t: t, h: a.Handler()}
	rec = c.do(http.MethodPost, "/api/test-whatsapp", map[string]string{"chat": "4791234567@c.us"})
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "engine down")
}

func TestAdminLoginRefusesOtherPhone(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	fl := &fakeLogin{}
	a.newAuth = func(string) garminLogin { return fl }
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodPost, "/api/garmin/login/request", map[string]string{"phone": "+4799999999"})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "change garmin.phone")

	// The same number in another spelling is fine.
	rec = c.do(http.MethodPost, "/api/garmin/login/request", map[string]string{"phone": "+47 12 34 56 78"})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestAdminLogsEndpoint(t *testing.T) {
	logs := NewLogBuffer(10)
	log := slog.New(logs.Handler(slog.NewTextHandler(io.Discard, nil)))
	log.Info("hello", "who", "world")
	a := NewAdmin(writeExampleConfig(t, "http://openwa:2785"), AdminConfig{}, "test", logs, discardLog())
	c := adminClient{t: t, h: a.Handler()}
	rec := c.do(http.MethodGet, "/api/logs", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "who=world")

	a = NewAdmin(writeExampleConfig(t, "http://openwa:2785"), AdminConfig{}, "test", nil, discardLog())
	rec = adminClient{t: t, h: a.Handler()}.do(http.MethodGet, "/api/logs", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "no buffer is an empty list")
}

func TestLogBufferFormatting(t *testing.T) {
	assert.Len(t, NewLogBuffer(0).entries, 1, "size is at least one")

	b := NewLogBuffer(5)
	log := slog.New(b.Handler(slog.NewTextHandler(io.Discard, nil)))
	log.With("svc", "relay").WithGroup("req").Info("done",
		"path", "/x", "note", "two words",
		slog.Group("user", "id", 7), slog.Group("", "flat", true), slog.Attr{})
	log.Debug("dropped below info")
	es := b.Entries()
	require.Len(t, es, 1)
	assert.Equal(t, "done", es[0].Message)
	assert.Equal(t, `svc=relay req.path=/x req.note="two words" req.user.id=7 req.flat=true`, es[0].Attrs)
}

func TestOpenWAErrorAndHelpers(t *testing.T) {
	e := &OpenWAError{Method: "GET", Path: "/api/x", Status: 404, Code: "NOT_FOUND", Msg: "nope"}
	assert.Equal(t, "OpenWA GET /api/x: HTTP 404 NOT_FOUND: nope", e.Error())
	assert.Equal(t, "OpenWA GET /api/x: HTTP 500", (&OpenWAError{Method: "GET", Path: "/api/x", Status: 500}).Error())
	assert.Equal(t, "abc", truncate("abc", 5))
	assert.Equal(t, "ab…", truncate("abc", 2))
}

func TestDeleteWebhook(t *testing.T) {
	var got string
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	})
	require.NoError(t, ow.DeleteWebhook(context.Background(), "wh 1"))
	assert.Equal(t, "DELETE /api/sessions/"+testSessionID+"/webhooks/wh 1", got)
}

func TestRedirectDropsCredentialsOnOtherHost(t *testing.T) {
	var other http.Header
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id": %q, "status": "ready"}`, testSessionID)
	}))
	t.Cleanup(elsewhere.Close)
	// Same server, other host name: 127.0.0.1 vs localhost.
	elsewhereURL := strings.Replace(elsewhere.URL, "127.0.0.1", "localhost", 1)

	var sameHost http.Header
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sessions/" + testSessionID:
			http.Redirect(w, r, "/moved", http.StatusFound)
		case "/moved":
			sameHost = r.Header.Clone()
			http.Redirect(w, r, elsewhereURL+"/login", http.StatusFound)
		}
	}))
	t.Cleanup(gw.Close)

	ow := NewOpenWA(OpenWAConfig{URL: gw.URL, APIKey: "k3y", Session: testSessionID,
		Headers: []Header{{Name: "CF-Access-Client-Secret", Value: "shh"}}}, discardLog())
	_, err := ow.GetSession(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "k3y", sameHost.Get("X-API-Key"), "kept on the same host")
	assert.Equal(t, "shh", sameHost.Get("CF-Access-Client-Secret"))
	require.NotNil(t, other)
	assert.Empty(t, other.Get("X-API-Key"), "dropped on another host")
	assert.Empty(t, other.Get("CF-Access-Client-Secret"))
	assert.Equal(t, "application/json", other.Get("Accept"))

	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(loop.Close)
	_, err = NewOpenWA(OpenWAConfig{URL: loop.URL, Session: testSessionID}, discardLog()).GetSession(context.Background())
	assert.ErrorContains(t, err, "stopped after 10 redirects")
}

func TestEnsureWebhookOlderGatewayWithoutHeaders(t *testing.T) {
	var puts []map[string]any
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `[{"id": "wh-1", "url": "http://relay:8090/hook"}]`)
		case http.MethodPut:
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			puts = append(puts, body)
			if _, ok := body["headers"]; ok {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"statusCode": 400, "message": ["property headers should not exist"]}`)
				return
			}
			fmt.Fprint(w, `{"id": "wh-1"}`)
		}
	})
	id, created, err := ow.EnsureWebhook(context.Background(), "http://relay:8090/hook", "0123456789abcdef", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "wh-1", id)
	assert.False(t, created)
	require.Len(t, puts, 2, "retried without the headers field")

	// With headers configured the refusal is reported, not hidden.
	puts = nil
	_, _, err = ow.EnsureWebhook(context.Background(), "http://relay:8090/hook", "0123456789abcdef", nil,
		[]Header{{Name: "Authorization", Value: "x"}})
	assert.ErrorContains(t, err, "headers should not exist")
	assert.Len(t, puts, 1)
}

func TestConfigHelpers(t *testing.T) {
	for listen, want := range map[string]bool{
		"127.0.0.1:8091": true, "localhost:8091": true, "[::1]:8091": true,
		":8091": false, "0.0.0.0:8091": false, "relay:8091": false, "8091": false,
	} {
		assert.Equal(t, want, IsLoopbackListen(listen), listen)
	}
	for name, want := range map[string]bool{
		"Content-Type": true, "User-Agent": true, "Upgrade": true, "X-Openwa-Event": true,
		"Authorization": false, "Cf-Access-Client-Id": false,
	} {
		assert.Equal(t, want, webhookReserved(name), name)
	}
	assert.False(t, isDigits(""))

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, WriteExample(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, ExampleConfig, string(data))
}

type failingLogin struct{ fakeLogin }

func (*failingLogin) RequestOTP(context.Context, string, string) (*gm.OtpRequest, error) {
	return nil, errors.New("garmin says no")
}

func TestAdminRejectsBadRequests(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}
	raw := func(method, p, body string) int {
		return c.do(method, p, nil, func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(body))
			r.ContentLength = int64(len(body))
		}).Code
	}
	for _, p := range []string{"/api/garmin/login/request", "/api/garmin/login/confirm", "/api/test-whatsapp"} {
		assert.Equal(t, http.StatusBadRequest, raw(http.MethodPost, p, "{"), p)
	}
	assert.Equal(t, http.StatusBadRequest, raw(http.MethodPut, "/api/config", "{"))
	assert.Equal(t, http.StatusBadRequest, raw(http.MethodPut, "/api/config", `{"garmin": "not a map"}`))

	a.newAuth = func(string) garminLogin { return &failingLogin{} }
	rec := c.do(http.MethodPost, "/api/garmin/login/request", map[string]string{})
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "garmin says no")

	// Without a readable config file, nothing works but nothing crashes.
	require.NoError(t, os.Remove(path))
	assert.Equal(t, http.StatusInternalServerError, c.do(http.MethodGet, "/api/config", nil).Code)
	assert.Equal(t, http.StatusInternalServerError, c.do(http.MethodPut, "/api/config", map[string]any{}).Code)
	assert.Equal(t, http.StatusInternalServerError, c.do(http.MethodPost, "/api/garmin/login/request", map[string]string{}).Code)
	assert.Equal(t, http.StatusInternalServerError, c.do(http.MethodPost, "/api/test-whatsapp", map[string]string{"chat": "4791234567@c.us"}).Code)
	assert.Equal(t, http.StatusOK, c.do(http.MethodGet, "/api/status", nil).Code)
}

func TestAdminProbeReportsAndCaches(t *testing.T) {
	var sessionCalls int
	hooksFail := true
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/sessions":
			fmt.Fprintf(w, `[{"id": %q, "name": "my-session", "status": "ready"}]`, testSessionID)
		case strings.HasSuffix(r.URL.Path, "/webhooks"):
			if hooksFail {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"statusCode": 403, "message": "viewer key"}`)
				return
			}
			fmt.Fprint(w, `[{"id": "wh-1", "url": "http://relay:8090/webhooks/openwa", "active": false}]`)
		default:
			sessionCalls++
			fmt.Fprintf(w, `{"id": %q, "name": "my-session", "status": "qr"}`, testSessionID)
		}
	}))
	t.Cleanup(gw.Close)
	a := NewAdmin(writeExampleConfig(t, gw.URL), AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}
	probe := func(q string) *openWAProbe {
		rec := c.do(http.MethodGet, "/api/status"+q, nil)
		var st adminStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		require.NotNil(t, st.OpenWA.Probe)
		return st.OpenWA.Probe
	}
	p := probe("")
	assert.True(t, p.Reachable)
	assert.False(t, p.Ready)
	assert.Contains(t, p.WebhookErr, "viewer key")
	probe("")
	assert.Equal(t, 1, sessionCalls, "cached for 10 seconds")

	hooksFail = false
	p = probe("?refresh=1")
	assert.Equal(t, 2, sessionCalls)
	assert.Equal(t, "inactive", p.Webhook)

	// Unreachable gateway.
	a = NewAdmin(writeExampleConfig(t, "http://127.0.0.1:1"), AdminConfig{}, "test", nil, discardLog())
	c = adminClient{t: t, h: a.Handler()}
	p = probe("")
	assert.False(t, p.Reachable)
	assert.NotEmpty(t, p.Error)
}

func TestNotJSONHint(t *testing.T) {
	mk := func(ct, host string) *http.Response {
		u, _ := url.Parse("https://" + host + "/x")
		return &http.Response{Header: http.Header{"Content-Type": {ct}}, Request: &http.Request{URL: u}}
	}
	assert.Empty(t, notJSONHint(mk("application/json; charset=utf-8", "gw")))
	assert.Empty(t, notJSONHint(mk("", "gw")))
	assert.Contains(t, notJSONHint(mk("text/html", "team.cloudflareaccess.com")), "Cloudflare Access")
	assert.Contains(t, notJSONHint(mk("text/html", "gw")), "not behind a login page")
	h := notJSONHint(mk("text/plain", "gw"))
	assert.Contains(t, h, "got text/plain from gw")
	assert.NotContains(t, h, "login page")
}

func TestValidateRules(t *testing.T) {
	for _, tc := range []struct {
		mutate func(*Config)
		err    string
	}{
		{func(c *Config) { c.OpenWA.URL = "" }, "openwa.url is required"},
		{func(c *Config) { c.OpenWA.Webhook.Listen = "" }, "openwa.webhook.listen is required"},
		{func(c *Config) { c.OpenWA.Webhook.URL = "" }, "openwa.webhook.url is required"},
		{func(c *Config) { c.Mappings[0].Garmin = "" }, "mappings[0].garmin is required"},
		{func(c *Config) { c.Fallback.WhatsApp = "nope" }, "fallback.whatsapp"},
		{func(c *Config) { c.Alerts.WhatsApp = "nope" }, "alerts.whatsapp"},
		{func(c *Config) {
			c.Routes = []Route{{Name: "R", Garmin: []string{""}, WhatsApp: []string{"4791234567@c.us"}}}
		}, "empty garmin address"},
		{func(c *Config) {
			c.Routes = []Route{{Name: "R", Garmin: []string{"a@example.com"}, WhatsApp: []string{"nope"}}}
		}, "is not a chat ID"},
	} {
		cfg := baseConfig()
		tc.mutate(&cfg)
		assert.ErrorContains(t, cfg.Validate(), tc.err)
	}

	cfg := baseConfig()
	cfg.OpenWA.Webhook.Path = "hook"
	cfg.normalize()
	assert.Equal(t, "/hook", cfg.OpenWA.Webhook.Path)
	cfg.OpenWA.Webhook.Path = ""
	cfg.normalize()
	assert.Equal(t, "/webhooks/openwa", cfg.OpenWA.Webhook.Path)

	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	assert.ErrorContains(t, err, "reading config file")
}

func TestAdminAuthModes(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	get := func(a *Admin, host, password string) *httptest.ResponseRecorder {
		return adminClient{t: t, h: a.Handler(), host: host, password: password}.do(http.MethodGet, "/api/logs", nil)
	}

	t.Run("auth disabled: no password, listed hosts and localhost only", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{DisableAuth: true, Password: "ignored pw", AllowedHosts: []string{" Relay.Example.com "}}, "test", nil, discardLog())
		assert.Equal(t, http.StatusOK, get(a, "relay.example.com", "").Code, "no password asked")
		assert.Equal(t, http.StatusOK, get(a, "RELAY.example.com:443", "").Code, "case and port do not matter")
		assert.Equal(t, http.StatusOK, get(a, "127.0.0.1:8091", "").Code)
		assert.Equal(t, http.StatusOK, get(a, "[::1]:8091", "").Code)
		rec := get(a, "attacker.example", "")
		assert.Equal(t, http.StatusForbidden, rec.Code, "DNS rebinding is refused")
		assert.Contains(t, rec.Body.String(), `got "attacker.example"`, "the refusal names the host to allow")
		assert.Empty(t, rec.Header().Get("WWW-Authenticate"))

		// Writes still need the custom header and the same origin.
		c := adminClient{t: t, h: a.Handler(), host: "relay.example.com"}
		assert.Equal(t, http.StatusForbidden, c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Del("X-Relay-Admin") }).Code)
		assert.Equal(t, http.StatusForbidden, c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }).Code)
		assert.Equal(t, http.StatusAccepted, c.do(http.MethodPost, "/api/restart", nil, func(r *http.Request) { r.Header.Set("Origin", "https://relay.example.com") }).Code)
	})

	t.Run("password with allowed hosts checks both", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{Password: "correct horse", AllowedHosts: []string{"relay.example.com"}}, "test", nil, discardLog())
		assert.Equal(t, http.StatusOK, get(a, "relay.example.com", "correct horse").Code)
		assert.Equal(t, http.StatusUnauthorized, get(a, "relay.example.com", "").Code)
		rec := get(a, "other.example", "correct horse")
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "not in admin.allowed_hosts")
	})

	t.Run("password without allowed hosts answers to any host", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{Password: "correct horse"}, "test", nil, discardLog())
		assert.Equal(t, http.StatusOK, get(a, "anything.example", "correct horse").Code)
	})

	t.Run("no password set: localhost and listed hosts", func(t *testing.T) {
		a := NewAdmin(path, AdminConfig{AllowedHosts: []string{"relay.lan"}}, "test", nil, discardLog())
		assert.Equal(t, http.StatusOK, get(a, "relay.lan:8091", "").Code)
		assert.Equal(t, http.StatusOK, get(a, "localhost", "").Code)
		assert.Equal(t, http.StatusForbidden, get(a, "attacker.example", "").Code)
	})
}

func TestAdminConfigCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  AdminConfig
		err  string
	}{
		{"off", AdminConfig{}, ""},
		{"loopback, no password", AdminConfig{Listen: "127.0.0.1:8091"}, ""},
		{"public, password", AdminConfig{Listen: ":8091", Password: "long enough"}, ""},
		{"public, short password", AdminConfig{Listen: ":8091", Password: "short"}, "admin.password"},
		{"public, auth off with hosts", AdminConfig{Listen: ":8091", DisableAuth: true, AllowedHosts: []string{"relay.example.com"}}, ""},
		{"public, auth off without hosts", AdminConfig{Listen: ":8091", DisableAuth: true}, "admin.allowed_hosts is required"},
		{"loopback, auth off without hosts", AdminConfig{Listen: "127.0.0.1:8091", DisableAuth: true}, ""},
		{"IP host", AdminConfig{Listen: ":8091", DisableAuth: true, AllowedHosts: []string{"192.168.1.5", "[::1]"}}, ""},
		{"host with port", AdminConfig{Listen: ":8091", DisableAuth: true, AllowedHosts: []string{"relay.example.com:8091"}}, "not a host name"},
		{"host with scheme", AdminConfig{Listen: ":8091", DisableAuth: true, AllowedHosts: []string{"https://relay.example.com"}}, "not a host name"},
		{"bad listen", AdminConfig{Listen: "8091"}, "host:port"},
	} {
		err := tc.cfg.Check()
		if tc.err == "" {
			assert.NoError(t, err, tc.name)
		} else {
			assert.ErrorContains(t, err, tc.err, tc.name)
		}
	}

	cfg := baseConfig()
	cfg.Admin = AdminConfig{Listen: ":8091", DisableAuth: true, AllowedHosts: []string{" Relay.Example.com ", ""}}
	cfg.normalize()
	assert.Equal(t, []string{"relay.example.com"}, cfg.Admin.AllowedHosts)
	assert.NoError(t, cfg.Validate())
}

func TestAdminStartWarnsWithoutAuth(t *testing.T) {
	logs := NewLogBuffer(10)
	log := slog.New(logs.Handler(slog.NewTextHandler(io.Discard, nil)))
	a := NewAdmin(writeExampleConfig(t, "http://openwa:2785"), AdminConfig{DisableAuth: true, AllowedHosts: []string{"x"}}, "test", nil, log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, a.Start(ctx, "0.0.0.0:0"))
	var warned bool
	for _, e := range logs.Entries() {
		warned = warned || strings.Contains(e.Message, "has no password")
	}
	assert.True(t, warned)
}
