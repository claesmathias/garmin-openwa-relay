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
	mu        sync.Mutex
	n         int
	sent      []sentWA
	media     []byte // returned by DownloadMedia
	downloads int
}

func (f *fakeWA) SendText(_ context.Context, to, content string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.sent = append(f.sent, sentWA{To: to, Text: content})
	return fmt.Sprintf("STANZA%d", f.n), nil // Baileys sessions return the bare stanza ID
}

func (f *fakeWA) SendImage(ctx context.Context, to string, _ []byte, _, _, caption string) (string, error) {
	return f.SendText(ctx, to, "[image] "+caption)
}

func (f *fakeWA) SendVoiceNote(ctx context.Context, to string, _ []byte, _ string) (string, error) {
	return f.SendText(ctx, to, "[voice]")
}

func (f *fakeWA) DownloadMedia(_ context.Context, _, _ string, maxBytes int64) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloads++
	if f.media == nil {
		return nil, "", fmt.Errorf("not in test")
	}
	if maxBytes > 0 && int64(len(f.media)) > maxBytes {
		return nil, "", errMediaTooLarge
	}
	return f.media, "image/jpeg", nil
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
	cfg.OpenWA.Session = "test"
	cfg.OpenWA.Webhook.URL = "http://relay:8090/webhooks/openwa"
	cfg.OpenWA.Webhook.Secret = "0123456789abcdef0123"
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
		"id": "ABC", "type": "text", "body": "Stay safe!",
		"from": "4790000001@c.us", "chatId": "4790000001@c.us", "fromMe": false}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{"+4711111111"}, g.sent[0].To)
	assert.Equal(t, "Stay safe!", g.sent[0].Body)
}

func TestWAGroupMessageGetsSenderPrefix(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "XYZ", "type": "text", "body": "ok",
		"from": "120363000000000001@g.us", "chatId": "120363000000000001@g.us",
		"isGroup": true, "author": "4791111111@c.us", "contact": {"pushName": "Bob"}}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{"+4722222222"}, g.sent[0].To)
	assert.Equal(t, "Bob: ok", g.sent[0].Body)
}

func TestWAUnknownChatIsIgnoredSilently(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "S1", "type": "text", "body": "spam",
		"from": "4795555555@c.us", "chatId": "4795555555@c.us"}`))
	assert.Empty(t, g.sent)
	assert.Empty(t, w.sent, "strangers must not get replies from the bot")
}

func TestWAFromMeIsIgnored(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "S2", "type": "text", "body": "echo",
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
		"id": "U1", "type": "text", "body": "where?",
		"from": "4790000009@c.us", "chatId": "4790000009@c.us"}`))
	assert.Empty(t, g.sent)
	require.Len(t, w.sent, 2)
	assert.Contains(t, w.sent[1].Text, "quote")

	// Quoting the forwarded message routes back to the original Garmin sender.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "U2", "type": "text", "body": "On my way",
		"from": "4790000009@c.us", "chatId": "4790000009@c.us",
		"quotedMessage": {"id": "STANZA1", "body": "*+4799999999*: Need a pickup"}}`))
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
		"id": "Q", "type": "text", "body": "hijack",
		"from": "4795555555@c.us", "chatId": "4795555555@c.us",
		"quotedMessage": {"id": "STANZA1", "body": "secret"}}`))
	assert.Empty(t, g.sent)
}

func TestWAUnsupportedTypeNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "V", "type": "video", "body": "look",
		"media": {"mimetype": "video/mp4", "omitted": true, "sizeBytes": 9000000},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	require.Len(t, g.sent, 1, "caption is still relayed")
	assert.Equal(t, "look", g.sent[0].Body)
	require.Len(t, w.sent, 1)
	assert.True(t, strings.HasPrefix(w.sent[0].Text, "⚠️ video messages"))
}

func TestWAGarminErrorNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.err = fmt.Errorf("HTTP 500")
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "E", "type": "text", "body": "hello",
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "Could not deliver to Garmin")
}

func TestWALocation(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "L", "type": "location", "body": "",
		"location": {"latitude": 59.9139, "longitude": 10.7522, "description": "Oslo"},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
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

	cfg = baseConfig()
	cfg.OpenWA.Session = ""
	assert.ErrorContains(t, cfg.Validate(), "openwa.session")

	cfg = baseConfig()
	cfg.OpenWA.Webhook.Secret = "short"
	assert.ErrorContains(t, cfg.Validate(), "secret")
}

func TestWADuplicateDeliveryIsDropped(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	m := `{"id": "D1", "type": "text", "body": "once", "from": "4790000001@c.us", "chatId": "4790000001@c.us"}`
	r.handleWAMessage(context.Background(), waMsg(t, m))
	r.handleWAMessage(context.Background(), waMsg(t, m))
	assert.Len(t, g.sent, 1)
}

func TestWAMediaDownloadRespectsLimit(t *testing.T) {
	cfg := baseConfig()
	cfg.OpenWA.MaxMediaMB = 1
	r, g, w := testRelay(t, cfg)

	// Declared size over the limit: refused without downloading.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "BIG", "type": "image", "body": "",
		"media": {"mimetype": "image/jpeg", "omitted": true, "sizeBytes": 5000000},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	assert.Empty(t, g.sent)
	assert.Zero(t, w.downloads)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "limit is 1 MB")

	// Omitted media of unknown size is downloaded, capped at the limit.
	w.media = make([]byte, 2<<20)
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "BIG2", "type": "image", "body": "",
		"media": {"mimetype": "image/jpeg", "omitted": true},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))
	assert.Equal(t, 1, w.downloads)
	assert.Empty(t, g.sent)
	assert.Contains(t, w.sent[1].Text, "over the 1 MB limit")
}

func TestInlineMediaDecoding(t *testing.T) {
	m := waMsg(t, `{"id": "I", "type": "image", "media": {"mimetype": "image/jpeg", "data": "AQID"}}`)
	data, ok := m.InlineMedia()
	require.True(t, ok)
	assert.Equal(t, []byte{1, 2, 3}, data)

	m = waMsg(t, `{"id": "I", "type": "image", "media": {"mimetype": "image/jpeg", "data": "data:image/jpeg;base64,AQID"}}`)
	data, ok = m.InlineMedia()
	require.True(t, ok)
	assert.Equal(t, []byte{1, 2, 3}, data)

	m = waMsg(t, `{"id": "I", "type": "image", "media": {"mimetype": "image/jpeg", "omitted": true, "sizeBytes": 3}}`)
	_, ok = m.InlineMedia()
	assert.False(t, ok)
}

func TestOnWebhookQueuesAndSignalsBusy(t *testing.T) {
	r, _, _ := testRelay(t, baseConfig())
	r.waQ = make(chan *WAMessage, 1)
	d := WebhookDelivery{Event: "message.received", Data: json.RawMessage(`{"id": "W1", "type": "text", "body": "x", "chatId": "4790000001@c.us"}`)}
	assert.Equal(t, WebhookAccepted, r.onWebhook(d))
	assert.Equal(t, WebhookBusy, r.onWebhook(d), "full queue must make OpenWA retry")
	assert.Equal(t, WebhookAccepted, r.onWebhook(WebhookDelivery{Event: "session.status"}), "other events are acknowledged")
	m := <-r.waQ
	assert.Equal(t, "W1", m.ID)
}

func TestInboundChatsCoverMappingsAndFallback(t *testing.T) {
	cfg := baseConfig()
	cfg.Fallback.WhatsApp = "4790000009@c.us"
	r, _, _ := testRelay(t, cfg)
	assert.Equal(t, []string{"120363000000000001@g.us", "4790000001@c.us", "4790000009@c.us"}, r.inboundChats())
}

func TestStanzaID(t *testing.T) {
	assert.Equal(t, "3EB0C767", stanzaID("true_4712345678@c.us_3EB0C767"))
	assert.Equal(t, "3EB0C7", stanzaID("false_120363@g.us_3EB0C7_4799@c.us"))
	assert.Equal(t, "RAW", stanzaID("RAW"))
}
