package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

// garminMediaMsg is a Garmin message from Dad (a mapped sender) carrying media.
func garminMediaMsg(body string, mt gm.MediaType) gm.MessageModel {
	msg := garminMsg("+4711111111", body)
	id := uuid.New()
	msg.MediaID, msg.MediaType = &id, &mt
	return msg
}

// waMediaMsg is a WhatsApp message in Dad's chat with inline media.
func waMediaMsg(t *testing.T, typ, mime, caption string, data []byte) *WAMessage {
	t.Helper()
	return waMsg(t, fmt.Sprintf(`{
		"id": "M-%s", "type": %q, "body": %q,
		"media": {"mimetype": %q, "data": %q},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`,
		typ, typ, caption, mime, base64.StdEncoding.EncodeToString(data)))
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	return ffmpegGenerate(t, "-f", "lavfi", "-i", "testsrc=size=640x480", "-frames:v", "1", "-f", "image2", "-c:v", "mjpeg", "pipe:1")
}

func jpegSize(t *testing.T, b []byte) (w, h int) {
	t.Helper()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
	require.NoError(t, err)
	return cfg.Width, cfg.Height
}

func isJPEG(b []byte) bool { return len(b) > 2 && b[0] == 0xff && b[1] == 0xd8 }
func isAVIF(b []byte) bool { return len(b) > 32 && bytes.Contains(b[:32], []byte("ftypavif")) }

// ---------------------------------------------------------------------------
// Garmin -> WhatsApp
// ---------------------------------------------------------------------------

func TestGarminPhotoPostedAsJPEGWithCaption(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	avif, err := transcodeImageToAVIF(context.Background(), testJPEG(t))
	require.NoError(t, err)
	g.media = avif

	r.handleGarminMessage(context.Background(), garminMediaMsg("summit!", gm.MediaTypeImageAvif))

	require.Len(t, w.images, 1)
	img := w.images[0]
	assert.Equal(t, "4790000001@c.us", img.To)
	assert.Equal(t, "image/jpeg", img.Mime)
	assert.True(t, isJPEG(img.Data), "AVIF from Garmin is converted to JPEG")
	assert.Contains(t, img.Caption, "summit!")
	require.Len(t, w.sent, 1, "the text goes in the caption, not in a second message")

	// Quoting the photo in WhatsApp answers its Garmin sender.
	f, ok := r.store.Lookup("STANZA1")
	require.True(t, ok, "the photo is recorded for reply routing")
	assert.Equal(t, "+4711111111", f.GarminFrom)
}

func TestGarminPhotoCaptionRefusedFallsBackToText(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	avif, err := transcodeImageToAVIF(context.Background(), testJPEG(t))
	require.NoError(t, err)
	g.media = avif
	w.noCaption = true

	r.handleGarminMessage(context.Background(), garminMediaMsg("summit!", gm.MediaTypeImageAvif))

	require.Len(t, w.images, 1)
	assert.Empty(t, w.images[0].Caption, "retried without a caption")
	require.Len(t, w.sent, 2)
	assert.Contains(t, w.sent[1].Text, "summit!", "the text follows as its own message")
}

func TestGarminPhotoWithoutText(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	avif, err := transcodeImageToAVIF(context.Background(), testJPEG(t))
	require.NoError(t, err)
	g.media = avif

	r.handleGarminMessage(context.Background(), garminMediaMsg("", gm.MediaTypeImageAvif))

	require.Len(t, w.images, 1)
	assert.Empty(t, w.images[0].Caption)
	assert.Len(t, w.sent, 1, "only the photo")
}

func TestGarminPhotoThatIsNotAVIFReportsFailure(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	g.media = []byte("not an image")

	r.handleGarminMessage(context.Background(), garminMediaMsg("summit!", gm.MediaTypeImageAvif))

	assert.Empty(t, w.images)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "summit!")
	assert.Contains(t, w.sent[0].Text, "attachment could not be forwarded")
}

func TestGarminVoiceNotePostedAsIs(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.media = []byte("OggS fake opus")

	r.handleGarminMessage(context.Background(), garminMediaMsg("listen", gm.MediaTypeAudioOgg))

	require.Len(t, w.voices, 1)
	assert.Equal(t, []byte("OggS fake opus"), w.voices[0], "Garmin's Ogg Opus needs no conversion")
	assert.Equal(t, "audio/ogg; codecs=opus", w.voiceMime[0], "WhatsApp on iPhone drops plain audio/ogg")
	require.Len(t, w.sent, 2, "a voice note has no caption: the text is a separate message")
	assert.Equal(t, "[voice]", w.sent[0].Text)
	assert.Contains(t, w.sent[1].Text, "listen")
}

func TestGarminMediaDownloadFailureKeepsText(t *testing.T) {
	r, _, w := testRelay(t, baseConfig()) // the fake has no media to download

	r.handleGarminMessage(context.Background(), garminMediaMsg("summit!", gm.MediaTypeImageAvif))

	assert.Empty(t, w.images)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "summit!")
	assert.Contains(t, w.sent[0].Text, "attachment could not be forwarded")
}

func TestGarminUnknownMediaType(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.media = []byte{1, 2, 3}

	r.handleGarminMessage(context.Background(), garminMediaMsg("??", gm.MediaType("VideoMp4")))

	assert.Empty(t, w.images)
	assert.Empty(t, w.voices)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "attachment could not be forwarded")
}

func TestGarminMediaNotForwardedWhenDisabled(t *testing.T) {
	cfg := baseConfig()
	cfg.Forwarding.ForwardMedia = false
	r, g, w := testRelay(t, cfg)
	g.media = []byte("OggS")

	r.handleGarminMessage(context.Background(), garminMediaMsg("hi", gm.MediaTypeAudioOgg))

	assert.Empty(t, w.voices)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "attachment not forwarded")
}

// ---------------------------------------------------------------------------
// WhatsApp -> Garmin
// ---------------------------------------------------------------------------

func TestWAPhotoSentToGarminAsAVIF(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())

	r.handleWAMessage(context.Background(), waMediaMsg(t, "image", "image/jpeg", "view from here", testJPEG(t)))

	require.Len(t, g.sentMedia, 1)
	m := g.sentMedia[0]
	assert.Equal(t, []string{"+4711111111"}, m.To)
	assert.Equal(t, gm.MediaTypeImageAvif, m.Type)
	assert.True(t, isAVIF(m.Data), "JPEG from WhatsApp is converted to AVIF")
	assert.Equal(t, "view from here", m.Body, "the caption is the message text")
	assert.Empty(t, w.sent, "no notice on success")
	assert.Equal(t, 1, r.stats.snapshot().WhatsAppToGarmin)
}

func TestWAPhotoIsScaledDown(t *testing.T) {
	requireFFmpeg(t)
	r, g, _ := testRelay(t, baseConfig())
	big := ffmpegGenerate(t, "-f", "lavfi", "-i", "testsrc=size=4000x3000", "-frames:v", "1", "-f", "image2", "-c:v", "mjpeg", "pipe:1")

	r.handleWAMessage(context.Background(), waMediaMsg(t, "image", "image/jpeg", "", big))

	require.Len(t, g.sentMedia, 1)
	assert.Less(t, len(g.sentMedia[0].Data), len(big), "a large photo gets smaller for satellite")
	back, err := transcodeImageToJPEG(context.Background(), g.sentMedia[0].Data)
	require.NoError(t, err)
	w, h := jpegSize(t, back)
	assert.LessOrEqual(t, max(w, h), 1920, "longest side is at most 1920 px")
}

func TestWAGroupPhotoCaptionGetsSenderName(t *testing.T) {
	requireFFmpeg(t)
	r, g, _ := testRelay(t, baseConfig())
	m := waMsg(t, fmt.Sprintf(`{
		"id": "G1", "type": "image", "body": "look",
		"media": {"mimetype": "image/jpeg", "data": %q},
		"from": "120363000000000001@g.us", "chatId": "120363000000000001@g.us",
		"isGroup": true, "author": "4799999999@c.us", "contact": {"pushName": "Bob"}}`,
		base64.StdEncoding.EncodeToString(testJPEG(t))))

	r.handleWAMessage(context.Background(), m)

	require.Len(t, g.sentMedia, 1)
	assert.Equal(t, "Bob: look", g.sentMedia[0].Body)
}

func TestWAVoiceNoteSentToGarminAsOggWithDuration(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	aac := ffmpegGenerate(t, "-f", "lavfi", "-i", "sine=d=3", "-c:a", "aac", "-f", "adts", "pipe:1")

	r.handleWAMessage(context.Background(), waMediaMsg(t, "voice", "audio/aac", "", aac))

	require.Len(t, g.sentMedia, 1)
	m := g.sentMedia[0]
	assert.Equal(t, gm.MediaTypeAudioOgg, m.Type)
	assert.Equal(t, "OggS", string(m.Data[:4]))
	assert.Equal(t, 1, m.Opts, "the duration is sent with the voice note")
	assert.Empty(t, w.sent)
}

func TestWAAudioFileSentToGarmin(t *testing.T) {
	requireFFmpeg(t)
	r, g, _ := testRelay(t, baseConfig())
	aac := ffmpegGenerate(t, "-f", "lavfi", "-i", "sine=d=2", "-c:a", "aac", "-f", "adts", "pipe:1")

	r.handleWAMessage(context.Background(), waMediaMsg(t, "audio", "audio/aac", "", aac))

	require.Len(t, g.sentMedia, 1)
	assert.Equal(t, gm.MediaTypeAudioOgg, g.sentMedia[0].Type)
}

func TestWABrokenPhotoNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())

	r.handleWAMessage(context.Background(), waMediaMsg(t, "image", "image/jpeg", "x", []byte("not an image")))

	assert.Empty(t, g.sentMedia)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "Could not deliver to Garmin: converting image")
	assert.Equal(t, 1, r.stats.snapshot().WhatsAppToGarminFails)
}

func TestWABrokenVoiceNoteNotifiesChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())

	r.handleWAMessage(context.Background(), waMediaMsg(t, "voice", "audio/ogg", "", []byte("not audio")))

	assert.Empty(t, g.sentMedia)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "Could not deliver to Garmin: converting audio")
}

func TestWAPhotoDownloadedWhenNotInline(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	w.media = testJPEG(t)

	r.handleWAMessage(context.Background(), waMsg(t, `{
		"id": "BIG", "type": "image", "body": "",
		"media": {"mimetype": "image/jpeg", "omitted": true, "sizeBytes": 2000000},
		"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`))

	assert.Equal(t, 1, w.downloads, "fetched from OpenWA")
	require.Len(t, g.sentMedia, 1)
	assert.True(t, isAVIF(g.sentMedia[0].Data))
}

func TestWAUnsupportedMediaTypes(t *testing.T) {
	for _, typ := range []string{"video", "document", "sticker"} {
		t.Run(typ, func(t *testing.T) {
			r, g, w := testRelay(t, baseConfig())

			r.handleWAMessage(context.Background(), waMediaMsg(t, typ, "application/octet-stream", "", []byte{1}))
			assert.Empty(t, g.sent, "nothing to relay without a caption")
			require.Len(t, w.sent, 1)
			assert.True(t, strings.HasPrefix(w.sent[0].Text, "⚠️ "+typ+" messages can't be sent to Garmin"), w.sent[0].Text)

			r.handleWAMessage(context.Background(), waMsg(t, fmt.Sprintf(`{
				"id": "C-%s", "type": %q, "body": "with caption",
				"from": "4790000001@c.us", "chatId": "4790000001@c.us"}`, typ, typ)))
			require.Len(t, g.sent, 1, "the caption is still relayed")
			assert.Equal(t, "with caption", g.sent[0].Body)
			assert.Empty(t, g.sentMedia, "the file itself is not")
		})
	}
}
