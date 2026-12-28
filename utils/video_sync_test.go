package utils

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	syncClipH264  = []string{"-c:v", "libx264", "-bf", "2", "-b_strategy", "0"}
	blackEndLog   = regexp.MustCompile(`black_end:([0-9.]+)`)
	silenceEndLog = regexp.MustCompile(`silence_end: ([0-9.]+)`)
)

const syncClipSubs = "1\n00:00:01,000 --> 00:00:05,000\nCue\n"

// renderSyncClip renders 6s whose top half turns white as a tone starts, 4s
// in.
func renderSyncClip(t *testing.T, ffmpeg, name string, codec ...string) string {
	t.Helper()
	return renderTestMedia(t, ffmpeg, name, slices.Concat([]string{
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=6,drawbox=w=iw:h=ih/2:c=black:t=fill:enable='lt(n,100)',drawbox=w=iw:h=ih/2:c=white:t=fill:enable='gte(n,100)'",
		"-f", "lavfi", "-i", "aevalsrc='if(gte(t,4),0.8*sin(2*PI*1000*t),0)':d=6:s=48000",
	}, codec, []string{"-g", "50", "-c:a", "ac3"})...)
}

// requireInSync checks that the picture and sound of a transcoded sync clip
// change together.
func requireInSync(t *testing.T, ffmpeg, media string) {
	t.Helper()
	out, err := exec.Command(ffmpeg, "-hide_banner", "-nostats", "-i", media,
		"-vf", "crop=iw:ih/2:0:0,blackdetect=d=0.5", "-af", "silencedetect=n=-30dB:d=0.5", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("read output: %v: %s", err, out)
	}
	at := func(log *regexp.Regexp) float64 {
		m := log.FindSubmatch(out)
		if m == nil {
			t.Fatalf("output lacks %s:\n%s", log, out)
		}
		seconds, err := strconv.ParseFloat(string(m[1]), 64)
		if err != nil {
			t.Fatal(err)
		}
		return seconds
	}
	// One frame late is 40ms; audio frames blur the tone by a few.
	if picture, sound := at(blackEndLog), at(silenceEndLog); math.Abs(picture-sound) > 0.025 {
		t.Fatalf("picture at %.3fs, sound at %.3fs", picture, sound)
	}
}

// requireEvenFrames checks that decoded frames are shown in order, one every
// 1/fps: wrong B-frame times play as judder.
func requireEvenFrames(t *testing.T, ffmpeg, media string, fps float64) {
	t.Helper()
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "frame=pts_time", "-of", "csv=p=0", media).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var last float64
	for i, field := range strings.Fields(string(out)) {
		pts, err := strconv.ParseFloat(strings.Trim(field, ","), 64)
		if err != nil {
			t.Fatalf("frame %d has no time: %v", i, err)
		}
		if gap := pts - last; i > 0 && math.Abs(gap-1/fps) > 0.002 {
			t.Fatalf("frame %d is shown %.3fs after the one before, want %.3fs", i, gap, 1/fps)
		}
		last = pts
	}
	if last == 0 {
		t.Fatal("no frames")
	}
}

// DLNA and Chromecast transcodes of AVI must play picture and sound
// together too, from a path or an open file (server mode, Android).
func TestServeTranscodedAVIInSyncWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := renderSyncClip(t, ffmpeg, "source.avi", syncClipH264...)
	tt := []struct {
		name  string
		serve func(context.Context, *os.File, any, *TranscodeOptions) error
		out   string
		seek  int
		open  bool
	}{
		{name: "dlna", serve: serveDLNAToFile, out: "out.ts"},
		{name: "dlna from a seek", serve: serveDLNAToFile, out: "out.ts", seek: 2},
		{name: "dlna open file", serve: serveDLNAToFile, out: "out.ts", seek: 2, open: true},
		{name: "chromecast", serve: serveChromecastToFile, out: "out.mp4"},
		{name: "chromecast from a seek", serve: serveChromecastToFile, out: "out.mp4", seek: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var input any = source
			if tc.open {
				f, err := os.Open(source)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if ffmpegInputForFile(ffmpeg, f) == "pipe:0" {
					t.Skip("FFmpeg reads open files as unseekable pipes")
				}
				input = f
			}
			out, err := os.Create(filepath.Join(t.TempDir(), tc.out))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			if err := tc.serve(t.Context(), out, input, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek}); err != nil {
				t.Fatalf("transcode: %v", err)
			}
			requireInSync(t, ffmpeg, out.Name())
		})
	}
}

func serveDLNAToFile(ctx context.Context, w *os.File, input any, opts *TranscodeOptions) error {
	var cmd exec.Cmd
	return ServeDLNATranscodedStream(ctx, w, input, &cmd, opts)
}

func serveChromecastToFile(ctx context.Context, w *os.File, input any, opts *TranscodeOptions) error {
	var cmd exec.Cmd
	return ServeChromecastTranscodedStream(ctx, w, input, &cmd, opts)
}

// Chromecast HLS starts a new FFmpeg run at the segment a seek lands on, and
// burned subtitles keep container times: each run must be in sync.
func TestChromecastHLSKeepsAVIInSyncWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := renderSyncClip(t, ffmpeg, "source.avi", syncClipH264...)
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte(syncClipSubs), 0o644); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name  string
		start int
		subs  string
	}{
		{name: "from the start"},
		{name: "from a seek", start: 2},
		{name: "burned subtitles from a seek", start: 2, subs: subs},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			h, err := StartChromecastHLS(ChromecastHLSConfig{
				Input:        source,
				Duration:     6,
				Options:      &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: tc.subs},
				StartSeconds: tc.start,
			})
			if err != nil {
				t.Fatalf("StartChromecastHLS: %v", err)
			}
			t.Cleanup(h.Close)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			init, err := h.initSegment(ctx)
			if err != nil {
				t.Fatalf("init: %v", err)
			}
			files := []string{init}
			for n := chromecastHLSSegmentAt(tc.start); n < h.segments; n++ {
				segment, err := h.segment(ctx, n)
				if err != nil {
					t.Fatalf("segment %d: %v", n, err)
				}
				files = append(files, segment)
			}
			var media []byte
			for _, file := range files {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				media = append(media, data...)
			}
			joined := filepath.Join(t.TempDir(), "joined.mp4")
			if err := os.WriteFile(joined, media, 0o644); err != nil {
				t.Fatal(err)
			}
			requireInSync(t, ffmpeg, joined)
		})
	}
}

// A run that stops before the media ends hands over to the next one: moving
// the picture earlier must not cost its last frames, nor repeat sound.
func TestChromecastHLSRunCoversItsSegmentsWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	source := renderTestMedia(t, ffmpeg, "source.avi", slices.Concat([]string{
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=9", "-f", "lavfi", "-i", "sine=f=440:d=9",
	}, syncClipH264, []string{"-c:a", "ac3"})...)
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte(syncClipSubs), 0o644); err != nil {
		t.Fatal(err)
	}
	burn, err := prepareSubtitleBurn(t.Context(), &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: subs, SeekSeconds: chromecastHLSStart(1)})
	if err != nil || burn.enabled() == "" {
		t.Skipf("cannot burn subtitles: %v", err)
	}
	t.Cleanup(burn.cleanup)
	// Segment 1 is seconds 2 to 6.
	args := chromecastHLSArgs{
		ffmpeg: ffmpeg, in: source, first: 1, count: 1, bounded: true, burn: burn,
		videoSync:      probeVideoSync(t.Context(), ffmpeg, source, source, nil),
		segmentOptions: hlsSegmentOptionsFlag(ffmpeg),
	}.build(transcodeSoftwareEncoderPlan(videoEncoderProfileChromecastFile), "")
	run := exec.Command(args[0], args[1:]...)
	run.Dir = t.TempDir()
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("run: %v: %s", err, tailFFmpegStderr(string(out)))
	}
	packets := func(stream string) int {
		out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", stream, "-count_packets",
			"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", filepath.Join(run.Dir, hlsStreamName)).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		n, err := strconv.Atoi(strings.Trim(strings.Fields(string(out))[0], ","))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// 4s at 25 fps, and of 1024-sample AAC frames at 48 kHz, one of priming.
	if picture, sound := packets("v:0"), packets("a:0"); picture != 100 || sound < 187 || sound > 189 {
		t.Fatalf("run holds %d video and %d audio frames, want 100 and about 188", picture, sound)
	}
}
