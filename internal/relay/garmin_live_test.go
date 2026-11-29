//go:build live

// Live test against Garmin Messenger (Hermes). It only runs with the "live"
// build tag and an existing session created by "garmin-openwa-relay login":
//
//	GARMIN_LIVE_SESSION_DIR   directory holding hermes_credentials.json (required)
//
//	go test -tags live -run LiveGarmin -v ./internal/relay/
//
// The test logs in with the saved session (refreshing the token if needed),
// reads one conversation and connects to the SignalR hub. It sends nothing.
package relay

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

func TestLiveGarminLogin(t *testing.T) {
	dir := os.Getenv("GARMIN_LIVE_SESSION_DIR")
	if dir == "" {
		t.Skip("set GARMIN_LIVE_SESSION_DIR to a directory with a saved Garmin session")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	auth := gm.NewHermesAuth(gm.WithSessionDir(dir), gm.WithLogger(log))
	require.NoError(t, auth.Resume(ctx), "loading the saved session")

	api := gm.NewHermesAPI(auth, gm.WithAPILogger(log))
	convs, err := api.GetConversations(ctx, gm.WithLimit(1))
	require.NoError(t, err, "authenticated API call")
	t.Logf("API OK: %d conversation(s) returned", len(convs.Conversations))

	sr := gm.NewHermesSignalR(auth, gm.WithSignalRLogger(log))
	opened := make(chan struct{})
	sr.OnOpen(func() { close(opened) })
	srCtx, srCancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() { errc <- sr.Start(srCtx) }()

	select {
	case <-opened:
		t.Log("SignalR connected")
	case err := <-errc:
		t.Fatalf("SignalR: %v", err)
	case <-ctx.Done():
		t.Fatal("SignalR did not connect in time")
	}
	srCancel()
	sr.Stop()
}
