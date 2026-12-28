package utils

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/logging"
	"math"
)

func TestChromecastHLSEligible(t *testing.T) {
	local := ChromecastHLSCandidate{Media: "/media/film.mkv", MediaType: "video/x-matroska", Transcode: true, Duration: 5400}
	with := func(edit func(*ChromecastHLSCandidate)) ChromecastHLSCandidate {
		c := local
		edit(&c)
		return c
	}
	tt := []struct {
		name string
		c    ChromecastHLSCandidate
		want bool
	}{
		{name: "local transcode", c: local, want: true},
		{name: "torrent logical path", c: with(func(c *ChromecastHLSCandidate) { c.Media = "torrent/abc/film.mkv" }), want: true},
		{name: "direct play", c: with(func(c *ChromecastHLSCandidate) { c.Transcode = false })},
		{name: "stdin", c: with(func(c *ChromecastHLSCandidate) { c.Media = io.NopCloser(strings.NewReader("")) })},
		{name: "external url", c: with(func(c *ChromecastHLSCandidate) { c.External = true })},
		{name: "unknown duration", c: with(func(c *ChromecastHLSCandidate) { c.Duration = 0 })},
		{name: "audio transcode", c: with(func(c *ChromecastHLSCandidate) { c.MediaType = "audio/flac" })},
		{name: "image", c: with(func(c *ChromecastHLSCandidate) { c.MediaType = "image/png" })},
		{name: "undetected type may be audio", c: with(func(c *ChromecastHLSCandidate) { c.MediaType = "/" })},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChromecastHLSEligible(tc.c); got != tc.want {
				t.Fatalf("ChromecastHLSEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChromecastHLSPlaylist(t *testing.T) {
	const header = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=\"init.mp4\"\n"
	tt := []struct {
		name     string
		duration float64
		want     string
	}{
		{
			// A short first segment starts playback sooner; the rest sit
			// on the 6s grid.
			name:     "lists every segment with its exact length",
			duration: 14.5,
			want: header + "#EXTINF:2.000000,\nseg_00000.m4s\n#EXTINF:4.000000,\nseg_00001.m4s\n" +
				"#EXTINF:6.000000,\nseg_00002.m4s\n#EXTINF:2.500000,\nseg_00003.m4s\n#EXT-X-ENDLIST\n",
		},
		{
			// The probed duration is inexact: FFmpeg may never write it.
			name:     "tail too short to exist is not listed",
			duration: 12.2,
			want: header + "#EXTINF:2.000000,\nseg_00000.m4s\n#EXTINF:4.000000,\nseg_00001.m4s\n" +
				"#EXTINF:6.000000,\nseg_00002.m4s\n#EXT-X-ENDLIST\n",
		},
		{
			name:     "media shorter than a segment",
			duration: 0.2,
			want:     header + "#EXTINF:0.200000,\nseg_00000.m4s\n#EXT-X-ENDLIST\n",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(chromecastHLSPlaylist(tc.duration)); got != tc.want {
				t.Fatalf("playlist:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// fakeHLSEncoder stands in for FFmpeg: each run writes its segments in
// order, one per step, and stops at the real end of the media.
type fakeHLSEncoder struct {
	fakeHLSMedia
	init []byte

	mu     sync.Mutex
	starts []int
}

type fakeHLSMedia struct {
	// mediaEnd is the first segment the media does not have.
	mediaEnd int
	step     time.Duration
	// hold keeps runs starting at these segments from writing anything.
	hold map[int]bool
	// fail fails the first run starting at a segment.
	fail map[int]error
	// shortOnce ends the first run cleanly at this segment, as a failed
	// read does.
	shortOnce int
	// emptyOnce makes the first run starting at a segment exit cleanly
	// with nothing, as a failed read at its very start does.
	emptyOnce map[int]bool
}

func (f *fakeHLSEncoder) run(ctx context.Context, runDir string, first, count int, _ func() int) error {
	f.mu.Lock()
	f.starts = append(f.starts, first)
	err := f.fail[first]
	delete(f.fail, first)
	mediaEnd := f.mediaEnd
	if f.shortOnce > 0 {
		mediaEnd, f.shortOnce = f.shortOnce, 0
	}
	if f.emptyOnce[first] {
		delete(f.emptyOnce, first)
		mediaEnd = first
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if f.hold[first] {
		<-ctx.Done()
		return ctx.Err()
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(runDir, hlsInitName), f.init, 0o644); err != nil {
		return err
	}
	for n := first; n < min(first+count, mediaEnd); n++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.step):
		}
		// Like FFmpeg's temp_file: a segment only appears once complete.
		path := filepath.Join(runDir, chromecastHLSSegmentName(n))
		if err := os.WriteFile(path+".tmp", []byte(strconv.Itoa(n)), 0o644); err != nil {
			return err
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeHLSEncoder) runs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts)
}

func newFakeChromecastHLS(t *testing.T, segments int, enc *fakeHLSEncoder) *ChromecastHLS {
	t.Helper()
	poll := chromecastHLSPoll
	chromecastHLSPoll = 2 * time.Millisecond
	t.Cleanup(func() { chromecastHLSPoll = poll })
	if enc.mediaEnd == 0 {
		enc.mediaEnd = segments
	}
	enc.init = readInitFixture(t, "h264_aac.mp4")
	// A whole number of grid segments after the short first two.
	duration := float64(chromecastHLSStart(segments))
	h := newChromecastHLS(t.TempDir(), duration, enc.run, logging.Discard)
	t.Cleanup(h.Close)
	return h
}

// playbackUpTo requests segments in order, as playback does, skipping ahead
// no further than a request waits for the encoder.
func playbackUpTo(last int) []int {
	var requests []int
	for n := 0; n < last; n += chromecastHLSWaitAhead {
		requests = append(requests, n)
	}
	return append(requests, last)
}

func TestChromecastHLSSegmentsOnDemand(t *testing.T) {
	const segments = 1000
	tt := []struct {
		name string
		enc  fakeHLSMedia
		// requests are served in order; each must return its own segment.
		requests []int
		// wantRuns are the segments FFmpeg was started at.
		wantRuns []int
	}{
		{
			name:     "sequential playback keeps one encoder",
			requests: []int{0, 1, 2, 3, 4, 5},
			wantRuns: []int{0},
		},
		{
			name:     "segment just ahead of the encoder waits for it",
			enc:      fakeHLSMedia{step: 5 * time.Millisecond},
			requests: []int{chromecastHLSWaitAhead},
			wantRuns: []int{0},
		},
		{
			name:     "seek far ahead restarts at the target",
			enc:      fakeHLSMedia{step: 5 * time.Millisecond},
			requests: []int{0, 500, 501},
			wantRuns: []int{0, 500},
		},
		{
			name:     "seek back before the encoder restarts at the target",
			enc:      fakeHLSMedia{step: 5 * time.Millisecond},
			requests: []int{500, 20, 21},
			wantRuns: []int{0, 500, 20},
		},
		{
			name:     "seek back into segments still on disk reuses them",
			requests: []int{0, 1, 2, 0},
			wantRuns: []int{0},
		},
		{
			// The run is still encoding past the evicted segment: waiting
			// on it would never deliver.
			name:     "seek back to a segment evicted from the active run restarts",
			enc:      fakeHLSMedia{step: time.Millisecond},
			requests: append(playbackUpTo(chromecastHLSKeepBehind+3), 0),
			wantRuns: []int{0, 0},
		},
		{
			// Segments far behind are evicted: seeking back re-encodes.
			name:     "seek back to an evicted segment restarts",
			requests: []int{0, 500, 0},
			wantRuns: []int{0, 500, 0},
		},
		{
			// Runs are bounded; the next one must not wait for a request
			// past the produced segments, which would stall playback.
			name:     "next chunk starts before playback reaches the end of one",
			requests: playbackUpTo(chromecastHLSChunk - 1),
			wantRuns: []int{0, chromecastHLSChunk},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			enc := &fakeHLSEncoder{fakeHLSMedia: tc.enc}
			h := newFakeChromecastHLS(t, segments, enc)
			h.mu.Lock()
			h.startRunLocked(0)
			h.mu.Unlock()
			for len(enc.runs()) == 0 {
				time.Sleep(time.Millisecond)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for _, n := range tc.requests {
				path, err := h.segment(ctx, n)
				if err != nil {
					t.Fatalf("Segment(%d): %v", n, err)
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != strconv.Itoa(n) {
					t.Fatalf("Segment(%d) = %q, %v", n, data, err)
				}
			}
			// The lookahead run starts asynchronously.
			deadline := time.Now().Add(2 * time.Second)
			for len(enc.runs()) < len(tc.wantRuns) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := enc.runs(); !slices.Equal(got, tc.wantRuns) {
				t.Fatalf("encoder started at %v, want %v", got, tc.wantRuns)
			}
		})
	}
}

func TestChromecastHLSSegmentErrors(t *testing.T) {
	encodeErr := errors.New("encoder broke")
	tt := []struct {
		name    string
		enc     fakeHLSMedia
		request int
		// during runs while the request waits.
		during func(t *testing.T, h *ChromecastHLS)
		want   error
	}{
		{name: "past the playlist", request: 50, want: ErrChromecastHLSNoSegment},
		{name: "negative", request: -1, want: ErrChromecastHLSNoSegment},
		{
			// A probed duration longer than the streams must not hang the
			// receiver on a segment FFmpeg never writes.
			name:    "media ends before the probed duration",
			enc:     fakeHLSMedia{mediaEnd: 48},
			request: 49,
			want:    ErrChromecastHLSNoSegment,
		},
		{name: "encoder failure reaches the request", enc: fakeHLSMedia{fail: map[int]error{30: encodeErr}}, request: 30, want: encodeErr},
		{
			// Two far-apart requests must not kill each other's encoder
			// forever: the newer one wins.
			name:    "request replaced by a later seek",
			enc:     fakeHLSMedia{hold: map[int]bool{20: true}},
			request: 20,
			during: func(t *testing.T, h *ChromecastHLS) {
				if _, err := h.segment(t.Context(), 40); err != nil {
					t.Errorf("Segment(40): %v", err)
				}
			},
			want: ErrChromecastHLSSuperseded,
		},
		{
			name:    "close releases a waiting request",
			enc:     fakeHLSMedia{hold: map[int]bool{20: true}},
			request: 20,
			during:  func(_ *testing.T, h *ChromecastHLS) { h.Close() },
			want:    ErrChromecastHLSClosed,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			enc := &fakeHLSEncoder{fakeHLSMedia: tc.enc}
			h := newFakeChromecastHLS(t, 50, enc)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if tc.during == nil {
					return
				}
				// Let the request start its run first.
				for len(enc.runs()) == 0 {
					time.Sleep(time.Millisecond)
				}
				tc.during(t, h)
			}()
			_, err := h.segment(ctx, tc.request)
			<-done
			if !errors.Is(err, tc.want) {
				t.Fatalf("Segment(%d) error = %v, want %v", tc.request, err, tc.want)
			}
		})
	}
}

func TestChromecastHLSCloseRemovesDirectory(t *testing.T) {
	h := newFakeChromecastHLS(t, 10, &fakeHLSEncoder{})
	if _, err := h.segment(t.Context(), 0); err != nil {
		t.Fatalf("Segment: %v", err)
	}
	h.Close()
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("job directory still exists: %v", err)
	}
}

// FFmpeg exits 0 when reading the input fails mid-movie (torrent I/O): the
// request reaching that point must get a fresh run, not a media end.
func TestChromecastHLSCleanStopIsRetried(t *testing.T) {
	tt := []struct {
		name     string
		enc      fakeHLSMedia
		requests []int
	}{
		{name: "stop mid-run", enc: fakeHLSMedia{shortOnce: 22}, requests: []int{21, 22, 23}},
		{
			// An earlier stop that playback got past must not become
			// the end of the media when a later run finds nothing once.
			name:     "empty run after an earlier stop",
			enc:      fakeHLSMedia{shortOnce: 22, emptyOnce: map[int]bool{300: true}},
			requests: []int{21, 22, 23, 300, 301},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeChromecastHLS(t, 1000, &fakeHLSEncoder{fakeHLSMedia: tc.enc})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for _, n := range tc.requests {
				if _, err := h.segment(ctx, n); err != nil {
					t.Fatalf("segment(%d): %v", n, err)
				}
				if _, err := h.Status(); err != nil {
					t.Fatalf("Status at segment %d = %v, want no failure", n, err)
				}
			}
		})
	}
}

// A probe can report more than the streams hold, or the file is truncated:
// FFmpeg then exits cleanly short of its target while the receiver plays
// far behind. That is the end of the media, not a failed cast.
func TestChromecastHLSShortMediaEndsWithoutFailure(t *testing.T) {
	tt := []struct {
		name     string
		segments int
		mediaEnd int
	}{
		{name: "far shorter than probed", segments: 50, mediaEnd: 30},
		{name: "short tail past a chunk boundary", segments: chromecastHLSChunk + 3, mediaEnd: chromecastHLSChunk - 2},
		{name: "ends exactly on a chunk boundary", segments: chromecastHLSChunk + 3, mediaEnd: chromecastHLSChunk},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			enc := &fakeHLSEncoder{mediaEnd: tc.mediaEnd}
			h := newFakeChromecastHLS(t, tc.segments, enc)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for _, n := range playbackUpTo(tc.mediaEnd - 1) {
				if _, err := h.segment(ctx, n); err != nil {
					t.Fatalf("segment(%d): %v", n, err)
				}
				if _, err := h.Status(); err != nil {
					t.Fatalf("Status at segment %d = %v, want no failure", n, err)
				}
			}
			if _, err := h.segment(ctx, tc.mediaEnd); !errors.Is(err, ErrChromecastHLSNoSegment) {
				t.Fatalf("segment(%d) error = %v, want %v", tc.mediaEnd, err, ErrChromecastHLSNoSegment)
			}
			if _, err := h.Status(); err != nil {
				t.Fatalf("Status at the end = %v, want no failure", err)
			}
		})
	}
}

// A hung FFmpeg (stalled torrent) must end as a failure the GUI sees, and
// stop counting as a transcode that is still starting.
func TestChromecastHLSTimeoutIsAFailure(t *testing.T) {
	wait := chromecastHLSSegmentWait
	chromecastHLSSegmentWait = 50 * time.Millisecond
	t.Cleanup(func() { chromecastHLSSegmentWait = wait })
	h := newFakeChromecastHLS(t, 50, &fakeHLSEncoder{hold: map[int]bool{0: true}})
	if _, err := h.segment(t.Context(), 0); !errors.Is(err, ErrChromecastHLSTimeout) {
		t.Fatalf("segment(0) error = %v, want %v", err, ErrChromecastHLSTimeout)
	}
	// The run started just after the request's wait did, so it stops
	// counting as starting just after the request times out.
	deadline := time.Now().Add(5 * time.Second)
	for {
		active, err := h.Status()
		if !active && errors.Is(err, ErrChromecastHLSTimeout) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Status = %v, %v, want inactive and the timeout", active, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// A slow start that timed one request out but then delivered is playback
// that works: its end must not be reported as a failed transcode.
func TestChromecastHLSRecoveredTimeoutIsNoFailure(t *testing.T) {
	wait := chromecastHLSSegmentWait
	t.Cleanup(func() { chromecastHLSSegmentWait = wait })
	chromecastHLSSegmentWait = 20 * time.Millisecond
	h := newFakeChromecastHLS(t, 50, &fakeHLSEncoder{step: 200 * time.Millisecond})
	if _, err := h.segment(t.Context(), 0); !errors.Is(err, ErrChromecastHLSTimeout) {
		t.Fatalf("segment(0) error = %v, want %v", err, ErrChromecastHLSTimeout)
	}
	chromecastHLSSegmentWait = wait
	if _, err := h.segment(t.Context(), 0); err != nil {
		t.Fatalf("segment(0) retried: %v", err)
	}
	if _, err := h.Status(); err != nil {
		t.Fatalf("Status after the segment was served = %v, want no failure", err)
	}
}

// The GUI keeps polling an idle receiver only while a transcode is active.
func TestChromecastHLSStatusActiveUntilFirstSegment(t *testing.T) {
	enc := &fakeHLSEncoder{hold: map[int]bool{0: true}}
	h := newFakeChromecastHLS(t, 50, enc)
	h.mu.Lock()
	h.startRunLocked(0)
	h.mu.Unlock()
	if active, err := h.Status(); !active || err != nil {
		t.Fatalf("Status while encoding the first segment = %v, %v", active, err)
	}
	if _, err := h.segment(t.Context(), 30); err != nil {
		t.Fatalf("Segment(30): %v", err)
	}
	if active, err := h.Status(); active || err != nil {
		t.Fatalf("Status once segments flow = %v, %v", active, err)
	}
}

// playableSegment writes a segment the way a player reads it: behind the
// served init segment.
func playableSegment(t *testing.T, h *ChromecastHLS, segment string) string {
	t.Helper()
	var media []byte
	for _, file := range []string{filepath.Join(h.dir, hlsInitName), segment} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		media = append(media, data...)
	}
	probe := filepath.Join(t.TempDir(), "probe.mp4")
	if err := os.WriteFile(probe, media, 0o644); err != nil {
		t.Fatalf("write probe: %v", err)
	}
	return probe
}

// firstVideoPTS is the earliest video presentation time of a segment.
func firstVideoPTS(t *testing.T, ffmpeg string, h *ChromecastHLS, segment string) float64 {
	t.Helper()
	probe := playableSegment(t, h, segment)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", probe).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", segment, err)
	}
	first := -1.0
	for line := range strings.FieldsSeq(string(out)) {
		pts, err := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64)
		if err == nil && (first < 0 || pts < first) {
			first = pts
		}
	}
	if first < 0 {
		t.Fatalf("no video packets in %s", segment)
	}
	return first
}

// Segments of different FFmpeg runs share one timeline: the receiver plays
// a segment encoded after a seek at its playlist position.
func TestChromecastHLSRestartKeepsTimelineWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:01,000 --> 00:00:30,000\nCue\n"), 0o644); err != nil {
		t.Fatalf("write subs: %v", err)
	}
	tt := []struct {
		name string
		// source renders 33s of 23.976 fps video: segment boundaries
		// fall between frames.
		source []string
		subs   string
	}{
		{name: "matroska", source: []string{"-c:v", "mpeg2video", "-c:a", "ac3", "-f", "matroska"}},
		{
			// The container's times start past zero; the timeline must not.
			name:   "burned subtitles over a nonzero start time",
			source: []string{"-c:v", "mpeg2video", "-c:a", "mp2", "-output_ts_offset", "1.4", "-f", "mpegts"},
			subs:   subs,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			source := renderTestMedia(t, ffmpeg, "source.bin", append([]string{
				"-f", "lavfi", "-i", "testsrc2=s=320x240:r=24000/1001:d=33",
				"-f", "lavfi", "-i", "sine=f=440:d=33",
			}, tc.source...)...)
			h, err := StartChromecastHLS(ChromecastHLSConfig{
				Input:    source,
				Duration: 33,
				Options:  &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: tc.subs, SubtitleSize: SubtitleSizeMedium},
			})
			if err != nil {
				t.Fatalf("StartChromecastHLS: %v", err)
			}
			t.Cleanup(h.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()

			// Segment 6 is past the encoder's reach from 0: a restart;
			// so is going back to 0.
			starts := make(map[int]float64)
			for _, n := range []int{6, 0, 1, 2} {
				path, err := h.segment(ctx, n)
				if err != nil {
					t.Fatalf("Segment(%d): %v", n, err)
				}
				starts[n] = firstVideoPTS(t, ffmpeg, h, path)
			}
			for n, got := range starts {
				want := float64(chromecastHLSStart(n))
				// A boundary lands on the next frame, under 42ms later.
				if got < want-0.05 || got > want+0.1 {
					t.Fatalf("segment %d starts at %.3fs, want %.0fs", n, got, want)
				}
			}
			_, master, err := h.Open(ctx, ChromecastHLSPlaylist)
			if err != nil {
				t.Fatalf("master: %v", err)
			}
			for _, want := range []string{`CODECS="avc1.`, ",mp4a.40.2", "RESOLUTION=320x240", hlsStreamName} {
				if !strings.Contains(string(master), want) {
					t.Fatalf("master lacks %q:\n%s", want, master)
				}
			}
		})
	}
}

// A run may start at a damaged keyframe, whose picture only comes back at the
// next one. Its segments must still start where the playlist says, to the
// last, with or without burned subtitles.
func TestChromecastHLSDamagedKeyframeKeepsTimelineWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := renderTestMedia(t, ffmpeg, "source.avi",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=14", "-f", "lavfi", "-i", "sine=f=440:d=14",
		"-c:v", "libx264", "-bf", "0", "-g", "50", "-c:a", "ac3")
	// The keyframe at 2s, where segment 1 starts.
	damageVideoPacket(t, ffmpeg, source, 50)
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:01,000 --> 00:00:13,000\nCue\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, subs := range map[string]string{"plain": "", "burned subtitles": subs} {
		t.Run(name, func(t *testing.T) {
			h, err := StartChromecastHLS(ChromecastHLSConfig{
				Input: source, Duration: 14, StartSeconds: 2,
				Options: &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: subs},
			})
			if err != nil {
				t.Fatalf("StartChromecastHLS: %v", err)
			}
			t.Cleanup(h.Close)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			for n := 1; n < h.segments; n++ {
				path, err := h.segment(ctx, n)
				if err != nil {
					t.Fatalf("segment %d: %v", n, err)
				}
				if got, want := firstVideoPTS(t, ffmpeg, h, path), float64(chromecastHLSStart(n)); math.Abs(got-want) > 0.1 {
					t.Fatalf("segment %d starts at %.2fs, want %.0fs", n, got, want)
				}
			}
		})
	}
}

// damageVideoPacket zeroes the data of video packet n of an AVI.
func damageVideoPacket(t *testing.T, ffmpeg, path string, n int) {
	t.Helper()
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pos,size", "-of", "default=nw=1:nk=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	values := map[string][]int64{}
	for line := range strings.FieldsSeq(string(out)) {
		name, value, _ := strings.Cut(line, "=")
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatalf("packet %s: %v", line, err)
		}
		values[name] = append(values[name], v)
	}
	if len(values["pos"]) <= n || len(values["size"]) <= n {
		t.Fatalf("no video packet %d", n)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// pos is the chunk header.
	if _, err := f.WriteAt(make([]byte, values["size"][n]), values["pos"][n]+8); err != nil {
		t.Fatal(err)
	}
}

// Burned captions must show at their time in a run started by a seek, also
// when the container does not start at 0.
func TestChromecastHLSBurnedCaptionTimesWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	if !ffmpegFilterAvailable(ffmpeg, "subtitles") {
		t.Skip("FFmpeg has no subtitles filter")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:09,000 --> 00:00:11,000\nHello there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	movie := func(t *testing.T, name, codec string) string {
		args := []string{"-f", "lavfi", "-i", "color=black:s=320x180:r=25:d=14", "-f", "lavfi", "-i", "sine=d=14:r=48000"}
		if codec != "" {
			args = append(args, "-i", subs, "-map", "2:s", "-c:s", codec)
		}
		return renderTestMedia(t, ffmpeg, name, append(args, "-map", "0:v", "-map", "1:a",
			"-c:v", "mpeg4", "-g", "25", "-c:a", "aac", "-output_ts_offset", "100")...)
	}
	text := map[float64]bool{7: false, 10: true, 11.5: false}
	tt := []struct {
		name     string
		source   func(t *testing.T) string
		external bool
		track    int
		segment  int
		duration float64
		visible  map[float64]bool
	}{
		{name: "external in ts", source: func(t *testing.T) string { return movie(t, "source.ts", "") }, external: true, segment: 2, duration: 14, visible: text},
		{name: "external in mkv", source: func(t *testing.T) string { return movie(t, "source.mkv", "") }, external: true, segment: 2, duration: 14, visible: text},
		{name: "embedded srt", source: func(t *testing.T) string { return movie(t, "source.mkv", "srt") }, segment: 2, duration: 14, visible: text},
		{name: "embedded ass", source: func(t *testing.T) string { return movie(t, "source.mkv", "ass") }, segment: 2, duration: 14, visible: text},
		{name: "embedded bitmap", source: func(t *testing.T) string {
			_, media := bitmapSubtitleFixture(t)
			return media
		}, track: 1, segment: 1, duration: 6, visible: map[float64]bool{3: true, 4.5: true, 5.5: false}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			source := tc.source(t)
			opts := &TranscodeOptions{FFmpegPath: ffmpeg}
			if tc.external {
				opts.SubsPath = subs
			} else {
				var err error
				if opts.EmbeddedSubtitle, err = EmbeddedSubtitleForBurn(ffmpeg, source, tc.track); err != nil || opts.EmbeddedSubtitle == nil {
					t.Fatalf("select embedded subtitle: %v", err)
				}
			}
			start := chromecastHLSStart(tc.segment)
			h, err := StartChromecastHLS(ChromecastHLSConfig{Input: source, Duration: tc.duration, Options: opts, StartSeconds: start})
			if err != nil {
				t.Fatalf("StartChromecastHLS: %v", err)
			}
			t.Cleanup(h.Close)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			path, err := h.segment(ctx, tc.segment)
			if err != nil {
				t.Fatalf("segment: %v", err)
			}
			media := playableSegment(t, h, path)
			for at, want := range tc.visible {
				frame, err := exec.Command(ffmpeg, "-loglevel", "error", "-i", media, "-ss", strconv.FormatFloat(at-float64(start), 'f', -1, 64),
					"-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
				if err != nil || len(frame) == 0 {
					t.Fatalf("decode frame at %vs: %v", at, err)
				}
				if visible := slices.Max(frame) > 150; visible != want {
					t.Fatalf("caption at %vs: visible = %v, want %v", at, visible, want)
				}
			}
		})
	}
}

// Segments are cut at forced keyframes only. An encoder that ignores them
// (here NVENC without forced IDR) would deliver nothing until it exits:
// the job must notice and settle on libx264.
func TestChromecastHLSEncoderIgnoringKeyframesFallsBackWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	if plan, err := selectTranscodeVideoEncoder(ffmpeg, videoEncoderProfileChromecastFile); err != nil || plan.codec != "h264_nvenc" {
		t.Skip("needs a working h264_nvenc")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := renderTestMedia(t, ffmpeg, "source.mkv",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=60",
		"-c:v", "mpeg2video")
	h, err := StartChromecastHLS(ChromecastHLSConfig{Input: source, Duration: 60, Options: &TranscodeOptions{FFmpegPath: ffmpeg}})
	if err != nil {
		t.Fatalf("StartChromecastHLS: %v", err)
	}
	t.Cleanup(h.Close)
	h.mu.Lock()
	h.encoder = &chromecastHLSEncoder{plan: videoEncoderPlan{
		codec:      "h264_nvenc_no_idr",
		hardware:   true,
		filterTail: "format=yuv420p",
		codecArgs:  []string{"-c:v", "h264_nvenc", "-profile:v", "high"},
	}}
	h.startRunLocked(0)
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	segment, err := h.segment(ctx, 1)
	if err != nil {
		t.Fatalf("segment(1): %v", err)
	}
	// The served init segment must be the new encoder's: the old one
	// does not decode its segments.
	probe := playableSegment(t, h, segment)
	if out, err := exec.Command(ffmpeg, "-v", "error", "-i", probe, "-f", "null", "-").CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("init.mp4 + segment 1 do not decode: %v: %s", err, out)
	}
	// Pinned once the run ends, for the runs that follow.
	for {
		h.mu.Lock()
		codec := h.encoder.plan.codec
		h.mu.Unlock()
		if codec == "libx264" {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("job encoder = %s, want libx264", codec)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Audio outlasting the video is not a missed cut: the encoder keeps
// cutting where the playlist says, so a working hardware encoder must stay.
func TestChromecastHLSAudioTailKeepsHardwareEncoderWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	plan, err := selectTranscodeVideoEncoder(ffmpeg, videoEncoderProfileChromecastFile)
	if err != nil || !plan.hardware {
		t.Skip("needs a hardware H.264 encoder")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := renderTestMedia(t, ffmpeg, "source.mkv",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=20",
		"-f", "lavfi", "-i", "sine=f=440:d=45",
		"-c:v", "mpeg2video", "-c:a", "ac3")
	h, err := StartChromecastHLS(ChromecastHLSConfig{Input: source, Duration: 45, Options: &TranscodeOptions{FFmpegPath: ffmpeg}})
	if err != nil {
		t.Fatalf("StartChromecastHLS: %v", err)
	}
	t.Cleanup(h.Close)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := h.segment(ctx, 3); err != nil {
		t.Fatalf("segment(3): %v", err)
	}
	// The run reads to the end of the media before the job settles.
	for {
		h.mu.Lock()
		done, encoder := h.run.done, h.encoder
		h.mu.Unlock()
		if done && encoder != nil {
			if encoder.plan.codec != plan.codec {
				t.Fatalf("job encoder = %s, want %s kept", encoder.plan.codec, plan.codec)
			}
			break
		}
		if ctx.Err() != nil {
			t.Fatal("run did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, blacklisted := chromecastHLSNoCut.Load(ffmpeg + "|" + plan.codec); blacklisted {
		t.Fatalf("%s blacklisted for an audio tail", plan.codec)
	}
}
