package utils

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
)

var (
	// ErrHLSMode reports a decision that does not produce HLS.
	ErrHLSMode = errors.New("decision does not produce HLS")
	// ErrHLSDirNotEmpty protects caller data: the job removes its dir on Close.
	ErrHLSDirNotEmpty = errors.New("HLS output directory is not empty")
	// ErrHLSSeek reports a start past 0 in a stream FFmpeg can only read from
	// its beginning.
	ErrHLSSeek = errors.New("cannot seek in this media: FFmpeg reads it as a stream")
	// ErrHLSNoOutput reports FFmpeg exiting before the first segment.
	ErrHLSNoOutput = errors.New("FFmpeg produced no HLS segment")
	// ErrHLSJobClosed is the job error after Close stopped production.
	ErrHLSJobClosed = errors.New("HLS job closed")
)

const (
	hlsPollInterval  = 150 * time.Millisecond
	hlsSegmentPrefix = "seg_"
	// hlsMinBandwidth keeps BANDWIDTH plausible for tiny first segments.
	hlsMinBandwidth = 64000
	// Stream copies and HDR transcodes run ahead of playback at this rate,
	// after a burst of source seconds that fills the first segments for a
	// fast start. Unpaced HDR transcodes stall macOS: handed a finished
	// media playlist within seconds, it stops loading segments a minute in
	// (verified live).
	hlsCopyReadRate  = "4"
	hlsCopyReadBurst = 30.0
	// FFmpeg with -readrate_catchup reads the burst at that rate (readrate
	// x 1.05 by default, verified on 8.0): this reads it at once.
	hlsCopyReadCatchup = "1000"
	// hlsStartTargets target durations are listed past a receiver start
	// inside the output before Ready, as HLS clients avoid starting near
	// the live edge: macOS started 8s into one or two 8.3s segments sits
	// black until its next reload a target duration later (verified live).
	hlsStartTargets = 3
	// hlsSegmentMovflags stops FFmpeg's DASH sidx fixup, which moves the
	// first frame of each fMP4 segment to the previous segment's end: an
	// open-GOP HEVC CRA then presents at its first leading picture's time,
	// early by the number of leading pictures. HLS needs no sidx.
	hlsSegmentMovflags = "movflags=+skip_sidx"
	// airPlayHLSEndTail is how many seconds before the media end an HLS
	// start lands at most: FFmpeg seeked to the end yields no playable
	// output, which receivers report as a play failure.
	airPlayHLSEndTail = 5
)

// AirPlayHLSSeek returns the source second an AirPlay HLS output for a
// start at sec begins at: sec, but at most airPlayHLSEndTail seconds before
// the end of media lasting duration seconds (0 if unknown), so a seek to
// the end plays the last seconds and completes.
func AirPlayHLSSeek(sec int, duration float64) int {
	sec = max(sec, 0)
	if duration <= 0 {
		return sec
	}
	return min(sec, max(int(duration)-airPlayHLSEndTail, 0))
}

// HLSJob is an FFmpeg process writing fMP4 HLS into a job-owned directory.
type HLSJob struct {
	dir    string
	cancel context.CancelCauseFunc
	ready  chan struct{}
	done   chan struct{}

	origin float64
	// hdr is set while production keeps HDR; final before Ready.
	hdr *atomic.Bool
	// Written by the job goroutine before ready/done close.
	subtitles bool
	err       error
	complete  bool

	stats TranscodeStats

	closeOnce sync.Once
	closeErr  error
}

// TranscodeInfo is what FFmpeg reports about the job.
func (j *HLSJob) TranscodeInfo() TranscodeInfo { return j.stats.Info() }

// Dir is the output directory, served as-is (HTTPserver.AddAirPlayHLS).
func (j *HLSJob) Dir() string { return j.dir }

// Playlist is the playlist to queue, inside Dir: master.m3u8, or for HDR
// output stream.m3u8, the media playlist. Receivers start HDR HLS only from
// it (verified on macOS). Valid after Ready.
func (j *HLSJob) Playlist() string {
	if j.HDR() {
		return hlsStreamName
	}
	return hlsMasterName
}

// HDR reports HDR output (PQ or HLG). Valid after Ready: an HDR encode that
// fails to start falls back to tone-mapped SDR.
func (j *HLSJob) HDR() bool { return j.hdr != nil && j.hdr.Load() }

// Ready waits until init.mp4, the first segment and master.m3u8 exist.
func (j *HLSJob) Ready(ctx context.Context) error {
	select {
	case <-j.ready:
		return nil
	case <-j.done:
		select {
		case <-j.ready:
			return nil
		default:
		}
		if j.err != nil {
			return fmt.Errorf("HLSJob.Ready: %w", j.err)
		}
		return fmt.Errorf("HLSJob.Ready: %w", ErrHLSNoOutput)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done closes when FFmpeg exited and cleanup finished.
func (j *HLSJob) Done() <-chan struct{} { return j.done }

// Err is the production error once Done is closed: nil on success,
// ErrHLSJobClosed after Close.
func (j *HLSJob) Err() error {
	select {
	case <-j.done:
		return j.err
	default:
		return nil
	}
}

// Complete reports that FFmpeg finished and the playlist has ENDLIST.
func (j *HLSJob) Complete() bool {
	select {
	case <-j.done:
		return j.complete
	default:
		return false
	}
}

// Subtitles reports a WebVTT rendition in the master (select it with
// airplay.Session.SelectSubtitle(0)). Valid after Ready.
func (j *HLSJob) Subtitles() bool {
	select {
	case <-j.ready:
		return j.subtitles
	default:
		return false
	}
}

// Origin is the source time in seconds where the output starts. It differs
// from SeekSeconds for stream copies, which start at the keyframe FFmpeg
// lands on. Receiver positions are relative to it.
func (j *HLSJob) Origin() float64 { return j.origin }

// Close stops FFmpeg (tree kill), waits for it and removes Dir. Idempotent.
func (j *HLSJob) Close() error {
	j.closeOnce.Do(func() {
		j.cancel(ErrHLSJobClosed)
		<-j.done
		if err := os.RemoveAll(j.dir); err != nil {
			j.closeErr = fmt.Errorf("HLSJob.Close: %w", err)
		}
	})
	return j.closeErr
}

// hlsJobSpec lets each producer (file remux/transcode, live audio) share the
// job lifecycle.
type hlsJobSpec struct {
	dir string
	// origin is the source time of the output start (HLSJob.Origin).
	origin float64
	// run produces output until done or ctx ends.
	run func(ctx context.Context) error
	// ready is polled until it returns true; it may write the master
	// playlist and set job fields. An error stops the job.
	ready func(j *HLSJob) (bool, error)
	// playlist is the media playlist checked for ENDLIST on success.
	playlist string
	// cleanup runs after run returned, before Done closes.
	cleanup func()
	// hdr backs HLSJob.HDR; nil for SDR producers.
	hdr *atomic.Bool
	// log receives the job's end (logHLSJobEnd); nil discards.
	log *slog.Logger
	// function names the producer in log records.
	function string
}

// startHLSJob runs spec on a context cancelled by cancel (and Close).
func startHLSJob(ctx context.Context, cancel context.CancelCauseFunc, spec hlsJobSpec) *HLSJob {
	j := &HLSJob{
		dir:    spec.dir,
		origin: spec.origin,
		hdr:    spec.hdr,
		cancel: cancel,
		ready:  make(chan struct{}),
		done:   make(chan struct{}),
	}
	runDone := make(chan error, 1)
	go func() { runDone <- spec.run(WithTranscodeStats(ctx, &j.stats)) }()
	go func() {
		defer close(j.done)
		if spec.cleanup != nil {
			defer spec.cleanup()
		}
		tick := time.NewTicker(hlsPollInterval)
		defer tick.Stop()
		isReady, failed := false, false
		check := func() error {
			if isReady || failed {
				return nil
			}
			ok, err := spec.ready(j)
			if err != nil {
				failed = true
				return err
			}
			if ok {
				isReady = true
				close(j.ready)
			}
			return nil
		}
		for {
			select {
			case err := <-runDone:
				if err == nil {
					err = check()
				}
				if err == nil && spec.playlist != "" {
					p, readErr := readMediaPlaylist(filepath.Join(spec.dir, spec.playlist))
					j.complete = readErr == nil && p.endList
				}
				j.err = err
				logHLSJobEnd(ctx, spec, err, isReady)
				return
			case <-tick.C:
				if err := check(); err != nil {
					cancel(err)
				}
			}
		}
	}()
	return j
}

// hlsLogFilesMax bounds the directory listing of a failed job's log record.
const hlsLogFilesMax = 20

// logHLSJobEnd logs a job ending without a playable start or failing
// mid-item, once: Ready's caller may only show the error, and later
// failures reach no caller. err carries FFmpeg's stderr tail. Failures
// before Ready list the directory, which tells a missing init.mp4 or
// playlist from FFmpeg writing nothing.
func logHLSJobEnd(ctx context.Context, spec hlsJobSpec, err error, ready bool) {
	if spec.log == nil {
		return
	}
	attrs := []any{"function", spec.function, "ready", ready}
	if !ready {
		attrs = append(attrs, "files", hlsDirFiles(spec.dir))
	}
	switch {
	case errors.Is(err, ErrHLSJobClosed):
		if !ready {
			spec.log.DebugContext(ctx, "airplay hls job closed before ready", attrs...)
		}
	case err != nil:
		spec.log.ErrorContext(ctx, "airplay hls job failed", append(attrs, "error", err)...)
	case !ready:
		spec.log.ErrorContext(ctx, "airplay hls job failed", append(attrs, "error", ErrHLSNoOutput)...)
	}
}

// hlsDirFiles lists up to hlsLogFilesMax names in dir.
func hlsDirFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{"(" + err.Error() + ")"}
	}
	names := make([]string, 0, min(len(entries), hlsLogFilesMax+1))
	for i, entry := range entries {
		if i == hlsLogFilesMax {
			names = append(names, fmt.Sprintf("(+%d more)", len(entries)-i))
			break
		}
		names = append(names, entry.Name())
	}
	return names
}

// StartAirPlayHLS writes d (AirPlayRemux or AirPlayTranscode) as fMP4 EVENT
// HLS into dir: init.mp4, seg_NNNNN.m4s, stream.m3u8, a go2tv master.m3u8
// with CODECS from init.mp4 and, for d.WebVTT with opts.SubsPath, a WebVTT
// rendition (subs.m3u8 + subs.vtt). HDR output (d.HDR) is queued from
// stream.m3u8 (HLSJob.Playlist); an HDR transcode whose encoder fails to
// start is tone-mapped to SDR instead.
//
// input is a file path, torrent logical path, http(s) URL or reader; once
// started the job owns an io.Closer reader and closes it when production
// ends. dir must be absent or empty; the job owns it. ctx bounds startup
// only: production runs until it finishes or Close. A reader FFmpeg cannot
// seek fails with ErrHLSSeek unless it starts at 0.
func StartAirPlayHLS(ctx context.Context, input any, opts *TranscodeOptions, d AirPlayDecision, dir string) (*HLSJob, error) {
	if opts == nil || opts.FFmpegPath == "" || dir == "" {
		return nil, fmt.Errorf("StartAirPlayHLS: %w", ErrInvalidInput)
	}
	if d.Mode != AirPlayRemux && d.Mode != AirPlayTranscode {
		return nil, fmt.Errorf("StartAirPlayHLS: %w: %s", ErrHLSMode, d.Mode)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("StartAirPlayHLS: %w", err)
	}
	owned, _ := input.(io.Closer)
	// FFmpeg runs in dir: a relative input would miss (filter paths: see
	// escapeFFmpegPath).
	if path, ok := input.(string); ok {
		input = absLocalPath(path)
	}
	input, in, err := airPlayFFmpegInput(opts.FFmpegPath, input)
	if err != nil {
		return nil, fmt.Errorf("StartAirPlayHLS: %w", err)
	}
	if in == "pipe:0" && opts.SeekSeconds > 0 {
		// Reading up to the start can take minutes, and a receiver told to
		// start past what is produced shows nothing.
		return nil, fmt.Errorf("StartAirPlayHLS: %w", ErrHLSSeek)
	}
	if err := prepareHLSDir(dir); err != nil {
		return nil, fmt.Errorf("StartAirPlayHLS: %w", err)
	}

	jobCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopStartup := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	burn := &subtitleBurn{cleanup: func() {}}
	fail := func(err error) (*HLSJob, error) {
		stopStartup()
		cancel(err)
		burn.cleanup()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("StartAirPlayHLS: %w", err)
	}
	logger := opts.Log()
	transcode := d.Mode == AirPlayTranscode

	a := airPlayHLSArgs{ffmpeg: opts.FFmpegPath, in: in, d: d, track: opts.AudioTrack, seek: max(opts.SeekSeconds, 0)}
	if a.track <= 0 {
		a.track = d.AudioTrack
	}
	if in != "pipe:0" {
		// Older FFmpeg rejects unknown options: unpaced there.
		a.pace = ffmpegOptionAvailable(opts.FFmpegPath, "readrate_initial_burst")
		a.catchup = a.pace && ffmpegOptionAvailable(opts.FFmpegPath, "readrate_catchup")
	}
	a.segmentOptions = hlsSegmentOptionsFlag(opts.FFmpegPath)
	switch {
	case !transcode:
		a.copyTimes = copyTimesArgs(opts.FFmpegPath, d.DecodeLead)
	case d.FindVideoDelay:
		a.videoSync = probeVideoSync(jobCtx, opts.FFmpegPath, input, in, logger)
	default:
		a.videoSync.delay = d.VideoDelay
	}

	if transcode && d.Burn {
		var burnErr error
		burn, burnErr = prepareSubtitleBurn(jobCtx, opts)
		if jobCtx.Err() != nil {
			return fail(context.Cause(jobCtx))
		}
		if burnErr != nil {
			logger.WarnContext(ctx, "subtitle burn-in skipped", "function", "StartAirPlayHLS", "error", burnErr)
		}
		burn.fromZero(a.seek)
		a.burn = burn
	}

	var vtt []byte
	var sourceDuration float64
	if d.WebVTT && opts.SubsPath != "" {
		vtt, err = SubtitlesForPlaybackContext(jobCtx, opts.SubsPath, 0, opts.FFmpegPath)
		switch {
		case jobCtx.Err() != nil:
			return fail(context.Cause(jobCtx))
		case err != nil:
			logger.WarnContext(ctx, "subtitle rendition skipped", "function", "StartAirPlayHLS", "error", err)
			vtt = nil
		default:
			// Without it the rendition covers up to the last cue.
			sourceDuration, err = formatDurationContext(jobCtx, opts.FFmpegPath, input, in)
			if err != nil {
				logger.DebugContext(ctx, "subtitle playlist duration probe failed", "function", "StartAirPlayHLS", "error", err)
			}
		}
	}

	var plan videoEncoderPlan
	var hw string
	switch {
	case transcode && d.HDR != "" && in == "pipe:0":
		// A pipe cannot replay a failed HDR encode as SDR.
		a.d = d.SDR()
	case transcode && d.HDR != "":
		if plan, err = selectAirPlayHDREncoder(opts.FFmpegPath); err != nil {
			logger.WarnContext(ctx, "HDR encoder unavailable: tone-mapping to SDR", "function", "StartAirPlayHLS", "error", err)
			a.d = d.SDR()
		}
	}
	if transcode {
		if a.d.HDR == "" {
			if plan, err = selectTranscodeVideoEncoder(opts.FFmpegPath, videoEncoderProfileAirPlay); err != nil {
				return fail(err)
			}
		}
		a.toneMap = airPlayToneMap(opts.FFmpegPath, a.d)
		hw = a.decoder(jobCtx, input, plan, logger)
	}
	hdr := &atomic.Bool{}
	hdr.Store(a.d.HDR != "")
	// Transcodes start exactly at the seek; copies at the keyframe before.
	origin := float64(a.seek)
	if a.seek > 0 && (!transcode || d.FindKeyframe) {
		snap, limit := copySeekSnap, mediaProbeTimeout+copySeekSearch
		if transcode {
			snap = decodeSeekSnap
			if isHTTPInput(in) {
				// Slow links and torrents: a frozen picture beats a longer wait.
				limit = copySeekSlow
			}
		}
		searchCtx, endSearch := context.WithTimeout(jobCtx, limit)
		cut, err := findCopySeek(searchCtx, opts.FFmpegPath, input, in, a.seek, snap)
		endSearch()
		switch {
		case jobCtx.Err() != nil:
			return fail(context.Cause(jobCtx))
		case err != nil:
			logger.DebugContext(ctx, "seek keyframe probe failed", "function", "StartAirPlayHLS", "error", err)
		case !transcode:
			a.cut, origin = &cut, cut.origin
		case cut.exact && cut.origin <= origin:
			a.cut = &cut
			burn.startEarlier(origin - cut.at)
		}
	}
	if jobCtx.Err() != nil {
		return fail(context.Cause(jobCtx))
	}
	stopStartup()

	var ff exec.Cmd
	run := func(ctx context.Context) error {
		if !transcode {
			args := a.build(plan, "")
			logger.DebugContext(ctx, "airplay hls remux", "args", args)
			return runFFmpegToDir(ctx, &ff, input, in, dir, args)
		}
		attempt := func(args []string) (bool, error) {
			return runHLSAttempt(ctx, &ff, input, in, dir, args)
		}
		if a.d.HDR == "" {
			return runWithEncoderFallback(ctx, in, plan, videoEncoderProfileAirPlay, hw, a.build, logger, attempt)
		}
		err := runWithEncoderFallback(ctx, in, plan, videoEncoderProfileAirPlayHDR, hw, a.build, logger, attempt)
		if err == nil || ctx.Err() != nil || hlsSegmentWritten(dir) {
			return err
		}
		// Nothing reached a receiver yet: tone-map to SDR instead.
		logger.WarnContext(ctx, "HDR encode failed: tone-mapping to SDR", "function", "StartAirPlayHLS", "error", err)
		sdr := a
		sdr.d = a.d.SDR()
		sdrPlan, selErr := selectTranscodeVideoEncoder(sdr.ffmpeg, videoEncoderProfileAirPlay)
		if selErr != nil {
			return fmt.Errorf("SDR fallback: %w (HDR: %w)", selErr, err)
		}
		sdr.toneMap = airPlayToneMap(sdr.ffmpeg, sdr.d)
		sdrHW := sdr.decoder(ctx, input, sdrPlan, logger)
		hdr.Store(false)
		return runWithEncoderFallback(ctx, in, sdrPlan, videoEncoderProfileAirPlay, sdrHW, sdr.build, logger, attempt)
	}
	// A copy's receiver starts past origin (Prepared.Start, rounded the same).
	start := max(math.Round(float64(a.seek)-origin), 0)
	ready := func(j *HLSJob) (bool, error) {
		return airPlayHLSReady(j, dir, vtt, sourceDuration, origin, start)
	}
	cleanup := func() { burn.cleanup() }
	if owned != nil {
		// Closing on cancel unblocks exec's stdin copy from an idle reader,
		// which would otherwise hold the reap for transcodeReapTimeout.
		stopClosing := context.AfterFunc(jobCtx, func() { _ = owned.Close() })
		cleanup = func() {
			burn.cleanup()
			stopClosing()
			_ = owned.Close()
		}
	}
	return startHLSJob(jobCtx, cancel, hlsJobSpec{dir: dir, origin: origin, run: run, ready: ready, playlist: hlsStreamName, cleanup: cleanup, hdr: hdr, log: logger, function: "StartAirPlayHLS"}), nil
}

// decoder picks the hardware decoder of a transcode with plan and sets the
// deinterlacer. HDR and tone-mapped output decode to system memory: their
// CPU filters (10-bit scale, zscale) cannot run on full-GPU frames.
func (a *airPlayHLSArgs) decoder(ctx context.Context, input any, plan videoEncoderPlan, logger *slog.Logger) string {
	var hw string
	switch {
	case a.d.HDR != "":
		if a.in != "pipe:0" && plan.codec == "hevc_nvenc" && ffmpegHwaccelAvailable(a.ffmpeg, "cuda") {
			hw = cudaDownloadDecoder
		}
	default:
		var subs string
		if a.burn != nil {
			subs = a.burn.enabled()
		}
		hw = selectTranscodeVideoDecoder(a.ffmpeg, plan, subs, a.in, false)
		hw = rotationSafeTranscodeDecoder(ctx, a.ffmpeg, input, a.in, hw, logger)
		if a.d.ToneMap {
			hw = downloadDecoder(hw)
		}
	}
	if a.d.Deinterlace {
		a.deint, hw = airPlayDeinterlacer(a.ffmpeg, hw)
	}
	return hw
}

// downloadDecoder swaps a full-GPU decoder for its download variant.
func downloadDecoder(hw string) string {
	switch hw {
	case "cuda":
		return cudaDownloadDecoder
	case "vaapi":
		return vaapiDownloadDecoder
	default:
		return hw
	}
}

const (
	// airPlayToneMapFilter maps PQ/HLG to BT.709 SDR (verified on macOS).
	// PQ and HLG are BT.2020 (BT.2100): its primaries and matrix are set
	// for sources that tag only the transfer, which zscale cannot convert
	// otherwise. Tagged sources map the same.
	airPlayToneMapFilter = "zscale=t=linear:npl=100:pin=bt2020:p=bt2020:min=bt2020nc,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
	// airPlaySDRTagFilter only relabels HDR frames as BT.709: colors wash
	// out, but receivers start it. Encoders take color tags from frames.
	airPlaySDRTagFilter = "setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709"
)

// airPlayToneMap is the tone-mapping filter of d, "" without one.
func airPlayToneMap(ffmpeg string, d AirPlayDecision) string {
	switch {
	case !d.ToneMap:
		return ""
	case ffmpegFilterAvailable(ffmpeg, "zscale") && ffmpegFilterAvailable(ffmpeg, "tonemap"):
		return airPlayToneMapFilter
	case ffmpegFilterAvailable(ffmpeg, "setparams"):
		return airPlaySDRTagFilter
	default:
		return ""
	}
}

// airPlayFFmpegInput resolves input like ServeChromecastTranscodedStream.
func airPlayFFmpegInput(ffmpegPath string, input any) (any, string, error) {
	if url := progressiveReaderURL(input); url != "" {
		input = url
	}
	// Readers backed by a real file (Android content:// descriptors) are
	// handed to FFmpeg as a seekable fd rather than an unseekable pipe.
	if r, ok := input.(io.Reader); ok {
		if f, ok := underlyingOSFile(r); ok {
			input = f
		}
	}
	switch f := input.(type) {
	case string:
		if f == "" {
			return nil, "", ErrInvalidInput
		}
		in := mediasource.Input(f)
		return in, in, nil
	case *os.File:
		return f, ffmpegInputForFile(ffmpegPath, f), nil
	case io.Reader:
		return f, "pipe:0", nil
	default:
		return nil, "", ErrInvalidInput
	}
}

// absLocalPath makes a relative file path absolute; URLs pass through.
func absLocalPath(path string) string {
	if path == "" || strings.Contains(path, "://") || filepath.IsAbs(path) {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

func prepareHLSDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return os.MkdirAll(dir, 0o755)
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%w: %s", ErrHLSDirNotEmpty, dir)
	default:
		return nil
	}
}

// runHLSAttempt runs one encoder attempt from an empty directory and
// reports whether a segment exists (a receiver may have seen it).
func runHLSAttempt(ctx context.Context, ff *exec.Cmd, input any, in, dir string, args []string) (bool, error) {
	if err := clearDir(dir); err != nil {
		return true, err
	}
	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}
	err := runFFmpegProcess(ctx, ff, input, in, dir, io.Discard, args, func() bool { return hlsSegmentWritten(dir) })
	return hlsSegmentWritten(dir), err
}

func clearDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// hlsSegmentWritten reports whether FFmpeg completed any media segment.
func hlsSegmentWritten(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, hlsSegmentPrefix) && !strings.HasSuffix(name, ".tmp") {
			return true
		}
	}
	return false
}

// airPlayHLSReady finishes the directory once the first segment is listed
// and, for a receiver start past 0 (seconds into the output), hlsStartTargets
// target durations past it. Then it writes the subtitle rendition and
// master.m3u8 (written last, it gates Ready).
func airPlayHLSReady(j *HLSJob, dir string, vtt []byte, sourceDuration, origin, start float64) (bool, error) {
	playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
	if err != nil || len(playlist.segments) == 0 {
		// Read errors are transient while FFmpeg renames (Windows).
		return false, nil
	}
	if start > 0 && !playlist.endList && playlist.duration() < start+hlsStartTargets*playlist.targetDuration {
		return false, nil
	}
	first := playlist.segments[0]
	if filepath.Base(first.uri) != first.uri {
		return false, fmt.Errorf("airPlayHLSReady: unexpected segment URI %q", first.uri)
	}
	initData, err := os.ReadFile(filepath.Join(dir, hlsInitName))
	if err != nil {
		return false, nil
	}
	segData, err := os.ReadFile(filepath.Join(dir, first.uri))
	if err != nil {
		return false, nil
	}
	info, err := parseInit(initData)
	if err != nil {
		return false, fmt.Errorf("airPlayHLSReady: %w", err)
	}

	var subs *subsRendition
	if vtt != nil {
		// Cue 0 is the output start (origin) at the first decode time.
		var mpegts uint64
		if times, err := segmentDecodeTimes(segData); err == nil {
			mpegts, _ = info.mpegtsTime(times)
		}
		shifted := shiftWebVTT(vtt, int64(math.Round(origin*1000)))
		duration := max(sourceDuration-origin, lastCueEnd(shifted))
		// Cuts stop at the media end, or a bound when its length is unknown.
		limit := cmp.Or(max(sourceDuration-origin, 0), cueSplitUnknownEnd)
		split := splitWebVTTCues(shifted, cueSplitMillis, int64(math.Round(limit*1000)))
		if err := writeFileAtomic(filepath.Join(dir, hlsSubsVTT), withTimestampMap(split, mpegts)); err != nil {
			return false, fmt.Errorf("airPlayHLSReady: %w", err)
		}
		if err := writeFileAtomic(filepath.Join(dir, hlsSubsPlaylist), subtitlePlaylist(duration)); err != nil {
			return false, fmt.Errorf("airPlayHLSReady: %w", err)
		}
		subs = &subsRendition{name: "Subtitles"}
		j.subtitles = true
	}

	variant := hlsVariant{
		uri:        hlsStreamName,
		codecs:     info.codecs(),
		bandwidth:  segmentBandwidth(len(segData), first.duration),
		resolution: info.resolution(),
	}
	if err := writeMasterPlaylist(dir, variant, subs); err != nil {
		return false, fmt.Errorf("airPlayHLSReady: %w", err)
	}
	return true, nil
}

// hlsSegmentOptionsFlag is the hls muxer option that sets fMP4 segment
// options: hls_segment_options (FFmpeg 5.0+) or hls_ts_options (before
// 6.0, also merged into fMP4 segments); "" without either.
func hlsSegmentOptionsFlag(ffmpeg string) string {
	for _, name := range []string{"hls_segment_options", "hls_ts_options"} {
		if ffmpegMuxerOptionAvailable(ffmpeg, "hls", name) {
			return name
		}
	}
	return ""
}

// segmentBandwidth estimates peak BANDWIDTH from the first segment, with
// headroom for later, busier segments.
func segmentBandwidth(size int, duration float64) int {
	if duration <= 0 {
		return hlsMinBandwidth
	}
	return max(int(float64(size)*8/duration*1.5), hlsMinBandwidth)
}

// airPlayHLSArgs builds the FFmpeg command for one attempt.
type airPlayHLSArgs struct {
	ffmpeg string
	in     string
	d      AirPlayDecision
	track  int // one-based audio track, 0 = first
	seek   int
	// cut replaces seek for a stream copy whose keyframe was found. A
	// transcode decodes from there and drops what precedes seek.
	cut  *copySeek
	burn *subtitleBurn
	// pace limits a stream copy or HDR transcode to readRate x realtime
	// after an initial burst (FFmpeg supports it; build decides): unpaced,
	// a copy writes a second full movie at disk speed.
	pace bool
	// catchup sets the rate the burst is read at (FFmpeg supports it).
	catchup bool
	// segmentOptions is the hls option passing hlsSegmentMovflags, "" if
	// FFmpeg has none.
	segmentOptions string
	// copyTimes times a copied picture that has no presentation times
	// (d.DecodeLead), nil if that is not needed or available.
	copyTimes []string
	// videoSync corrects a transcoded picture without them.
	videoSync videoSync
	// deint is the software deinterlacer of interlaced transcodes, "" for
	// progressive sources; GPU paths use their own variant.
	deint string
	// toneMap maps HDR to SDR (d.ToneMap); it runs on CPU frames.
	toneMap string
}

func (a airPlayHLSArgs) burning() bool {
	return a.d.Mode == AirPlayTranscode && a.burn != nil && a.burn.enabled() != ""
}

func (a airPlayHLSArgs) build(plan videoEncoderPlan, hw string) []string {
	transcode := a.d.Mode == AirPlayTranscode
	burning := a.burning()
	overlay := burning && (a.burn.overlay != "" || a.burn.bitmap != nil)
	args := []string{a.ffmpeg, "-hide_banner", "-nostats"}
	if transcode {
		args = append(args, transcodeInputArgs(plan, hw)...)
	}
	// Output starts at 0, burn-in included (subtitleBurn.outputSeek): fMP4
	// carries a -copyts offset as an initial empty edit, which AVPlayer need
	// not honor.
	args = append(args, a.seekArgs()...)
	if a.pace && (!transcode || a.d.HDR != "") {
		burst := hlsCopyReadBurst
		if a.cut != nil && a.cut.exact {
			// Read from the cut on, but played from the seek.
			burst += max(float64(a.seek)-a.cut.origin, 0)
		}
		args = append(args, "-readrate", hlsCopyReadRate, "-readrate_initial_burst", strconv.FormatFloat(burst, 'f', -1, 64))
		if a.catchup {
			args = append(args, "-readrate_catchup", hlsCopyReadCatchup)
		}
	}
	args = append(args, "-i", a.in)

	sync := a.videoSync.filter(float64(a.seek), false)
	switch {
	case !transcode:
		args = append(args, a.maps()...)
		args = append(args, "-c:v", "copy")
		args = append(args, a.copyTimes...)
		if a.d.VideoTag != "" {
			args = append(args, "-tag:v", a.d.VideoTag)
		}
		if a.d.VideoTag == "dvh1" {
			// The mov muxer writes the dvcC record AVPlayer needs only then.
			args = append(args, "-strict", "unofficial")
		}
	case overlay && a.toneMap != "":
		// Tone-map at 1080p (float RGB at 4K runs below realtime); the
		// subtitle canvas follows the scaled video.
		pre := joinVideoFilters(sync, a.deint, softwareTranscodeScaleFilter, a.toneMap)
		args = append(args, a.burn.videoArgs(pre, "", plan.filterTail, a.track)...)
		args = append(args, plan.codecArgs...)
	case overlay:
		args = append(args, a.burn.videoArgs(joinVideoFilters(sync, a.deint), softwareTranscodeScaleFilter, plan.filterTail, a.track)...)
		args = append(args, plan.codecArgs...)
	default:
		var vf string
		switch hw {
		case "cuda":
			vf = joinVideoFilters(sync, a.gpuDeint(cudaDeinterlaceFilter), cudaTranscodeScaleFilter)
		case "vaapi":
			vf = joinVideoFilters(sync, a.gpuDeint(vaapiDeinterlaceFilter), vaapiTranscodeScaleFilter)
		default:
			var subs string
			if burning {
				subs = a.burn.videoFilter(false)
			}
			switch {
			case a.toneMap != "":
				// Tone-map after downscaling (float RGB is costly) and burn
				// text after it, so it stays SDR white.
				vf = joinVideoFilters(sync, a.deint, softwareTranscodeScaleFilter, a.toneMap, subs, plan.filterTail)
			default:
				// Deinterlace first: burned text must not be combed or blended.
				vf = joinVideoFilters(sync, a.deint, subs, softwareTranscodeScaleFilter, plan.filterTail)
			}
		}
		args = append(args, "-vf", vf)
		args = append(args, a.maps()...)
		args = append(args, plan.codecArgs...)
	}
	if transcode && a.d.HDR != "" {
		// Keep the source's PQ/HLG signaling; hvc1 is what AVPlayer plays.
		args = append(args, "-tag:v", "hvc1", "-color_primaries", "bt2020", "-color_trc", a.d.HDR, "-colorspace", "bt2020nc")
	}
	args = append(args, a.audioArgs()...)
	if a.d.AudioCopy && (transcode && a.seek > 0 || a.cut != nil && a.cut.exact) {
		// Copied audio would start where the demuxer landed: seconds ahead
		// of a re-encoded picture, or just before an exact cut.
		args = append(args, "-copypriorss:a", "0")
	}
	if skip := float64(a.seek) - a.inputSeek(); transcode && skip > 0 {
		args = append(args, "-ss", strconv.FormatFloat(skip, 'f', 6, 64))
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", "6",
		"-hls_list_size", "0",
		"-hls_playlist_type", "event",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", hlsInitName,
	)
	if a.segmentOptions != "" {
		args = append(args, "-"+a.segmentOptions, hlsSegmentMovflags)
	}
	// Bare names: FFmpeg runs in dir. Segment names are templates with no
	// working escape for % (FFmpeg keeps %% as is), and the bare init name
	// only lands beside a playlist path holding '/' (not Windows paths).
	args = append(args, "-hls_segment_filename", hlsSegmentPrefix+"%05d.m4s", hlsStreamName)
	if burning {
		args = append(args, a.burn.outputArgs()...)
	}
	return args
}

// inputSeek is the media time in seconds the input is read from.
func (a airPlayHLSArgs) inputSeek() float64 {
	if a.cut != nil && a.cut.exact {
		return a.cut.at
	}
	return float64(a.seek)
}

// seekArgs seeks the input so that picture and sound start together.
func (a airPlayHLSArgs) seekArgs() []string {
	switch {
	case a.cut != nil && a.cut.exact:
		return []string{"-ss", strconv.FormatFloat(a.inputSeek(), 'f', 6, 64)}
	case a.seek <= 0:
		return nil
	case a.d.Mode == AirPlayRemux && a.d.AudioCodec != "" && !a.d.AudioCopy:
		// Copied video starts at the keyframe before the seek: converted
		// audio must too, not be trimmed to the seek.
		return []string{"-noaccurate_seek", "-ss", strconv.Itoa(a.seek)}
	default:
		return []string{"-ss", strconv.Itoa(a.seek)}
	}
}

func (a airPlayHLSArgs) gpuDeint(filter string) string {
	if a.deint == "" {
		return ""
	}
	return filter
}

// Deinterlacers keep the frame rate (send_frame) and leave progressive
// frames of mixed sources alone.
const (
	cudaDeinterlaceFilter  = "yadif_cuda=mode=send_frame:parity=auto:deint=interlaced"
	vaapiDeinterlaceFilter = "deinterlace_vaapi=rate=frame:auto=1"
)

// airPlayDeinterlacer picks the software deinterlacer for an interlaced
// transcode and swaps a full-GPU decoder lacking its deinterlace filter
// for its download variant, which uses the software filter.
func airPlayDeinterlacer(ffmpeg, hw string) (filter, decoder string) {
	filter = "bwdif=mode=send_frame:parity=auto:deint=interlaced"
	if !ffmpegFilterAvailable(ffmpeg, "bwdif") {
		filter = "yadif=mode=send_frame:parity=auto:deint=interlaced"
	}
	switch {
	case hw == "cuda" && !ffmpegFilterAvailable(ffmpeg, "yadif_cuda"):
		hw = cudaDownloadDecoder
	case hw == "vaapi" && !ffmpegFilterAvailable(ffmpeg, "deinterlace_vaapi"):
		hw = vaapiDownloadDecoder
	}
	return filter, hw
}

// maps always selects streams explicitly: FFmpeg's default picks the
// highest-channel audio and would add subtitle streams to the HLS output.
func (a airPlayHLSArgs) maps() []string {
	maps := []string{"-map", "0:V:0?"}
	if a.d.AudioCodec != "" {
		maps = append(maps, "-map", audioStreamMap(a.track))
	}
	return maps
}

func (a airPlayHLSArgs) audioArgs() []string {
	switch {
	case a.d.AudioCodec == "":
		return []string{"-an"}
	case a.d.AudioCopy && a.d.AudioCodec == "aac":
		// ADTS AAC (MPEG-TS) needs an ASC for fMP4 or the muxer aborts;
		// the filter passes raw AAC through and rejects other codecs.
		return []string{"-c:a", "copy", "-bsf:a", "aac_adtstoasc"}
	case a.d.AudioCopy:
		return []string{"-c:a", "copy"}
	case a.d.AudioCodec == "eac3":
		args := []string{"-c:a", "eac3", "-b:a", "640k", "-ar", "48000"}
		if a.d.AudioChannels > 0 {
			args = append(args, "-ac", strconv.Itoa(a.d.AudioChannels))
		}
		return args
	default:
		return []string{"-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-ac", "2"}
	}
}

// formatDurationContext probes the container duration of an FFmpeg input.
func formatDurationContext(ctx context.Context, ffmpegPath string, input any, in string) (float64, error) {
	return formatTimeContext(ctx, ffmpegPath, input, in, "duration")
}

// formatTimeContext probes a time of the container in seconds: duration or
// start_time. Pipes are not probed: that would consume the stream FFmpeg
// needs.
func formatTimeContext(ctx context.Context, ffmpegPath string, input any, in, name string) (float64, error) {
	if in == "pipe:0" {
		return 0, ErrInvalidInput
	}
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return 0, fmt.Errorf("formatTimeContext: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobePath, "-loglevel", "error", "-show_entries", "format="+name, "-of", "json", in)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	if err := mediaProbeStdin(cmd, input, in); err != nil {
		return 0, fmt.Errorf("formatTimeContext: %w", err)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("formatTimeContext: %w", err)
	}
	var info struct {
		Format map[string]any `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return 0, fmt.Errorf("formatTimeContext: %w", err)
	}
	value, _ := info.Format[name].(string)
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("formatTimeContext: %s: %w", name, err)
	}
	return seconds, nil
}

const (
	// copySeekSnap is how far past the seek a copy may start rather than
	// going back a keyframe, which costs a search and waiting for more
	// segments.
	copySeekSnap = 1.0
	// decodeSeekSnap is copySeekSnap for transcodes, which show the picture at
	// the seek: about a frame.
	decodeSeekSnap = 0.05
	// copySeekSlow is how long finding the landing takes on slow inputs
	// (torrents, HTTP): they start at the keyframe after the seek instead of
	// also searching for the one before, which copySeekSearch bounds.
	copySeekSlow   = 2 * time.Second
	copySeekSearch = 5 * time.Second
	// ffmpegBFrameSlack is how much earlier FFmpeg seeks inputs with
	// B-frames whose demuxer seeks by decode time (4.4 to 8.0).
	ffmpegBFrameSlack = 3.0 / 23
)

// copySeekWindows are the seconds before the seek searched for a keyframe,
// nearest first.
var copySeekWindows = []float64{0, 2, 6, 14, 30}

var errNoKeyframe = errors.New("no keyframe")

// copySeek is where a stream copy starts, or a transcode starts decoding.
// Times are media time in seconds.
type copySeek struct {
	// origin is the first keyframe.
	origin float64
	// exact seeks the input to at and drops audio before it. Otherwise the
	// plain seek lands on origin, audio included.
	exact bool
	at    float64
	// start is the container start time, which media times count from.
	start float64
}

// videoPacket holds a packet's times in seconds.
type videoPacket struct{ pts, dts float64 }

// videoKeyframe is a keyframe and whether B-frames were seen around it.
type videoKeyframe struct {
	videoPacket
	bFrames bool
}

// cut starts a copy at k, picture and sound. FFmpeg must not land past the
// keyframe: it seeks MPEG-TS by decode time.
func (k videoKeyframe) cut(start float64) copySeek {
	c := copySeek{origin: k.pts, at: k.pts, exact: true, start: start}
	if delay := k.pts - k.dts; delay > 0 && (!k.bFrames || delay >= ffmpegBFrameSlack) {
		c.at = max(k.dts, 0)
	}
	return c
}

// hasBFrames reports packets not stored in presentation order.
func hasBFrames(packets []videoPacket) bool {
	return !slices.IsSortedFunc(packets, func(a, b videoPacket) int { return cmp.Compare(a.pts, b.pts) })
}

// findCopySeek finds the keyframe a stream copy for a start at seek begins
// with, up to snap seconds after it.
//
// Demuxers with an index land on the keyframe before the seek, sound and
// picture alike. MPEG-TS lands anywhere: sound would start there and the
// picture at the next keyframe, seconds later. So look back for a keyframe
// and cut both there. On slow inputs that keyframe can still be the next one.
//
// A transcode only decodes from there, if it is not after the seek: its picture
// would freeze up to the next keyframe otherwise.
func findCopySeek(ctx context.Context, ffmpegPath string, input any, in string, seek int, snap float64) (copySeek, error) {
	target := float64(seek)
	began := time.Now()
	next, start, err := landedKeyframe(ctx, ffmpegPath, input, in, seek)
	switch {
	case err != nil && !errors.Is(err, errNoKeyframe):
		return copySeek{}, fmt.Errorf("findCopySeek: %w", err)
	case err == nil && next.pts <= target:
		return copySeek{origin: next.pts}, nil
	case err == nil && (next.pts <= target+snap || time.Since(began) > copySeekSlow):
		return next.cut(start), nil
	}
	before, beforeErr := keyframeBefore(ctx, ffmpegPath, input, in, start, target)
	switch {
	case ctx.Err() != nil:
		return copySeek{}, ctx.Err()
	case beforeErr == nil:
		return before.cut(start), nil
	case err == nil:
		return next.cut(start), nil
	default:
		return copySeek{}, fmt.Errorf("findCopySeek: %w", beforeErr)
	}
}

// mediaProbeStdin hands cmd the file of an fd: or stdinPath input. The probe
// shares its offset; the job's runner rewinds again.
func mediaProbeStdin(cmd *exec.Cmd, input any, in string) error {
	if in != "fd:" && in != stdinPath {
		return nil
	}
	f, ok := input.(*os.File)
	if !ok {
		return ErrInvalidInput
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind: %w", err)
	}
	cmd.Stdin = f
	return nil
}

// ffmpegInputStart is the container start time FFmpeg logs for an input,
// if known: "  Duration: 00:00:40.02, start: 100.000000, bitrate: 95 kb/s".
var ffmpegInputStart = regexp.MustCompile(`(?m)^ *Duration: [^,]+, start: (-?[0-9.]+)`)

// landedKeyframe returns the first keyframe a stream copy seeked to seek
// writes, and the container start time. FFmpeg copies it with the same -ss
// as the job, so demuxer-specific landing matches. errNoKeyframe means none
// follows.
func landedKeyframe(ctx context.Context, ffmpegPath string, input any, in string, seek int) (key videoKeyframe, start float64, err error) {
	if in == "pipe:0" {
		return key, 0, ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	// Container times: how a seek rebases others varies across versions. A
	// few more frames show whether there are B-frames.
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-nostats", "-v", "info",
		"-ss", strconv.Itoa(seek), "-copyts", "-i", in,
		"-map", "0:V:0", "-c", "copy", "-frames:v", "8", "-f", "framemd5", "-")
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := mediaProbeStdin(cmd, input, in); err != nil {
		return key, 0, fmt.Errorf("landedKeyframe: %w", err)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return key, 0, ctx.Err()
	}
	if err != nil {
		return key, 0, fmt.Errorf("landedKeyframe: %w: %s", err, tailFFmpegStderr(stderr.String()))
	}
	if m := ffmpegInputStart.FindSubmatch(stderr.Bytes()); m != nil {
		if start, err = strconv.ParseFloat(string(m[1]), 64); err != nil {
			return key, 0, fmt.Errorf("landedKeyframe: container start: %w", err)
		}
	}
	packets, err := parseFrameMD5(out)
	if err != nil {
		return key, 0, fmt.Errorf("landedKeyframe: %w", err)
	}
	if len(packets) == 0 {
		return key, start, errNoKeyframe
	}
	key = videoKeyframe{videoPacket{packets[0].pts - start, packets[0].dts - start}, hasBFrames(packets)}
	return key, start, nil
}

// keyframeBefore returns the last keyframe up to target in media time. One
// ffprobe reads copySeekWindows until it is found.
func keyframeBefore(ctx context.Context, ffmpegPath string, input any, in string, start, target float64) (videoKeyframe, error) {
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return videoKeyframe{}, fmt.Errorf("keyframeBefore: %w", err)
	}
	var intervals []string
	for i := 1; i < len(copySeekWindows) && copySeekWindows[i-1] < target; i++ {
		// Container times. Seeks by decode time land past a keyframe
		// presented at from: begin a little earlier.
		from, to := start+max(target-copySeekWindows[i], 0)-0.5, start+target-copySeekWindows[i-1]
		intervals = append(intervals, strconv.FormatFloat(from, 'f', 6, 64)+"%"+strconv.FormatFloat(to, 'f', 6, 64))
	}
	ctx, cancel := context.WithTimeout(ctx, copySeekSearch)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobePath, "-loglevel", "error", "-select_streams", "V:0",
		"-read_intervals", strings.Join(intervals, ","),
		"-show_entries", "packet=pts_time,dts_time,flags", "-of", "compact=p=0", in)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	if err := mediaProbeStdin(cmd, input, in); err != nil {
		return videoKeyframe{}, fmt.Errorf("keyframeBefore: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return videoKeyframe{}, fmt.Errorf("keyframeBefore: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return videoKeyframe{}, fmt.Errorf("keyframeBefore: %w", err)
	}
	key, err := lastKeyframe(stdout, start, target)
	cancel()
	_ = cmd.Wait()
	if err != nil {
		return videoKeyframe{}, fmt.Errorf("keyframeBefore: %w", err)
	}
	return key, nil
}

// lastKeyframe reads ffprobe packets ("pts_time=1.0|dts_time=0.9|flags=K__")
// of windows going back in time and returns the last keyframe up to target
// of the first window having one.
func lastKeyframe(r io.Reader, start, target float64) (videoKeyframe, error) {
	var key videoPacket
	var window []videoPacket
	found := false
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		var p videoPacket
		var flags string
		var ptsErr, dtsErr error
		for field := range strings.SplitSeq(strings.TrimSpace(scanner.Text()), "|") {
			switch name, value, _ := strings.Cut(field, "="); name {
			case "pts_time":
				p.pts, ptsErr = strconv.ParseFloat(value, 64)
			case "dts_time":
				p.dts, dtsErr = strconv.ParseFloat(value, 64)
			case "flags":
				flags = value
			}
		}
		if ptsErr != nil || dtsErr != nil || flags == "" {
			continue
		}
		p.pts -= start
		p.dts -= start
		if n := len(window); n > 0 && p.dts < window[n-1].dts {
			// The next window.
			if found {
				break
			}
			window = window[:0]
		}
		window = append(window, p)
		if strings.HasPrefix(flags, "K") && p.pts <= target {
			key, found = p, true
		}
	}
	if !found {
		return videoKeyframe{}, cmp.Or(scanner.Err(), errNoKeyframe)
	}
	return videoKeyframe{key, hasBFrames(window)}, nil
}

// parseFrameMD5 returns the packet times in FFmpeg's framemd5 output of one
// stream ("#tb 0: 1/1000", then "0, dts, pts, ...").
func parseFrameMD5(out []byte) ([]videoPacket, error) {
	var num, den float64
	var packets []videoPacket
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "#tb 0:"); ok {
			n, d, _ := strings.Cut(strings.TrimSpace(rest), "/")
			num, _ = strconv.ParseFloat(n, 64)
			den, _ = strconv.ParseFloat(d, 64)
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 || den == 0 {
			break
		}
		dts, dtsErr := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64)
		pts, ptsErr := strconv.ParseFloat(strings.TrimSpace(fields[2]), 64)
		if err := errors.Join(dtsErr, ptsErr); err != nil {
			return nil, fmt.Errorf("parseFrameMD5: %w", err)
		}
		packets = append(packets, videoPacket{pts: pts * num / den, dts: dts * num / den})
	}
	return packets, nil
}
