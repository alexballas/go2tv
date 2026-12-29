package utils

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// offsetSourceFixture renders a source whose container starts past zero, the way
// broadcast .ts files do, plus an external caption file counting from the start
// of the media. It skips when FFmpeg or libass is unavailable.
func offsetSourceFixture(t *testing.T, duration, offset int, cue string) (ffmpegPath, media, subs string) {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	if !ffmpegFilterAvailable(ffmpegPath, "subtitles") {
		t.Skip("libass unavailable")
	}
	dir := t.TempDir()
	media = filepath.Join(dir, "offset.ts")
	subs = filepath.Join(dir, "captions.srt")
	caption := "1\n" + cue + "\nVisible caption\n"
	if err := os.WriteFile(subs, []byte(caption), 0o600); err != nil {
		t.Fatal(err)
	}
	// Black video keeps the caption the only bright content in a frame.
	fixture := exec.Command(ffmpegPath, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("color=size=320x180:rate=10:duration=%d", duration),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", duration),
		"-map", "0:v", "-map", "1:a", "-c:v", "mpeg2video", "-g", "10", "-c:a", "mp2",
		"-output_ts_offset", strconv.Itoa(offset), media)
	if output, err := fixture.CombinedOutput(); err != nil {
		t.Fatalf("create offset fixture: %v: %s", err, output)
	}
	return ffmpegPath, media, subs
}

// TestExternalSubtitleBurnKeepsCueAfterSeek pins that a burned external caption
// stays at its own time when the source starts past zero and the user seeks. The
// container keeps its start time under -copyts, so the captions filter has to see
// media time instead of container time.
func TestExternalSubtitleBurnKeepsCueAfterSeek(t *testing.T) {
	ffmpegPath, media, subs := offsetSourceFixture(t, 15, 5, "00:00:07,000 --> 00:00:09,000")
	origin := subtitleBurnFromZero(context.Background(), ffmpegPath, media)
	if origin <= 0 {
		t.Fatalf("fixture container starts at %v, want a positive start time", origin)
	}

	protocols := []struct {
		name, extension string
		serve           func(context.Context, string, *exec.Cmd, *TranscodeOptions) error
	}{
		{"DLNA", ".ts", func(ctx context.Context, output string, command *exec.Cmd, opts *TranscodeOptions) error {
			file, err := os.Create(output)
			if err != nil {
				return err
			}
			defer file.Close()
			if err := ServeDLNATranscodedStream(ctx, file, media, command, opts); err != nil {
				return err
			}
			return file.Close()
		}},
		{"Chromecast", ".mp4", func(ctx context.Context, output string, command *exec.Cmd, opts *TranscodeOptions) error {
			var buffer bytes.Buffer
			if err := ServeChromecastTranscodedStream(ctx, &buffer, media, command, opts); err != nil {
				return err
			}
			return os.WriteFile(output, buffer.Bytes(), 0o600)
		}},
	}
	for _, protocol := range protocols {
		t.Run(protocol.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var logs bytes.Buffer
			var command exec.Cmd
			output := filepath.Join(t.TempDir(), "cast"+protocol.extension)
			opts := &TranscodeOptions{FFmpegPath: ffmpegPath, SubsPath: subs, SeekSeconds: 2, SubtitleSize: SubtitleSizeLarge, LogOutput: &logs}
			if err := protocol.serve(ctx, output, &command, opts); err != nil {
				t.Fatalf("transcode: %v\n%s", err, &logs)
			}

			// The cue covers media 7-9 s, so two seconds in it must show at 5-7 s.
			for _, tc := range []struct {
				seconds float64
				visible bool
			}{{2, false}, {5.5, true}, {8, false}} {
				frame := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-i", output,
					"-ss", strconv.FormatFloat(tc.seconds, 'f', -1, 64),
					"-frames:v", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
				pixels, err := frame.Output()
				if err != nil || len(pixels) == 0 {
					t.Fatalf("frame at %vs: bytes=%d error=%v", tc.seconds, len(pixels), err)
				}
				bright := 0
				for _, channel := range pixels {
					if channel > 50 {
						bright++
					}
				}
				if visible := bright > 200; visible != tc.visible {
					t.Fatalf("captions at %vs: visible=%v want=%v (bright=%d)", tc.seconds, visible, tc.visible, bright)
				}
			}
		})
	}
}
