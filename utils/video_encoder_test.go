package utils

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestMediaCodecFormatSelection(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name, format, encoders, want, codec string
		wantErr                             bool
	}{
		{"Qualcomm NV12", "nv12", "h264_mediacodec", "format=nv12", "h264_mediacodec", false},
		{"planar only", "yuv420p", "h264_mediacodec", "format=yuv420p", "h264_mediacodec", false},
		{"software fallback", "unsupported", "h264_mediacodec libx264", "format=yuv420p", "libx264", false},
		{"no working encoder", "unsupported", "h264_mediacodec", "", "", true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO2TV_TEST_FFMPEG_HELPER", "1")
			t.Setenv("GO2TV_TEST_FFMPEG_CALLS", filepath.Join(t.TempDir(), "calls.json"))
			t.Setenv("GO2TV_TEST_FFMPEG_MODE", "format")
			t.Setenv("GO2TV_TEST_FFMPEG_FORMAT", tc.format)
			t.Setenv("GO2TV_TEST_FFMPEG_ENCODERS", tc.encoders)
			profile := videoEncoderProfileChromecastFile
			plan, err := selectTranscodeEncoderCandidates(executable, profile, transcodeMediaCodecCandidates(profile))
			if tc.wantErr {
				if !errors.Is(err, ErrNoVideoEncoder) {
					t.Fatalf("expected missing encoder error, got %v", err)
				}
				return
			}
			if err != nil || plan.filterTail != tc.want || plan.codec != tc.codec {
				t.Fatalf("selected %+v, error %v; want %s with %q", plan, err, tc.codec, tc.want)
			}
			if tc.codec == "libx264" {
				if plan.hardware {
					t.Fatalf("expected software fallback, got %+v", plan)
				}
				return
			}
			// The plan used for streaming must retain the device's accepted format.
			var command exec.Cmd
			var output bytes.Buffer
			err = runTranscodeWithFallback(context.Background(), &command, "movie.mkv", "movie.mkv", &output, plan, profile, "", func(p videoEncoderPlan, _ string) []string {
				return append([]string{executable, "-vf", joinVideoFilters("scale=640:360", p.filterTail)}, p.codecArgs...)
			}, nil)
			if err != nil || output.String() != "media" {
				t.Fatalf("stream with selected format: output %q, error %v", output.String(), err)
			}
		})
	}
}

func TestTranscodeMissingSoftwareEncoder(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name  string
		serve func(context.Context, io.Writer, any, *exec.Cmd, *TranscodeOptions) error
	}{
		{"DLNA", ServeDLNATranscodedStream},
		{"Chromecast", ServeChromecastTranscodedStream},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO2TV_TEST_FFMPEG_HELPER", "1")
			t.Setenv("GO2TV_TEST_FFMPEG_ENCODERS", "")
			var command exec.Cmd
			err := tc.serve(context.Background(), io.Discard, "movie.mkv", &command, &TranscodeOptions{FFmpegPath: executable})
			if !errors.Is(err, ErrNoVideoEncoder) || command.Process != nil {
				t.Fatalf("expected encoder error before streaming, got %v, process %v", err, command.Process)
			}
		})
	}
	// Hardware can pass its probe and still fail on the requested movie.
	t.Run("hardware fails at startup", func(t *testing.T) {
		t.Setenv("GO2TV_TEST_FFMPEG_HELPER", "1")
		t.Setenv("GO2TV_TEST_FFMPEG_ENCODERS", "h264_mediacodec")
		t.Setenv("GO2TV_TEST_FFMPEG_MODE", "encoder_failure")
		calls := filepath.Join(t.TempDir(), "calls.json")
		t.Setenv("GO2TV_TEST_FFMPEG_CALLS", calls)
		profile := videoEncoderProfileDLNA
		plan := transcodeHardwareEncoderPlan(profile, "h264_mediacodec", nil)
		var command exec.Cmd
		err := runTranscodeWithFallback(context.Background(), &command, "movie.mkv", "movie.mkv", io.Discard, plan, profile, "", func(p videoEncoderPlan, _ string) []string {
			return append([]string{executable}, p.codecArgs...)
		}, nil)
		data, readErr := os.ReadFile(calls)
		if !errors.Is(err, ErrNoVideoEncoder) || readErr != nil || bytes.Contains(data, []byte("libx264")) {
			t.Fatalf("expected missing encoder error without software attempt: %v, calls %s, read error %v", err, data, readErr)
		}
	})
}

func TestTranscodeHardwareCodecArgs(t *testing.T) {
	tt := []struct {
		codec, dlna, raw, file string
	}{
		{"h264_nvenc", "-g 30 -rc vbr -b:v 10M -maxrate 20M -bufsize 40M -preset p4", "-profile:v high -g 30 -rc vbr -b:v 10M -maxrate 20M -bufsize 40M -preset p4", "-profile:v high -g 30 -rc vbr -b:v 10M -maxrate 20M -bufsize 40M -preset p4"},
		{"h264_amf", "-g 30 -quality balanced -rc vbr_peak", "-profile:v high -g 30 -maxrate 5M -bufsize 1M -quality balanced -rc vbr_peak", "-profile:v high -g 30 -b:v 10M -maxrate 20M -bufsize 40M -quality balanced -rc vbr_peak"},
		{"h264_videotoolbox", "-g 30 -b:v 5M -qmin -1 -qmax -1", "-profile:v high -g 30 -b:v 5M -qmin -1 -qmax -1", "-profile:v high -g 30 -b:v 5M -qmin -1 -qmax -1"},
		{"h264_vaapi", "-g 30", "-profile:v high -g 30 -maxrate 5M -bufsize 1M", "-profile:v high -g 30 -b:v 10M -maxrate 20M -bufsize 40M"},
		{"h264_qsv", "-g 30", "-profile:v high -g 30 -maxrate 5M -bufsize 1M", "-profile:v high -g 30 -b:v 10M -maxrate 20M -bufsize 40M"},
		{"h264_mediacodec", "-g 30 -b:v 5M -maxrate 10M -bufsize 20M", "-profile:v high -g 30 -maxrate 5M -bufsize 1M", "-profile:v high -g 30 -b:v 5M -maxrate 10M -bufsize 20M"},
		{"h264_v4l2m2m", "-g 30 -b:v 5M -maxrate 10M -bufsize 20M", "-profile:v high -g 30 -maxrate 5M -bufsize 1M", "-profile:v high -g 30 -b:v 5M -maxrate 10M -bufsize 20M"},
		{"h264_omx", "-g 30", "-profile:v high -g 30 -maxrate 5M -bufsize 1M", "-profile:v high -g 30 -b:v 5M -maxrate 10M -bufsize 20M"},
	}
	for _, tc := range tt {
		for _, profile := range []struct {
			name videoEncoderProfile
			want string
		}{
			{videoEncoderProfileDLNA, tc.dlna},
			{videoEncoderProfileChromecastRaw, tc.raw},
			{videoEncoderProfileChromecastFile, tc.file},
			// AirPlay HLS: file bitrates plus 2s IDRs for exact segments.
			{videoEncoderProfileAirPlay, tc.file + " -force_key_frames expr:gte(t,n_forced*2)"},
		} {
			t.Run(tc.codec+"/"+string(profile.name), func(t *testing.T) {
				want := append([]string{"-c:v", tc.codec}, strings.Fields(profile.want)...)
				if got := transcodeHardwareCodecArgs(profile.name, tc.codec); !slices.Equal(got, want) {
					t.Fatalf("args = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestSelectTranscodeEncoderMissingExecutable(t *testing.T) {
	_, err := selectTranscodeVideoEncoder("/path/does/not/exist/ffmpeg", videoEncoderProfileChromecastFile)
	if err == nil {
		t.Fatalf("expected missing FFmpeg error")
	}
}

func TestSelectTranscodeEncoderUsesHardware(t *testing.T) {
	candidates := transcodeHardwareEncoderCandidates(videoEncoderProfileChromecastFile)
	if len(candidates) == 0 {
		t.Skip("no hardware encoder candidates for this platform")
	}

	expectedCodec := candidates[0].codec
	ffmpegPath := writeFakeTranscodeFFmpeg(t)
	t.Setenv("FAKE_SUPPORTED_CODEC", expectedCodec)

	plan, err := selectTranscodeVideoEncoder(ffmpegPath, videoEncoderProfileChromecastFile)
	if err != nil {
		t.Fatalf("select encoder: %v", err)
	}
	if plan.codec != expectedCodec {
		t.Fatalf("expected codec %q, got %q", expectedCodec, plan.codec)
	}
	if !plan.hardware {
		t.Fatalf("expected hardware plan for codec %q", expectedCodec)
	}
}

func TestSelectTranscodeEncoderFallsBackOnProbeFailure(t *testing.T) {
	ffmpegPath := writeFakeTranscodeFFmpeg(t)
	t.Setenv("FAKE_SUPPORTED_CODEC", "")

	plan, err := selectTranscodeVideoEncoder(ffmpegPath, videoEncoderProfileChromecastFile)
	if err != nil {
		t.Fatalf("select encoder: %v", err)
	}
	if plan.codec != "libx264" {
		t.Fatalf("expected libx264 fallback when probes fail, got %q", plan.codec)
	}
	if plan.hardware {
		t.Fatalf("expected software fallback when probes fail, got hardware plan %+v", plan)
	}
}

// A failed probe (no GPU behind hevc_nvenc, busy GPU, timeout) stands for a
// while, so items and seeks do not each wait for it, but must not disable
// HDR output for the rest of the process.
func TestSelectAirPlayHDREncoderRetriesFailedProbe(t *testing.T) {
	if len(airPlayHDREncoderCandidates(runtime.GOOS)) == 0 {
		t.Skip("no HDR encoder candidates for this platform")
	}
	ffmpegPath := writeFakeTranscodeFFmpeg(t)
	t.Setenv("FAKE_SUPPORTED_CODEC", "")
	if _, err := selectAirPlayHDREncoder(ffmpegPath); !errors.Is(err, ErrNoHDREncoder) {
		t.Fatalf("failed probe: err %v, want ErrNoHDREncoder", err)
	}
	t.Setenv("FAKE_SUPPORTED_CODEC", "hevc_nvenc")
	if _, err := selectAirPlayHDREncoder(ffmpegPath); !errors.Is(err, ErrNoHDREncoder) {
		t.Fatalf("within the retry interval: err %v, want the failure kept", err)
	}
	retry := hdrEncoderRetryAfter
	hdrEncoderRetryAfter = 0
	t.Cleanup(func() { hdrEncoderRetryAfter = retry })
	plan, err := selectAirPlayHDREncoder(ffmpegPath)
	if err != nil || plan.codec != "hevc_nvenc" {
		t.Fatalf("probe after the retry interval: plan %q err %v, want hevc_nvenc", plan.codec, err)
	}
}

func writeFakeTranscodeFFmpeg(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		return writeFakeTranscodeFFmpegWindows(t)
	}

	script := `#!/bin/sh
if [ "$1" = "-hide_banner" ] && [ "$2" = "-encoders" ]; then
  echo "Encoders:"
  echo " V..... libx264             fake"
  echo " V..... h264_nvenc           fake"
  echo " V..... h264_amf             fake"
  echo " V..... h264_qsv             fake"
  echo " V..... h264_vaapi           fake"
  echo " V..... h264_videotoolbox    fake"
  echo " V..... hevc_nvenc           fake"
  exit 0
fi
supported="$FAKE_SUPPORTED_CODEC"
for arg in "$@"; do
  if [ -n "$supported" ] && [ "$arg" = "$supported" ]; then
    exit 0
  fi
done
echo "unsupported codec" >&2
exit 1
`

	path := filepath.Join(t.TempDir(), "fake-ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return path
}

func writeFakeTranscodeFFmpegWindows(t *testing.T) string {
	t.Helper()

	script := `@echo off
if "%1"=="-hide_banner" if "%2"=="-encoders" (
  echo Encoders:
  echo  V..... libx264             fake
  echo  V..... h264_nvenc           fake
  echo  V..... h264_amf             fake
  echo  V..... h264_qsv             fake
  echo  V..... h264_vaapi           fake
  echo  V..... h264_videotoolbox    fake
  echo  V..... hevc_nvenc           fake
  exit /b 0
)
set "supported=%FAKE_SUPPORTED_CODEC%"
:args
if "%1"=="" goto unsupported
if not "%supported%"=="" if "%1"=="%supported%" exit /b 0
shift
goto args
:unsupported
echo unsupported codec 1>&2
exit /b 1
`

	path := filepath.Join(t.TempDir(), "fake-ffmpeg.cmd")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return path
}

// Errors carry whole FFmpeg lines on one line: the tail used to cut the
// first word ("Invalid") and keep raw newlines.
func TestTailFFmpegStderr(t *testing.T) {
	invalid := "[in#0 @ 0x61334c532ec0] Error opening input: Invalid data found when processing input\n" +
		"Error opening input file fd:.\n" +
		"Error opening input files: Invalid data found when processing input\n"
	tt := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: " \n", want: "no ffmpeg stderr output"},
		{
			name:  "drops lines that do not fit whole",
			input: strings.Repeat("x", 200) + "\n" + invalid,
			want: "[in#0 @ 0x61334c532ec0] Error opening input: Invalid data found when processing input; " +
				"Error opening input file fd:.; Error opening input files: Invalid data found when processing input",
		},
		{
			name:  "long last line keeps its end from a word",
			input: "frame=1 " + strings.Repeat("word ", 60) + "fatal end\n",
			want:  "…" + strings.Repeat("word ", 46) + "fatal end",
		},
		{
			// 241 bytes: the last 240 start inside the euro sign.
			name:  "long last line without spaces stays valid UTF-8",
			input: "€" + strings.Repeat("é", 119) + "\n",
			want:  "…" + strings.Repeat("é", 119),
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := tailFFmpegStderr(tc.input); got != tc.want {
				t.Fatalf("tailFFmpegStderr() = %q, want %q", got, tc.want)
			}
		})
	}
}
