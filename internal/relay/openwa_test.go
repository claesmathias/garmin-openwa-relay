package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSessionID = "8f3c2b1a-9d4e-4c7a-8b2f-1e6d5a4c3b2a"

func testOpenWA(t *testing.T, session string, h http.HandlerFunc) *OpenWA {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewOpenWA(OpenWAConfig{URL: srv.URL, APIKey: "k3y", Session: session}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestSessionResolvedByName(t *testing.T) {
	var lookups atomic.Int32
	ow := testOpenWA(t, "business", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "k3y", r.Header.Get("X-API-Key"))
		switch r.URL.Path {
		case "/api/sessions":
			lookups.Add(1)
			assert.Equal(t, "business", r.URL.Query().Get("name"))
			fmt.Fprintf(w, `[{"id": %q, "name": "business", "status": "ready"}]`, testSessionID)
		case "/api/sessions/" + testSessionID + "/messages/send-text":
			fmt.Fprint(w, `{"messageId": "3EB0", "timestamp": 1}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	for range 2 {
		_, err := ow.SendText(context.Background(), "x@c.us", "hi")
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, lookups.Load(), "session ID is cached")
}

func TestSessionByUUIDSkipsLookup(t *testing.T) {
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/sessions/"+testSessionID, r.URL.Path)
		fmt.Fprintf(w, `{"id": %q, "name": "personal", "status": "ready"}`, testSessionID)
	})
	ready, detail, err := ow.Health(context.Background())
	require.NoError(t, err)
	assert.True(t, ready)
	assert.Contains(t, detail, `"personal"`)
}

func TestUnknownSessionName(t *testing.T) {
	ow := testOpenWA(t, "nope", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) })
	_, err := ow.SendText(context.Background(), "x@c.us", "hi")
	assert.ErrorContains(t, err, `no session named "nope"`)
}

func TestSendRequestShapes(t *testing.T) {
	bodies := map[string]map[string]any{}
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies[r.URL.Path] = body
		fmt.Fprint(w, `{"messageId": "ID1", "timestamp": 1}`)
	})
	ctx := context.Background()
	id, err := ow.SendText(ctx, "4712345678@c.us", "hi")
	require.NoError(t, err)
	assert.Equal(t, "ID1", id)
	_, err = ow.SendImage(ctx, "4712345678@c.us", []byte{1, 2, 3}, "image/jpeg", "pic.jpg", "look")
	require.NoError(t, err)
	_, err = ow.SendVoiceNote(ctx, "4712345678@c.us", []byte("OggS"), "audio/ogg; codecs=opus")
	require.NoError(t, err)

	base := "/api/sessions/" + testSessionID + "/messages/"
	assert.Equal(t, map[string]any{"chatId": "4712345678@c.us", "text": "hi"}, bodies[base+"send-text"])
	assert.Equal(t, map[string]any{"chatId": "4712345678@c.us", "base64": "AQID", "mimetype": "image/jpeg",
		"filename": "pic.jpg", "caption": "look"}, bodies[base+"send-image"])
	assert.Equal(t, map[string]any{"chatId": "4712345678@c.us", "base64": "T2dnUw==",
		"mimetype": "audio/ogg; codecs=opus", "ptt": true}, bodies[base+"send-audio"])
}

func TestErrorShapes(t *testing.T) {
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sessions/"+testSessionID+"/messages/send-text" {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"statusCode": 429, "message": "Send pacing", "code": "SEND_PACING_LIMITED"}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"statusCode": 400, "message": ["chatId must be a valid chat JID", "text should not be empty"], "error": "Bad Request"}`)
	})
	_, err := ow.SendText(context.Background(), "x@c.us", "hi")
	var e *OpenWAError
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 429, e.Status)
	assert.Equal(t, "SEND_PACING_LIMITED", e.Code)

	_, err = ow.SendImage(context.Background(), "bad", nil, "image/jpeg", "", "")
	require.ErrorAs(t, err, &e)
	assert.Equal(t, "chatId must be a valid chat JID; text should not be empty", e.Msg)
}

func TestDownloadMedia(t *testing.T) {
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/sessions/"+testSessionID+"/messages/4712345678@c.us/3EB0/media", r.URL.Path)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xe0})
	})
	data, mt, err := ow.DownloadMedia(context.Background(), "4712345678@c.us", "3EB0", 0)
	require.NoError(t, err)
	assert.Equal(t, "image/jpeg", mt)
	assert.Len(t, data, 4)

	_, _, err = ow.DownloadMedia(context.Background(), "4712345678@c.us", "3EB0", 3)
	assert.ErrorIs(t, err, errMediaTooLarge)
}

func TestEnsureWebhookCreatesThenUpdates(t *testing.T) {
	var existing []map[string]any
	var calls []string
	ow := testOpenWA(t, testSessionID, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		base := "/api/sessions/" + testSessionID + "/webhooks"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			_ = json.NewEncoder(w).Encode(existing)
		case r.Method == http.MethodPost && r.URL.Path == base:
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "http://relay:8090/hook", body["url"])
			assert.Equal(t, []any{"message.received"}, body["events"])
			assert.Equal(t, "0123456789abcdef", body["secret"])
			assert.Equal(t, map[string]any{"conditions": []any{map[string]any{
				"field": "chatId", "operator": "is", "value": []any{"1@c.us", "2@g.us"}}}}, body["filters"])
			assert.Equal(t, map[string]any{"CF-Access-Client-Id": "x.access"}, body["headers"])
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": "wh-1", "url": "http://relay:8090/hook", "active": true}`)
			existing = []map[string]any{{"id": "wh-1", "url": "http://relay:8090/hook"}, {"id": "n8n", "url": "http://n8n/x"}}
		case r.Method == http.MethodPut && r.URL.Path == base+"/wh-1":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, true, body["active"])
			assert.Equal(t, map[string]any{}, body["headers"], "removed headers are cleared in OpenWA")
			fmt.Fprint(w, `{"id": "wh-1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	ctx := context.Background()
	id, created, err := ow.EnsureWebhook(ctx, "http://relay:8090/hook", "0123456789abcdef", []string{"1@c.us", "2@g.us"},
		[]Header{{Name: "CF-Access-Client-Id", Value: "x.access"}})
	require.NoError(t, err)
	assert.Equal(t, "wh-1", id)
	assert.True(t, created)

	id, created, err = ow.EnsureWebhook(ctx, "http://relay:8090/hook", "0123456789abcdef", []string{"1@c.us", "2@g.us"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "wh-1", id)
	assert.False(t, created, "existing webhook with the same URL is updated, others are left alone")
	assert.Len(t, calls, 4)
}

func TestOpenWAHTMLAnswerExplained(t *testing.T) {
	c := testOpenWA(t, "business", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		_, err := io.WriteString(w, "<html><body>login</body></html>")
		assert.NoError(t, err)
	})
	_, err := c.SessionID(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "got text/html")
	assert.Contains(t, err.Error(), "check openwa.url")
	assert.NotContains(t, err.Error(), "invalid character")
}

func TestOpenWASendsAccessTokenAndHeaders(t *testing.T) {
	var id, secret, extra string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret = r.Header.Get("CF-Access-Client-Id"), r.Header.Get("CF-Access-Client-Secret")
		extra = r.Header.Get("X-Proxy-Token")
		w.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(w, `{"id":"`+testSessionID+`","name":"business","status":"ready"}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(srv.Close)
	c := NewOpenWA(OpenWAConfig{URL: srv.URL, APIKey: "k", Session: testSessionID,
		Headers: []Header{{Name: "CF-Access-Client-Id", Value: "abc.access"},
			{Name: "CF-Access-Client-Secret", Value: "shh"}, {Name: "X-Proxy-Token", Value: "tok"}}}, slog.Default())
	_, err := c.GetSession(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "abc.access", id)
	assert.Equal(t, "shh", secret)
	assert.Equal(t, "tok", extra)
}
