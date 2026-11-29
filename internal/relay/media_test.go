package relay

import (
	"bytes"
	"context"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
}

func ffmpegGenerate(t *testing.T, args ...string) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error"}, args...)...).Output()
	require.NoError(t, err)
	return out
}

func TestImageRoundTrip(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	jpg := ffmpegGenerate(t, "-f", "lavfi", "-i", "testsrc=size=2400x1600", "-frames:v", "1", "-f", "image2", "-c:v", "mjpeg", "pipe:1")

	avif, err := transcodeImageToAVIF(ctx, jpg)
	require.NoError(t, err)
	assert.True(t, bytes.Contains(avif[:32], []byte("ftypavif")), "AVIF brand expected")

	back, err := transcodeImageToJPEG(ctx, avif)
	require.NoError(t, err)
	assert.Equal(t, []byte{0xff, 0xd8}, back[:2], "JPEG magic expected")
}

func TestAudioToOggWithDuration(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	m4a := ffmpegGenerate(t, "-f", "lavfi", "-i", "sine=d=40", "-c:a", "aac", "-f", "adts", "pipe:1")

	ogg, err := transcodeAudioToOGG(ctx, m4a)
	require.NoError(t, err)
	assert.Equal(t, "OggS", string(ogg[:4]))

	ms := getAudioDurationMs(ctx, ogg)
	assert.InDelta(t, 30000, ms, 500, "clip is capped at 30 s")
}
