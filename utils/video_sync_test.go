package utils

import (
	"cmp"
	"context"
	"fmt"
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
	syncClipMPEG4 = []string{"-c:v", "mpeg4", "-bf", "2"}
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

// renderLateBFrames joins an 8s intro without B-frames to the sync clip with
// them. FFmpeg probes only the first frames, so it reports none.
func renderLateBFrames(t *testing.T, ffmpeg string, codec ...string) string {
	t.Helper()
	intro := renderTestMedia(t, ffmpeg, "intro.avi", "-f", "lavfi", "-i", "color=black:s=320x240:r=25:d=8",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=8", codec[0], codec[1], "-bf", "0", "-g", "50", "-c:a", "ac3")
	film := renderSyncClip(t, ffmpeg, "film.avi", codec...)
	list := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(list, fmt.Appendf(nil, "file '%s'\nfile '%s'\n", intro, film), 0o644); err != nil {
		t.Fatal(err)
	}
	source := renderTestMedia(t, ffmpeg, "source.avi", "-f", "concat", "-safe", "0", "-i", list, "-c", "copy")
	streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if streams.Video.ReorderFrames != 0 {
		t.Skip("this FFmpeg probes far enough to see the B-frames")
	}
	return source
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
		"-show_entries", "frame=best_effort_timestamp_time", "-of", "csv=p=0", media).Output()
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
	late := renderLateBFrames(t, ffmpeg, syncClipH264...)
	lateMPEG4 := renderLateBFrames(t, ffmpeg, syncClipMPEG4...)
	tt := []struct {
		name  string
		serve func(context.Context, *os.File, any, *TranscodeOptions) error
		out   string
		seek  int
		open  bool
		// source defaults to the clip with B-frames throughout.
		source string
	}{
		{name: "dlna", serve: serveDLNAToFile, out: "out.ts"},
		{name: "dlna from a seek", serve: serveDLNAToFile, out: "out.ts", seek: 2},
		{name: "dlna open file", serve: serveDLNAToFile, out: "out.ts", seek: 2, open: true},
		{name: "chromecast", serve: serveChromecastToFile, out: "out.mp4"},
		{name: "chromecast from a seek", serve: serveChromecastToFile, out: "out.mp4", seek: 2},
		{name: "dlna late b-frames", serve: serveDLNAToFile, out: "out.ts", source: late},
		{name: "dlna late b-frames from a seek", serve: serveDLNAToFile, out: "out.ts", seek: 5, source: late},
		{name: "dlna late mpeg4 b-frames open file", serve: serveDLNAToFile, out: "out.ts", open: true, source: lateMPEG4},
		{name: "chromecast late b-frames", serve: serveChromecastToFile, out: "out.mp4", source: late},
		{name: "chromecast late b-frames from a seek", serve: serveChromecastToFile, out: "out.mp4", seek: 10, source: late},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			path := cmp.Or(tc.source, source)
			var input any = path
			if tc.open {
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if tc.seek > 0 && ffmpegInputForFile(ffmpeg, f) == "pipe:0" {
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
	lateSource := renderLateBFrames(t, ffmpeg, syncClipH264...)
	tt := []struct {
		name  string
		start int
		subs  string
		late  bool
	}{
		{name: "from the start"},
		{name: "from a seek", start: 2},
		{name: "burned subtitles from a seek", start: 2, subs: subs},
		{name: "late b-frames", late: true},
		{name: "late b-frames, burned subtitles from a seek", start: 6, subs: subs, late: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			input, duration := source, 6.0
			if tc.late {
				input, duration = lateSource, 14
			}
			h, err := StartChromecastHLS(ChromecastHLSConfig{
				Input:        input,
				Duration:     duration,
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

// A run that stops before the media ends hands over to the next one: timing
// the picture right must not cost its last frames, nor repeat sound.
func TestChromecastHLSRunCoversItsSegmentsWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte(syncClipSubs), 0o644); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name   string
		source string
		// segment is seconds 2 to 6 (1) or 6 to 12 (2).
		segment, seconds int
	}{
		{name: "b-frames", segment: 1, seconds: 4, source: renderTestMedia(t, ffmpeg, "source.avi", slices.Concat([]string{
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=9", "-f", "lavfi", "-i", "sine=f=440:d=9",
		}, syncClipH264, []string{"-c:a", "ac3"})...)},
		{name: "late b-frames", segment: 2, seconds: 6, source: renderLateBFrames(t, ffmpeg, syncClipH264...)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			burn, err := prepareSubtitleBurn(t.Context(), &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: subs, SeekSeconds: chromecastHLSStart(tc.segment)})
			if err != nil || burn.enabled() == "" {
				t.Skipf("cannot burn subtitles: %v", err)
			}
			t.Cleanup(burn.cleanup)
			burn.fromZero(chromecastHLSStart(tc.segment))
			args := chromecastHLSArgs{
				ffmpeg: ffmpeg, in: tc.source, first: tc.segment, count: 1, bounded: true, burn: burn,
				videoSync:      probeVideoSync(t.Context(), ffmpeg, tc.source, tc.source, nil),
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
			// 25 fps, and 1024-sample AAC frames at 48 kHz, one of priming.
			wantPicture, wantSound := 25*tc.seconds, 48000*tc.seconds/1024
			if picture, sound := packets("v:0"), packets("a:0"); picture != wantPicture || sound < wantSound || sound > wantSound+2 {
				t.Fatalf("run holds %d video and %d audio frames, want %d and about %d", picture, sound, wantPicture, wantSound+1)
			}
		})
	}
}
