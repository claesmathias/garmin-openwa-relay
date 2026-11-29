package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

type sentGarmin struct {
	To   []string
	Body string
}

type fakeGarmin struct {
	mu   sync.Mutex
	sent []sentGarmin
	err  error
}

func (f *fakeGarmin) SendMessage(_ context.Context, to []string, body string, _ ...gm.SendMessageOption) (*gm.SendMessageV2Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.sent = append(f.sent, sentGarmin{To: to, Body: body})
	return &gm.SendMessageV2Response{}, nil
}

func (f *fakeGarmin) SendMediaMessage(ctx context.Context, to []string, body string, _ []byte, _ gm.MediaType, opts ...gm.SendMessageOption) (*gm.SendMessageV2Response, error) {
	return f.SendMessage(ctx, to, body, opts...)
}

func (f *fakeGarmin) DownloadMedia(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, gm.MediaType) ([]byte, error) {
	return nil, fmt.Errorf("not in test")
}

func (f *fakeGarmin) GetConversationDetail(context.Context, uuid.UUID, ...gm.GetConversationDetailOption) (*gm.ConversationDetailModel, error) {
	return nil, fmt.Errorf("not in test")
}

type sentWA struct {
	To, Text string
}

type fakeWA struct {
	mu   sync.Mutex
	n    int
	sent []sentWA
}

func (f *fakeWA) SendText(_ context.Context, to, content string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.sent = append(f.sent, sentWA{To: to, Text: content})
	return fmt.Sprintf("true_%s_STANZA%d", to, f.n), nil
}

func (f *fakeWA) SendImage(ctx context.Context, to string, _ []byte, _, _, caption string) (string, error) {
	return f.SendText(ctx, to, "[image] "+caption)
}

func (f *fakeWA) SendVoiceNote(ctx context.Context, to string, _ []byte, _ string) (string, error) {
	return f.SendText(ctx, to, "[voice]")
}

func (f *fakeWA) DecryptMedia(context.Context, json.RawMessage) ([]byte, string, error) {
	return nil, "", fmt.Errorf("not in test")
}

func testRelay(t *testing.T, cfg Config) (*Relay, *fakeGarmin, *fakeWA) {
	t.Helper()
	cfg.normalize()
	require.NoError(t, cfg.Validate())
	store, err := NewMsgStore(t.TempDir(), 7)
	require.NoError(t, err)
	g, w := &fakeGarmin{}, &fakeWA{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newRelay(&cfg, log, g, w, store), g, w
}

func baseConfig() Config {
	cfg := DefaultConfig()
	cfg.Garmin.Phone = "+4700000000"
	cfg.Mappings = []Mapping{
		{Name: "Dad", Garmin: "+47 111 11 111", WhatsApp: "4790000001@c.us"},
		{Name: "Alice", Garmin: "+4722222222", WhatsApp: "120363000000000001@g.us"},
	}
	return cfg
}

func garminMsg(from, body string) gm.MessageModel {
	return gm.MessageModel{
		MessageID:      uuid.New(),
		ConversationID: uuid.New(),
		From:           &from,
		MessageBody:    &body,
	}
}

func waMsg(t *testing.T, js string) *WAMessage {
	t.Helper()
	m, err := ParseWAMessage(json.RawMessage(js))
	require.NoError(t, err)
	return m
}

func TestGarminToMappedDirectChat(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	var delivered []uuid.UUID
	r.markDelivered = func(_, id uuid.UUID) { delivered = append(delivered, id) }

	msg := garminMsg("+4711111111", "Camp reached")
	r.handleGarminMessage(context.Background(), msg)

	require.Len(t, w.sent, 1)
	assert.Equal(t, "4790000001@c.us", w.sent[0].To)
	assert.Equal(t, "Camp reached", w.sent[0].Text, "1:1 chat needs no label")
	assert.Equal(t, []uuid.UUID{msg.MessageID}, delivered)

	// Same message again (e.g. after a reconnect) is dropped.
	r.handleGarminMessage(context.Background(), msg)
	assert.Len(t, w.sent, 1)
}

func TestGarminToGroupIsLabelled(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	r.handleGarminMessage(context.Background(), garminMsg("+4722222222", "hi"))
	require.Len(t, w.sent, 1)
	assert.Equal(t, "*Alice*: hi", w.sent[0].Text)
}

func TestGarminLocationFormatting(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	msg := garminMsg("+4711111111", "")
	lat, lon, alt := 61.123456, 8.5, 1450.0
	msg.UserLocation = &gm.UserLocation{LatitudeDegrees: &lat, LongitudeDegrees: &lon, ElevationMeters: &alt}
	r.handleGarminMessage(context.Background(), msg)
	require.Len(t, w.sent, 1)
	assert.Equal(t, "📍 61.12346, 8.50000 · 1450 m\nhttps://www.google.com/maps?q=61.123456,8.500000", w.sent[0].Text)
}

func TestGarminUnmappedWithoutFallbackIsDropped(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	r.handleGarminMessage(context.Background(), garminMsg("+4799999999", "who?"))
	assert.Empty(t, w.sent)
}

func TestGarminOwnMessagesAreNotEchoed(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	r.handleGarminMessage(context.Background(), garminMsg("+4700000000", "sent by relay"))
	assert.Empty(t, w.sent)
}

func TestWAMappedChatRoutesToGarmin(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000001@c.us_ABC", "type": "chat", "body": "Stay safe!",
		"from": "4790000001@c.us", "chatId": "4790000001@c.us", "fromMe": false}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{"+4711111111"}, g.sent[0].To)
	assert.Equal(t, "Stay safe!", g.sent[0].Body)
}

func TestWAGroupMessageGetsSenderPrefix(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_120363000000000001@g.us_XYZ_4791111111@c.us", "type": "chat", "body": "ok",
		"from": "120363000000000001@g.us", "chatId": {"_serialized": "120363000000000001@g.us"},
		"isGroupMsg": true, "sender": {"id": "4791111111@c.us", "pushname": "Bob"}}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{"+4722222222"}, g.sent[0].To)
	assert.Equal(t, "Bob: ok", g.sent[0].Body)
}

func TestWAUnknownChatIsIgnoredSilently(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4795555555@c.us_S1", "type": "chat", "body": "spam",
		"from": "4795555555@c.us", "chatId": "4795555555@c.us"}`))
	assert.Empty(t, g.sent)
	assert.Empty(t, w.sent, "strangers must not get replies from the bot")
}

func TestWAFromMeIsIgnored(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "true_4790000001@c.us_S2", "type": "chat", "body": "echo",
		"to": "4790000001@c.us", "chatId": "4790000001@c.us", "fromMe": true}`))
	assert.Empty(t, g.sent)
}

func TestFallbackRequiresQuotedReply(t *testing.T) {
	cfg := baseConfig()
	cfg.Fallback.WhatsApp = "4790000009@c.us"
	r, g, w := testRelay(t, cfg)

	// Unmapped Garmin sender lands in the fallback chat, labelled.
	r.handleGarminMessage(context.Background(), garminMsg("+4799999999", "Need a pickup"))
	require.Len(t, w.sent, 1)
	assert.Equal(t, "4790000009@c.us", w.sent[0].To)
	assert.Equal(t, "*+4799999999*: Need a pickup", w.sent[0].Text)

	// An unquoted message in the fallback chat gets a hint, nothing to Garmin.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000009@c.us_U1", "type": "chat", "body": "where?",
		"from": "4790000009@c.us", "chatId": "4790000009@c.us"}`))
	assert.Empty(t, g.sent)
	require.Len(t, w.sent, 2)
	assert.Contains(t, w.sent[1].Text, "quote")

	// Quoting the forwarded message routes back to the original Garmin sender.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000009@c.us_U2", "type": "chat", "body": "On my way",
		"from": "4790000009@c.us", "chatId": "4790000009@c.us",
		"quotedMsgObj": {"id": "true_4790000009@c.us_STANZA1"}}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{"+4799999999"}, g.sent[0].To)
	assert.Equal(t, "On my way", g.sent[0].Body)
}

func TestQuoteFromAnotherChatDoesNotRoute(t *testing.T) {
	cfg := baseConfig()
	cfg.Fallback.WhatsApp = "4790000009@c.us"
	r, g, _ := testRelay(t, cfg)
	r.handleGarminMessage(context.Background(), garminMsg("+4799999999", "secret"))

	// A different (unmapped) chat quoting that stanza must not reach Garmin.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4795555555@c.us_Q", "type": "chat", "body": "hijack",
		"from": "4795555555@c.us", "chatId": "4795555555@c.us",
		"quotedStanzaID": "STANZA1"}`))
	assert.Empty(t, g.sent)
}

func TestWAUnsupportedTypeNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000001@c.us_V", "type": "video", "caption": "look",
		"body": "/9j/4AAQSkZJRgABAQ", "from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	require.Len(t, g.sent, 1, "caption is still relayed")
	assert.Equal(t, "look", g.sent[0].Body, "base64 thumbnail body must not be used as text")
	require.Len(t, w.sent, 1)
	assert.True(t, strings.HasPrefix(w.sent[0].Text, "⚠️ video messages"))
}

func TestWAGarminErrorNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.err = fmt.Errorf("HTTP 500")
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000001@c.us_E", "type": "chat", "body": "hello",
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "Could not deliver to Garmin")
}

func TestWALocation(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "false_4790000001@c.us_L", "type": "location", "lat": 59.9139, "lng": 10.7522,
		"loc": "Oslo", "from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, "📍 59.91390, 10.75220 Oslo", g.sent[0].Body)
}

func TestConfigValidation(t *testing.T) {
	cfg := baseConfig()
	cfg.Mappings[0].WhatsApp = "+4790000001"
	cfg.normalize()
	assert.ErrorContains(t, cfg.Validate(), "not a chat ID")

	cfg = baseConfig()
	cfg.Mappings[1].Garmin = "+47 11111111"
	cfg.normalize()
	assert.ErrorContains(t, cfg.Validate(), "more than once")

	cfg = baseConfig()
	cfg.Mappings = nil
	assert.ErrorContains(t, cfg.Validate(), "at least one")
}

func TestStanzaID(t *testing.T) {
	assert.Equal(t, "3EB0C767", stanzaID("true_4712345678@c.us_3EB0C767"))
	assert.Equal(t, "3EB0C7", stanzaID("false_120363@g.us_3EB0C7_4799@c.us"))
	assert.Equal(t, "RAW", stanzaID("RAW"))
}
