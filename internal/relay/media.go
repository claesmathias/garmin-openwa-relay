package relay

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Garmin carries images as AVIF and audio as mono Ogg Opus. WhatsApp does not
// render AVIF, so images are converted to JPEG on the way out; WhatsApp media
// is converted to Garmin's formats on the way in. All conversion uses ffmpeg.

// transcodeImageToJPEG converts an image (e.g. Garmin's AVIF) to JPEG.
// The input is written to a temp file because the AVIF/ISOBMFF demuxer
// needs seekable input.
func transcodeImageToJPEG(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	in, err := writeTemp("garmin-img-*.avif", data)
	if err != nil {
		return nil, err
	}
	defer os.Remove(in)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", in,
		"-frames:v", "1",
		"-c:v", "mjpeg", "-q:v", "3",
		"-f", "image2", "pipe:1",
	)
	return runFFmpeg(cmd, nil)
}

// transcodeImageToAVIF converts an image (JPEG, PNG, WebP, ...) to AVIF,
// capped at 1920px. The AVIF muxer requires seekable output, so it writes to a temp file.
func transcodeImageToAVIF(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	out, err := writeTemp("garmin-avif-*.avif", nil)
	if err != nil {
		return nil, err
	}
	defer os.Remove(out)

	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-frames:v", "1",
		"-vf", "scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease:flags=lanczos",
	}
	args = append(args, av1EncoderArgs()...)
	args = append(args, "-y", out)
	if _, err := runFFmpeg(exec.CommandContext(ctx, "ffmpeg", args...), data); err != nil {
		return nil, err
	}
	return os.ReadFile(out)
}

// transcodeAudioToOGG converts audio (WhatsApp voice notes, MP3, M4A, ...) to
// mono 16 kbps Ogg Opus, limited to 30 seconds for satellite bandwidth.
func transcodeAudioToOGG(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-t", "30",
		"-ar", "48000",
		"-ac", "1",
		"-c:a", "libopus",
		"-b:a", "16k",
		"-f", "ogg", "pipe:1",
	)
	return runFFmpeg(cmd, data)
}

var (
	av1Once sync.Once
	av1Args []string
)

// av1EncoderArgs picks an AV1 encoder: libaom-av1 (Alpine/Docker builds) or,
// failing that, libsvtav1 (e.g. Homebrew builds), which only supports 4:2:0.
func av1EncoderArgs() []string {
	av1Once.Do(func() {
		av1Args = []string{"-c:v", "libaom-av1", "-crf", "30", "-b:v", "0", "-cpu-used", "6", "-pix_fmt", "yuv444p"}
		out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
		if err == nil && !bytes.Contains(out, []byte("libaom-av1")) && bytes.Contains(out, []byte("libsvtav1")) {
			av1Args = []string{"-c:v", "libsvtav1", "-crf", "30", "-preset", "8", "-pix_fmt", "yuv420p"}
		}
	})
	return av1Args
}

// getAudioDurationMs returns the duration of an Ogg clip in milliseconds,
// or 0 if ffprobe is unavailable or the duration cannot be determined.
// The clip is probed from a file: Ogg duration is N/A when read from a pipe.
func getAudioDurationMs(ctx context.Context, data []byte) int {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return 0
	}
	in, err := writeTemp("garmin-audio-*.ogg", data)
	if err != nil {
		return 0
	}
	defer os.Remove(in)
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		in,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return 0
	}
	var secs float64
	if _, err := fmt.Sscanf(strings.TrimSpace(out.String()), "%f", &secs); err != nil {
		return 0
	}
	return int(secs * 1000)
}

func runFFmpeg(cmd *exec.Cmd, stdin []byte) ([]byte, error) {
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func writeTemp(pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	defer f.Close()
	if data != nil {
		if _, err := f.Write(data); err != nil {
			os.Remove(f.Name())
			return "", fmt.Errorf("writing temp file: %w", err)
		}
	}
	return f.Name(), nil
}
