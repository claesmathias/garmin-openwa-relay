package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealth(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h := newHealth(func() time.Time { return now })

	get := func() (int, HealthStatus) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		var s HealthStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &s))
		return rec.Code, s
	}

	// Starting up: not connected yet, but within the grace period.
	code, s := get()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "degraded", s.Status)

	h.setConnected(true)
	code, s = get()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, HealthStatus{Status: "ok", Garmin: "connected"}, s)

	// Disconnected: degraded, then unhealthy after the threshold.
	h.setConnected(false)
	now = now.Add(garminUnhealthyAfter - time.Second)
	code, s = get()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "degraded", s.Status)

	now = now.Add(time.Second)
	code, s = get()
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "unhealthy", s.Status)
	assert.Equal(t, int(garminUnhealthyAfter.Seconds()), s.DownSeconds)

	// A repeated "disconnected" does not reset the clock.
	h.setConnected(false)
	code, _ = get()
	assert.Equal(t, http.StatusServiceUnavailable, code)

	h.setConnected(true)
	code, _ = get()
	assert.Equal(t, http.StatusOK, code)
}

func TestHealthURL(t *testing.T) {
	assert.Equal(t, "http://127.0.0.1:8090/healthz", HealthURL(":8090"))
	assert.Equal(t, "http://127.0.0.1:9000/healthz", HealthURL("0.0.0.0:9000"))
	assert.Equal(t, "http://127.0.0.1:9000/healthz", HealthURL("[::]:9000"))
	assert.Equal(t, "http://10.0.0.5:8090/healthz", HealthURL("10.0.0.5:8090"))
	assert.Equal(t, "http://127.0.0.1:8090/healthz", HealthURL("bogus"))
}
