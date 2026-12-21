package relay

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	gm "garmin-openwa-relay/internal/hermes"
)

func TestTransient(t *testing.T) {
	dns := &url.Error{Op: "Get", URL: "http://openwa:2785/api/sessions", Err: &net.OpError{
		Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "server misbehaving", Name: "openwa", Server: "127.0.0.11:53", IsTemporary: true},
	}}
	cert := &url.Error{Op: "Get", URL: "https://openwa", Err: x509.UnknownAuthorityError{}}

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"DNS lookup (as in the field)", fmt.Errorf("finding OpenWA session %q: %w", "business", fmt.Errorf("OpenWA GET /api/sessions: %w", dns)), true},
		{"connection refused", fmt.Errorf("x: %w", syscall.ECONNREFUSED), true},
		{"timeout", fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		{"OpenWA 502", fmt.Errorf("x: %w", &OpenWAError{Status: http.StatusBadGateway}), true},
		{"OpenWA 429", &OpenWAError{Status: http.StatusTooManyRequests}, true},
		{"OpenWA 401 (bad API key)", &OpenWAError{Status: http.StatusUnauthorized}, false},
		{"OpenWA 404", &OpenWAError{Status: http.StatusNotFound}, false},
		{"Garmin 503", fmt.Errorf("x: %w", &gm.APIError{StatusCode: http.StatusServiceUnavailable}), true},
		{"Garmin 401 (login expired)", &gm.APIError{StatusCode: http.StatusUnauthorized}, false},
		{"untrusted certificate", cert, false},
		{"config", errors.New("config: openwa.url is required"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Transient(tc.err))
		})
	}
}

// A gateway that cannot be reached is transient end to end, as the client
// reports it.
func TestTransientUnreachableGateway(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()

	cfg := OpenWAConfig{URL: addr, Session: "business"}
	ow := NewOpenWA(cfg, discardLog())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := ow.SessionID(ctx)
	assert.Error(t, err)
	assert.True(t, Transient(err), "%v", err)
}

func TestRetryDelay(t *testing.T) {
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute}
	for n, d := range want {
		assert.Equal(t, d, RetryDelay(n), "attempt %d", n)
	}
	assert.Equal(t, 5*time.Minute, RetryDelay(1000))
}
