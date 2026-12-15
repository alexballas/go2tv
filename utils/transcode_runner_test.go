package utils

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// HLS output may restart with another encoder only before any segment
// exists; afterwards a receiver could already be reading it.
func TestHLSAttemptEncoderFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	tt := []struct {
		name         string
		hwSegment    bool
		wantSoftware bool
		wantErr      bool
	}{
		{name: "hardware fails before a segment", wantSoftware: true},
		{name: "hardware fails after a segment", hwSegment: true, wantErr: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(t.TempDir(), "calls")
			fake := filepath.Join(t.TempDir(), "ffmpeg")
			script := `#!/bin/sh
echo "$@" >> "` + calls + `"
if [ "$2" = "-encoders" ]; then
  printf 'Encoders:\n V..... libx264 fake\n V..... h264_nvenc fake\n'
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "h264_nvenc" ]; then
    if [ "` + strconv.FormatBool(tc.hwSegment) + `" = "true" ]; then : > "` + filepath.Join(dir, "seg_00000.m4s") + `"; fi
    echo "nvenc runtime failed" >&2
    exit 1
  fi
done
exit 0
`
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			profile := videoEncoderProfileAirPlay
			plan := transcodeHardwareEncoderPlan(profile, "h264_nvenc", nil)
			var ff exec.Cmd
			err := runWithEncoderFallback(t.Context(), "movie.mkv", plan, profile, "", func(p videoEncoderPlan, _ string) []string {
				return append([]string{fake}, p.codecArgs...)
			}, nil, func(args []string) (bool, error) {
				return runHLSAttempt(t.Context(), &ff, "movie.mkv", "movie.mkv", dir, args)
			})
			data, readErr := os.ReadFile(calls)
			if readErr != nil {
				t.Fatalf("read calls: %v", readErr)
			}
			if software := strings.Contains(string(data), "libx264"); software != tc.wantSoftware {
				t.Fatalf("software retry = %v, want %v; calls:\n%s", software, tc.wantSoftware, data)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

type failedTranscodeWriter struct{ err error }

func (w failedTranscodeWriter) Write([]byte) (int, error) { return 0, w.err }

func TestTranscodeReapsProcessAfterOutputFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	disconnected := errors.New("receiver disconnected")
	tt := []struct {
		name string
		err  error
		want error
	}{
		{name: "closed receiver", err: disconnected, want: disconnected},
		{name: "short write", want: io.ErrShortWrite},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var command exec.Cmd
			_, err := runFFmpegTranscode(ctx, &command, nil, "", failedTranscodeWriter{err: tc.err}, []string{"sh", "-c", "exec yes encoded"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("transcode error = %v, want %v", err, tc.want)
			}
			if command.ProcessState == nil {
				t.Fatal("encoder was not reaped after its output pipe failed")
			}
		})
	}
}
