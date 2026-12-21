package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

// saveSession writes a saved Garmin session for phone next to the config.
func saveSession(t *testing.T, configPath, phone string) {
	t.Helper()
	claims, err := json.Marshal(map[string]string{"sub": phone})
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	tok := enc([]byte(`{"alg":"none"}`)) + "." + enc(claims) + ".sig"
	dir := filepath.Join(filepath.Dir(configPath), "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hermes_credentials.json"),
		[]byte(`{"access_token":"`+tok+`","refresh_token":"r","instance_id":"i","expires_at":9999999999}`), 0o600))
}

func TestCheckSessionAccount(t *testing.T) {
	require.NoError(t, checkSessionAccount("", "+4712345678"), "unknown account")
	require.NoError(t, checkSessionAccount("+47 123 45 678", "+4712345678"))
	err := checkSessionAccount("+4712345678", "+4799999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "log in again with +4799999999")
}

func TestAdminStatusShowsSessionAccount(t *testing.T) {
	path := writeExampleConfig(t, "http://127.0.0.1:1")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}
	status := func() adminStatus {
		rec := c.do(http.MethodGet, "/api/status", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var st adminStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		return st
	}

	saveSession(t, path, "+4712345678")
	st := status()
	assert.True(t, st.Garmin.SessionSaved)
	assert.Equal(t, "+4712345678", st.Garmin.SessionPhone)
	assert.False(t, st.Garmin.SessionMismatch)

	saveSession(t, path, "+4799999999")
	st = status()
	assert.Equal(t, "+4799999999", st.Garmin.SessionPhone)
	assert.True(t, st.Garmin.SessionMismatch, "the session is for another account than garmin.phone")
}

func TestAdminSaveWarnsWhenPhoneChanges(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	saveSession(t, path, "+4712345678")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	put := func(phone string) map[string]any {
		rec := c.do(http.MethodGet, "/api/config", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var got struct {
			Config map[string]any `json:"config"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		got.Config["garmin"].(map[string]any)["phone"] = phone
		rec = c.do(http.MethodPut, "/api/config", got.Config)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	resp := put("+4712345678")
	assert.Nil(t, resp["login_needed"], "same account")
	resp = put("+4799999999")
	assert.Equal(t, true, resp["login_needed"])
	assert.Equal(t, "+4712345678", resp["session_phone"])
}

// Switching the OpenWA session removes the relay's webhook from the old
// session once the relay runs on the new one, and not before.
func TestAdminSessionSwitchRemovesOldWebhook(t *testing.T) {
	deleted := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/sessions":
			fmt.Fprint(w, `[{"id":"old-id","name":"my-session"},{"id":"new-id","name":"other"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/old-id/webhooks":
			fmt.Fprint(w, `[{"id":"mine","url":"http://relay:8090/webhooks/openwa"},{"id":"theirs","url":"http://elsewhere/hook"}]`)
		case r.Method == http.MethodDelete:
			deleted <- r.URL.Path
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	path := writeExampleConfig(t, srv.URL)
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	setSession := func(name string) {
		rec := c.do(http.MethodGet, "/api/config", nil)
		var got struct {
			Config map[string]any `json:"config"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		got.Config["openwa"].(map[string]any)["session"] = name
		rec = c.do(http.MethodPut, "/api/config", got.Config)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	setSession("other")
	setSession("third") // the live registration is still the first one
	setSession("other")
	select {
	case p := <-deleted:
		t.Fatalf("removed %s before the restart", p)
	case <-time.After(50 * time.Millisecond):
	}

	cfg, err := Load(path)
	require.NoError(t, err)
	rl, _, _ := testRelay(t, *cfg)
	a.SetRunning(rl)
	select {
	case p := <-deleted:
		assert.Equal(t, "/api/sessions/old-id/webhooks/mine", p)
	case <-time.After(5 * time.Second):
		t.Fatal("the old session's webhook was not removed")
	}
	select {
	case p := <-deleted:
		t.Fatalf("also removed %s", p)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHookMoved(t *testing.T) {
	base := OpenWAConfig{URL: "http://openwa", Session: "a", Webhook: WebhookConfig{URL: "http://relay/hook", Register: true}}
	same := base
	assert.False(t, hookMoved(&base, &same))
	for name, change := range map[string]func(*OpenWAConfig){
		"session":     func(c *OpenWAConfig) { c.Session = "b" },
		"gateway":     func(c *OpenWAConfig) { c.URL = "http://other" },
		"webhook url": func(c *OpenWAConfig) { c.Webhook.URL = "http://relay/new" },
		"unregister":  func(c *OpenWAConfig) { c.Webhook.Register = false },
	} {
		cur := base
		change(&cur)
		assert.True(t, hookMoved(&base, &cur), name)
	}
	manual := base
	manual.Webhook.Register = false
	assert.False(t, hookMoved(&manual, &base), "a hook the relay did not register is left alone")
}

func TestGarminSessionAttrs(t *testing.T) {
	cfg, err := Load(writeExampleConfig(t, "http://openwa:2785"))
	require.NoError(t, err)
	rl, _, _ := testRelay(t, *cfg)
	rl.auth = gm.NewHermesAuth()
	assert.Equal(t, []any{"account", "+4712345678"}, rl.garminSessionAttrs(), "falls back to garmin.phone")

	claims, _ := json.Marshal(map[string]string{"sub": "+4799999999"})
	rl.auth.AccessToken = "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	rl.auth.InstanceID = "0123456789abcdef"
	rl.auth.ExpiresAt = 1800000000
	assert.Equal(t, []any{"account", "+4799999999", "device", "01234567…", "token_expires", time.Unix(1800000000, 0).Format(time.RFC3339)}, rl.garminSessionAttrs())
	assert.Equal(t, "short", shortID("short"))
}
