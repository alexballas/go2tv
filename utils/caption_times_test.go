package utils

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// captionClip is black video with a caption to burn in, transcoded from seek.
type captionClip struct {
	name     string
	source   string
	subs     string            // external subtitles
	embedded *EmbeddedSubtitle // or a track of source
	seek     int
	duration float64
	// visible tells for source seconds whether the caption shows.
	visible map[float64]bool
}

func (c captionClip) options(ffmpeg string) *TranscodeOptions {
	return &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: c.subs, EmbeddedSubtitle: c.embedded, SeekSeconds: c.seek}
}

// requireCaptions checks media, a transcode of the clip from its seek.
func (c captionClip) requireCaptions(t *testing.T, ffmpeg, media string) {
	t.Helper()
	for at, want := range c.visible {
		frame, err := exec.Command(ffmpeg, "-loglevel", "error", "-i", media, "-ss", strconv.FormatFloat(at-float64(c.seek), 'f', -1, 64),
			"-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
		if err != nil || len(frame) == 0 {
			t.Fatalf("decode frame at %vs: %v", at, err)
		}
		if visible := slices.Max(frame) > 150; visible != want {
			t.Fatalf("caption at %vs: visible = %v, want %v", at, visible, want)
		}
	}
}

// captionClips has every kind of subtitle, in containers whose times do not
// start at 0 (broadcast recordings).
func captionClips(t *testing.T, ffmpeg string) []captionClip {
	t.Helper()
	if !ffmpegFilterAvailable(ffmpeg, "subtitles") {
		t.Skip("FFmpeg has no subtitles filter")
	}
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:09,000 --> 00:00:11,000\nHello there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	embedded := func(source string, track int) *EmbeddedSubtitle {
		selected, err := EmbeddedSubtitleForBurn(ffmpeg, source, track)
		if err != nil || selected == nil {
			t.Fatalf("select embedded subtitle: %v", err)
		}
		return selected
	}
	text := func(name, file, start, codec string, encode ...string) captionClip {
		args := []string{"-f", "lavfi", "-i", "color=black:s=320x180:r=25:d=14", "-f", "lavfi", "-i", "sine=d=14:r=48000"}
		if codec != "" {
			args = append(args, "-i", subs, "-map", "2:s", "-c:s", codec)
		}
		clip := captionClip{name: name, seek: 6, duration: 14, visible: map[float64]bool{7: false, 8.5: false, 9.5: true, 10.5: true, 11.5: false}}
		args = append(args, "-map", "0:v", "-map", "1:a", "-c:v", "mpeg4", "-g", "25", "-c:a", "aac", "-output_ts_offset", start)
		clip.source = renderTestMedia(t, ffmpeg, file, append(args, encode...)...)
		if codec == "" {
			clip.subs = subs
		} else {
			clip.embedded = embedded(clip.source, 0)
		}
		return clip
	}
	_, bitmap := bitmapSubtitleFixture(t)
	return []captionClip{
		text("external", "source.mkv", "0", ""),
		text("external in ts", "source.ts", "1.4", ""),
		text("external in late ts", "source.ts", "100", ""),
		text("external in ts with sparse keyframes", "source.ts", "100", "", "-g", "100", "-sc_threshold", "1000000000"),
		text("external in late mkv", "source.mkv", "100", ""),
		text("embedded srt", "source.mkv", "100", "srt"),
		text("embedded ass", "source.mkv", "100", "ass"),
		{name: "embedded bitmap", source: bitmap, embedded: embedded(bitmap, 1), seek: 2, duration: 6,
			visible: map[float64]bool{3: true, 4.5: true, 5.5: false}},
	}
}

// Burned captions must show at their time after a seek on DLNA and
// progressive Chromecast transcodes, from a path or an open file.
func TestServeTranscodedBurnedCaptionTimesWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	clips := captionClips(t, ffmpeg)
	tt := []struct {
		name  string
		serve func(context.Context, *os.File, any, *TranscodeOptions) error
		out   string
		open  bool
	}{
		{name: "dlna", serve: serveDLNAToFile, out: "out.ts"},
		{name: "dlna open file", serve: serveDLNAToFile, out: "out.ts", open: true},
		{name: "chromecast", serve: serveChromecastToFile, out: "out.mp4"},
	}
	for _, tc := range tt {
		for _, clip := range clips {
			t.Run(tc.name+" "+clip.name, func(t *testing.T) {
				var input any = clip.source
				if tc.open {
					f, err := os.Open(clip.source)
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					input = f
				}
				out, err := os.Create(filepath.Join(t.TempDir(), tc.out))
				if err != nil {
					t.Fatal(err)
				}
				defer out.Close()
				if err := tc.serve(t.Context(), out, input, clip.options(ffmpeg)); err != nil {
					t.Fatalf("transcode: %v", err)
				}
				clip.requireCaptions(t, ffmpeg, out.Name())
			})
		}
	}
}
