package utils

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStillVideoArgs(t *testing.T) {
	vaapi := transcodeHardwareEncoderPlan(videoEncoderProfileAirPlay, "h264_vaapi", []string{"-vaapi_device", "/dev/dri/renderD128"})
	tt := []struct {
		name      string
		plan      *videoEncoderPlan
		codec     string
		vfSuffix  string
		stillTune bool
	}{
		{name: "libx264", codec: "libx264", vfSuffix: ",format=yuv420p", stillTune: true},
		// Without libx264 the hardware encoder needs its device and upload.
		{name: "hardware fallback", plan: &vaapi, codec: "h264_vaapi", vfSuffix: ",format=nv12,hwupload"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			args := stillVideoArgs("ffmpeg", "photo.jpg", 30*time.Second, "out.tmp", tc.plan)
			input := slices.Index(args, "-i")
			if input < 0 || args[input+1] != "photo.jpg" {
				t.Fatalf("input missing: %q", args)
			}
			if tc.plan != nil && slices.Index(args, "-vaapi_device") > input {
				t.Fatalf("device args must precede -i: %q", args)
			}
			if got := argAfter(args, "-c:v"); got != tc.codec {
				t.Fatalf("-c:v = %q, want %q", got, tc.codec)
			}
			if got := argAfter(args, "-vf"); !strings.HasSuffix(got, tc.vfSuffix) {
				t.Fatalf("-vf = %q, want suffix %q", got, tc.vfSuffix)
			}
			if got := argAfter(args, "-tune") == "stillimage"; got != tc.stillTune {
				t.Fatalf("-tune stillimage = %v, want %v", got, tc.stillTune)
			}
			if got := argAfter(args, "-t"); got != "30.000" {
				t.Fatalf("-t = %q, want 30.000", got)
			}
			if args[len(args)-1] != "out.tmp" || argAfter(args, "-f") != "mp4" {
				t.Fatalf("output must be the temp file as mp4: %q", args)
			}
		})
	}
}

func TestRenderStillVideoWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	src := t.TempDir()
	png := filepath.Join(src, "odd.png")
	gif := filepath.Join(src, "anim.gif")
	for _, c := range [][]string{
		// 3x3: odd sizes must become even for 4:2:0 H.264.
		{"-f", "lavfi", "-i", "color=red:s=16x16", "-vf", "scale=3:3", "-frames:v", "1", png},
		// Animated GIF: the gif demuxer has no -loop option.
		{"-f", "lavfi", "-i", "testsrc2=s=64x48:r=5:d=1", gif},
	} {
		cmd := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, c...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("cannot render test image: %v: %s", err, out)
		}
	}
	pngData, err := os.ReadFile(png)
	if err != nil {
		t.Fatal(err)
	}

	tt := []struct {
		name  string
		input any
	}{
		{name: "odd png path", input: png},
		{name: "gif path", input: gif},
		// Android content:// sources arrive as plain readers (pipe:0).
		{name: "png reader", input: struct{ io.Reader }{bytes.NewReader(pngData)}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "still.mp4")
			if err := RenderStillVideo(t.Context(), ffmpeg, tc.input, 3*time.Second, out); err != nil {
				t.Fatalf("RenderStillVideo: %v", err)
			}
			info := probeOutput(t, ffmpeg, out)
			if len(info.Streams) != 1 {
				t.Fatalf("streams = %+v, want one video stream", info.Streams)
			}
			s := info.Streams[0]
			if s.CodecName != "h264" || s.PixFmt != "yuv420p" {
				t.Fatalf("codec/pix_fmt = %s/%s, want h264/yuv420p", s.CodecName, s.PixFmt)
			}
			if s.Width == 0 || s.Height == 0 || s.Width%2 != 0 || s.Height%2 != 0 {
				t.Fatalf("size %dx%d is not even", s.Width, s.Height)
			}
			if d := info.duration(t); math.Abs(d-3) > 0.5 {
				t.Fatalf("duration = %.2f, want 3±0.5", d)
			}
			assertOnlyFiles(t, dir, "still.mp4")
		})
	}
}

func TestRenderStillVideoFailureLeavesNoOutput(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	dir := t.TempDir()
	bogus := filepath.Join(dir, "bogus.jpg")
	if err := os.WriteFile(bogus, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenderStillVideo(t.Context(), ffmpeg, bogus, time.Second, filepath.Join(dir, "still.mp4")); err == nil {
		t.Fatalf("RenderStillVideo of a non-image succeeded")
	}
	// A partial file must never be served.
	assertOnlyFiles(t, dir, "bogus.jpg")
}

type probedOutput struct {
	Streams []struct {
		CodecName  string `json:"codec_name"`
		CodecType  string `json:"codec_type"`
		PixFmt     string `json:"pix_fmt"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
		SampleRate string `json:"sample_rate"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func (p probedOutput) duration(t *testing.T) float64 {
	t.Helper()
	d, err := strconv.ParseFloat(p.Format.Duration, 64)
	if err != nil {
		t.Fatalf("duration %q: %v", p.Format.Duration, err)
	}
	return d
}

func probeOutput(t *testing.T, ffmpeg, path string) probedOutput {
	t.Helper()
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-show_streams", "-show_format", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var info probedOutput
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatalf("ffprobe json: %v", err)
	}
	return info
}

// assertOnlyFiles fails when dir holds anything else, e.g. temp leftovers.
func assertOnlyFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("dir holds %q, want %q", got, want)
	}
}

func argAfter(args []string, flag string) string {
	i := slices.Index(args, flag)
	if i < 0 || i+1 >= len(args) {
		return ""
	}
	return args[i+1]
}
