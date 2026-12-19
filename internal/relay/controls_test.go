package relay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminResetFails(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	assert.Equal(t, http.StatusConflict, c.do(http.MethodPost, "/api/traffic/reset-fails", nil).Code, "no relay running")

	cfg, err := Load(path)
	require.NoError(t, err)
	rl, _, _ := testRelay(t, *cfg)
	rl.stats.garminToWA(true)
	rl.stats.garminToWA(false)
	rl.stats.waToGarmin(false)
	a.SetRunning(rl)

	rec := c.do(http.MethodPost, "/api/traffic/reset-fails", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	tr := rl.stats.snapshot()
	assert.Zero(t, tr.GarminToWhatsAppFails)
	assert.Zero(t, tr.WhatsAppToGarminFails)
	assert.Equal(t, 1, tr.GarminToWhatsApp, "delivered counts are kept")
	assert.NotNil(t, tr.LastGarminToWhatsApp)
}

func TestAdminStopAndStart(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}
	state := func() string {
		rec := c.do(http.MethodGet, "/api/status", nil)
		var st adminStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		return st.State
	}

	// Running: stop is accepted and signalled, start is refused.
	cfg, err := Load(path)
	require.NoError(t, err)
	rl, _, _ := testRelay(t, *cfg)
	a.SetRunning(rl)
	assert.Equal(t, http.StatusConflict, c.do(http.MethodPost, "/api/start", nil).Code)
	assert.Equal(t, http.StatusAccepted, c.do(http.MethodPost, "/api/stop", nil).Code)
	select {
	case <-a.StopRequested():
	default:
		t.Fatal("stop was not signalled")
	}

	// Paused: stop is refused, start asks the run loop to start.
	a.SetPaused()
	assert.Equal(t, "paused", state())
	assert.Equal(t, http.StatusConflict, c.do(http.MethodPost, "/api/stop", nil).Code)
	assert.Equal(t, http.StatusAccepted, c.do(http.MethodPost, "/api/start", nil).Code)
	select {
	case <-a.RestartRequested():
	default:
		t.Fatal("start was not signalled")
	}

	// A stop left over from before must not stop the next relay.
	a.SetRunning(rl)
	assert.Equal(t, http.StatusAccepted, c.do(http.MethodPost, "/api/stop", nil).Code)
	a.SetStarting()
	select {
	case <-a.StopRequested():
		t.Fatal("a stale stop survived SetStarting")
	default:
	}
}

func TestAdminOpenWASessionControl(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/sessions":
			fmt.Fprintf(w, `[{"id": %q, "name": "my-session", "status": "ready"}]`, testSessionID)
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/"+testSessionID+"/stop":
			calls = append(calls, "stop")
			fmt.Fprint(w, `{"status": "stopped"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/"+testSessionID+"/start":
			calls = append(calls, "start")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"message": "Session already started", "statusCode": 400}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	a := NewAdmin(writeExampleConfig(t, srv.URL), AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodPost, "/api/openwa/session/stop", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = c.do(http.MethodPost, "/api/openwa/session/start", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "already started", "OpenWA's reason reaches the page")

	assert.Equal(t, http.StatusNotFound, c.do(http.MethodPost, "/api/openwa/session/logout", nil).Code, "logout is not offered")
	assert.Equal(t, []string{"stop", "start"}, calls)
}
