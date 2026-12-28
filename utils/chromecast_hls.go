package utils

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/workdir"
)

// Chromecast transcodes of local files and torrents are served as a VOD
// playlist listing every fMP4 segment up front, so the receiver knows the
// real duration and seeks natively. FFmpeg encodes segments on demand and is
// restarted at the requested segment when the receiver jumps.

var (
	// ErrChromecastHLSNoSegment reports a segment outside the media.
	ErrChromecastHLSNoSegment = errors.New("HLS segment does not exist")
	// ErrChromecastHLSSuperseded reports a request another seek replaced.
	ErrChromecastHLSSuperseded = errors.New("HLS segment request superseded")
	// ErrChromecastHLSClosed is returned after Close.
	ErrChromecastHLSClosed = errors.New("chromecast HLS job closed")
	// ErrChromecastHLSTimeout reports a segment FFmpeg did not deliver in time.
	ErrChromecastHLSTimeout = errors.New("HLS segment not ready in time")
	// ErrChromecastHLSIncomplete reports FFmpeg exiting cleanly before the
	// segments it was started for, as it does when reading the input fails.
	ErrChromecastHLSIncomplete = errors.New("FFmpeg stopped before the requested HLS segments")
	// errChromecastHLSNoCut reports an encoder ignoring forced keyframes:
	// without them no segment is cut until FFmpeg exits.
	errChromecastHLSNoCut = errors.New("encoder emitted no keyframe at a segment boundary")
)

const (
	// chromecastHLSSegmentSeconds: forced keyframes put every segment at a
	// fixed source position whichever FFmpeg run encodes it.
	chromecastHLSSegmentSeconds = 6
	// chromecastHLSHeadSeconds shortens segment 0 (segment 1 ends on the
	// grid): the receiver downloads a whole segment before its first
	// frame, and one of 6s at 10 Mbps is 7.5 MB.
	chromecastHLSHeadSeconds = 2
	// chromecastHLSChunk bounds one FFmpeg run (10 min). HLS has no HTTP
	// backpressure, so an unbounded run would write the whole movie to disk.
	chromecastHLSChunk = 100
	// chromecastHLSLookahead starts the next run this many segments before
	// the produced ones end, so playback never waits on FFmpeg's startup.
	chromecastHLSLookahead = 10
	// chromecastHLSWaitAhead: a request at most this far past the segment
	// being encoded waits; further away FFmpeg restarts there.
	chromecastHLSWaitAhead = 3
	// chromecastHLSKeepBehind segments stay on disk behind the last request.
	chromecastHLSKeepBehind = 10
	// chromecastHLSMinTail: a shorter last segment is not listed, as the
	// probed duration is not exact and a missing segment fails playback.
	chromecastHLSMinTail = 0.5
	// chromecastHLSShortTail: a run may end this many segments before the
	// probed end (streams shorter than the container); a larger shortfall
	// is a failed read.
	chromecastHLSShortTail = 5
	// chromecastHLSNoCutFrames encoded without a finished segment mean
	// the encoder ignores forced keyframes: a segment is 6s at most, which
	// is fewer frames up to 250 fps.
	chromecastHLSNoCutFrames = 1500
	chromecastHLSBandwidth   = 10_000_000
	chromecastHLSProgress    = "progress.txt"
	chromecastHLSRunPrefix   = "run_"
	chromecastHLSDirPrefix   = "go2tv-cchls-"
)

// chromecastHLSNoCut holds the encoders, by FFmpeg path, that ignored forced
// keyframes: later casts skip them without waiting on the watch again.
var chromecastHLSNoCut sync.Map

// Vars: tests shorten them.
var (
	chromecastHLSPoll        = 25 * time.Millisecond
	chromecastHLSSegmentWait = 2 * time.Minute
)

// ChromecastHLSCandidate describes a Chromecast cast for ChromecastHLSEligible.
type ChromecastHLSCandidate struct {
	// Media is the value served over HTTP: only a path string (local file
	// or torrent logical path) is seekable by FFmpeg.
	Media any
	// MediaType is the source MIME type, before transcoding.
	MediaType string
	Transcode bool
	// External marks remote and live URLs, including radio.
	External bool
	// Duration is the probed source length in seconds, 0 if unknown.
	Duration float64
}

// ChromecastHLSEligible reports whether a cast is served as HLS: a video
// transcode of a seekable source of known length. Everything else keeps the
// progressive stream.
func ChromecastHLSEligible(c ChromecastHLSCandidate) bool {
	path, ok := c.Media.(string)
	switch {
	case !ok || path == "":
		// stdin, pipes and other readers
	case !c.Transcode || c.External || c.Duration <= 0:
	case !strings.HasPrefix(strings.ToLower(c.MediaType), "video/"):
		// audio transcodes, images
	default:
		return true
	}
	return false
}

// ChromecastHLSConfig configures StartChromecastHLS.
type ChromecastHLSConfig struct {
	// Input is a local file or torrent logical path.
	Input string
	// Duration is the source length in seconds.
	Duration float64
	// Options carries the FFmpeg path, burned subtitles, audio track and
	// logging of the progressive transcode. SeekSeconds is ignored.
	Options *TranscodeOptions
	// StartSeconds is where the receiver starts (resume); encoding begins
	// there instead of at 0.
	StartSeconds int
}

// chromecastHLSProducer encodes count segments from segment first into
// runDir until done or ctx ends. collected is the first segment of the run
// not yet moved out of runDir.
type chromecastHLSProducer func(ctx context.Context, runDir string, first, count int, collected func() int) error

// ChromecastHLS serves one media item as on-demand VOD HLS.
type ChromecastHLS struct {
	dir string
	// remove deletes dir.
	remove   func()
	segments int
	playlist []byte
	produce  chromecastHLSProducer
	log      *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	runs   sync.WaitGroup

	mu sync.Mutex
	// changed is closed and replaced on every state change waiters watch.
	changed chan struct{}
	run     *chromecastHLSRun
	runSeq  int
	// end is the first segment the media turned out not to have.
	end int
	// last is the segment requested most recently.
	last int
	// waiting counts requests blocked on FFmpeg.
	waiting int
	// failed is the error the last failed request got, until FFmpeg is
	// started again. A run failing with nobody waiting is not one: the
	// receiver may be playing far behind it and a later run may succeed.
	failed error
	closed bool
	// Encoder choice of the first run that produced output: every run
	// must match the init segment the receiver already holds.
	encoder *chromecastHLSEncoder

	closeOnce sync.Once
}

type chromecastHLSRun struct {
	first, end int
	// next is the segment being encoded: all of [first,next) were collected.
	next int
	// initDone: this run's init.mp4 was compared with the served one.
	initDone bool
	// retry: the run starts at or past where the previous one stopped
	// cleanly short of its range. Finding nothing again ends the media.
	retry   bool
	started time.Time
	// dir is where FFmpeg writes this run.
	dir    string
	cancel context.CancelFunc
	done   bool
	err    error
}

type chromecastHLSEncoder struct {
	plan videoEncoderPlan
	hw   string
}

// chromecastHLSStart is the source second segment n starts at: a short
// segment 0, then the fixed grid.
func chromecastHLSStart(n int) int {
	switch {
	case n <= 0:
		return 0
	case n == 1:
		return chromecastHLSHeadSeconds
	default:
		return (n - 1) * chromecastHLSSegmentSeconds
	}
}

// chromecastHLSSegmentAt is the segment holding source second sec.
func chromecastHLSSegmentAt(sec int) int {
	if sec < chromecastHLSHeadSeconds {
		return 0
	}
	return sec/chromecastHLSSegmentSeconds + 1
}

func chromecastHLSSegmentCount(duration float64) int {
	last := chromecastHLSSegmentAt(int(duration))
	if last > 0 && duration-float64(chromecastHLSStart(last)) < chromecastHLSMinTail {
		last--
	}
	return last + 1
}

func chromecastHLSSegmentName(n int) string {
	return fmt.Sprintf("%s%05d.m4s", hlsSegmentPrefix, n)
}

// chromecastHLSSegmentNumber is the segment a complete segment file holds.
func chromecastHLSSegmentNumber(name string) (int, bool) {
	number, ok := strings.CutPrefix(name, hlsSegmentPrefix)
	n, err := strconv.Atoi(strings.TrimSuffix(number, ".m4s"))
	return n, ok && err == nil && chromecastHLSSegmentName(n) == name
}

// chromecastHLSPlaylist lists every segment of the media with its exact
// length; the last one ends at duration.
func chromecastHLSPlaylist(duration float64) []byte {
	segments := chromecastHLSSegmentCount(duration)
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=\"%s\"\n",
		chromecastHLSSegmentSeconds, hlsInitName)
	for n := range segments {
		length := float64(chromecastHLSStart(n+1) - chromecastHLSStart(n))
		if n == segments-1 {
			length = min(length, max(duration-float64(chromecastHLSStart(n)), 0.001))
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", length, chromecastHLSSegmentName(n))
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

// ChromecastHLSWorkRoot holds the job directories: disk-backed (/tmp is
// often RAM) and swept of what a crashed process left.
func ChromecastHLSWorkRoot() string { return workdir.Root("chromecast") }

// StartChromecastHLS creates the job directory and starts encoding at
// cfg.StartSeconds right away, so FFmpeg's startup overlaps the receiver's.
// Close stops FFmpeg and removes the directory.
func StartChromecastHLS(cfg ChromecastHLSConfig) (*ChromecastHLS, error) {
	if cfg.Options == nil || cfg.Options.FFmpegPath == "" || cfg.Input == "" || cfg.Duration <= 0 {
		return nil, fmt.Errorf("StartChromecastHLS: %w", ErrInvalidInput)
	}
	// frag_discont keeps fMP4 decode times absolute across runs; FFmpeg
	// before 4.4 has no way to pass it.
	segmentOptions := hlsSegmentOptionsFlag(cfg.Options.FFmpegPath)
	if segmentOptions == "" {
		return nil, fmt.Errorf("StartChromecastHLS: FFmpeg cannot pass movflags to HLS segments: %w", ErrInvalidInput)
	}
	dir, remove, err := workdir.New(ChromecastHLSWorkRoot(), chromecastHLSDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("StartChromecastHLS: %w", err)
	}
	h := newChromecastHLS(dir, cfg.Duration, nil, cfg.Options.Log())
	h.remove = remove
	in := mediasource.Input(cfg.Input)
	if in == cfg.Input {
		// FFmpeg runs in the run directory.
		in = absLocalPath(in)
	}
	h.produce = (&chromecastHLSFFmpeg{
		job:            h,
		in:             in,
		opts:           cfg.Options,
		segmentOptions: segmentOptions,
	}).run
	h.mu.Lock()
	h.last = min(chromecastHLSSegmentAt(max(cfg.StartSeconds, 0)), h.segments-1)
	h.startRunLocked(h.last)
	h.mu.Unlock()
	return h, nil
}

func newChromecastHLS(dir string, duration float64, produce chromecastHLSProducer, log *slog.Logger) *ChromecastHLS {
	ctx, cancel := context.WithCancel(context.Background())
	segments := chromecastHLSSegmentCount(duration)
	return &ChromecastHLS{
		dir:      dir,
		remove:   func() { _ = os.RemoveAll(dir) },
		segments: segments,
		end:      segments,
		playlist: chromecastHLSPlaylist(duration),
		produce:  produce,
		log:      log,
		ctx:      ctx,
		cancel:   cancel,
		changed:  make(chan struct{}),
	}
}

// ChromecastHLSPlaylist is the playlist to LOAD, below the job's URL prefix:
// a master carrying CODECS.
const ChromecastHLSPlaylist = "master.m3u8"

// Status reports the job like a progressive transcode request: active
// while a request waits on FFmpeg or a run has yet to produce a segment
// (for as long as a request would wait), and the error that failed a
// request since FFmpeg was last started.
func (h *ChromecastHLS) Status() (active bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false, nil
	}
	run := h.run
	starting := run != nil && !run.done && run.next == run.first && time.Since(run.started) < chromecastHLSSegmentWait
	return h.waiting > 0 || starting, h.failed
}

// failLocked records err as the job's failure when it is one: an encoder
// error or a timeout, not a request for a missing or replaced segment.
func (h *ChromecastHLS) failLocked(err error) error {
	switch {
	case errors.Is(err, ErrChromecastHLSNoSegment), errors.Is(err, ErrChromecastHLSSuperseded), errors.Is(err, ErrChromecastHLSClosed):
	case errors.Is(err, context.Canceled):
		// The receiver dropped the request.
	default:
		h.failed = err
	}
	return err
}

// Open resolves a request name below the job's URL prefix to a file path
// (segments, init) or to playlist data. It blocks until a segment exists.
func (h *ChromecastHLS) Open(ctx context.Context, name string) (path string, data []byte, err error) {
	switch name {
	case hlsStreamName:
		return "", h.playlist, nil
	case ChromecastHLSPlaylist:
		data, err := h.master(ctx)
		return "", data, err
	case hlsInitName:
		path, err := h.initSegment(ctx)
		return path, nil, err
	}
	n, ok := chromecastHLSSegmentNumber(name)
	if !ok {
		return "", nil, fmt.Errorf("ChromecastHLS.Open %q: %w", name, ErrChromecastHLSNoSegment)
	}
	path, err = h.segment(ctx, n)
	return path, nil, err
}

// segment returns the file of segment n, encoding it first when needed.
func (h *ChromecastHLS) segment(ctx context.Context, n int) (string, error) {
	path := filepath.Join(h.dir, chromecastHLSSegmentName(n))
	ctx, cancel := context.WithTimeoutCause(ctx, chromecastHLSSegmentWait, ErrChromecastHLSTimeout)
	defer cancel()

	h.mu.Lock()
	defer h.mu.Unlock()
	if n >= 0 && n < h.end && !h.closed {
		h.last = n
		h.evictLocked(n)
	}
	var run *chromecastHLSRun
	for {
		var err error
		switch {
		case h.closed:
			err = ErrChromecastHLSClosed
		case n < 0 || n >= h.end:
			err = ErrChromecastHLSNoSegment
		case fileExists(path):
			// Served: an earlier failure (a timeout) was recovered from.
			h.failed = nil
			h.lookaheadLocked(n)
			return path, nil
		case run == h.run && run != nil && run.done && errors.Is(run.err, ErrChromecastHLSIncomplete):
			// A clean stop is either the end of the media or a failed
			// read: one more run from n tells (a retry).
			run = h.startRunLocked(n)
		case run == h.run && run != nil && run.done:
			// It ended without n: failed, or the media is shorter.
			err = cmp.Or(run.err, ErrChromecastHLSNoSegment)
		case !chromecastHLSRestart(n, h.run):
			// Wait on the run that will reach n.
			run = h.run
		case run == nil:
			run = h.startRunLocked(n)
		default:
			// A later request moved the encoder away from n.
			err = ErrChromecastHLSSuperseded
		}
		if err == nil {
			err = h.waitLocked(ctx)
		}
		if err != nil {
			return "", fmt.Errorf("ChromecastHLS.segment %d: %w", n, h.failLocked(err))
		}
	}
}

// waitLocked releases h.mu until the job's state changes or ctx ends.
func (h *ChromecastHLS) waitLocked(ctx context.Context) error {
	changed := h.changed
	h.waiting++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.waiting--
	}()
	select {
	case <-changed:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// chromecastHLSRestart reports whether a request for the missing segment n
// needs a new run: none is active, or n lies outside its range, behind the
// segment it is encoding (evicted since) or too far ahead of it.
func chromecastHLSRestart(n int, run *chromecastHLSRun) bool {
	return run == nil || run.done || n < run.next || n >= run.end || n > run.next+chromecastHLSWaitAhead
}

// lookaheadLocked starts the next run when the segments after n run out and
// no run is encoding.
func (h *ChromecastHLS) lookaheadLocked(n int) {
	if h.run != nil && !h.run.done {
		return
	}
	for m := n + 1; m <= n+chromecastHLSLookahead && m < h.end; m++ {
		if !fileExists(filepath.Join(h.dir, chromecastHLSSegmentName(m))) {
			h.startRunLocked(m)
			return
		}
	}
}

// evictLocked bounds disk use to the segments around the request for n.
func (h *ChromecastHLS) evictLocked(n int) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		m, ok := chromecastHLSSegmentNumber(entry.Name())
		if !ok || (m >= n-chromecastHLSKeepBehind && m <= n+chromecastHLSChunk+chromecastHLSLookahead) {
			continue
		}
		_ = os.Remove(filepath.Join(h.dir, entry.Name()))
	}
}

func (h *ChromecastHLS) notifyLocked() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// startRunLocked replaces the active run with one encoding from first.
func (h *ChromecastHLS) startRunLocked(first int) *chromecastHLSRun {
	if h.run != nil {
		h.run.cancel()
	}
	ctx, cancel := context.WithCancel(h.ctx)
	h.runSeq++
	run := &chromecastHLSRun{
		first:   first,
		next:    first,
		end:     min(first+chromecastHLSChunk, h.end),
		started: time.Now(),
		dir:     filepath.Join(h.dir, chromecastHLSRunPrefix+strconv.Itoa(h.runSeq)),
		cancel:  cancel,
	}
	if last := h.run; last != nil {
		run.retry = last.done && errors.Is(last.err, ErrChromecastHLSIncomplete) && first >= last.next
	}
	h.run = run
	h.failed = nil
	h.notifyLocked()
	h.runs.Go(func() { h.runLoop(ctx, run) })
	return run
}

// runLoop moves finished segments of a run into the job directory.
func (h *ChromecastHLS) runLoop(ctx context.Context, run *chromecastHLSRun) {
	defer run.cancel()
	collected := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return run.next
	}
	result := make(chan error, 1)
	go func() { result <- h.produce(ctx, run.dir, run.first, run.end-run.first, collected) }()
	tick := time.NewTicker(chromecastHLSPoll)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			_ = h.collect(ctx, run)
		case err := <-result:
			collectErr := h.collect(ctx, run)
			_ = os.RemoveAll(run.dir)
			h.mu.Lock()
			run.done = true
			switch {
			case ctx.Err() != nil:
				// Replaced or closed.
			case err != nil || collectErr != nil:
				run.err = cmp.Or(err, collectErr)
			case run.next == run.end:
				if h.run == run && fileExists(filepath.Join(h.dir, chromecastHLSSegmentName(h.last))) {
					// Playback may already be near the end of this chunk.
					h.lookaheadLocked(h.last)
				}
			case h.segments-run.next <= chromecastHLSShortTail:
				// The streams are a little shorter than probed.
				h.end = run.next
			case run.retry && run.next == run.first:
				// Nothing again past where the last run stopped: the
				// media ends here.
				h.end = run.first
			default:
				// FFmpeg exits 0 when reading the input fails (torrent
				// I/O): a request reaching this point retries first.
				run.err = ErrChromecastHLSIncomplete
			}
			if run.err != nil {
				h.log.Error("chromecast hls run failed", "function", "ChromecastHLS", "first", run.first, "next", run.next, "error", run.err)
			}
			h.notifyLocked()
			h.mu.Unlock()
			return
		}
	}
}

// collect publishes the complete segments of run.dir, and the init segment
// before the first of them. FFmpeg writes segments as .tmp until complete.
// A nil error means every finished segment was published.
func (h *ChromecastHLS) collect(ctx context.Context, run *chromecastHLSRun) error {
	for {
		h.mu.Lock()
		n := run.next
		h.mu.Unlock()
		if n >= run.end {
			return nil
		}
		name := chromecastHLSSegmentName(n)
		src := filepath.Join(run.dir, name)
		// A replaced run must not refill what its successor evicted.
		if ctx.Err() != nil || !fileExists(src) {
			return nil
		}
		dst := filepath.Join(h.dir, name)
		// Under the lock: a served segment and next advance together,
		// and the producer cannot discard in between.
		h.mu.Lock()
		if run.next != n {
			h.mu.Unlock()
			continue
		}
		if !run.initDone {
			if err := h.publishInitLocked(run.dir); err != nil {
				h.mu.Unlock()
				return fmt.Errorf("ChromecastHLS.collect: %w", err)
			}
			run.initDone = true
		}
		if err := os.Rename(src, dst); err != nil {
			// Windows cannot replace a copy the receiver is reading:
			// that copy serves n. Otherwise retry on the next poll.
			if !fileExists(dst) {
				h.mu.Unlock()
				return fmt.Errorf("ChromecastHLS.collect: %w", err)
			}
			_ = os.Remove(src)
		}
		run.next = n + 1
		h.notifyLocked()
		h.mu.Unlock()
	}
}

// discard drops everything served so far, for a producer that found its
// output wrong and encodes again with another encoder: neither the old
// segments nor their init segment match what it writes next.
func (h *ChromecastHLS) discard(runDir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	run := h.run
	if run == nil || run.done || run.dir != runDir {
		return
	}
	// First, under the lock: the collector must find nothing to republish.
	_ = clearDir(runDir)
	entries, _ := os.ReadDir(h.dir)
	for _, entry := range entries {
		if name := entry.Name(); name == hlsInitName || strings.HasPrefix(name, hlsSegmentPrefix) {
			_ = os.Remove(filepath.Join(h.dir, name))
		}
	}
	run.next, run.initDone = run.first, false
}

// publishInitLocked copies a run's init.mp4 into the job directory once;
// later runs must write the same one.
func (h *ChromecastHLS) publishInitLocked(runDir string) error {
	data, err := os.ReadFile(filepath.Join(runDir, hlsInitName))
	if err != nil {
		return err
	}
	if _, err := parseInit(data); err != nil {
		return err
	}
	dst := filepath.Join(h.dir, hlsInitName)
	served, err := os.ReadFile(dst)
	switch {
	case err != nil:
		if err := writeFileAtomic(dst, data); err != nil {
			return err
		}
		h.notifyLocked()
	case !bytes.Equal(served, data):
		h.log.Warn("chromecast hls init segment changed between runs", "function", "ChromecastHLS", "dir", runDir)
	}
	return nil
}

// initSegment waits for init.mp4, which the first run writes with its
// first segment.
func (h *ChromecastHLS) initSegment(ctx context.Context) (string, error) {
	path := filepath.Join(h.dir, hlsInitName)
	ctx, cancel := context.WithTimeoutCause(ctx, chromecastHLSSegmentWait, ErrChromecastHLSTimeout)
	defer cancel()
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		var err error
		switch run := h.run; {
		case fileExists(path):
			return path, nil
		case h.closed:
			err = ErrChromecastHLSClosed
		case run == nil || run.done:
			// Nothing will write it: the run failed or found no media.
			err = ErrChromecastHLSNoSegment
			if run != nil {
				err = cmp.Or(run.err, err)
			}
		default:
			err = h.waitLocked(ctx)
		}
		if err != nil {
			return "", fmt.Errorf("ChromecastHLS.initSegment: %w", h.failLocked(err))
		}
	}
}

// master renders the master playlist with CODECS from init.mp4. The
// receiver cannot play before it has init.mp4 and a segment anyway, and the
// first run started with the job, so waiting here costs it nothing.
func (h *ChromecastHLS) master(ctx context.Context) ([]byte, error) {
	path, err := h.initSegment(ctx)
	if err != nil {
		return nil, fmt.Errorf("ChromecastHLS.master: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ChromecastHLS.master: %w", err)
	}
	info, err := parseInit(data)
	if err != nil {
		return nil, fmt.Errorf("ChromecastHLS.master: %w", err)
	}
	return masterPlaylist(hlsVariant{
		uri:        hlsStreamName,
		codecs:     info.codecs(),
		bandwidth:  chromecastHLSBandwidth,
		resolution: info.resolution(),
	}, nil), nil
}

// Close stops FFmpeg and removes the job directory. Idempotent.
func (h *ChromecastHLS) Close() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.notifyLocked()
		h.mu.Unlock()
		h.cancel()
		h.runs.Wait()
		h.remove()
	})
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// chromecastHLSFFmpeg is the FFmpeg producer of a job.
type chromecastHLSFFmpeg struct {
	job *ChromecastHLS
	// in is the FFmpeg input: an absolute path or a torrent URL.
	in   string
	opts *TranscodeOptions
	// segmentOptions is the hls muxer option passing fMP4 movflags.
	segmentOptions string

	// origin is the container start time, probed for -copyts runs.
	originOnce sync.Once
	origin     float64

	videoSyncOnce sync.Once
	videoSync     videoSync
}

func (f *chromecastHLSFFmpeg) run(ctx context.Context, runDir string, first, count int, collected func() int) error {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("chromecastHLS run: %w", err)
	}
	// Per-run copy: subtitle burn-in follows the seek position.
	opts := &TranscodeOptions{
		FFmpegPath:       f.opts.FFmpegPath,
		SubsPath:         f.opts.SubsPath,
		SeekSeconds:      chromecastHLSStart(first),
		SubtitleSize:     f.opts.SubtitleSize,
		SubtitleFontsDir: f.opts.SubtitleFontsDir,
		LogOutput:        f.opts.LogOutput,
		EmbeddedSubtitle: f.opts.EmbeddedSubtitle,
		TorrentSource:    f.opts.TorrentSource,
		AudioTrack:       f.opts.AudioTrack,
	}
	burn, err := prepareSubtitleBurn(ctx, opts)
	defer burn.cleanup()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		opts.LogError("chromecastHLS", "subtitle burn-in skipped", err)
	}

	f.job.mu.Lock()
	encoder := f.job.encoder
	f.job.mu.Unlock()
	if encoder == nil {
		// Both selections are cached per process, as for progressive.
		plan, err := selectTranscodeVideoEncoder(opts.FFmpegPath, videoEncoderProfileChromecastFile)
		if err != nil {
			return fmt.Errorf("chromecastHLS run: %w", err)
		}
		encoder = &chromecastHLSEncoder{plan: plan, hw: selectTranscodeVideoDecoder(opts.FFmpegPath, plan, burn.enabled(), f.in, false)}
	}
	// The job's context: a canceled run must not leave later ones without.
	f.videoSyncOnce.Do(func() { f.videoSync = probeVideoSync(f.job.ctx, opts.FFmpegPath, f.in, f.in, opts.Log()) })
	args := chromecastHLSArgs{
		ffmpeg:         opts.FFmpegPath,
		in:             f.in,
		first:          first,
		count:          count,
		track:          opts.AudioTrack,
		burn:           burn,
		videoSync:      f.videoSync,
		segmentOptions: f.segmentOptions,
		// The last run reads to the end of the media.
		bounded: first+count < f.job.segments,
	}
	if args.copyTS() {
		f.originOnce.Do(func() { f.origin = formatStartTime(ctx, opts.FFmpegPath, f.in) })
		args.origin = f.origin
	}
	wrote := func() bool { return chromecastHLSWritten(runDir, first, collected) > first }
	last := *encoder
	err = runWithEncoderFallback(ctx, f.in, encoder.plan, videoEncoderProfileChromecastFile, encoder.hw,
		func(plan videoEncoderPlan, hw string) []string {
			last = chromecastHLSEncoder{plan: plan, hw: hw}
			return args.build(plan, hw)
		}, opts.Log(),
		func(args []string) (bool, error) {
			key := opts.FFmpegPath + "|" + last.plan.codec
			if _, ignores := chromecastHLSNoCut.Load(key); ignores {
				// Another decoder does not change the encoder.
				return false, errChromecastHLSNoCut
			}
			if err := clearDir(runDir); err != nil {
				return true, err
			}
			attempt, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			// libx264 honors forced keyframes; only hardware encoders
			// are watched, blacklisted and replaced.
			hardware := last.plan.hardware
			if hardware {
				go watchChromecastHLSCuts(attempt, stop, filepath.Join(runDir, chromecastHLSProgress), wrote)
			}
			var cmd exec.Cmd
			err := runFFmpegProcess(attempt, &cmd, f.in, f.in, runDir, io.Discard, args, wrote)
			if err == nil && hardware && chromecastHLSMissedCuts(runDir, first, f.job.segments) {
				// It finished before the watch could tell.
				err = errChromecastHLSNoCut
			}
			if errors.Is(err, errChromecastHLSNoCut) {
				// What it wrote is not what the playlist lists.
				chromecastHLSNoCut.Store(key, true)
				f.job.discard(runDir)
				return false, err
			}
			return wrote(), err
		})
	if wrote() {
		f.job.mu.Lock()
		f.job.encoder = &last
		f.job.mu.Unlock()
	}
	if err != nil {
		return fmt.Errorf("chromecastHLS run: %w", err)
	}
	return nil
}

// watchChromecastHLSCuts fails an attempt that encoded
// chromecastHLSNoCutFrames video frames without a finished segment: the hls
// muxer only cuts at keyframes, and not every hardware encoder honors
// forced ones. The startup fallback then reaches libx264, which does.
func watchChromecastHLSCuts(ctx context.Context, fail context.CancelCauseFunc, progress string, wrote func() bool) {
	tick := time.NewTicker(2 * chromecastHLSPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if wrote() {
			return
		}
		if ffmpegProgressFrames(progress) > chromecastHLSNoCutFrames {
			fail(errChromecastHLSNoCut)
			return
		}
	}
}

// chromecastHLSWritten is the first segment a run starting at first has
// not finished: collected ones, plus those still in runDir. The directory
// is read first, as the collector moves segments out of it meanwhile.
func chromecastHLSWritten(runDir string, first int, collected func() int) int {
	written := first
	entries, _ := os.ReadDir(runDir)
	for _, entry := range entries {
		if n, ok := chromecastHLSSegmentNumber(entry.Name()); ok {
			written = max(written, n+1)
		}
	}
	return max(written, collected())
}

// chromecastHLSMissedCuts reports a cleanly finished run with a segment
// longer than the playlist lists: a forced keyframe was not one, so the
// segment swallowed its successors. FFmpeg's own playlist of the run gives
// the lengths, in video time on every FFmpeg version. segments is the
// job's count: the last one ends wherever the media does.
func chromecastHLSMissedCuts(runDir string, first, segments int) bool {
	playlist, err := readMediaPlaylist(filepath.Join(runDir, hlsStreamName))
	if err != nil {
		return false
	}
	for k, segment := range playlist.segments {
		n := first + k
		if n >= segments-1 {
			break
		}
		if segment.duration > float64(chromecastHLSStart(n+1)-chromecastHLSStart(n))+1 {
			return true
		}
	}
	return false
}

// ffmpegProgressFrames reads the latest video frame count of an FFmpeg
// -progress file, 0 if there is none yet. Unlike its out_time, which mixes
// streams differently across FFmpeg versions, it is a video clock.
func ffmpegProgressFrames(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	const tail = 1 << 10
	if info, err := f.Stat(); err == nil && info.Size() > tail {
		_, _ = f.Seek(-tail, io.SeekEnd)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return 0
	}
	frames := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "frame="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				frames = n
			}
		}
	}
	return frames
}

// formatStartTime probes the container start time in seconds, 0 if unknown.
func formatStartTime(ctx context.Context, ffmpegPath, in string) float64 {
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobePath, "-loglevel", "error", "-show_entries", "format=start_time", "-of", "json", in)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	var info struct {
		Format struct {
			StartTime string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return 0
	}
	start, err := strconv.ParseFloat(info.Format.StartTime, 64)
	if err != nil {
		return 0
	}
	return start
}

// chromecastHLSArgs builds the FFmpeg command of one run.
type chromecastHLSArgs struct {
	ffmpeg string
	in     string
	first  int
	count  int
	track  int
	burn   *subtitleBurn
	// bounded stops the run after count segments.
	bounded        bool
	segmentOptions string
	// origin is the container start time -copyts output carries.
	origin    float64
	videoSync videoSync
}

// copyTS: burn-in matches subtitles in container time, as the progressive
// transcode does.
func (a chromecastHLSArgs) copyTS() bool {
	return a.burn.enabled() != "" && (a.first > 0 || a.burn.overlay != "")
}

// keyframes forces a keyframe at each segment start, counted from the first
// frame of the run: the hls muxer cuts there, so segment numbers match the
// playlist whichever run encodes them.
func (a chromecastHLSArgs) keyframes() string {
	seek := chromecastHLSStart(a.first)
	expr := fmt.Sprintf("(n_forced%+d)*%d-%d", a.first-1, chromecastHLSSegmentSeconds, seek)
	// Segments 0 and 1 are off the grid.
	for k := 1 - a.first; k >= 0; k-- {
		expr = fmt.Sprintf("if(eq(n_forced,%d),%d,%s)", k, chromecastHLSStart(a.first+k)-seek, expr)
	}
	return "expr:gte(t," + expr + ")"
}

func (a chromecastHLSArgs) build(plan videoEncoderPlan, hw string) []string {
	seek := chromecastHLSStart(a.first)
	length := strconv.Itoa(chromecastHLSStart(a.first+a.count) - seek)
	overlay := a.burn.overlay != "" || a.burn.bitmap != nil
	copyTS := a.copyTS()
	// The run's first output time, and its end where only filters know it.
	var start, end float64
	if copyTS {
		start = a.origin + float64(seek)
	}

	// The progress file lets the run notice an encoder that never cuts.
	args := []string{a.ffmpeg, "-hide_banner", "-nostats", "-progress", chromecastHLSProgress}
	if seek > 0 {
		args = append(args, "-ss", strconv.Itoa(seek))
	}
	if copyTS {
		// With -copyts an output -t counts from 0, not from the seek.
		switch {
		case a.bounded && a.videoSync.delay > 0:
			// An input -t counts the late picture times: read past the end
			// for the last frames, and cut picture and sound there.
			seconds := float64(chromecastHLSStart(a.first+a.count) - seek)
			end = start + seconds
			args = append(args, "-t", strconv.FormatFloat(seconds+a.videoSync.delay, 'f', 6, 64))
		case a.bounded:
			args = append(args, "-t", length)
		}
		args = append(args, "-copyts")
	}
	args = append(args, transcodeInputArgs(plan, hw)...)
	args = append(args, "-i", a.in)

	sync := a.videoSync.filter(start, end)
	if overlay {
		args = append(args, a.burn.videoArgs(sync, softwareTranscodeScaleFilter, plan.filterTail, a.track)...)
	} else {
		var vf string
		switch hw {
		case "cuda":
			vf = joinVideoFilters(sync, cudaTranscodeScaleFilter)
		case "vaapi":
			vf = joinVideoFilters(sync, vaapiTranscodeScaleFilter)
		default:
			vf = joinVideoFilters(sync, a.burn.videoFilter(copyTS), softwareTranscodeScaleFilter, plan.filterTail)
		}
		args = append(args, "-vf", vf)
		args = append(args, selectedStreamMaps(a.track)...)
	}
	args = append(args, plan.codecArgs...)
	// Segments are cut at keyframes, so only the forced ones may exist,
	// and they must be IDR to count as keyframes.
	args = append(args, "-g", "100000")
	if plan.codec == "libx264" {
		args = append(args, "-sc_threshold", "0")
	}
	for _, option := range []string{"forced-idr", "forced_idr"} {
		if ffmpegHelpOptionAvailable(a.ffmpeg, "encoder="+plan.codec, option) {
			args = append(args, "-"+option, "1")
			break
		}
	}
	if end > 0 {
		args = append(args, "-af", fmt.Sprintf("atrim=end=%.6f", end))
	}
	args = append(args,
		"-force_key_frames", a.keyframes(),
		"-c:a", "aac",
		"-b:a", "192k",
		"-ar", "48000",
		"-ac", "2",
		"-map_chapters", "-1",
	)

	// Output times are source positions: the seek, or for -copyts the
	// container's own times less its start.
	offset := float64(seek)
	if copyTS {
		offset = -a.origin
	} else if a.bounded {
		args = append(args, "-t", length)
	}
	if offset != 0 {
		args = append(args, "-output_ts_offset", strconv.FormatFloat(offset, 'f', -1, 64))
	}
	return append(append(args,
		// Negative B-frame decode times of the run at 0 must not shift it
		// against later runs.
		"-avoid_negative_ts", "disabled",
		"-f", "hls",
		// Shorter than any segment: every forced keyframe must cut.
		"-hls_time", "1",
		"-hls_list_size", "0",
		"-hls_playlist_type", "vod",
		"-hls_flags", "independent_segments+temp_file",
		"-start_number", strconv.Itoa(a.first),
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", hlsInitName,
		// frag_discont writes absolute decode times instead of an edit
		// list in the init segment. HLS needs no sidx.
		"-"+a.segmentOptions, "movflags=+frag_discont+skip_sidx",
		// Bare names: FFmpeg runs in the run directory.
		"-hls_segment_filename", hlsSegmentPrefix+"%05d.m4s", hlsStreamName,
	), a.burn.outputArgs()...)
}
