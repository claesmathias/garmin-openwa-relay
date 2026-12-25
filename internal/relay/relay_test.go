package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

type sentGarmin struct {
	To   []string
	Body string
}

type sentGarminMedia struct {
	To   []string
	Body string
	Data []byte
	Type gm.MediaType
	Opts int
}

type fakeGarmin struct {
	mu        sync.Mutex
	sent      []sentGarmin
	sentMedia []sentGarminMedia
	err       error
	members   []gm.UserInfoModel
	lookups   int
	media     []byte // returned by DownloadMedia

	nextID    uuid.UUID // the ID given to sent messages
	convs     map[uuid.UUID][]gm.ConversationMessageModel
	convErr   error
	statusErr error
	detailErr map[uuid.UUID]error
	statuses  []gm.StatusReceiptsForMessage
}

func (f *fakeGarmin) GetConversations(context.Context, ...gm.GetConversationsOption) (*gm.GetConversationsModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &gm.GetConversationsModel{}
	for id := range f.convs {
		out.Conversations = append(out.Conversations, gm.ConversationMetaModel{ConversationID: id})
	}
	return out, f.convErr
}

func (f *fakeGarmin) GetUpdatedStatuses(context.Context, time.Time, ...gm.GetUpdatedStatusesOption) (*gm.GetUpdatedStatusesResponse, error) {
	return &gm.GetUpdatedStatusesResponse{StatusReceiptsForMessages: f.statuses}, f.statusErr
}

func (f *fakeGarmin) SendMessage(_ context.Context, to []string, body string, _ ...gm.SendMessageOption) (*gm.SendMessageV2Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.sent = append(f.sent, sentGarmin{To: to, Body: body})
	return &gm.SendMessageV2Response{MessageID: f.nextID}, nil
}

func (f *fakeGarmin) SendMediaMessage(ctx context.Context, to []string, body string, data []byte, mt gm.MediaType, opts ...gm.SendMessageOption) (*gm.SendMessageV2Response, error) {
	f.mu.Lock()
	if f.err == nil {
		f.sentMedia = append(f.sentMedia, sentGarminMedia{To: to, Body: body, Data: data, Type: mt, Opts: len(opts)})
	}
	f.mu.Unlock()
	return f.SendMessage(ctx, to, body, opts...)
}

func (f *fakeGarmin) DownloadMedia(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, gm.MediaType) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.media == nil {
		return nil, fmt.Errorf("not in test")
	}
	return f.media, nil
}

func (f *fakeGarmin) GetConversationDetail(_ context.Context, id uuid.UUID, _ ...gm.GetConversationDetailOption) (*gm.ConversationDetailModel, error) {
	if err := f.detailErr[id]; err != nil {
		return nil, err
	}
	if msgs, ok := f.convs[id]; ok {
		return &gm.ConversationDetailModel{Messages: msgs}, nil
	}
	return nil, fmt.Errorf("not in test")
}

func (f *fakeGarmin) GetConversationMembers(context.Context, uuid.UUID) ([]gm.UserInfoModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.members == nil {
		return nil, fmt.Errorf("not in test")
	}
	return f.members, nil
}

type sentWA struct {
	To, Text string
}

type sentImage struct {
	To, Mime, Filename, Caption string
	Data                        []byte
}

type fakeWA struct {
	mu        sync.Mutex
	n         int
	sent      []sentWA
	images    []sentImage
	voices    [][]byte
	voiceMime []string
	media     []byte // returned by DownloadMedia
	downloads int
	// noCaption makes SendImage fail when a caption is given, like a
	// gateway that does not take one.
	noCaption bool
	err       error // of sending
	imageErr  error
	textErr   error
	reactions []string
}

func (f *fakeWA) React(_ context.Context, chat, id, emoji string) error {
	if f.err != nil {
		return f.err
	}
	f.reactions = append(f.reactions, chat+" "+id+" "+emoji)
	return nil
}

func (f *fakeWA) SendText(_ context.Context, to, content string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	if f.textErr != nil && !strings.HasPrefix(content, "[") { // not from SendImage or SendVoiceNote
		return "", f.textErr
	}
	f.n++
	f.sent = append(f.sent, sentWA{To: to, Text: content})
	return fmt.Sprintf("STANZA%d", f.n), nil // Baileys sessions return the bare stanza ID
}

func (f *fakeWA) SendImage(ctx context.Context, to string, data []byte, mime, filename, caption string) (string, error) {
	f.mu.Lock()
	if f.noCaption && caption != "" {
		f.mu.Unlock()
		return "", fmt.Errorf("caption not supported")
	}
	if f.imageErr != nil {
		f.mu.Unlock()
		return "", f.imageErr
	}
	f.images = append(f.images, sentImage{To: to, Mime: mime, Filename: filename, Caption: caption, Data: data})
	f.mu.Unlock()
	return f.SendText(ctx, to, "[image] "+caption)
}

func (f *fakeWA) SendVoiceNote(ctx context.Context, to string, data []byte, mime string) (string, error) {
	f.mu.Lock()
	f.voices = append(f.voices, data)
	f.voiceMime = append(f.voiceMime, mime)
	f.mu.Unlock()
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
	cfg.Mappings[0].WhatsApp = "+47 900 00 001"
	cfg.normalize()
	assert.NoError(t, cfg.Validate(), "phone numbers are accepted")
	assert.Equal(t, "4790000001@c.us", cfg.Mappings[0].WhatsApp)

	cfg = baseConfig()
	cfg.Mappings[0].WhatsApp = "not-a-chat"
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

// Garmin's message history reports senders by the user ID it derives from
// their address (UUID v5), not by the address itself.
func garminUserID(addr string) string { return gm.PhoneToHermesUserID(addr) }

func TestGarminSenderAsUserIDMatchesMapping(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	// The mapping matches on the derived ID, without asking Garmin.
	r.handleGarminMessage(context.Background(), garminMsg(garminUserID("+4711111111"), "Camp reached"))
	require.Len(t, w.sent, 1)
	assert.Equal(t, "4790000001@c.us", w.sent[0].To)
	assert.Equal(t, "Camp reached", w.sent[0].Text)
	assert.Zero(t, g.lookups)
	f, ok := r.store.Lookup("STANZA1")
	require.True(t, ok)
	assert.Equal(t, "+4711111111", f.GarminFrom, "replies go to the address, not the ID")
}

func TestGarminOwnUserIDIsNotEchoed(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	r.handleGarminMessage(context.Background(), garminMsg(garminUserID("+4700000000"), "sent by the relay account"))
	assert.Empty(t, w.sent)
}

func TestGarminUserIDResolvedToAddressForFallbackAndReplies(t *testing.T) {
	cfg := baseConfig()
	cfg.Fallback.WhatsApp = "4790000009@c.us"
	r, g, w := testRelay(t, cfg)
	friend := "friend@example.com"
	id := garminUserID(friend)
	g.members = []gm.UserInfoModel{{UserIdentifier: &id, Address: &friend}}

	r.handleGarminMessage(context.Background(), garminMsg(id, "hello"))
	require.Len(t, w.sent, 1)
	assert.Equal(t, "*friend@example.com*: hello", w.sent[0].Text, "labelled with the address, not the ID")

	r.handleGarminMessage(context.Background(), garminMsg(id, "again"))
	assert.Equal(t, 1, g.lookups, "members are looked up once per user")

	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "U9", "type": "text", "body": "hi back",
		"from": "4790000009@c.us", "chatId": "4790000009@c.us",
		"quotedMessage": {"id": "STANZA1"}}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{friend}, g.sent[0].To, "the reply goes to the address")
}

func TestGarminSatelliteMarker(t *testing.T) {
	sat, inet := gm.SentViaSatellite, gm.SentViaInternet
	cases := []struct {
		name string
		via  *gm.SentVia
		mark bool
		want string
	}{
		{"satellite", &sat, true, "🛰️ Camp reached"},
		{"internet", &inet, true, "Camp reached"},
		{"unknown", nil, true, "Camp reached"},
		{"disabled", &sat, false, "Camp reached"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Forwarding.MarkSatellite = c.mark
			r, _, w := testRelay(t, cfg)
			msg := garminMsg("+4711111111", "Camp reached")
			msg.SentVia = c.via
			r.handleGarminMessage(context.Background(), msg)
			require.Len(t, w.sent, 1)
			assert.Equal(t, c.want, w.sent[0].Text)
		})
	}
}

// --- recipient routes -------------------------------------------------------

const inreach = "+4795555555" // the inReach user's own Garmin account

func routeConfig() Config {
	cfg := baseConfig()
	cfg.Routes = []Route{
		{Name: "Mom", Garmin: []string{"Mom@Mail.com", "+47 933 33 333"}, WhatsApp: []string{"+47 933 33 333", "120363000000000777@g.us"}},
		{Name: "Family", Garmin: []string{"family@mail.com"}, WhatsApp: []string{"120363000000000777@g.us", "4794444444@c.us"}},
	}
	return cfg
}

// membersFor builds conversation members the way Garmin returns them.
func membersFor(addrs ...string) []gm.UserInfoModel {
	var out []gm.UserInfoModel
	for _, a := range addrs {
		id := garminUserID(normalizeGarminAddr(a))
		out = append(out, gm.UserInfoModel{UserIdentifier: &id, Address: &a})
	}
	return out
}

func TestRouteConfigNormalizesAndValidates(t *testing.T) {
	cfg := routeConfig()
	cfg.normalize()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []string{"mom@mail.com", "+4793333333"}, cfg.Routes[0].Garmin)
	assert.Equal(t, []string{"4793333333@c.us", "120363000000000777@g.us"}, cfg.Routes[0].WhatsApp)

	cfg = routeConfig()
	cfg.Routes[0].WhatsApp = nil
	cfg.normalize()
	assert.ErrorContains(t, cfg.Validate(), "at least one whatsapp")

	cfg = routeConfig()
	cfg.Routes[1].Garmin = nil
	cfg.normalize()
	assert.ErrorContains(t, cfg.Validate(), "at least one garmin")

	cfg = routeConfig()
	cfg.Routes[0].WhatsApp = []string{"4790000001@c.us"} // Dad's mapped chat
	cfg.normalize()
	assert.ErrorContains(t, cfg.Validate(), "also a mapping")

	cfg = routeConfig()
	cfg.Mappings = nil
	cfg.normalize()
	assert.NoError(t, cfg.Validate(), "routes alone are enough")
}

func TestGarminMessageRoutedByRecipient(t *testing.T) {
	r, g, w := testRelay(t, routeConfig())
	var delivered int
	r.markDelivered = func(_, _ uuid.UUID) { delivered++ }
	// inReach → {relay, mom@mail.com}: a group conversation with three members.
	g.members = membersFor("+4700000000", inreach, "mom@mail.com")

	msg := garminMsg(garminUserID(inreach), "Summit!")
	r.handleGarminMessage(context.Background(), msg)

	require.Len(t, w.sent, 2, "both of Mom's chats")
	assert.Equal(t, "4793333333@c.us", w.sent[0].To)
	assert.Equal(t, "120363000000000777@g.us", w.sent[1].To)
	assert.Equal(t, "*"+inreach+"*: Summit!", w.sent[0].Text, "labelled with the sender's address")
	assert.Equal(t, 1, delivered, "marked delivered once")
}

func TestGarminMessageToSeveralRoutesIsPostedOncePerChat(t *testing.T) {
	r, g, w := testRelay(t, routeConfig())
	g.members = membersFor("+4700000000", inreach, "+4793333333", "family@mail.com")
	r.handleGarminMessage(context.Background(), garminMsg(inreach, "Home at 6"))

	var chats []string
	for _, s := range w.sent {
		chats = append(chats, s.To)
	}
	assert.Equal(t, []string{"4793333333@c.us", "120363000000000777@g.us", "4794444444@c.us"}, chats,
		"the shared group gets the message once")
}

func TestRouteUsesToFieldAndMappingName(t *testing.T) {
	cfg := routeConfig()
	cfg.Mappings = append(cfg.Mappings, Mapping{Name: "Mathias", Garmin: inreach, WhatsApp: "4796666666@c.us"})
	r, _, w := testRelay(t, cfg)
	msg := garminMsg(inreach, "ok")
	msg.To = []string{"family@mail.com", "+4700000000"}
	r.handleGarminMessage(context.Background(), msg)

	require.Len(t, w.sent, 2)
	assert.Equal(t, "*Mathias*: ok", w.sent[0].Text, "the sender's mapping names it")
	assert.NotContains(t, []string{w.sent[0].To, w.sent[1].To}, "4796666666@c.us", "a route match replaces the sender mapping")
}

func TestNoRouteMatchFallsBackToSenderMapping(t *testing.T) {
	cfg := routeConfig()
	cfg.Mappings = append(cfg.Mappings, Mapping{Name: "Mathias", Garmin: inreach, WhatsApp: "4796666666@c.us"})
	r, g, w := testRelay(t, cfg)
	g.members = membersFor("+4700000000", inreach) // sent to the relay only

	r.handleGarminMessage(context.Background(), garminMsg(garminUserID(inreach), "just to the relay"))
	require.Len(t, w.sent, 1)
	assert.Equal(t, "4796666666@c.us", w.sent[0].To)
	assert.Equal(t, "just to the relay", w.sent[0].Text)
}

func TestRouteChatReplyGoesBackToSender(t *testing.T) {
	r, g, w := testRelay(t, routeConfig())

	// Before any Garmin message, a reply has nowhere to go.
	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "R0", "type": "text", "body": "hello?", "contact": {"pushName": "Mom"},
		"from": "4793333333@c.us", "chatId": "4793333333@c.us"}`))
	assert.Empty(t, g.sent)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "no recent Garmin message")

	g.members = membersFor("+4700000000", inreach, "mom@mail.com")
	r.handleGarminMessage(context.Background(), garminMsg(garminUserID(inreach), "Summit!"))

	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "R1", "type": "text", "body": "Well done!", "contact": {"pushName": "Mom"},
		"from": "4793333333@c.us", "chatId": "4793333333@c.us"}`))
	require.Len(t, g.sent, 1)
	assert.Equal(t, []string{inreach}, g.sent[0].To, "back to the sender, as an address")
	assert.Equal(t, "Mom: Well done!", g.sent[0].Body, "route chats always name the WhatsApp sender")
}

func TestInboundChatsIncludeRouteChats(t *testing.T) {
	r, _, _ := testRelay(t, routeConfig())
	chats := r.inboundChats()
	for _, c := range []string{"4793333333@c.us", "120363000000000777@g.us", "4794444444@c.us"} {
		assert.Contains(t, chats, c)
	}
}

func TestMsgStoreLatest(t *testing.T) {
	s, err := NewMsgStore(t.TempDir(), 7)
	require.NoError(t, err)
	_, ok := s.Latest("c@c.us")
	assert.False(t, ok)
	require.NoError(t, s.Add(Forwarded{Stanza: "A", ChatID: "c@c.us", GarminFrom: "old", SentAt: time.Now().Add(-time.Hour)}))
	require.NoError(t, s.Add(Forwarded{Stanza: "B", ChatID: "c@c.us", GarminFrom: "new", SentAt: time.Now()}))
	require.NoError(t, s.Add(Forwarded{Stanza: "C", ChatID: "other@c.us", GarminFrom: "x", SentAt: time.Now().Add(time.Minute)}))
	f, ok := s.Latest("c@c.us")
	require.True(t, ok)
	assert.Equal(t, "new", f.GarminFrom)
}

func TestLoadRoutesFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
garmin: {phone: "+4700000000"}
openwa:
  url: http://openwa:2785
  session: test
  webhook: {listen: ":8090", url: "http://relay:8090/webhooks/openwa", secret: "0123456789abcdef0123"}
routes:
  - name: "Mom"
    garmin: ["Mom@Example.com", "+47 911 11 111"]
    whatsapp: ["+47 911 11 111", "120363012345678901@g.us"]
`), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, Route{Name: "Mom", Garmin: []string{"mom@example.com", "+4791111111"},
		WhatsApp: []string{"4791111111@c.us", "120363012345678901@g.us"}}, cfg.Routes[0])
	assert.True(t, cfg.Forwarding.MarkSatellite, "defaults survive a partial file")
}
