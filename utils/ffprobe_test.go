package utils

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseMediaStreams(t *testing.T) {
	tt := []struct {
		fixture   string
		video     *VideoStream // nil = no video stream expected
		audio     []AudioStream
		formats   string
		subtitles int
	}{
		{
			// Cover art must not be mistaken for the video stream.
			fixture: "attached_pic.mp3",
			audio:   []AudioStream{{Index: 0, Codec: "mp3", Channels: 1, SampleRate: 44100}},
			formats: "mp3",
		},
		{
			fixture: "h264_aac.mp4",
			video:   &VideoStream{Codec: "h264", Tag: "avc1", Profile: "High", PixFmt: "yuv420p", FieldOrder: "progressive", Level: 13, BitDepth: 8, Width: 320, Height: 240, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "aac", Channels: 1, SampleRate: 48000, Default: true}},
			formats: "mov",
		},
		{
			// HEVC lacks bits_per_raw_sample; depth comes from pix_fmt.
			fixture: "hevc_hvc1_eac3.mp4",
			video:   &VideoStream{Codec: "hevc", Tag: "hvc1", Profile: "Main 10", PixFmt: "yuv420p10le", FieldOrder: "progressive", Level: 60, BitDepth: 10, Width: 320, Height: 240, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "eac3", Channels: 6, SampleRate: 48000, Default: true}},
			formats: "mp4",
		},
		{
			// Matroska placeholder tags are dropped.
			fixture: "mkv_h264_dts.mkv",
			video:   &VideoStream{Codec: "h264", Profile: "High", PixFmt: "yuv420p", FieldOrder: "progressive", Level: 13, BitDepth: 8, Width: 320, Height: 240, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "dts", Channels: 2, SampleRate: 48000}},
			formats: "matroska",
		},
		{
			fixture: "interlaced.ts",
			video:   &VideoStream{Codec: "h264", Profile: "High", PixFmt: "yuv420p", FieldOrder: "tt", Level: 21, BitDepth: 8, Width: 320, Height: 240, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "aac", Channels: 1, SampleRate: 48000}},
			formats: "mpegts",
		},
		{
			fixture: "dv7.mkv",
			video:   &VideoStream{Codec: "hevc", Profile: "Main 10", PixFmt: "yuv420p10le", FieldOrder: "progressive", ColorTransfer: "smpte2084", Level: 60, BitDepth: 10, Width: 3840, Height: 2160, DVProfile: 7, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "truehd", Channels: 8, SampleRate: 48000}},
			formats: "matroska",
		},
		{
			fixture: "hdr10.mkv",
			video:   &VideoStream{Codec: "hevc", Profile: "Main 10", PixFmt: "yuv420p10le", FieldOrder: "progressive", ColorTransfer: "smpte2084", Level: 60, BitDepth: 10, Width: 320, Height: 240, FPS: 25, ReorderFrames: 2},
			audio:   []AudioStream{{Index: 1, Codec: "ac3", Channels: 2, SampleRate: 48000}},
			formats: "matroska",
		},
	}
	for _, tc := range tt {
		t.Run(tc.fixture, func(t *testing.T) {
			got := loadProbeFixture(t, tc.fixture)
			switch {
			case tc.video == nil && got.Video != nil:
				t.Fatalf("Video = %+v, want none", *got.Video)
			case tc.video != nil && got.Video == nil:
				t.Fatalf("Video missing, want %+v", *tc.video)
			case tc.video != nil && *got.Video != *tc.video:
				t.Fatalf("Video = %+v, want %+v", *got.Video, *tc.video)
			}
			if len(got.Audio) != len(tc.audio) {
				t.Fatalf("Audio = %+v, want %+v", got.Audio, tc.audio)
			}
			for i := range tc.audio {
				if got.Audio[i] != tc.audio[i] {
					t.Fatalf("Audio[%d] = %+v, want %+v", i, got.Audio[i], tc.audio[i])
				}
			}
			if !slices.Contains(got.FormatNames, tc.formats) {
				t.Fatalf("FormatNames = %v, want %q", got.FormatNames, tc.formats)
			}
			if math.Abs(got.Duration-1) > 0.1 {
				t.Fatalf("Duration = %v, want ~1s", got.Duration)
			}
		})
	}
}

func TestParseMediaStreamsErrors(t *testing.T) {
	tt := []struct {
		name   string
		output string
		want   error
	}{
		{name: "no streams", output: `{"format":{"format_name":"mp3"},"streams":[]}`, want: ErrNoMediaStreams},
		{name: "only cover art", output: `{"streams":[{"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}}]}`, want: ErrNoMediaStreams},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseMediaStreams([]byte(tc.output)); !errors.Is(err, tc.want) {
				t.Fatalf("parseMediaStreams() error = %v, want %v", err, tc.want)
			}
		})
	}
}

// The AirPlay parser must not move the Chromecast transcode verdict.
func TestIsChromecastCompatibleProbeFixtures(t *testing.T) {
	tt := []struct {
		fixture string
		want    bool
	}{
		{"h264_aac.mp4", true},
		{"hevc_hvc1_eac3.mp4", false},
		{"mkv_h264_dts.mkv", false},
		{"vp9.webm", true},
		{"interlaced.ts", false},
		{"dv7.mkv", false},
	}
	for _, tc := range tt {
		t.Run(tc.fixture, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "airplay", "probe", tc.fixture+".json"))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			info, err := parseMediaCodecInfo(data)
			if err != nil {
				t.Fatalf("parseMediaCodecInfo: %v", err)
			}
			if got := IsChromecastCompatible(info); got != tc.want {
				t.Fatalf("IsChromecastCompatible(%+v) = %v, want %v", *info, got, tc.want)
			}
		})
	}
}

func TestGetMediaStreamsWithFFprobe(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	dir := t.TempDir()
	cover := filepath.Join(dir, "cover.png")
	media := filepath.Join(dir, "song.mp3")
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "color=c=red:s=16x16:d=1", "-frames:v", "1", cover},
		{"-f", "lavfi", "-i", "sine=d=1", "-i", cover, "-map", "0:a", "-map", "1:v", "-c:a", "libmp3lame", "-c:v", "mjpeg", "-disposition:v", "attached_pic", media},
	} {
		cmd := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("ffmpeg cannot build fixture: %v: %s", err, out)
		}
	}

	check := func(t *testing.T, got *MediaStreams, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if got.Video != nil || len(got.Audio) != 1 || got.Audio[0].Codec != "mp3" {
			t.Fatalf("probe = %+v, want one mp3 stream and no video", got)
		}
	}
	tt := []struct {
		name  string
		probe func(t *testing.T) (*MediaStreams, error)
	}{
		{name: "path", probe: func(*testing.T) (*MediaStreams, error) {
			return GetMediaStreamsContext(context.Background(), ffmpeg, media)
		}},
		{name: "reader keeps offset", probe: func(t *testing.T) (*MediaStreams, error) {
			f, err := os.Open(media)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.Seek(7, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			got, err := GetMediaStreamsReaderContext(context.Background(), ffmpeg, f)
			if pos, seekErr := f.Seek(0, io.SeekCurrent); seekErr != nil || pos != 7 {
				t.Fatalf("reader offset = %d (%v), want 7", pos, seekErr)
			}
			return got, err
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.probe(t)
			check(t, got, err)
		})
	}
}

// A VBR MP3 without a Xing header has a bitrate-guessed duration, which
// AirPlay receivers seek wrongly; one with the header does not. A CBR MP3
// without an Info header is exact, so it needs no copy.
func TestGetMediaStreamsDurationEstimated(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	const (
		vbr = "-q:a 2"
		cbr = "-b:a 128k"
		// Silent then loud: the opening frames share one bitrate.
		quietIntro = "aevalsrc=exprs='if(lt(t,20),0,0.5*random(0))':d=24"
	)
	tt := []struct {
		name   string
		src    string
		enc    string
		xing   string
		reader bool
		want   bool
	}{
		{name: "xing header", enc: vbr, xing: "1"},
		{name: "vbr without xing header", enc: vbr, xing: "0", want: true},
		{name: "vbr without xing header from a reader", enc: vbr, xing: "0", reader: true, want: true},
		{name: "vbr with a constant-rate intro", src: quietIntro, enc: vbr, xing: "0", want: true},
		{name: "cbr without info header", enc: cbr, xing: "0"},
		{name: "cbr without info header from a reader", enc: cbr, xing: "0", reader: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			media := filepath.Join(t.TempDir(), "song.mp3")
			src := cmp.Or(tc.src, "sine=d=3")
			args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", src, "-c:a", "libmp3lame"}
			args = append(args, strings.Fields(tc.enc)...)
			cmd := exec.Command(ffmpeg, append(args, "-write_xing", tc.xing, media)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Skipf("ffmpeg cannot build fixture: %v: %s", err, out)
			}
			var got *MediaStreams
			var err error
			if tc.reader {
				if !ffmpegInputProtocolAvailableContext(t.Context(), ffmpeg, "fd") {
					// FFmpeg 4.4: readers go through pipe:0, whose unknown size
					// leaves the duration unknown, not estimated.
					t.Skip("FFmpeg lacks the fd protocol")
				}
				f, ferr := os.Open(media)
				if ferr != nil {
					t.Fatal(ferr)
				}
				defer f.Close()
				got, err = GetMediaStreamsReaderContext(context.Background(), ffmpeg, f)
			} else {
				got, err = GetMediaStreamsContext(context.Background(), ffmpeg, media)
			}
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if got.DurationEstimated != tc.want {
				t.Fatalf("DurationEstimated = %v, want %v", got.DurationEstimated, tc.want)
			}
		})
	}
}

// A VBR MP3 without a Xing header probes to a bitrate guess; the stream copy
// measures the real length, which bounds speaker seeks and the timeline. A
// reader is measured only when a local file backs it, and keeps its offset.
func TestStreamCopyDuration(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	dir := t.TempDir()
	vbr := filepath.Join(dir, "vbr.mp3")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "sine=f=440:d=20",
		"-c:a", "libmp3lame", "-q:a", "6", "-write_xing", "0", vbr).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot build fixture: %v: %s", err, out)
	}
	junk := filepath.Join(dir, "junk.mp3")
	if err := os.WriteFile(junk, bytes.Repeat([]byte{0x5a}, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	vbrBytes, err := os.ReadFile(vbr)
	if err != nil {
		t.Fatal(err)
	}
	fileReader := func(t *testing.T) (float64, error) {
		f, err := os.Open(vbr)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Seek(100, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		d, err := StreamCopyDurationReader(t.Context(), ffmpeg, f)
		if pos, _ := f.Seek(0, io.SeekCurrent); pos != 100 {
			t.Fatalf("reader offset = %d, want 100 restored", pos)
		}
		return d, err
	}
	tt := []struct {
		name    string
		measure func(t *testing.T) (float64, error)
		want    float64
		wantErr error
	}{
		{name: "vbr mp3 without xing", measure: func(t *testing.T) (float64, error) { return StreamCopyDuration(t.Context(), ffmpeg, vbr) }, want: 20},
		{name: "file reader", measure: fileReader, want: 20},
		{name: "reader without a file is not read through", measure: func(t *testing.T) (float64, error) {
			return StreamCopyDurationReader(t.Context(), ffmpeg, bytes.NewReader(vbrBytes))
		}, wantErr: ErrInvalidInput},
		{name: "not media", measure: func(t *testing.T) (float64, error) { return StreamCopyDuration(t.Context(), ffmpeg, junk) }, wantErr: errAny},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.measure(t)
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("measure: %v", err)
			case tc.wantErr == nil && math.Abs(got-tc.want) > 0.1:
				t.Fatalf("duration = %v, want %v", got, tc.want)
			case tc.wantErr != nil && err == nil:
				t.Fatalf("duration = %v, want error", got)
			case tc.wantErr != nil && tc.wantErr != errAny && !errors.Is(err, tc.wantErr):
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// errAny accepts any error in a table row.
var errAny = errors.New("any error")

// Only a local file FFprobe finds invalid is unplayable media. Pipes,
// URLs (torrent readers) and I/O failures such as permissions stay unjudged:
// they may play.
func TestGetMediaStreamsUnreadable(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	dir := t.TempDir()
	garbage := make([]byte, 64<<10)
	media := filepath.Join(dir, "garbage.mp4")
	locked := filepath.Join(dir, "locked.mp4")
	for _, name := range []string{media, locked} {
		if err := os.WriteFile(name, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "garbage.mp4", time.Time{}, bytes.NewReader(garbage))
	}))
	defer srv.Close()
	open := func(t *testing.T) *os.File {
		f, err := os.Open(media)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	tt := []struct {
		name           string
		skip           bool
		probe          func(t *testing.T) (*MediaStreams, error)
		wantUnreadable bool
	}{
		{name: "path", wantUnreadable: true, probe: func(*testing.T) (*MediaStreams, error) {
			return GetMediaStreamsContext(context.Background(), ffmpeg, media)
		}},
		{name: "file reader", wantUnreadable: true, probe: func(t *testing.T) (*MediaStreams, error) {
			return GetMediaStreamsReaderContext(context.Background(), ffmpeg, open(t))
		}},
		// FFmpeg 4.4 lacks fd:, so the file goes through pipe:0.
		{name: "file reader without fd protocol", wantUnreadable: true, probe: func(t *testing.T) (*MediaStreams, error) {
			ffmpegProtocolCache.Store(ffmpeg+"|fd", false)
			t.Cleanup(func() { ffmpegProtocolCache.Delete(ffmpeg + "|fd") })
			return GetMediaStreamsReaderContext(context.Background(), ffmpeg, open(t))
		}},
		{name: "pipe reader", probe: func(t *testing.T) (*MediaStreams, error) {
			return GetMediaStreamsReaderContext(context.Background(), ffmpeg, struct{ io.ReadSeeker }{open(t)})
		}},
		{name: "url reader", probe: func(t *testing.T) (*MediaStreams, error) {
			return GetMediaStreamsReaderContext(context.Background(), ffmpeg, urlReader{open(t), srv.URL + "/garbage.mp4"})
		}},
		// Root and Windows ignore the mode.
		{name: "permission denied", skip: runtime.GOOS == "windows" || os.Geteuid() == 0, probe: func(*testing.T) (*MediaStreams, error) {
			return GetMediaStreamsContext(context.Background(), ffmpeg, locked)
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip {
				t.Skip("file modes not enforced")
			}
			_, err := tc.probe(t)
			if err == nil || errors.Is(err, ErrUnreadableMedia) != tc.wantUnreadable {
				t.Fatalf("probe error = %v, want unreadable %v", err, tc.wantUnreadable)
			}
		})
	}
}

// mkvmerge writes audio before the first video keyframe: the frame probe
// must still reach the video frame, from every rewindable input kind.
func TestProbeFrameTransfer(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	media := renderTestMedia(t, ffmpeg, "audio-first.mkv",
		"-f", "lavfi", "-i", "sine=d=3", "-itsoffset", "1", "-f", "lavfi", "-i", "testsrc2=s=64x64:r=25:d=2",
		"-map", "0:a", "-map", "1:v", "-c:a", "ac3", "-c:v", "libx265", "-pix_fmt", "yuv420p10le",
		"-x265-params", "log-level=error:transfer=smpte2084")
	open := func(t *testing.T) *os.File {
		f, err := os.Open(media)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		// The stream probe leaves the offset past the header.
		if _, err := f.Seek(4096, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		return f
	}
	tt := []struct {
		name    string
		input   func(t *testing.T) (string, io.Reader)
		want    string
		wantErr error
	}{
		{name: "path", want: "smpte2084", input: func(*testing.T) (string, io.Reader) { return media, nil }},
		{name: "file reader", want: "smpte2084", input: func(t *testing.T) (string, io.Reader) {
			f := open(t)
			return ffmpegInputForFileContext(t.Context(), ffmpeg, f), f
		}},
		{name: "seekable pipe reader", want: "smpte2084", input: func(t *testing.T) (string, io.Reader) {
			return "pipe:0", struct{ io.ReadSeeker }{open(t)}
		}},
		{name: "non-seekable pipe", wantErr: errNotRewindable, input: func(t *testing.T) (string, io.Reader) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = r.Close(), w.Close() })
			return "pipe:0", r
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			in, stdin := tc.input(t)
			got, err := probeFrameTransfer(t.Context(), ffprobe, in, stdin, 1)
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Fatalf("probeFrameTransfer() = %q, %v, want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// Only deep video without a stream transfer pays for a frame decode, and a
// failed frame probe keeps the stream probe's result.
func TestGetMediaStreamsFrameTransfer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake ffprobe test skipped on windows")
	}
	tt := []struct {
		name       string
		fixture    string
		framesFail bool
		want       string
		wantCalls  string
	}{
		{name: "android hdr10 mkv takes frame transfer", fixture: "android_small_hevc_main10.mkv", want: "smpte2084", wantCalls: "streams frames"},
		{name: "failed frame probe keeps stream result", fixture: "android_small_hevc_main10.mkv", framesFail: true, wantCalls: "streams frames"},
		{name: "8-bit SDR skips frame probe", fixture: "android_small_h264_aac.mkv", wantCalls: "streams"},
		{name: "tagged transfer skips frame probe", fixture: "hdr10.mkv", want: "smpte2084", wantCalls: "streams"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture, err := filepath.Abs(filepath.Join("testdata", "airplay", "probe", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(dir, "calls")
			frames := `echo frames >> "` + calls + `"; cat "` + fixture + `.frames.json"`
			if tc.framesFail {
				frames = `echo frames >> "` + calls + `"; exit 1`
			}
			scripts := map[string]string{
				"ffmpeg": "#!/bin/sh\nexit 0\n",
				"ffprobe": `#!/bin/sh
case "$*" in
*-select_streams*) ` + frames + ` ;;
*) echo streams >> "` + calls + `"; cat "` + fixture + `.json" ;;
esac
`,
			}
			for name, script := range scripts {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			media := filepath.Join(dir, "media.mkv")
			if err := os.WriteFile(media, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := GetMediaStreamsContext(t.Context(), filepath.Join(dir, "ffmpeg"), media)
			if err != nil {
				t.Fatalf("GetMediaStreamsContext: %v", err)
			}
			if got.Video.ColorTransfer != tc.want {
				t.Fatalf("ColorTransfer = %q, want %q", got.Video.ColorTransfer, tc.want)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if gotCalls := strings.Join(strings.Fields(string(data)), " "); gotCalls != tc.wantCalls {
				t.Fatalf("ffprobe calls = %q, want %q", gotCalls, tc.wantCalls)
			}
		})
	}
}

// urlReader is a progressive source FFmpeg reads by URL (torrents).
type urlReader struct {
	io.ReadSeeker
	url string
}

func (r urlReader) URL() string { return r.url }

// TestIsChromecastCompatible tests codec compatibility checking
func TestIsChromecastCompatible(t *testing.T) {
	tests := []struct {
		name     string
		info     *MediaCodecInfo
		expected bool
	}{
		{
			name: "Compatible MP4 H.264 AAC",
			info: &MediaCodecInfo{
				VideoCodec:   "h264",
				VideoProfile: "high",
				AudioCodec:   "aac",
				Container:    "mp4",
			},
			expected: true,
		},
		{
			name: "Compatible WebM VP9 Opus",
			info: &MediaCodecInfo{
				VideoCodec:   "vp9",
				VideoProfile: "",
				AudioCodec:   "opus",
				Container:    "webm",
			},
			expected: true,
		},
		{
			name: "Incompatible video codec (AVI)",
			info: &MediaCodecInfo{
				VideoCodec:   "mpeg4",
				VideoProfile: "",
				AudioCodec:   "aac",
				Container:    "avi",
			},
			expected: false,
		},
		{
			name: "Incompatible audio codec (DTS)",
			info: &MediaCodecInfo{
				VideoCodec:   "h264",
				VideoProfile: "high",
				AudioCodec:   "dts",
				Container:    "mp4",
			},
			expected: false,
		},
		{
			name: "Audio only (FLAC)",
			info: &MediaCodecInfo{
				VideoCodec:   "",
				VideoProfile: "",
				AudioCodec:   "flac",
				Container:    "mp4",
			},
			expected: true,
		},
		{
			name:     "Nil info",
			info:     nil,
			expected: false,
		},
		{
			name: "Compatible - ffprobe comma-separated format (matroska,webm)",
			info: &MediaCodecInfo{
				VideoCodec:   "h264",
				VideoProfile: "high",
				AudioCodec:   "aac",
				Container:    "matroska,webm",
			},
			expected: true,
		},
		{
			name: "Compatible - ffprobe comma-separated format (mov,mp4,m4a,3gp,3g2,mj2)",
			info: &MediaCodecInfo{
				VideoCodec:   "h264",
				VideoProfile: "high",
				AudioCodec:   "aac",
				Container:    "mov,mp4,m4a,3gp,3g2,mj2",
			},
			expected: true,
		},
		{
			name: "Incompatible - ffprobe comma-separated with no matching format",
			info: &MediaCodecInfo{
				VideoCodec:   "h264",
				VideoProfile: "high",
				AudioCodec:   "aac",
				Container:    "avi,divx",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsChromecastCompatible(tt.info)
			if result != tt.expected {
				t.Errorf("IsChromecastCompatible() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

// TestFormatDuration - test formatDuration
func TestFormatDuration(t *testing.T) {
	tests := []struct {
		name     string
		input    time.Duration
		expected string
	}{
		{
			name:     "Zero duration",
			input:    0,
			expected: "00:00:00.000",
		},
		{
			name:     "Milliseconds only",
			input:    123 * time.Millisecond,
			expected: "00:00:00.123",
		},
		{
			name:     "Seconds and milliseconds",
			input:    12*time.Second + 345*time.Millisecond,
			expected: "00:00:12.345",
		},
		{
			name:     "Minutes, seconds, and milliseconds",
			input:    5*time.Minute + 23*time.Second + 789*time.Millisecond,
			expected: "00:05:23.789",
		},
		{
			name:     "Hours, minutes, seconds, and milliseconds",
			input:    2*time.Hour + 15*time.Minute + 9*time.Second + 56*time.Millisecond,
			expected: "02:15:09.056",
		},
		{
			name:     "More than a day",
			input:    26*time.Hour + 45*time.Minute + 33*time.Second + 1*time.Millisecond,
			expected: "26:45:33.001",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := formatDuration(test.input)
			if result != test.expected {
				t.Fatalf("for input %v, expected %q but got %q", test.input, test.expected, result)
			}
		})
	}
}
