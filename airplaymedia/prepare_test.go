package airplaymedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

type fakeJob struct {
	dir    string
	subs   bool
	origin float64
	input  any
	done   chan struct{}
	ready  error
	hdr    bool

	mu     sync.Mutex
	closed bool
}

func (j *fakeJob) Dir() string                 { return j.dir }
func (j *fakeJob) Playlist() string            { return "master.m3u8" }
func (j *fakeJob) HDR() bool                   { return j.hdr }
func (j *fakeJob) Ready(context.Context) error { return j.ready }
func (j *fakeJob) Done() <-chan struct{}       { return j.done }
func (j *fakeJob) Err() error                  { return nil }
func (j *fakeJob) Complete() bool              { return false }
func (j *fakeJob) Subtitles() bool             { return j.subs }
func (j *fakeJob) Origin() float64             { return j.origin }
func (j *fakeJob) isClosed() bool              { j.mu.Lock(); defer j.mu.Unlock(); return j.closed }
func (j *fakeJob) Close() error                { j.mu.Lock(); defer j.mu.Unlock(); return j.closeLocked() }
func (j *fakeJob) closeLocked() error {
	if j.closed {
		return nil
	}
	j.closed = true
	close(j.done)
	if c, ok := j.input.(io.Closer); ok {
		_ = c.Close()
	}
	return os.RemoveAll(j.dir)
}

// fakeEnv replaces FFmpeg-backed seams and records what Prepare asked for.
type fakeEnv struct {
	have bool
	// oldFFmpeg is FFmpeg before 6.1, which drops Dolby Vision in HLS.
	oldFFmpeg bool
	streams   *utils.MediaStreams
	probeErr  error
	burn      *utils.EmbeddedSubtitle
	readyErr  error
	// hdrEncoder: a hardware HEVC Main 10 encoder exists; hdrFails makes
	// the job tone-map instead, as when it fails to start.
	hdrEncoder, hdrFails bool
	// lateBFrames: a copy would judder on this FFmpeg.
	lateBFrames bool

	probed   []string
	hlsOpts  *utils.TranscodeOptions
	hlsD     utils.AirPlayDecision
	hlsInput any
	job      *fakeJob
	liveURL  string
	stillDur time.Duration
	audioOut string
	// audioCopied: the audio file was remuxed, not transcoded.
	audioCopied bool
	// outStreams answers the probe of the written audio file.
	outStreams *utils.MediaStreams
	// copyDuration answers streamCopyDuration; copied lists its inputs.
	copyDuration float64
	copied       []string
	extracted    bool
	burned       bool
}

func (e *fakeEnv) install(t *testing.T) {
	t.Helper()
	oldFind, oldProbe, oldProbeReader, oldDV := findFFmpeg, probe, probeReader, keepsDolbyVision
	oldHLS, oldLive, oldStill, oldAudio, oldRemux, oldMP3 := startHLS, startLiveHLS, renderStill, transcodeAudio, remuxAudio, remuxMP3
	oldExtract, oldExtractReader, oldBurn, oldHDR, oldCheck := extractSub, extractSubReader, burnSubtitle, hdrEncoder, checkCopy
	oldCopyDuration, oldCopyDurationReader := streamCopyDuration, streamCopyDurationReader
	t.Cleanup(func() {
		streamCopyDuration, streamCopyDurationReader = oldCopyDuration, oldCopyDurationReader
		findFFmpeg, probe, probeReader, keepsDolbyVision = oldFind, oldProbe, oldProbeReader, oldDV
		startHLS, startLiveHLS, renderStill, transcodeAudio, remuxAudio, remuxMP3 = oldHLS, oldLive, oldStill, oldAudio, oldRemux, oldMP3
		extractSub, extractSubReader, burnSubtitle, hdrEncoder, checkCopy = oldExtract, oldExtractReader, oldBurn, oldHDR, oldCheck
	})
	hdrEncoder = func(string) bool { return e.hdrEncoder }
	checkCopy = func(_ context.Context, _ string, _ any, in utils.AirPlayDecisionInput, d utils.AirPlayDecision) utils.AirPlayDecision {
		if in.LateBFrames = e.lateBFrames; in.LateBFrames {
			return utils.AirPlayDecide(in)
		}
		return d
	}
	streamCopyDuration = func(_ context.Context, _ string, path string) (float64, error) {
		e.copied = append(e.copied, path)
		return e.copyDuration, nil
	}
	streamCopyDurationReader = func(context.Context, string, io.ReadSeeker) (float64, error) {
		e.copied = append(e.copied, "reader")
		return e.copyDuration, nil
	}

	findFFmpeg = func(context.Context, string) (string, bool) {
		if e.have {
			return "/usr/bin/ffmpeg", true
		}
		return "", false
	}
	keepsDolbyVision = func(context.Context, string) bool { return !e.oldFFmpeg }
	probe = func(_ context.Context, _ string, input string) (*utils.MediaStreams, error) {
		e.probed = append(e.probed, input)
		if e.outStreams != nil && input == e.audioOut {
			return e.outStreams, nil
		}
		if e.probeErr != nil {
			return nil, e.probeErr
		}
		if e.streams == nil {
			return nil, errors.New("probe failed")
		}
		return e.streams, nil
	}
	probeReader = func(context.Context, string, io.ReadSeeker) (*utils.MediaStreams, error) {
		e.probed = append(e.probed, "reader")
		if e.probeErr != nil {
			return nil, e.probeErr
		}
		return e.streams, nil
	}
	newJob := func(dir string, input any) (*fakeJob, error) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nstream.m3u8\n"), 0o600); err != nil {
			return nil, err
		}
		e.job = &fakeJob{dir: dir, input: input, done: make(chan struct{}), ready: e.readyErr}
		return e.job, nil
	}
	startHLS = func(_ context.Context, input any, opts *utils.TranscodeOptions, d utils.AirPlayDecision, dir string) (Job, error) {
		e.hlsOpts, e.hlsD, e.hlsInput = opts, d, input
		j, err := newJob(dir, input)
		if err != nil {
			return nil, err
		}
		j.subs = d.WebVTT && opts.SubsPath != ""
		j.hdr = d.HDR != "" && !(e.hdrFails && d.Mode == utils.AirPlayTranscode)
		if opts.SeekSeconds > 0 {
			// Stream copies start at the keyframe before the seek.
			j.origin = float64(opts.SeekSeconds) - 1.4
		}
		return j, nil
	}
	startLiveHLS = func(_ context.Context, _ string, src utils.RemoteAudio, dir string, _ *slog.Logger) (Job, error) {
		e.liveURL = src.URL
		return newJob(dir, nil)
	}
	renderStill = func(_ context.Context, _ string, _ any, dur time.Duration, out string) error {
		e.stillDur = dur
		return os.WriteFile(out, []byte("still"), 0o600)
	}
	transcodeAudio = func(_ context.Context, _ string, _ any, _ int, out string) error {
		e.audioOut = out
		return os.WriteFile(out, []byte("audio"), 0o600)
	}
	remuxAudio = func(_ context.Context, _ string, _ any, _ int, out string) error {
		e.audioOut, e.audioCopied = out, true
		return os.WriteFile(out, []byte("audio"), 0o600)
	}
	remuxMP3 = func(_ context.Context, _ string, _ any, _ int, out string) error {
		e.audioOut, e.audioCopied = out, true
		return os.WriteFile(out, []byte("audio"), 0o600)
	}
	extractSub = func(context.Context, string, int, string) (string, error) {
		e.extracted = true
		f, err := os.CreateTemp(t.TempDir(), "sub-*.srt")
		if err != nil {
			return "", err
		}
		_ = f.Close()
		return f.Name(), nil
	}
	burnSubtitle = func(_ context.Context, _ string, path string, track int) (*utils.EmbeddedSubtitle, error) {
		e.burned = true
		if e.burn == nil {
			return nil, nil
		}
		es := *e.burn
		es.Path, es.Track = path, track
		return &es, nil
	}
}

func h264AAC(formats ...string) *utils.MediaStreams {
	return &utils.MediaStreams{
		FormatNames: formats,
		Duration:    120,
		Video:       &utils.VideoStream{Codec: "h264", Tag: "avc1", Profile: "High", PixFmt: "yuv420p", Level: 41, BitDepth: 8, Width: 1920, Height: 1080, FPS: 24},
		Audio:       []utils.AudioStream{{Index: 1, Codec: "aac", Channels: 2, SampleRate: 48000, Default: true}},
	}
}

type fakeSource struct{}

func (fakeSource) Open(context.Context) (io.ReadSeekCloser, error) { return nil, errors.New("unused") }
func (fakeSource) URL() string                                     { return "http://127.0.0.1:1/torrent/movie.mkv" }
func (fakeSource) MIME() string                                    { return "video/x-matroska" }
func (fakeSource) Size() int64                                     { return 0 }

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

func TestPrepare(t *testing.T) {
	mp4 := h264AAC("mov", "mp4", "m4a", "3gp", "3g2", "mj2")
	mkv := h264AAC("matroska", "webm")
	pgs := h264AAC("matroska", "webm")
	pgs.Subtitles = []utils.SubtitleStream{{Index: 2, Codec: "hdmv_pgs_subtitle", Bitmap: true}}
	mkvSubs := h264AAC("matroska", "webm")
	mkvSubs.Subtitles = []utils.SubtitleStream{{Index: 2, Codec: "subrip"}}
	dualAudio := h264AAC("mov", "mp4")
	dualAudio.Audio = []utils.AudioStream{
		{Index: 1, Codec: "aac", Channels: 2},
		{Index: 2, Codec: "aac", Channels: 2, Default: true},
	}
	dv5 := func(formats ...string) *utils.MediaStreams {
		s := h264AAC(formats...)
		s.Video = &utils.VideoStream{Codec: "hevc", Tag: "dvh1", Profile: "Main 10", PixFmt: "yuv420p10le", BitDepth: 10, DVProfile: 5, Width: 3840, Height: 2160, FPS: 24}
		return s
	}
	ogg := &utils.MediaStreams{FormatNames: []string{"ogg"}, Duration: 200, Audio: []utils.AudioStream{{Codec: "vorbis", Channels: 2, Default: true}}}
	noXing := &utils.MediaStreams{FormatNames: []string{"mp3"}, Duration: 250, DurationEstimated: true, Audio: []utils.AudioStream{{Codec: "mp3", Channels: 2, Default: true}}}
	flac := &utils.MediaStreams{FormatNames: []string{"flac"}, Duration: 200, Audio: []utils.AudioStream{{Codec: "flac", Channels: 2, Default: true}}}
	hdr10 := func(formats ...string) *utils.MediaStreams {
		s := h264AAC(formats...)
		s.Video = &utils.VideoStream{Codec: "hevc", Tag: "hvc1", Profile: "Main 10", PixFmt: "yuv420p10le", ColorTransfer: "smpte2084", BitDepth: 10, Width: 3840, Height: 2160, FPS: 24}
		return s
	}
	// retries checks the request a refused start is retried with.
	retries := func(t *testing.T, p *Prepared, req Request, sdr, transcode bool) {
		t.Helper()
		retry, ok := p.Retry(req)
		switch {
		case ok != (sdr || transcode):
			t.Fatalf("Retry ok = %v, want %v", ok, sdr || transcode)
		case ok && (retry.ForceSDR != sdr || retry.ForceTranscode != (transcode || req.ForceTranscode)):
			t.Fatalf("Retry = ForceSDR %v ForceTranscode %v; want %v %v", retry.ForceSDR, retry.ForceTranscode, sdr, transcode)
		}
	}

	const torrentPath = "/torrents/abc/movie.mkv"
	t.Cleanup(mediasource.Register(torrentPath, fakeSource{}))

	tt := []struct {
		name    string
		req     Request
		env     fakeEnv
		wantErr error
		// Zero values are checked too.
		wantForm     Form
		wantPlay     airplay.MediaType
		wantStart    time.Duration
		wantSubTrack int
		wantSeekable bool
		wantLive     bool
		check        func(t *testing.T, p *Prepared, e *fakeEnv)
	}{
		{
			name:     "compatible mp4 plays directly",
			req:      Request{Media: "/m/movie.mp4", EmbeddedSubtitle: -1, SeekSeconds: 30},
			env:      fakeEnv{have: true, streams: mp4},
			wantForm: FormDirectFile, wantPlay: airplay.MediaTypeFile, wantStart: 30 * time.Second, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if p.MediaType != "video/mp4" || p.Duration != 120 || e.hlsOpts != nil {
					t.Fatalf("mime %q duration %v hls %v; want video/mp4, 120, no HLS", p.MediaType, p.Duration, e.hlsOpts != nil)
				}
			},
		},
		{
			// The copy starts at the keyframe before the seek (3.6s); the
			// receiver starts at the target instead of replaying the GOP, on
			// a whole receiver second where split WebVTT cues start.
			name:     "mkv remuxes to hls from the seek keyframe",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, SeekSeconds: 5},
			env:      fakeEnv{have: true, streams: mkv},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantStart: time.Second, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayRemux || e.hlsOpts.SeekSeconds != 5 || p.Offset != 3.6 || p.Duration != 120 {
					t.Fatalf("mode %s seek %d offset %v duration %v; want remux, 5, 3.6, 120", e.hlsD.Mode, e.hlsOpts.SeekSeconds, p.Offset, p.Duration)
				}
				if p.MediaType != "application/vnd.apple.mpegurl" {
					t.Fatalf("MediaType = %q", p.MediaType)
				}
			},
		},
		{
			// FFmpeg seeked to the end writes nothing playable: the receiver
			// plays the last seconds instead (keyframe 113.6, target 115).
			name:     "seek at the end remuxes the last seconds",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, SeekSeconds: 120},
			env:      fakeEnv{have: true, streams: mkv},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantStart: time.Second, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsOpts.SeekSeconds != 115 || p.Offset != 113.6 {
					t.Fatalf("seek %d offset %v; want 115, 113.6", e.hlsOpts.SeekSeconds, p.Offset)
				}
			},
		},
		{
			name:     "external srt becomes a webvtt rendition",
			req:      Request{Media: "/m/movie.mp4", SubtitlePath: "/m/movie.srt", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: mp4},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: 0, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !e.hlsD.WebVTT || e.hlsD.Burn || e.hlsOpts.SubsPath != "/m/movie.srt" {
					t.Fatalf("decision %+v subs %q; want WebVTT from /m/movie.srt", e.hlsD, e.hlsOpts.SubsPath)
				}
			},
		},
		{
			name:     "embedded text track is extracted for the rendition",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: 0},
			env:      fakeEnv{have: true, streams: mkvSubs},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: 0, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !e.extracted || e.hlsOpts.SubsPath == "" || e.hlsD.Burn {
					t.Fatalf("extracted %v subs %q burn %v; want extracted WebVTT", e.extracted, e.hlsOpts.SubsPath, e.hlsD.Burn)
				}
			},
		},
		{
			name:     "bitmap embedded subtitles burn in",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: 0},
			env:      fakeEnv{have: true, streams: pgs, burn: &utils.EmbeddedSubtitle{Bitmap: true}},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayTranscode || !e.hlsD.Burn || e.hlsOpts.EmbeddedSubtitle == nil || e.extracted {
					t.Fatalf("decision %+v embedded %v extracted %v; want transcode with burn, no extraction", e.hlsD, e.hlsOpts.EmbeddedSubtitle, e.extracted)
				}
			},
		},
		{
			name:     "torrent embedded subtitle burns without extraction",
			req:      Request{Media: torrentPath, EmbeddedSubtitle: 0},
			env:      fakeEnv{have: true, streams: mkvSubs, burn: &utils.EmbeddedSubtitle{PlainText: true}},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.extracted || !e.hlsD.Burn || e.hlsOpts.EmbeddedSubtitle.Path != (fakeSource{}).URL() {
					t.Fatalf("extracted %v burn %v embedded %+v; want burn from the torrent URL", e.extracted, e.hlsD.Burn, e.hlsOpts.EmbeddedSubtitle)
				}
			},
		},
		{
			name:     "torrent captions remux unless burning is on",
			req:      Request{Media: torrentPath, EmbeddedSubtitle: -1, TorrentSource: fakeSource{}},
			env:      fakeEnv{have: true, streams: mkvSubs},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayRemux || e.hlsD.Burn || e.hlsOpts.TorrentSource != nil {
					t.Fatalf("decision %+v torrent source %v; want remux without burn", e.hlsD, e.hlsOpts.TorrentSource)
				}
			},
		},
		{
			name:     "torrent captions burn when asked",
			req:      Request{Media: torrentPath, EmbeddedSubtitle: -1, TorrentSource: fakeSource{}, BurnSubtitles: true},
			env:      fakeEnv{have: true, streams: mkvSubs},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayTranscode || !e.hlsD.Burn || e.hlsOpts.TorrentSource == nil {
					t.Fatalf("decision %+v torrent source %v; want transcode burning the torrent captions", e.hlsD, e.hlsOpts.TorrentSource)
				}
			},
		},
		{
			name:    "image without ffmpeg",
			req:     Request{Media: "/m/photo.jpg", EmbeddedSubtitle: -1},
			wantErr: ErrImageNeedsFFmpeg,
		},
		{
			name:    "mkv without ffmpeg",
			req:     Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1},
			wantErr: ErrFFmpegRequired,
		},
		{
			name:    "dolby vision 5 mkv needs FFmpeg 6.1",
			req:     Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1},
			env:     fakeEnv{have: true, oldFFmpeg: true, streams: dv5("matroska", "webm")},
			wantErr: ErrDolbyVisionFFmpeg,
		},
		{
			name:     "dolby vision 5 mkv remuxes as dvh1",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: dv5("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, _ *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayRemux || e.hlsD.VideoTag != "dvh1" {
					t.Fatalf("mode %s tag %q; want remux dvh1", e.hlsD.Mode, e.hlsD.VideoTag)
				}
			},
		},
		{
			name:     "dolby vision 5 mp4 plays directly with old FFmpeg",
			req:      Request{Media: "/m/movie.mp4", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, oldFFmpeg: true, streams: dv5("mov", "mp4")},
			wantForm: FormDirectFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
		},
		{
			name:     "hdr10 mkv remuxes keeping HDR, retried as SDR",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: hdr10("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayRemux || e.hlsD.HDR != "smpte2084" || !strings.Contains(p.Reason, "keeping HDR") {
					t.Fatalf("decision %+v reason %q; want an HDR remux", e.hlsD, p.Reason)
				}
				retries(t, p, Request{}, true, false)
			},
		},
		{
			name:     "hdr10 mp4 plays directly, retried as SDR",
			req:      Request{Media: "/m/movie.mp4", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: hdr10("mov", "mp4")},
			wantForm: FormDirectFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, _ *fakeEnv) {
				retries(t, p, Request{}, true, false)
			},
		},
		{
			name:     "avi whose late b-frames cannot be copied transcodes",
			req:      Request{Media: "/m/movie.avi", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, lateBFrames: true, streams: h264AAC("avi")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayTranscode || p.Reason != "B-frames in AVI: transcoding" {
					t.Fatalf("decision %+v reason %q; want a transcode", e.hlsD, p.Reason)
				}
				retries(t, p, Request{}, false, false)
			},
		},
		{
			name:     "hdr10 SDR retry tone-maps and is final",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, ForceSDR: true},
			env:      fakeEnv{have: true, hdrEncoder: true, streams: hdr10("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayTranscode || !e.hlsD.ToneMap || e.hlsD.HDR != "" {
					t.Fatalf("decision %+v; want a tone-mapped transcode", e.hlsD)
				}
				retries(t, p, Request{ForceSDR: true}, false, false)
			},
		},
		{
			name:     "hdr10 transcode keeps HDR with an HEVC 10-bit encoder",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, ForceTranscode: true},
			env:      fakeEnv{have: true, hdrEncoder: true, streams: hdr10("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.HDR != "smpte2084" || e.hlsD.VideoTag != "hvc1" {
					t.Fatalf("decision %+v; want HEVC keeping PQ", e.hlsD)
				}
				retries(t, p, Request{ForceTranscode: true}, true, false)
			},
		},
		{
			name:     "hdr10 transcode whose HDR encoder fails says it tone-maps",
			req:      Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, ForceTranscode: true},
			env:      fakeEnv{have: true, hdrEncoder: true, hdrFails: true, streams: hdr10("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, _ *fakeEnv) {
				if !p.Decision.ToneMap || p.Decision.HDR != "" || !strings.Contains(p.Reason, "tone-mapping HDR to SDR") {
					t.Fatalf("decision %+v reason %q; want tone-mapped SDR", p.Decision, p.Reason)
				}
				retries(t, p, Request{ForceTranscode: true}, false, false)
			},
		},
		{
			name:     "hdr10 with srt tone-maps for the webvtt rendition",
			req:      Request{Media: "/m/movie.mkv", SubtitlePath: "/m/movie.srt", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, hdrEncoder: true, streams: hdr10("matroska", "webm")},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: 0, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !e.hlsD.ToneMap || !e.hlsD.WebVTT || e.hlsD.HDR != "" {
					t.Fatalf("decision %+v; want tone-mapped SDR with WebVTT", e.hlsD)
				}
			},
		},
		{
			name:     "mp4 with srt and no ffmpeg still plays",
			req:      Request{Media: "/m/movie.mp4", SubtitlePath: "/m/movie.srt", EmbeddedSubtitle: -1},
			wantForm: FormDirectFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
		},
		{
			name:     "choosing the default audio track keeps direct play",
			req:      Request{Media: "/m/movie.mp4", EmbeddedSubtitle: -1, AudioTrack: 2},
			env:      fakeEnv{have: true, streams: dualAudio},
			wantForm: FormDirectFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
		},
		{
			name:     "image renders a still video",
			req:      Request{Media: "/m/photo.jpg", EmbeddedSubtitle: -1, ImageDuration: 60 * time.Second},
			env:      fakeEnv{have: true, streams: &utils.MediaStreams{Video: &utils.VideoStream{Codec: "mjpeg"}}},
			wantForm: FormFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !p.Image || e.stillDur != 65*time.Second || p.MediaType != "video/mp4" {
					t.Fatalf("image %v still %v mime %q; want image, 65s, video/mp4", p.Image, e.stillDur, p.MediaType)
				}
			},
		},
		{
			name:     "ogg audio file converts to m4a",
			req:      Request{Media: "/m/song.ogg", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: ogg},
			wantForm: FormFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if p.Path != e.audioOut || p.MediaType != "audio/mp4" || p.Duration != 200 {
					t.Fatalf("path %q mime %q duration %v; want %q audio/mp4 200", p.Path, p.MediaType, p.Duration, e.audioOut)
				}
			},
		},
		{
			// Receivers seek raw FLAC by byte estimate: off by seconds, EOF near the end.
			name:     "flac file remuxes to m4a, transcoding if refused",
			req:      Request{Media: "/m/song.flac", EmbeddedSubtitle: -1, SeekSeconds: 30},
			env:      fakeEnv{have: true, streams: flac},
			wantForm: FormFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true, wantStart: 30 * time.Second,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !e.audioCopied || p.Path != e.audioOut || p.MediaType != "audio/mp4" {
					t.Fatalf("copied %v path %q mime %q; want remuxed %q audio/mp4", e.audioCopied, p.Path, p.MediaType, e.audioOut)
				}
				retries(t, p, Request{}, false, true)
			},
		},
		{
			// Receivers guess a header-less MP3's duration from its bitrate:
			// seeks land wrong, items end early. macOS plays no MP3 in MP4.
			name: "mp3 without seek header gets one, transcoding if refused",
			req:  Request{Media: "/m/song.mp3", EmbeddedSubtitle: -1, SeekSeconds: 30},
			env: fakeEnv{have: true, streams: noXing, outStreams: &utils.MediaStreams{FormatNames: []string{"mp3"}, Duration: 190.5,
				Audio: []utils.AudioStream{{Codec: "mp3", Channels: 2, Default: true}}}},
			wantForm: FormFile, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true, wantStart: 30 * time.Second,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !e.audioCopied || p.Path != e.audioOut || filepath.Base(p.Path) != "audio.mp3" || p.MediaType != "audio/mpeg" {
					t.Fatalf("copied %v path %q mime %q; want copied audio.mp3 audio/mpeg", e.audioCopied, p.Path, p.MediaType)
				}
				// The guessed 250 s would override the receiver's duration.
				if p.Duration != 190.5 {
					t.Fatalf("duration = %v, want the copy's 190.5", p.Duration)
				}
				retries(t, p, Request{}, false, true)
			},
		},
		{
			name:     "remote m3u8 streams directly",
			req:      Request{Media: "https://cdn.example/live.m3u8", External: true, Live: true, EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true},
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeStreaming, wantSubTrack: -1, wantLive: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if p.URL != "https://cdn.example/live.m3u8" || len(e.probed) != 0 {
					t.Fatalf("URL %q probed %v; want pass-through without probing", p.URL, e.probed)
				}
			},
		},
		{
			name:     "remote ogg radio relays as live hls",
			req:      Request{Media: "http://radio.example/stream", MediaType: "application/ogg", External: true, Live: true, EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true},
			wantForm: FormLiveHLS, wantPlay: airplay.MediaTypeStreaming, wantSubTrack: -1, wantLive: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.liveURL != "http://radio.example/stream" {
					t.Fatalf("live relay of %q", e.liveURL)
				}
			},
		},
		{
			name:     "remote mp3 radio plays directly as a live file",
			req:      Request{Media: "http://radio.example/stream", MediaType: "audio/mpeg", External: true, Live: true, EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true},
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantLive: true,
		},
		{
			name:     "remote mp4 plays directly as a file",
			req:      Request{Media: "https://media.example/movie.mp4", External: true, EmbeddedSubtitle: -1, SeekSeconds: 10},
			env:      fakeEnv{have: true},
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantStart: 10 * time.Second, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !p.TranscodeFallback || len(e.probed) != 0 {
					t.Fatalf("fallback %v probed %v; want a transcode fallback and no probe", p.TranscodeFallback, e.probed)
				}
			},
		},
		{
			// AirPlay shows subtitles only as an HLS WebVTT rendition.
			name:     "remote mp4 with srt remuxes the url with webvtt",
			req:      Request{Media: "https://media.example/movie.mp4", External: true, SubtitlePath: "/m/movie.srt", EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: mp4},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: 0, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsInput != "https://media.example/movie.mp4" || !e.hlsD.WebVTT || e.hlsOpts.SubsPath != "/m/movie.srt" {
					t.Fatalf("input %v decision %+v subs %q; want WebVTT remux of the URL", e.hlsInput, e.hlsD, e.hlsOpts.SubsPath)
				}
			},
		},
		{
			name:     "remote mp4 with another audio track remuxes the url",
			req:      Request{Media: "https://media.example/movie.mp4", External: true, EmbeddedSubtitle: -1, AudioTrack: 1},
			env:      fakeEnv{have: true, streams: dualAudio},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsD.Mode != utils.AirPlayRemux || e.hlsOpts.AudioTrack != 1 {
					t.Fatalf("mode %s track %d; want remux of track 1", e.hlsD.Mode, e.hlsOpts.AudioTrack)
				}
			},
		},
		{
			name:     "remote mp4 with srt and no ffmpeg says why subtitles are missing",
			req:      Request{Media: "https://media.example/movie.mp4", External: true, SubtitlePath: "/m/movie.srt", EmbeddedSubtitle: -1},
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if !strings.Contains(p.Reason, "subtitles need FFmpeg") {
					t.Fatalf("Reason = %q, want a subtitles need FFmpeg note", p.Reason)
				}
			},
		},
		{
			name:     "remote mkv is probed and remuxed from the url",
			req:      Request{Media: "https://media.example/movie.mkv", External: true, EmbeddedSubtitle: -1},
			env:      fakeEnv{have: true, streams: mkv},
			wantForm: FormHLS, wantPlay: airplay.MediaTypeFile, wantSubTrack: -1, wantSeekable: true,
			check: func(t *testing.T, p *Prepared, e *fakeEnv) {
				if e.hlsInput != "https://media.example/movie.mkv" || e.hlsD.Mode != utils.AirPlayRemux {
					t.Fatalf("input %v mode %s; want remux of the URL", e.hlsInput, e.hlsD.Mode)
				}
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.env
			e.install(t)
			tc.req.WorkDir = t.TempDir()
			p, err := Prepare(context.Background(), tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Prepare() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			t.Cleanup(p.Cleanup)
			if p.Form != tc.wantForm || p.PlayType != tc.wantPlay || p.Start != tc.wantStart ||
				p.SubtitleTrack != tc.wantSubTrack || p.Seekable != tc.wantSeekable || p.Live != tc.wantLive {
				t.Fatalf("Prepare() = form %s play %s start %v subs %d seekable %v live %v; want %s %s %v %d %v %v",
					p.Form, p.PlayType, p.Start, p.SubtitleTrack, p.Seekable, p.Live,
					tc.wantForm, tc.wantPlay, tc.wantStart, tc.wantSubTrack, tc.wantSeekable, tc.wantLive)
			}
			if p.Reason == "" {
				t.Fatalf("Prepare() has no reason")
			}
			if tc.check != nil {
				tc.check(t, p, &e)
			}
			// What the GUI announces before the cast is what the cast does.
			if e.have && e.streams != nil && !tc.req.External && !strings.Contains(tc.req.Media, "://") {
				probed := utils.AirPlayDecisionInput{Streams: e.streams, Ext: filepath.Ext(tc.req.Media), Kind: mediaKind(tc.req, false), LateBFrames: e.lateBFrames}
				if got := Expect(tc.req, probed); got.Mode != p.Decision.Mode || got.AudioCopy != p.Decision.AudioCopy {
					t.Fatalf("Expect() = %s (audio copy %v), Prepare() did %s (%v)", got.Mode, got.AudioCopy, p.Decision.Mode, p.Decision.AudioCopy)
				}
			}
		})
	}
}

// A local file FFmpeg cannot read fails before any load: the receiver
// would only time out and a transcode fails too. Remote media still plays.
func TestPrepareUnreadableMedia(t *testing.T) {
	const torrentPath = "/torrents/abc/garbage.mkv"
	t.Cleanup(mediasource.Register(torrentPath, fakeSource{}))
	unreadable := fmt.Errorf("probe: %w", utils.ErrUnreadableMedia)
	lyrics := &utils.MediaStreams{FormatNames: []string{"lrc"}, Subtitles: []utils.SubtitleStream{{Codec: "text"}}}
	open := func() (io.ReadSeekCloser, error) { return nopSeekCloser{strings.NewReader("x")}, nil }
	tt := []struct {
		name     string
		req      Request
		env      fakeEnv
		wantErr  error
		wantForm Form
	}{
		{name: "local file", req: Request{Media: "/m/garbage.mp4"}, env: fakeEnv{probeErr: unreadable}, wantErr: ErrNotMedia},
		{name: "reader", req: Request{Media: "media.mp4", Open: open}, env: fakeEnv{probeErr: unreadable}, wantErr: ErrNotMedia},
		{name: "no audio or video", req: Request{Media: "/m/garbage.mp4"}, env: fakeEnv{streams: lyrics}, wantErr: ErrNotMedia},
		{name: "no streams", req: Request{Media: "/m/garbage.mp4"}, env: fakeEnv{probeErr: utils.ErrNoMediaStreams}, wantErr: ErrNotMedia},
		{name: "speaker", req: Request{Media: "/m/garbage.mp3", Speaker: true}, env: fakeEnv{probeErr: unreadable}, wantErr: ErrNotMedia},
		{name: "probe timeout still plays", req: Request{Media: "/m/movie.mp4"}, env: fakeEnv{probeErr: context.DeadlineExceeded}, wantForm: FormDirectFile},
		{name: "remote url plays directly", req: Request{Media: "https://media.example/garbage.mkv", External: true}, env: fakeEnv{probeErr: unreadable}, wantForm: FormDirectURL},
		{name: "torrent is not judged", req: Request{Media: torrentPath}, env: fakeEnv{probeErr: unreadable}, wantForm: FormHLS},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.env
			e.have = true
			e.install(t)
			tc.req.EmbeddedSubtitle, tc.req.WorkDir = -1, t.TempDir()
			p, err := Prepare(context.Background(), tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || e.job != nil {
					t.Fatalf("Prepare() error = %v, job %v; want %v and no job", err, e.job != nil, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			t.Cleanup(p.Cleanup)
			if p.Form != tc.wantForm {
				t.Fatalf("Prepare() form = %s, want %s", p.Form, tc.wantForm)
			}
		})
	}
}

type nopSeekCloser struct{ io.ReadSeeker }

func (nopSeekCloser) Close() error { return nil }

func TestPrepareStdin(t *testing.T) {
	tt := []struct {
		name    string
		have    bool
		wantErr error
	}{
		{name: "transcodes as live hls", have: true},
		{name: "without ffmpeg closes the stream", wantErr: ErrFFmpegRequired},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeEnv{have: tc.have}
			e.install(t)
			stdin := &closeRecorder{Reader: strings.NewReader("data")}
			p, err := Prepare(context.Background(), Request{Media: "-", Stdin: stdin, EmbeddedSubtitle: -1, WorkDir: t.TempDir()})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || !stdin.closed {
					t.Fatalf("Prepare() error = %v closed %v; want %v and a closed stream", err, stdin.closed, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			if p.Form != FormHLS || !p.Live || p.Seekable || e.hlsD.Mode != utils.AirPlayTranscode || e.hlsInput != io.Reader(stdin) {
				t.Fatalf("form %s live %v seekable %v mode %s; want live transcode HLS of stdin", p.Form, p.Live, p.Seekable, e.hlsD.Mode)
			}
			p.Cleanup()
			if !stdin.closed {
				t.Fatalf("Cleanup left stdin open")
			}
		})
	}
}

func TestPrepareFailureLeavesNoFiles(t *testing.T) {
	e := fakeEnv{have: true, streams: h264AAC("matroska"), readyErr: utils.ErrHLSNoOutput}
	e.install(t)
	work := t.TempDir()
	_, err := Prepare(context.Background(), Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1, WorkDir: work})
	if !errors.Is(err, utils.ErrHLSNoOutput) {
		t.Fatalf("Prepare() error = %v, want ErrHLSNoOutput", err)
	}
	if !e.job.isClosed() {
		t.Fatalf("failed job left running")
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Fatalf("work dir not cleaned: %v", entries)
	}
}

func TestRegisterServesAndCleanupRemoves(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name     string
		req      Request
		streams  *utils.MediaStreams
		rangeHdr string
		wantCode int
		wantType string
	}{
		{name: "direct file serves ranges", req: Request{Media: media, EmbeddedSubtitle: -1}, streams: h264AAC("mov", "mp4"),
			rangeHdr: "bytes=0-1", wantCode: http.StatusPartialContent, wantType: "video/mp4"},
		{name: "hls serves the master playlist", req: Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1}, streams: h264AAC("matroska"),
			wantCode: http.StatusOK, wantType: "application/vnd.apple.mpegurl"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeEnv{have: true, streams: tc.streams}
			e.install(t)
			work := t.TempDir()
			tc.req.WorkDir = work
			p, err := Prepare(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			srv := httphandlers.NewServer("127.0.0.1:0")
			ts := httptest.NewServer(srv.ServeMediaHandler())
			defer ts.Close()

			u, err := p.Register(srv, ts.URL+"/")
			if err != nil {
				t.Fatalf("Register() error = %v", err)
			}
			get := func() *http.Response {
				req, _ := http.NewRequest(http.MethodGet, u, nil)
				if tc.rangeHdr != "" {
					req.Header.Set("Range", tc.rangeHdr)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("GET %s: %v", u, err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				return resp
			}
			resp := get()
			if resp.StatusCode != tc.wantCode || resp.Header.Get("Content-Type") != tc.wantType {
				t.Fatalf("GET %s = %d %q, want %d %q", u, resp.StatusCode, resp.Header.Get("Content-Type"), tc.wantCode, tc.wantType)
			}

			p.Cleanup()
			p.Cleanup()
			if resp := get(); resp.StatusCode != http.StatusNotFound {
				t.Fatalf("GET after Cleanup = %d, want 404", resp.StatusCode)
			}
			if entries, _ := os.ReadDir(work); len(entries) != 0 {
				t.Fatalf("Cleanup left %v in the work dir", entries)
			}
			if _, err := os.Stat(media); err != nil {
				t.Fatalf("Cleanup touched the source: %v", err)
			}
			if _, err := p.Register(srv, ts.URL); !errors.Is(err, ErrCleanedUp) {
				t.Fatalf("Register after Cleanup error = %v, want ErrCleanedUp", err)
			}
		})
	}
}
