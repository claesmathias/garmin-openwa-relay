package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testOpenWA(t *testing.T, h http.HandlerFunc) *OpenWA {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewOpenWA(OpenWAConfig{URL: srv.URL, APIKey: "k3y"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestSendTextRequestShape(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/messages/sendText", r.URL.Path)
		assert.Equal(t, "k3y", r.Header.Get("X-API-Key"))
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]string{"to": "4712345678@c.us", "content": "hi"}, body)
		fmt.Fprint(w, `{"success": true, "data": "true_4712345678@c.us_3EB0"}`)
	})
	id, err := ow.SendText(context.Background(), "4712345678@c.us", "hi")
	require.NoError(t, err)
	assert.Equal(t, "true_4712345678@c.us_3EB0", id)
}

func TestSendImageUsesDataURLAndCaptionOption(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/messages/sendImage", r.URL.Path)
		var body struct {
			To       string            `json:"to"`
			File     string            `json:"file"`
			Filename string            `json:"filename"`
			Options  map[string]string `json:"options"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "data:image/jpeg;base64,AQID", body.File)
		assert.Equal(t, "pic.jpg", body.Filename)
		assert.Equal(t, "look", body.Options["caption"])
		fmt.Fprint(w, `{"success": true, "data": "true_x@c.us_IMG"}`)
	})
	_, err := ow.SendImage(context.Background(), "x@c.us", []byte{1, 2, 3}, "image/jpeg", "pic.jpg", "look")
	require.NoError(t, err)
}

func TestCallErrorShapes(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error": "API not available until the session is truly ready", "status": 503}`)
	})
	_, err := ow.SendText(context.Background(), "x@c.us", "hi")
	var owErr *OpenWAError
	require.ErrorAs(t, err, &owErr)
	assert.Equal(t, 503, owErr.Status)
	assert.Contains(t, owErr.Msg, "truly ready")
}

func TestDecryptMedia(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/media/decrypt", r.URL.Path)
		var body struct {
			Message map[string]any `json:"message"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "image", body.Message["type"])
		fmt.Fprint(w, `{"success": true, "data": "data:image/jpeg;base64,/9j/"}`)
	})
	data, mime, err := ow.DecryptMedia(context.Background(), json.RawMessage(`{"type":"image","id":"x"}`))
	require.NoError(t, err)
	assert.Equal(t, "image/jpeg", mime)
	assert.Equal(t, []byte{0xff, 0xd8, 0xff}, data)
}

func TestHealth(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/health", r.URL.Path)
		fmt.Fprint(w, `{"connected": true, "session": {"ready": true}}`)
	})
	ready, _, err := ow.Health(context.Background())
	require.NoError(t, err)
	assert.True(t, ready)
}

func TestSubscribeParsesSSE(t *testing.T) {
	ow := testOpenWA(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/events", r.URL.Path)
		assert.Equal(t, "message.received", r.URL.Query().Get("topics"))
		assert.Equal(t, "k3y", r.Header.Get("X-API-Key"))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": keep-alive\n\n")
		fmt.Fprint(w, "id: 1\nevent: message.received\n")
		fmt.Fprint(w, `data: {"id":"1","event":"message.received","sessionId":"s","ts":1,"payload":{"message":{"id":"false_1@c.us_A","type":"chat","body":"hello","from":"1@c.us"}}}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan EventEnvelope, 1)
	go ow.Subscribe(ctx, []string{"message.received"}, func(e EventEnvelope) {
		got <- e
		cancel()
	})

	select {
	case e := <-got:
		assert.Equal(t, "message.received", e.Event)
		raw, ok := e.Message()
		require.True(t, ok)
		m, err := ParseWAMessage(raw)
		require.NoError(t, err)
		assert.Equal(t, "hello", m.Text())
		assert.Equal(t, "1@c.us", m.Chat())
	case <-time.After(5 * time.Second):
		t.Fatal("no event received")
	}
}

func TestReadSSEMultilineData(t *testing.T) {
	var got []string
	_ = readSSE(strings.NewReader("data: a\ndata: b\n\ndata: c\n"), func(_, d string) { got = append(got, d) })
	assert.Equal(t, []string{"a\nb", "c"}, got)
}

func TestParseDataURL(t *testing.T) {
	data, mime, err := parseDataURL("data:audio/ogg; codecs=opus;base64,T2dnUw==")
	require.NoError(t, err)
	assert.Equal(t, "audio/ogg", mime)
	assert.Equal(t, "OggS", string(data))

	_, _, err = parseDataURL("https://example.com/x.jpg")
	assert.Error(t, err)
}
