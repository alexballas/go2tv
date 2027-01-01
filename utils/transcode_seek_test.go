package utils

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestServeTranscodedStreamSeekBuildsBufferedPathInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake ffmpeg test skipped on windows")
	}

	dir := t.TempDir()
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	argsPath := filepath.Join(dir, "args")
	script := `#!/bin/sh
has_lavfi=0
for arg in "$@"; do
  if [ "$arg" = "lavfi" ]; then
    has_lavfi=1
  fi
done
if [ "$1" = "-hide_banner" ] && [ "$2" = "-encoders" ]; then
  echo " V..... libx264 fake"
  exit 0
fi
if [ "$has_lavfi" = "1" ]; then
  exit 1
fi
printf '%s\n' "$@" > "$GO2TV_TRANSCODE_ARGS"
`
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO2TV_TRANSCODE_ARGS", argsPath)

	var command exec.Cmd
	if err := ServeTranscodedStream(context.Background(), &bytes.Buffer{}, "movie.mp4", &command, ffmpegPath, "", 37, SubtitleSizeMedium); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(data))
	seek := slices.Index(args, "-ss")
	if seek < 0 || seek+1 >= len(args) || args[seek+1] != "37" {
		t.Fatalf("seek args = %q", args)
	}
	if !slices.Contains(args, "-copyts") {
		t.Fatalf("seek did not retain source timestamps: %q", args)
	}
	if slices.Contains(args, "-mpegts_copyts") {
		t.Fatalf("restart seek exposed absolute MPEG-TS timestamps: %q", args)
	}
	if slices.Contains(args, "-re") {
		t.Fatalf("DLNA path transcode cannot build a startup buffer: %q", args)
	}
	if !slices.Contains(args, "-sn") {
		t.Fatalf("DLNA transcode without subtitles kept embedded subtitle streams: %q", args)
	}

	if err := ServeTranscodedStream(context.Background(), &bytes.Buffer{}, "movie.mp4", &command, ffmpegPath, "", 0, SubtitleSizeMedium); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args = strings.Fields(string(data))
	if slices.Contains(args, "-copyts") || slices.Contains(args, "-mpegts_copyts") {
		t.Fatalf("initial DLNA transcode preserved source timestamps: %q", args)
	}
}

// MPEG-TS seeks land between keyframes: the sound started at the seek and the
// picture only at the next keyframe, or stood still until then.
func TestServeTranscodedSeekStartsTogetherWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	recording := sparseKeyframeMedia(t, ffmpeg, "recording.ts", "-output_ts_offset", "100")
	// The file pickers offer MPEG-TS under this name, and Android without one.
	renamed := filepath.Join(t.TempDir(), "movie.mpeg")
	if err := os.Rename(sparseKeyframeMedia(t, ffmpeg, "movie.ts"), renamed); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name, source string
		open         bool
		serve        func(context.Context, *os.File, any, *TranscodeOptions) error
		out          string
	}{
		{name: "dlna", source: recording, serve: serveDLNAToFile, out: "out.ts"},
		{name: "dlna open mpeg file", source: renamed, open: true, serve: serveDLNAToFile, out: "out.ts"},
		{name: "chromecast", source: recording, serve: serveChromecastToFile, out: "out.mp4"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var input any = tc.source
			if tc.open {
				f, err := os.Open(tc.source)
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
			if err := tc.serve(t.Context(), out, input, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: sparseSeek}); err != nil {
				t.Fatalf("transcode: %v", err)
			}
			video, audio := firstPTS(t, ffprobe, "v:0", out.Name()), firstPTS(t, ffprobe, "a:0", out.Name())
			if late := video - audio; late < -0.2 || late > 0.2 {
				t.Fatalf("picture starts %vs after the sound", late)
			}
			requireSparseSeekStart(t, ffmpeg, out.Name())
		})
	}
}
