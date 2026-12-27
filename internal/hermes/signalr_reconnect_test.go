package garminmessenger

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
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

// A connection attempt that hangs must not hide that the old one is gone.
func TestHangingReconnectIsReported(t *testing.T) {
	oldCheck, oldTimeout := stateCheckInterval, connectTimeout
	stateCheckInterval, connectTimeout = 200*time.Millisecond, 3*time.Second
	t.Cleanup(func() { stateCheckInterval, connectTimeout = oldCheck, oldTimeout })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub, err := signalr.NewServer(ctx, signalr.SimpleHubFactory(&emptyHub{}), signalr.Logger(&slogAdapter{logger: discardLogger()}, false))
	require.NoError(t, err)
	inner := http.NewServeMux()
	hub.MapHTTP(signalr.WithHTTPServeMux(inner), "/messaging")
	var hang atomic.Bool
	var hung atomic.Int32
	var mu sync.Mutex
	var conns []net.Conn
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			hung.Add(1)
			<-r.Context().Done()
			return
		}
		inner.ServeHTTP(w, r)
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	sr := NewHermesSignalR(newTestAuth(srv.URL), WithSignalRLogger(discardLogger()))
	var opens, closes atomic.Int32
	sr.OnOpen(func() { opens.Add(1) })
	sr.OnClose(func() { closes.Add(1) })
	done := make(chan error, 1)
	go func() { done <- sr.Start(ctx) }()
	require.Eventually(t, func() bool { return opens.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

	hang.Store(true)
	mu.Lock()
	for _, c := range conns {
		_ = c.Close()
	}
	mu.Unlock()
	require.Eventually(t, func() bool { return closes.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return hung.Load() >= 1 }, 5*time.Second, 10*time.Millisecond)
	hang.Store(false)
	require.Eventually(t, func() bool { return opens.Load() == 2 }, 20*time.Second, 10*time.Millisecond, "the hanging attempt is given up")

	// The time limit was for connecting only.
	time.Sleep(connectTimeout + 500*time.Millisecond)
	assert.EqualValues(t, 1, closes.Load())
	sr.Stop()
	assert.NoError(t, <-done)
}

// tokenServer is a SignalR server that also hands out tokens. The negotiation
// records the token each connection is opened with.
func tokenServer(t *testing.T, ctx context.Context, refreshStatus *atomic.Int32) (url string, tokens func() []string) {
	t.Helper()
	hub, err := signalr.NewServer(ctx, signalr.SimpleHubFactory(&emptyHub{}), signalr.Logger(&slogAdapter{logger: discardLogger()}, false))
	require.NoError(t, err)
	inner := http.NewServeMux()
	hub.MapHTTP(signalr.WithHTTPServeMux(inner), "/messaging")
	var mu sync.Mutex
	var seen []string
	refreshes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Registration/App/Refresh":
			if code := int(refreshStatus.Load()); code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			mu.Lock()
			refreshes++
			n := refreshes
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(AppRegistrationResponse{InstanceID: testInstanceID, AccessAndRefreshToken: AccessAndRefreshToken{
				AccessToken: fmt.Sprintf("token-%d", n), RefreshToken: "r", ExpiresIn: 3600,
			}})
			return
		case "/messaging/negotiate":
			mu.Lock()
			seen = append(seen, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			mu.Unlock()
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// The connection must not outlive the token it was opened with.
func TestConnectionIsRenewedBeforeItsTokenExpires(t *testing.T) {
	oldCheck, oldMin := stateCheckInterval, minRenewInterval
	stateCheckInterval, minRenewInterval = 20*time.Millisecond, 0
	t.Cleanup(func() { stateCheckInterval, minRenewInterval = oldCheck, oldMin })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var status atomic.Int32
	status.Store(http.StatusOK)
	url, tokens := tokenServer(t, ctx, &status)

	auth := newTestAuth(url)
	auth.ExpiresAt = float64(time.Now().Unix() + tokenExpiryBuffer + 2)
	sr := NewHermesSignalR(auth, WithSignalRLogger(discardLogger()))
	var opens, closes, renews atomic.Int32
	sr.OnOpen(func() { opens.Add(1) })
	sr.OnClose(func() { closes.Add(1) })
	sr.OnRenew(func() { renews.Add(1) })
	done := make(chan error, 1)
	go func() { done <- sr.Start(ctx) }()
	require.Eventually(t, func() bool { return renews.Load() == 1 }, 15*time.Second, 10*time.Millisecond)
	time.Sleep(time.Second)
	assert.Equal(t, []string{"test-token", "token-1"}, tokens(), "renewed once, with the new token")
	assert.EqualValues(t, 1, opens.Load())
	assert.Zero(t, closes.Load(), "a renewal is not an outage")
	sr.Stop()
	assert.NoError(t, <-done)
	assert.EqualValues(t, 1, closes.Load())
}

// A valid connection is not given up for a token that can't be had, but one
// with an expired token is, and then counts as lost.
func TestRenewalWithoutANewToken(t *testing.T) {
	oldCheck, oldMin, oldTimeout := stateCheckInterval, minRenewInterval, connectTimeout
	stateCheckInterval, minRenewInterval, connectTimeout = 20*time.Millisecond, 0, time.Second
	t.Cleanup(func() { stateCheckInterval, minRenewInterval, connectTimeout = oldCheck, oldMin, oldTimeout })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	url, tokens := tokenServer(t, ctx, &status)

	auth := newTestAuth(url)
	auth.ExpiresAt = float64(time.Now().Unix() + tokenExpiryBuffer + 1)
	sr := NewHermesSignalR(auth, WithSignalRLogger(discardLogger()))
	var opens, closes atomic.Int32
	sr.OnOpen(func() { opens.Add(1) })
	sr.OnClose(func() { closes.Add(1) })
	done := make(chan error, 1)
	go func() { done <- sr.Start(ctx) }()
	require.Eventually(t, func() bool { return opens.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
	time.Sleep(2 * time.Second)
	assert.Zero(t, closes.Load())
	assert.Len(t, tokens(), 1, "the old connection is kept while its token is valid")

	sr.mu.Lock()
	sr.renewAt, sr.expires = time.Time{}, time.Now().Add(-time.Second)
	sr.mu.Unlock()
	require.Eventually(t, func() bool { return closes.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
	status.Store(http.StatusOK)
	require.Eventually(t, func() bool { return opens.Load() == 2 }, 20*time.Second, 10*time.Millisecond)
	sr.Stop()
	assert.NoError(t, <-done)
}

// A server that ends the connection and does not allow a
// reconnect. Start must return, so that the relay starts a new one.
func TestEndedByTheServerIsNotTakenForConnected(t *testing.T) {
	old := stateCheckInterval
	stateCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { stateCheckInterval = old })
	mux := http.NewServeMux()
	mux.HandleFunc("/messaging/negotiate", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"connectionId": "x"}`))
	})
	mux.HandleFunc("/messaging", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = c.Read(r.Context()) // the handshake
		_ = c.Write(r.Context(), websocket.MessageText, []byte("{}\x1e"))
		time.Sleep(300 * time.Millisecond)
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":7,"error":"token expired"}`+"\x1e"))
		_, _, _ = c.Read(r.Context())
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	sr := NewHermesSignalR(newTestAuth(srv.URL), WithSignalRLogger(discardLogger()))
	var opens, closes atomic.Int32
	sr.OnOpen(func() { opens.Add(1) })
	sr.OnClose(func() { closes.Add(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	assert.ErrorIs(t, sr.Start(ctx), ErrConnectionLost)
	assert.EqualValues(t, 1, opens.Load())
	assert.EqualValues(t, 1, closes.Load())
}

// The same while the connection is being renewed, which is not reported as an
// outage at first.
func TestEndedByTheServerDuringARenewal(t *testing.T) {
	old := stateCheckInterval
	stateCheckInterval = 200 * time.Millisecond
	t.Cleanup(func() { stateCheckInterval = old })
	var dials atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/messaging/negotiate", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"connectionId": "x"}`))
	})
	mux.HandleFunc("/messaging", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		n := dials.Add(1)
		_, _, _ = c.Read(r.Context()) // the handshake
		_ = c.Write(r.Context(), websocket.MessageText, []byte("{}\x1e"))
		if n > 1 {
			_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":7,"error":"restarting"}`+"\x1e"))
		}
		_, _, _ = c.Read(r.Context())
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	sr := NewHermesSignalR(newTestAuth(srv.URL), WithSignalRLogger(discardLogger()))
	var closes atomic.Int32
	sr.OnOpen(func() {
		sr.mu.Lock()
		sr.renewAt = time.Time{}
		sr.mu.Unlock()
	})
	sr.OnClose(func() { closes.Add(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	assert.ErrorIs(t, sr.Start(ctx), ErrConnectionLost)
	assert.EqualValues(t, 2, dials.Load())
	assert.EqualValues(t, 1, closes.Load())
}

// When a handshake fails the library keeps using that dead connection. Start
// must give up on it, and work when called again.
func TestFailedHandshakeIsNotRetriedForLong(t *testing.T) {
	oldCheck, oldGiveUp := stateCheckInterval, giveUpAfter
	stateCheckInterval, giveUpAfter = 20*time.Millisecond, 2*time.Second
	t.Cleanup(func() { stateCheckInterval, giveUpAfter = oldCheck, oldGiveUp })
	var dials atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/messaging/negotiate", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"connectionId": "x"}`))
	})
	mux.HandleFunc("/messaging", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		n := dials.Add(1)
		if n == 2 {
			_ = c.CloseNow()
			return
		}
		_, _, _ = c.Read(r.Context()) // the handshake
		_ = c.Write(r.Context(), websocket.MessageText, []byte("{}\x1e"))
		if n == 1 {
			time.Sleep(300 * time.Millisecond)
			_ = c.CloseNow()
			return
		}
		_, _, _ = c.Read(r.Context())
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	sr := NewHermesSignalR(newTestAuth(srv.URL), WithSignalRLogger(discardLogger()))
	opened := make(chan struct{}, 5)
	sr.OnOpen(func() { opened <- struct{}{} })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	assert.ErrorIs(t, sr.Start(ctx), ErrConnectionLost)
	assert.EqualValues(t, 2, dials.Load(), "the library never dialled again")
	<-opened
	done := make(chan error, 1)
	go func() { done <- sr.Start(ctx) }()
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Error("the second start does not connect")
	}
	sr.Stop()
	assert.NoError(t, <-done)
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
