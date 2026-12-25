package garminmessenger

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/philippseith/signalr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type emptyHub struct{ signalr.Hub }

// TestStartReportsReconnects drops the connection under a running client.
func TestStartReportsReconnects(t *testing.T) {
	old := stateCheckInterval
	stateCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { stateCheckInterval = old })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub, err := signalr.NewServer(ctx, signalr.SimpleHubFactory(&emptyHub{}), signalr.Logger(&slogAdapter{logger: discardLogger()}, false))
	require.NoError(t, err)
	mux := http.NewServeMux()
	hub.MapHTTP(signalr.WithHTTPServeMux(mux), "/messaging")

	var mu sync.Mutex
	var conns []net.Conn
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	auth := NewHermesAuth()
	auth.HermesBase, auth.AccessToken = srv.URL, "token"
	auth.ExpiresAt = float64(time.Now().Add(time.Hour).Unix())
	sr := NewHermesSignalR(auth, WithSignalRLogger(discardLogger()))
	var opens, closes atomic.Int32
	sr.OnOpen(func() { opens.Add(1) })
	sr.OnClose(func() { closes.Add(1) })
	done := make(chan error, 1)
	go func() { done <- sr.Start(ctx) }()
	require.Eventually(t, func() bool { return opens.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

	mu.Lock()
	for _, c := range conns {
		_ = c.Close()
	}
	mu.Unlock()
	require.Eventually(t, func() bool { return closes.Load() == 1 && opens.Load() == 2 }, 15*time.Second, 10*time.Millisecond,
		"a dropped connection is reported, and the new one too")

	sr.Stop()
	assert.NoError(t, <-done)
	assert.EqualValues(t, 2, closes.Load())
	sr.Stop()
	assert.EqualValues(t, 2, closes.Load(), "closing twice reports once")
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
