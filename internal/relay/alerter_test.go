package relay

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gotRequest struct {
	path, auth, body string
	header           http.Header
}

func recorder(t *testing.T, status int) (*httptest.Server, chan gotRequest) {
	ch := make(chan gotRequest, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- gotRequest{r.URL.Path, r.Header.Get("Authorization"), string(b), r.Header}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

// smtpServer takes one message and returns it, without TLS or login.
func smtpServer(t *testing.T) (port int, got chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	got = make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
		say("220 hi")
		var all strings.Builder
		data := false
		for sc := bufio.NewScanner(c); sc.Scan(); {
			l := sc.Text()
			all.WriteString(l + "\n")
			switch {
			case data && l == ".":
				data = false
				say("250 ok")
				got <- all.String()
			case data:
			case strings.HasPrefix(l, "DATA"):
				data = true
				say("354 go")
			case strings.HasPrefix(l, "QUIT"):
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func TestAlertsGoToEveryChannel(t *testing.T) {
	ntfy, ntfyGot := recorder(t, 200)
	hook, hookGot := recorder(t, 204)
	port, mail := smtpServer(t)
	cfg := AlertsConfig{
		CooldownMinutes: 30,
		Ntfy:            NtfyConfig{URL: ntfy.URL + "/topic", Token: "tk"},
		Webhook:         AlertWebhookConfig{URL: hook.URL + "/hook", Headers: []Header{{Name: "X-Key", Value: "k"}}},
		Email:           EmailConfig{Host: "127.0.0.1", Port: port, From: "relay@example.com", To: []string{"a@example.com", "b@example.com"}},
	}
	require.NoError(t, cfg.check())
	dir := t.TempDir()
	a := NewAlerter(cfg, nil, OpenState(dir, "+47", discardLog()), discardLog())
	a.Send(AlertGivenUp, "it broke")

	n := <-ntfyGot
	assert.Equal(t, "/topic", n.path)
	assert.Equal(t, "Bearer tk", n.auth)
	assert.Equal(t, "⚠️ garmin-openwa-relay: it broke", n.body)
	w := <-hookGot
	assert.Equal(t, "k", w.header.Get("X-Key"))
	var body map[string]string
	require.NoError(t, json.Unmarshal([]byte(w.body), &body))
	assert.Equal(t, "delivery_failed", body["type"])
	assert.Contains(t, body["message"], "it broke")
	m := <-mail
	assert.Contains(t, m, "RCPT TO:<b@example.com>")
	assert.Contains(t, m, "Subject: Garmin WhatsApp relay alert")
	assert.Contains(t, m, "it broke")

	// The cooldown survives a restart: a crash loop must not send one each time.
	a = NewAlerter(cfg, nil, OpenState(dir, "+47", discardLog()), discardLog())
	a.Send(AlertGivenUp, "again")
	assert.Empty(t, ntfyGot)
	a.Send(AlertNotRunning, "another type")
	assert.Len(t, ntfyGot, 1)
}

func TestFailedAlertIsNotCountedAsSent(t *testing.T) {
	ntfy, got := recorder(t, 500)
	a := NewAlerter(AlertsConfig{Ntfy: NtfyConfig{URL: ntfy.URL + "/t"}}, nil, OpenState(t.TempDir(), "+47", discardLog()), discardLog())
	a.Send(AlertGivenUp, "1")
	a.Send(AlertGivenUp, "2")
	assert.Len(t, got, 2)
}

// Following such a redirect as a GET answers 200 without an alert.
func TestRedirectedAlertIsNotTakenForSent(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusPermanentRedirect} {
		srv, got := recorder(t, 200)
		front := httptest.NewServer(http.RedirectHandler(srv.URL+"/secret", code))
		a := NewAlerter(AlertsConfig{Ntfy: NtfyConfig{URL: front.URL + "/secret"}}, nil, nil, discardLog())
		err := a.deliver(a.channels, "test", "x")["ntfy"]
		front.Close()
		if code == http.StatusPermanentRedirect { // keeps the POST
			require.NoError(t, err)
			assert.Contains(t, (<-got).body, "x")
			continue
		}
		require.ErrorContains(t, err, "redirects")
		assert.NotContains(t, err.Error(), "secret")
		assert.Empty(t, got)
	}
}

func TestAlertErrorsHideTheAddress(t *testing.T) {
	a := NewAlerter(AlertsConfig{Webhook: AlertWebhookConfig{URL: "http://127.0.0.1:1/secret-path"}}, nil, nil, discardLog())
	err := a.deliver(a.channels, "test", "x")["webhook"]
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-path")
}

func TestAlertsConfigCheck(t *testing.T) {
	ok := EmailConfig{Host: "h", Port: 587, Username: "me@example.com", To: []string{"you@example.com"}}
	assert.NoError(t, AlertsConfig{Email: ok}.check(), "from defaults to the user name")
	for name, c := range map[string]AlertsConfig{
		"topic":   {Ntfy: NtfyConfig{URL: "https://ntfy.sh"}},
		"scheme":  {Webhook: AlertWebhookConfig{URL: "ftp://x/y"}},
		"to":      {Email: EmailConfig{Host: "h", Port: 587, From: "a@b.c"}},
		"from":    {Email: EmailConfig{Host: "h", Port: 587, To: []string{"a@b.c"}}},
		"newline": {Email: EmailConfig{Host: "h", Port: 587, From: "a@b.c\r\nBcc: x@y.z", To: []string{"a@b.c"}}},
		"port":    {Email: EmailConfig{Host: "h", Port: 0, From: "a@b.c", To: []string{"a@b.c"}}},
	} {
		assert.Error(t, c.check(), name)
	}
}

func TestWhatsAppWatch(t *testing.T) {
	var alerts, backs int
	held := false
	w := waWatch{alert: func(time.Duration, string) bool { alerts++; return !held }, back: func() { backs++ }}
	t0 := time.Now()
	at := func(m int, ready bool) { w.checked(ready, "", t0.Add(time.Duration(m)*time.Minute)) }
	at(0, true)
	assert.Equal(t, 1, backs, "messages left by the previous run go out")
	at(1, false)
	at(5, false)
	assert.Zero(t, alerts)
	at(6, false)
	at(7, false)
	assert.Equal(t, 1, alerts, "one alert per outage")
	at(8, true)
	at(9, true)
	assert.Equal(t, 2, backs)
	at(10, false)
	held = true // by the cooldown
	at(15, false)
	at(16, false)
	assert.Equal(t, 3, alerts, "tried again until it goes out")
	held = false
	at(17, false)
	at(18, false)
	assert.Equal(t, 4, alerts)
}

func TestFailedRelayAlerts(t *testing.T) {
	ntfy, got := recorder(t, 200)
	cfg := baseConfig()
	r, _, _ := testRelay(t, cfg)
	r.alerter = NewAlerter(AlertsConfig{Ntfy: NtfyConfig{URL: ntfy.URL + "/t"}}, nil, r.state, discardLog())
	reportFailure(r.alerter, r.state, errDown)
	assert.Empty(t, got, "may pass on its own")
	r.state.update(func(d *stateData) { d.FailingSince = time.Now().Add(-20 * time.Minute) })
	reportFailure(r.alerter, r.state, errDown)
	assert.Contains(t, (<-got).body, "not been able to start for 20 min")
	assert.False(t, reportFailure(r.alerter, r.state, errDown), "held back by the cooldown")
	assert.True(t, reportFailure(r.alerter, r.state, io.ErrNoProgress))
	assert.Contains(t, (<-got).body, "is not running", "needs someone at once")
}

func TestAdminMessagesAndTestAlert(t *testing.T) {
	ntfy, got := recorder(t, 200)
	path := writeExampleConfig(t, "http://127.0.0.1:1")
	cfg, err := loadRawConfig(path)
	require.NoError(t, err)
	cfg.Alerts.Ntfy.URL = ntfy.URL + "/t"
	cfg.Alerts.Email = EmailConfig{Host: "127.0.0.1", Port: 1, From: "a@b.c", To: []string{"a@b.c"}}
	require.NoError(t, writeConfigPreserving(path, cfg))
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	do := func(method, p string) (int, string) {
		req := httptest.NewRequest(method, "http://localhost"+p, nil)
		req.Header.Set("X-Relay-Admin", "1")
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	code, body := do("POST", "/api/test-alert")
	assert.Equal(t, 200, code, body)
	assert.Contains(t, body, `{"channel":"ntfy"}`)
	assert.Contains(t, body, `"channel":"email","error":"dial`)
	assert.Contains(t, (<-got).body, "test alert")

	loaded, err := Load(path)
	require.NoError(t, err)
	OpenHistory(sessionDirOf(loaded), 7, discardLog()).Add(HistoryEntry{Text: "hello", Status: HistorySent})
	code, body = do("GET", "/api/messages")
	assert.Equal(t, 200, code)
	assert.Contains(t, body, `"text":"hello"`)
	code, _ = do("DELETE", "/api/messages")
	assert.Equal(t, 200, code)
	_, body = do("GET", "/api/messages")
	assert.Contains(t, body, `"messages":[]`)
}
