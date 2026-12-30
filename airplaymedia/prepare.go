// Package airplaymedia turns a media request into something an AirPlay
// receiver plays: the source as-is, a remuxed/transcoded HLS job, a
// generated file (still video, AAC audio) or a remote URL. GUI, CLI and
// server mode share it so the decision cannot drift between them.
package airplaymedia

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/workdir"
	"go2tv.app/go2tv/v3/utils"
)

// Form is what Prepare produced.
type Form int

const (
	// FormDirectFile serves the source as-is with Range.
	FormDirectFile Form = iota
	// FormDirectURL hands the receiver a remote URL; nothing is served.
	FormDirectURL
	// FormHLS serves a growing fMP4 EVENT HLS job (remux/transcode).
	FormHLS
	// FormLiveHLS serves live HLS: a radio relay (AAC) or a desktop capture.
	FormLiveHLS
	// FormFile serves a generated file (still video, AAC audio) with Range.
	FormFile
	// FormPCM is speaker audio decoded from a stream nothing serves (stdin);
	// Prepared.PCM opens it.
	FormPCM
)

func (f Form) String() string {
	switch f {
	case FormDirectFile:
		return "direct-file"
	case FormDirectURL:
		return "direct-url"
	case FormHLS:
		return "hls"
	case FormLiveHLS:
		return "live-hls"
	case FormFile:
		return "file"
	case FormPCM:
		return "pcm"
	default:
		return "unknown"
	}
}

const (
	hlsMIME = "application/vnd.apple.mpegurl"
	// stillMinDuration keeps a still on screen when auto-skip is off.
	stillMinDuration = 30 * time.Second
	// stillTail outlasts the auto-skip timer so the receiver never ends first.
	stillTail = 5 * time.Second
)

// Request describes one item to cast.
type Request struct {
	// Media is a local path, a torrent logical path (mediasource) or an
	// http(s) URL. With Open or Stdin it only names the media (extension).
	Media string
	// Open returns a fresh reader per call (Android content://).
	Open func() (io.ReadSeekCloser, error)
	// Stdin is an unseekable stream (CLI "-"). It is always transcoded to
	// HLS and Prepare owns it: it is closed on failure and by Cleanup.
	Stdin io.ReadCloser
	// MediaType is the MIME type when known (URL Content-Type).
	MediaType string
	// Kind is a mediamodel.MediaKind ("video", "audio", "image"); empty infers.
	Kind string
	// External marks Media as a remote URL (http(s) URLs are detected too).
	External bool
	// Live marks an endless stream (radio): no seek, no duration.
	Live bool
	// SubtitlePath is an external srt/vtt/ass file; it wins over EmbeddedSubtitle.
	SubtitlePath string
	// EmbeddedSubtitle is the zero-based embedded subtitle track, -1 for none.
	EmbeddedSubtitle int
	// BurnSubtitles renders the subtitle into the video (transcode).
	BurnSubtitles  bool
	ForceTranscode bool
	// ForceSDR transcodes HDR video tone-mapped to SDR (Prepared.Retry).
	ForceSDR     bool
	SubtitleSize utils.SubtitleSize
	// AudioTrack is the one-based audio track override, 0 = default.
	AudioTrack  int
	SeekSeconds int
	// FFmpegPath is empty for the platform default.
	FFmpegPath string
	// WorkDir holds generated output in a per-item subdir; empty =
	// DefaultWorkRoot().
	WorkDir string
	// TorrentSource burns the torrent's first embedded text track when no
	// other subtitle is chosen and BurnSubtitles is set
	// (castsubtitles.TorrentSource).
	TorrentSource mediasource.Source
	// ImageDuration is the auto-skip interval of images, 0 when off.
	ImageDuration time.Duration
	// OnTitle receives ICY titles of relayed (live HLS) stations.
	OnTitle func(string)
	// Country is the station's ISO 3166 code, if known.
	Country string
	// LogOutput receives FFmpeg and pipeline logs.
	LogOutput io.Writer
	// Speaker prepares for an AirPlay speaker: the source is served or
	// passed as-is for the client to decode with FFmpeg (no remux,
	// transcode or subtitles). Images and media with a video stream fail
	// with ErrSpeakerAudioOnly.
	Speaker bool
}

// Job is the running HLS producer of FormHLS and FormLiveHLS
// (*utils.HLSJob).
type Job interface {
	Dir() string
	// Playlist is the playlist to queue inside Dir.
	Playlist() string
	// HDR reports HDR output.
	HDR() bool
	Ready(ctx context.Context) error
	Done() <-chan struct{}
	Err() error
	Complete() bool
	Subtitles() bool
	Origin() float64
	Close() error
}

// JobRunning reports an HLS job still producing the item.
func (p *Prepared) JobRunning() bool {
	if p.Job == nil {
		return false
	}
	select {
	case <-p.Job.Done():
		return false
	default:
		return true
	}
}

// Transcoded reports media re-encoded while it plays
// (airplaycast.LoadRequest.Transcoded).
func (p *Prepared) Transcoded() bool {
	return (p.Form == FormHLS || p.Form == FormLiveHLS) && p.Decision.Mode == utils.AirPlayTranscode
}

// Retry returns req changed to retry p after the receiver never started it
// (airplay.ErrCouldNotPlay): tone-mapped to SDR for HDR output, else
// transcoded. ok is false when no retry can help.
func (p *Prepared) Retry(req Request) (retry Request, ok bool) {
	switch {
	case p.SDRFallback:
		req.ForceSDR = true
	case p.TranscodeFallback:
		req.ForceTranscode = true
	default:
		return req, false
	}
	return req, true
}

// LoadRequest is how to load p once Register returned mediaURL.
func (p *Prepared) LoadRequest(mediaURL string) airplaycast.LoadRequest {
	return airplaycast.LoadRequest{
		URL:           mediaURL,
		MediaType:     p.PlayType,
		Start:         p.Start,
		Live:          p.Live,
		Image:         p.Image,
		SubtitleTrack: p.SubtitleTrack,
		Transcoded:    p.Transcoded(),
		Duration:      time.Duration(p.Duration * float64(time.Second)),
		AudioTrack:    p.AudioTrack,
		PCM:           p.PCM,
	}
}

// Prepared is media ready to Register and queue.
type Prepared struct {
	Decision utils.AirPlayDecision
	Form     Form
	// Path is the served file of FormDirectFile (path or torrent logical
	// path; empty for Open readers) and FormFile.
	Path string
	// URL is the remote URL of FormDirectURL; Register returns served URLs.
	URL string
	// Job is the HLS producer of FormHLS and FormLiveHLS.
	Job Job
	// MediaType is the MIME type of what is queued.
	MediaType string
	PlayType  airplay.MediaType
	// Start is the receiver start position: SeekSeconds for direct play,
	// the seek past Offset for an HLS copy starting at an earlier keyframe.
	Start time.Duration
	// Offset is the source time in seconds at receiver position 0: HLS
	// restarts begin at the keyframe FFmpeg lands on, not at SeekSeconds.
	Offset float64
	// Duration is the source duration in seconds (ffprobe), 0 if unknown.
	// The receiver reports 0 while an EVENT playlist grows.
	Duration float64
	Seekable bool
	Image    bool
	Live     bool
	// SubtitleTrack is the HLS subtitle rendition to select
	// (airplay.Session.SelectSubtitle), -1 for none.
	SubtitleTrack int
	// TranscodeFallback: a refused start (airplay.ErrCouldNotPlay) may retry
	// with Request.ForceTranscode.
	TranscodeFallback bool
	// SDRFallback: the output keeps HDR, so a refused start may retry
	// tone-mapped to SDR (Request.ForceSDR). It wins over TranscodeFallback.
	SDRFallback bool
	// Reason is a short user-facing explanation of the decision.
	Reason string
	// Speaker marks media prepared for an AirPlay speaker
	// (Request.Speaker); AudioTrack is then the one-based track to decode.
	Speaker    bool
	AudioTrack int
	// PCM opens FormPCM audio once (airplaycast.LoadRequest.PCM).
	PCM airplaycast.PCMOpener

	open     func() (io.ReadSeekCloser, error)
	ext      string
	workRoot string

	mu  sync.Mutex
	dir string
	// removeDir deletes dir, marked live for stale sweeps of other
	// processes until then.
	removeDir func()
	temps     []string
	stdin     io.Closer // FormPCM's source, until Cleanup
	srv       *httphandlers.HTTPserver
	route     string
	hls       bool
	cleaned   bool
	once      sync.Once
}

// LiveHLS wraps a live HLS producer the caller started (desktop capture) as
// FormLiveHLS: transcoded, endless, not seekable. Cleanup closes job.
func LiveHLS(job Job, reason string) *Prepared {
	return &Prepared{
		Decision:      utils.AirPlayDecision{Mode: utils.AirPlayTranscode, Reason: reason},
		Form:          FormLiveHLS,
		Job:           job,
		MediaType:     hlsMIME,
		PlayType:      airplay.MediaTypeStreaming,
		Live:          true,
		SubtitleTrack: -1,
		Reason:        reason,
	}
}

// Test seams.
var (
	findFFmpeg = func(ctx context.Context, preferred string) (string, bool) {
		ffmpeg, err := utils.ResolveFFmpegPath(preferred)
		if err != nil || utils.CheckFFmpegContext(ctx, ffmpeg) != nil {
			return "", false
		}
		return ffmpeg, true
	}
	// keepsDolbyVision reports whether ffmpeg writes dvh1 and dvcC into HLS.
	keepsDolbyVision = func(ctx context.Context, ffmpeg string) bool {
		return utils.FFmpegAtLeast(ctx, ffmpeg, 6, 1)
	}
	hdrEncoder  = utils.AirPlayHDREncoderAvailable
	checkCopy   = utils.AirPlayCheckCopy
	probe       = utils.GetMediaStreamsContext
	probeReader = utils.GetMediaStreamsReaderContext
	// streamCopyDuration and streamCopyDurationReader measure a local file
	// whose probed duration was a bitrate guess.
	streamCopyDuration       = utils.StreamCopyDuration
	streamCopyDurationReader = utils.StreamCopyDurationReader
	startHLS                 = func(ctx context.Context, input any, opts *utils.TranscodeOptions, d utils.AirPlayDecision, dir string) (Job, error) {
		j, err := utils.StartAirPlayHLS(ctx, input, opts, d, dir)
		if err != nil {
			return nil, err
		}
		return j, nil
	}
	startLiveHLS = func(ctx context.Context, ffmpeg string, src utils.RemoteAudio, dir string, logger *slog.Logger) (Job, error) {
		j, err := utils.StartAirPlayLiveAudioHLS(ctx, ffmpeg, src, dir, logger)
		if err != nil {
			return nil, err
		}
		return j, nil
	}
	renderStill      = utils.RenderStillVideo
	transcodeAudio   = utils.TranscodeAudioFile
	remuxAudio       = utils.RemuxAudioFile
	remuxMP3         = utils.RemuxMP3File
	openPCM          = utils.OpenAudioPCM
	extractSub       = utils.ExtractSubContext
	extractSubReader = utils.ExtractSubReaderContext
	burnSubtitle     = utils.EmbeddedSubtitleForBurnContext
)

type builder struct {
	ctx    context.Context
	req    Request
	p      *Prepared
	ffmpeg string
	have   bool
	remote bool
	kind   string
	opts   *utils.TranscodeOptions
	// stdinTaken: a started job owns Stdin.
	stdinTaken bool
}

// Prepare probes, decides and produces req. ctx bounds startup only: an HLS
// job keeps running until Cleanup. On error everything is cleaned up.
func Prepare(ctx context.Context, req Request) (*Prepared, error) {
	if req.Media == "" && req.Open == nil && req.Stdin == nil {
		return nil, fmt.Errorf("Prepare: %w", ErrNoMedia)
	}
	p := &Prepared{SubtitleTrack: -1, open: req.Open, workRoot: req.WorkDir}
	b := &builder{ctx: ctx, req: req, p: p}
	b.remote = req.Open == nil && req.Stdin == nil && (req.External || isHTTPURL(req.Media))
	b.ffmpeg, b.have = findFFmpeg(ctx, req.FFmpegPath)
	b.kind = mediaKind(req, b.remote)
	b.opts = &utils.TranscodeOptions{
		FFmpegPath:   b.ffmpeg,
		SubtitleSize: req.SubtitleSize,
		LogOutput:    req.LogOutput,
	}
	err := ctx.Err()
	switch {
	case err != nil:
	case req.Speaker:
		err = b.speaker()
	default:
		err = b.run()
	}
	if err != nil {
		if req.Stdin != nil && !b.stdinTaken {
			_ = req.Stdin.Close()
		}
		p.Cleanup()
		return nil, fmt.Errorf("Prepare: %w", err)
	}
	return p, nil
}

// Expect is the decision Prepare would make for req on local media. in is what
// a probe told of that media: Streams, Ext, Kind and LateBFrames; req fills in
// the rest. It runs nothing, so it takes chosen subtitles to be usable.
func Expect(req Request, in utils.AirPlayDecisionInput) utils.AirPlayDecision {
	in.AudioTrack = audioOverride(in.Streams, req.AudioTrack)
	in.ForceTranscode, in.ForceSDR, in.Burn = req.ForceTranscode, req.ForceSDR, req.BurnSubtitles
	switch n := req.EmbeddedSubtitle; {
	case req.SubtitlePath != "":
		in.Subtitle = utils.AirPlaySubtitleText
	case n >= 0:
		if in.Streams == nil || n >= len(in.Streams.Subtitles) {
			break
		}
		in.Subtitle = utils.AirPlaySubtitleText
		if in.Streams.Subtitles[n].Bitmap {
			in.Subtitle = utils.AirPlaySubtitleBitmap
		}
		if _, torrent := mediasource.Lookup(req.Media); torrent {
			in.Burn = true // extracting would download it all
		}
	case req.TorrentSource != nil && req.BurnSubtitles && hasTextSubtitle(in.Streams):
		in.Subtitle = utils.AirPlaySubtitleText
	}
	return utils.AirPlayDecide(in)
}

func (b *builder) run() error {
	switch {
	case b.req.Stdin != nil:
		return b.stdin()
	case b.remote:
		done, err := b.external()
		if done || err != nil {
			return err
		}
	}
	return b.local()
}

// speakerReason is the Reason of speaker media.
const speakerReason = "AirPlay speaker: streaming audio"

// speaker prepares audio the client decodes with FFmpeg: stdin as FormPCM,
// everything else served (FormDirectFile) or passed (FormDirectURL) as-is.
func (b *builder) speaker() error {
	req, p := b.req, b.p
	// Unprobed (stdin, live) keeps the choice; probed drops a bad one below.
	p.Speaker, p.AudioTrack = true, audioOverride(nil, req.AudioTrack)
	// MIME type and extension name the container, not its streams (WMA,
	// MKA, MP3 in MP4): the probe below refuses only real video.
	video := b.kind == string(mediamodel.MediaKindVideo) && req.Stdin == nil
	switch {
	case !b.have:
		return ErrSpeakerNeedsFFmpeg
	case b.kind == string(mediamodel.MediaKindImage), video && req.Live:
		return ErrSpeakerAudioOnly
	}
	p.Decision = utils.AirPlayDecision{Mode: utils.AirPlayDirect, Reason: speakerReason}
	p.Reason = speakerReason
	p.PlayType = airplay.MediaTypeFile
	switch {
	case req.Stdin != nil:
		// Read once, from the start: piped input cannot seek.
		b.stdinTaken = true
		p.Form, p.Live, p.stdin = FormPCM, true, req.Stdin
		var once sync.Once
		p.PCM = func(context.Context, time.Duration) (io.ReadCloser, error) {
			err := airplay.ErrNotSeekable
			var src io.ReadCloser
			once.Do(func() {
				src, err = openPCM(req.Stdin, &utils.TranscodeOptions{FFmpegPath: b.ffmpeg, AudioTrack: p.AudioTrack}), nil
			})
			return src, err
		}
		return nil
	case b.remote:
		p.Form, p.URL, p.MediaType = FormDirectURL, req.Media, req.MediaType
		p.Live, p.Seekable = req.Live, !req.Live
		if req.Live && req.OnTitle != nil {
			// Decoding through the radio proxy reports ICY titles; clients
			// that only get the URL (server mode) relay the station.
			station := utils.RemoteAudio{URL: req.Media, OnTitle: req.OnTitle, Country: req.Country}
			p.PCM = func(context.Context, time.Duration) (io.ReadCloser, error) {
				return openPCM(station, &utils.TranscodeOptions{FFmpegPath: b.ffmpeg, AudioTrack: p.AudioTrack}), nil
			}
		}
	default:
		p.ext = strings.ToLower(path.Ext(req.Media))
		p.Form, p.Seekable = FormDirectFile, true
		if req.Open == nil {
			p.Path = req.Media
		}
		p.MediaType = directMIME(p.ext, req.MediaType)
	}
	if p.Live {
		return nil
	}
	p.Start = seconds(req.SeekSeconds)
	streams, err := b.probe()
	switch {
	case err != nil:
		return err
	case video && (streams == nil || streams.Video != nil):
		// Unprobed video stays refused; cover art is no video stream.
		return ErrSpeakerAudioOnly
	case streams != nil:
		p.Duration = streams.Duration
		p.AudioTrack = audioOverride(streams, req.AudioTrack)
		if streams.DurationEstimated && !b.remote {
			// A bitrate guess (MP3 without Xing) ends the timeline and
			// clamps seeks early; the packets give the real end.
			if d, err := b.copyDuration(); err == nil && d > 0 {
				p.Duration = d
			}
		}
	}
	return nil
}

// external applies ExternalURLPolicy; done=false continues with probing.
func (b *builder) external() (bool, error) {
	req := b.req
	pol := ExternalURLPolicy(req.Media, req.MediaType, req.Live, b.have)
	switch {
	case b.kind == string(mediamodel.MediaKindImage):
		return false, nil
	case pol.Form == FormLiveHLS:
		return true, b.liveHLS(pol)
	case pol.Probe, req.ForceTranscode && pol.Transcodable:
		return false, nil
	case wantsTracks(req) && pol.Transcodable:
		// Only HLS shows subtitles or another audio track: probe and remux.
		return false, nil
	}
	b.directURL(pol)
	if wantsSubtitles(req) {
		b.p.Reason += " (" + subtitleDropNote(pol, b.have) + ")"
	}
	return true, nil
}

// wantsSubtitles reports a user-chosen subtitle.
func wantsSubtitles(req Request) bool {
	return req.SubtitlePath != "" || req.EmbeddedSubtitle >= 0
}

// wantsTracks reports choices direct play would drop.
func wantsTracks(req Request) bool {
	return wantsSubtitles(req) || req.AudioTrack > 0
}

func subtitleDropNote(pol URLPolicy, haveFFmpeg bool) string {
	if !haveFFmpeg && !pol.Live && pol.PlayType != airplay.MediaTypeStreaming {
		return "subtitles need FFmpeg"
	}
	return "subtitles unsupported for this stream"
}

func (b *builder) directURL(pol URLPolicy) {
	p := b.p
	p.Decision = utils.AirPlayDecision{Mode: utils.AirPlayDirect, Reason: pol.Reason}
	p.Form = FormDirectURL
	p.URL = b.req.Media
	p.MediaType = b.req.MediaType
	p.PlayType = pol.PlayType
	p.Live = pol.Live
	p.Seekable = pol.Seekable
	p.TranscodeFallback = pol.Transcodable && !b.req.ForceTranscode
	p.Reason = pol.Reason
	if pol.Seekable {
		p.Start = seconds(b.req.SeekSeconds)
	}
}

func (b *builder) liveHLS(pol URLPolicy) error {
	p := b.p
	dir, err := p.workDir()
	if err != nil {
		return err
	}
	job, err := startLiveHLS(b.ctx, b.ffmpeg, utils.RemoteAudio{URL: b.req.Media, OnTitle: b.req.OnTitle, Country: b.req.Country}, filepath.Join(dir, "hls"), b.opts.Log())
	if err != nil {
		return err
	}
	p.Job = job
	if err := job.Ready(b.ctx); err != nil {
		return err
	}
	p.Decision = utils.AirPlayDecision{Mode: utils.AirPlayTranscode, AudioCodec: "aac", Reason: pol.Reason}
	p.Form = FormLiveHLS
	p.MediaType = hlsMIME
	p.PlayType = airplay.MediaTypeStreaming
	p.Live = true
	p.Reason = pol.Reason
	return nil
}

// stdin transcodes an unseekable stream; it cannot be probed or seeked.
func (b *builder) stdin() error {
	if !b.have {
		return ErrFFmpegRequired
	}
	in := utils.AirPlayDecisionInput{Ext: path.Ext(b.req.Media), Kind: string(mediamodel.MediaKindVideo), ForceTranscode: true}
	if b.req.SubtitlePath != "" {
		b.opts.SubsPath = b.req.SubtitlePath
		in.Subtitle, in.Burn = utils.AirPlaySubtitleText, b.req.BurnSubtitles
	}
	d := utils.AirPlayDecide(in)
	b.p.Live = true
	return b.startHLS(d, b.req.Stdin)
}

// local runs the decision table on a local, torrent, reader or probed
// remote source.
func (b *builder) local() error {
	req, p := b.req, b.p
	p.ext = strings.ToLower(path.Ext(req.Media))
	if b.remote {
		p.ext = urlExt(req.Media)
	}
	streams, err := b.probe()
	if err != nil {
		return err
	}
	if b.remote && streams == nil && b.kind != string(mediamodel.MediaKindImage) {
		// FFmpeg cannot read it either: let the receiver try.
		b.directURL(ExternalURLPolicy(req.Media, req.MediaType, req.Live, false))
		if wantsSubtitles(req) {
			p.Reason += " (subtitles unavailable)"
		}
		return nil
	}

	in := utils.AirPlayDecisionInput{
		Streams:        streams,
		Ext:            p.ext,
		Kind:           b.kind,
		AudioTrack:     audioOverride(streams, req.AudioTrack),
		ForceTranscode: req.ForceTranscode,
		ForceSDR:       req.ForceSDR,
	}
	note, err := b.subtitles(streams, &in)
	if err != nil {
		return err
	}
	d := utils.AirPlayDecide(in)
	if d.ToneMap && !req.ForceSDR && b.have && hdrEncoder(b.ffmpeg) {
		// Probed only now: most HDR plays directly or remuxes.
		in.HDREncoder = true
		d = utils.AirPlayDecide(in)
	}
	if d.DecodeLead > 0 && b.have {
		input, err := b.input()
		if err != nil {
			return err
		}
		d = checkCopy(b.ctx, b.ffmpeg, input, in, d)
		if c, ok := input.(io.Closer); ok {
			_ = c.Close()
		}
		if err := b.ctx.Err(); err != nil {
			return err
		}
	}
	hdr := streams != nil && streams.Video.HDR()
	if d.NeedsFFmpeg() && !b.have {
		if d.Mode == utils.AirPlayStill {
			return ErrImageNeedsFFmpeg
		}
		return ErrFFmpegRequired
	}
	if d.VideoTag == "dvh1" && d.NeedsFFmpeg() && !keepsDolbyVision(b.ctx, b.ffmpeg) {
		return ErrDolbyVisionFFmpeg
	}
	p.Decision = d
	p.Reason = d.Reason
	if note != "" {
		p.Reason += " (" + note + ")"
	}
	if streams != nil {
		p.Duration = streams.Duration
	}
	p.TranscodeFallback = b.have && !req.ForceTranscode &&
		(d.Mode == utils.AirPlayDirect || d.Mode == utils.AirPlayRemux ||
			d.Mode == utils.AirPlayAudioFile && d.AudioCopy)
	// Direct HDR plays on macOS; were it refused, SDR is the safer retry.
	p.SDRFallback = b.have && hdr && !d.ToneMap &&
		(d.Mode == utils.AirPlayDirect || d.Mode == utils.AirPlayRemux || d.Mode == utils.AirPlayTranscode)

	switch d.Mode {
	case utils.AirPlayDirect:
		b.direct()
		return nil
	case utils.AirPlayRemux, utils.AirPlayTranscode:
		b.opts.SeekSeconds = utils.AirPlayHLSSeek(req.SeekSeconds, p.Duration)
		b.opts.AudioTrack = in.AudioTrack
		input, err := b.input()
		if err != nil {
			return err
		}
		return b.startHLS(d, input)
	case utils.AirPlayAudioFile:
		name, mimeType, write := "audio.m4a", "audio/mp4", transcodeAudio
		switch {
		case d.AudioCopy && d.AudioCodec == "mp3":
			name, mimeType, write = "audio.mp3", "audio/mpeg", remuxMP3
		case d.AudioCopy:
			write = remuxAudio
		}
		if err := b.generate(name, mimeType, func(input any, out string) error {
			return write(b.ctx, b.ffmpeg, input, d.AudioTrack, out)
		}); err != nil {
			return err
		}
		if streams != nil && streams.DurationEstimated {
			// The source duration was a bitrate guess; the copy's header has
			// the frame count. Status shows this duration over the receiver's.
			if out, err := probe(b.ctx, b.ffmpeg, p.Path); err == nil && out.Duration > 0 {
				p.Duration = out.Duration
			}
		}
		return nil
	case utils.AirPlayStill:
		dur := max(req.ImageDuration+stillTail, stillMinDuration)
		if err := b.generate("still.mp4", "video/mp4", func(input any, out string) error {
			return renderStill(b.ctx, b.ffmpeg, input, dur, out)
		}); err != nil {
			return err
		}
		p.Image = true
		p.Seekable = false
		p.Start = 0
		p.Duration = dur.Seconds()
		p.TranscodeFallback = false
		return nil
	default:
		return fmt.Errorf("unexpected AirPlay mode %s", d.Mode)
	}
}

// probe returns nil streams when FFmpeg is missing or the probe failed, and
// ErrNotMedia when an own source has no audio or video FFmpeg can read.
func (b *builder) probe() (*utils.MediaStreams, error) {
	if !b.have {
		return nil, nil
	}
	var streams *utils.MediaStreams
	var err error
	switch {
	case b.req.Open != nil:
		var r io.ReadSeekCloser
		if r, err = b.req.Open(); err != nil {
			return nil, fmt.Errorf("open media: %w", err)
		}
		streams, err = probeReader(b.ctx, b.ffmpeg, r)
		_ = r.Close()
	default:
		streams, err = probe(b.ctx, b.ffmpeg, b.req.Media)
	}
	if ctxErr := b.ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	noMedia := err == nil && streams != nil && streams.Video == nil && len(streams.Audio) == 0
	switch {
	case (noMedia || errors.Is(err, utils.ErrUnreadableMedia) || errors.Is(err, utils.ErrNoMediaStreams)) && b.ownSource():
		// The receiver would only time out, and a transcode fails too.
		b.opts.Log().WarnContext(b.ctx, "airplay media unreadable", "function", "Prepare", "error", err)
		return nil, ErrNotMedia
	case err != nil:
		// Remote and torrent probes also fail on the network: let the
		// receiver try.
		b.opts.Log().WarnContext(b.ctx, "airplay media probe failed", "function", "Prepare", "error", err)
		return nil, nil
	}
	return streams, nil
}

// copyDuration measures the local source by stream copy; a reader that is
// no local file (a torrent) fails rather than being read to the end.
func (b *builder) copyDuration() (float64, error) {
	if b.req.Open == nil {
		return streamCopyDuration(b.ctx, b.ffmpeg, b.req.Media)
	}
	r, err := b.req.Open()
	if err != nil {
		return 0, fmt.Errorf("open media: %w", err)
	}
	defer r.Close()
	return streamCopyDurationReader(b.ctx, b.ffmpeg, r)
}

// ownSource reports a local file or reader: FFmpeg failing to read it
// rules out every form.
func (b *builder) ownSource() bool {
	if b.remote || b.req.Stdin != nil {
		return false
	}
	_, torrent := mediasource.Lookup(b.req.Media)
	return !torrent
}

// subtitles fills the subtitle need of in. note explains a dropped subtitle.
func (b *builder) subtitles(s *utils.MediaStreams, in *utils.AirPlayDecisionInput) (note string, err error) {
	req := b.req
	switch {
	case !wantsSubtitles(req) && req.TorrentSource == nil:
		return "", nil
	case !b.have:
		if wantsSubtitles(req) {
			return "subtitles need FFmpeg", nil
		}
		return "", nil
	}
	in.Burn = req.BurnSubtitles
	switch {
	case req.SubtitlePath != "":
		b.opts.SubsPath = req.SubtitlePath
		in.Subtitle = utils.AirPlaySubtitleText
	case req.EmbeddedSubtitle >= 0:
		return b.embeddedSubtitle(s, in)
	case req.BurnSubtitles && hasTextSubtitle(s):
		// Automatic torrent captions burn only: extracting would download
		// it all, and burning unasked would turn a remux into a transcode.
		b.opts.TorrentSource = req.TorrentSource
		in.Subtitle, in.Burn = utils.AirPlaySubtitleText, true
	}
	return "", nil
}

func (b *builder) embeddedSubtitle(s *utils.MediaStreams, in *utils.AirPlayDecisionInput) (string, error) {
	req := b.req
	n := req.EmbeddedSubtitle
	if s != nil && n >= len(s.Subtitles) {
		return "subtitle track not found", nil
	}
	bitmap := s != nil && s.Subtitles[n].Bitmap
	if req.Open != nil {
		if bitmap {
			return "image-based subtitles unsupported here", nil
		}
		return b.extractReaderSubtitle(n, in)
	}
	_, torrent := mediasource.Lookup(req.Media)
	if torrent || bitmap || req.BurnSubtitles {
		// Burning renders from the container: no extraction, typesetting kept.
		ok, err := b.burnEmbedded(n, in)
		switch {
		case err != nil || ok:
			return "", err
		case torrent || bitmap:
			return "subtitle track unavailable", nil
		}
	}
	subs, err := extractSub(b.ctx, b.ffmpeg, n, req.Media)
	switch {
	case b.ctx.Err() != nil:
		if subs != "" {
			_ = os.Remove(subs)
		}
		return "", b.ctx.Err()
	case errors.Is(err, utils.ErrBitmapSubtitles):
		ok, err := b.burnEmbedded(n, in)
		if err != nil || ok {
			return "", err
		}
		return "subtitle track unavailable", nil
	case err != nil:
		b.opts.Log().WarnContext(b.ctx, "airplay subtitle extraction failed", "function", "Prepare", "track", n, "error", err)
		return "subtitles unavailable", nil
	}
	b.p.addTemp(subs)
	b.opts.SubsPath = subs
	in.Subtitle = utils.AirPlaySubtitleText
	return "", nil
}

// burnEmbedded selects track n for burn-in; ok=false when it cannot be.
func (b *builder) burnEmbedded(n int, in *utils.AirPlayDecisionInput) (bool, error) {
	es, err := burnSubtitle(b.ctx, b.ffmpeg, mediasource.Input(b.req.Media), n)
	if ctxErr := b.ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if err != nil || es == nil {
		b.opts.Log().WarnContext(b.ctx, "airplay subtitle burn-in unavailable", "function", "Prepare", "track", n, "error", err)
		return false, nil
	}
	b.opts.EmbeddedSubtitle = es
	in.Subtitle, in.Burn = utils.AirPlaySubtitleText, true
	if es.Bitmap {
		in.Subtitle = utils.AirPlaySubtitleBitmap
	}
	return true, nil
}

func (b *builder) extractReaderSubtitle(n int, in *utils.AirPlayDecisionInput) (string, error) {
	dir, err := b.p.workDir()
	if err != nil {
		return "", err
	}
	r, err := b.req.Open()
	if err != nil {
		return "", fmt.Errorf("open media: %w", err)
	}
	defer r.Close()
	subs := filepath.Join(dir, "embedded.srt")
	f, err := os.Create(subs)
	if err != nil {
		return "", fmt.Errorf("create subtitle file: %w", err)
	}
	err = extractSubReader(b.ctx, b.ffmpeg, n, r, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	switch {
	case b.ctx.Err() != nil:
		return "", b.ctx.Err()
	case err != nil:
		b.opts.Log().WarnContext(b.ctx, "airplay subtitle extraction failed", "function", "Prepare", "track", n, "error", err)
		return "subtitles unavailable", nil
	}
	b.opts.SubsPath = subs
	in.Subtitle = utils.AirPlaySubtitleText
	return "", nil
}

func (b *builder) direct() {
	req, p := b.req, b.p
	p.PlayType = airplay.MediaTypeFile
	p.Start = seconds(req.SeekSeconds)
	p.Seekable = true
	if b.remote {
		p.Form = FormDirectURL
		p.URL = req.Media
		p.MediaType = req.MediaType
		return
	}
	p.Form = FormDirectFile
	if req.Open == nil {
		p.Path = req.Media
	}
	p.MediaType = directMIME(p.ext, req.MediaType)
}

// input is the producer input: a fresh reader for Open, else Media.
func (b *builder) input() (any, error) {
	if b.req.Open == nil {
		return b.req.Media, nil
	}
	r, err := b.req.Open()
	if err != nil {
		return nil, fmt.Errorf("open media: %w", err)
	}
	return r, nil
}

// startHLS runs d into the work dir and waits for the first segment. A
// started job owns an io.Closer input.
func (b *builder) startHLS(d utils.AirPlayDecision, input any) error {
	p := b.p
	closeInput := func() {
		if c, ok := input.(io.Closer); ok {
			_ = c.Close()
		}
	}
	dir, err := p.workDir()
	if err != nil {
		closeInput()
		return err
	}
	job, err := startHLS(b.ctx, input, b.opts, d, filepath.Join(dir, "hls"))
	if err != nil {
		closeInput()
		return err
	}
	b.stdinTaken = true
	p.Job = job
	if err := job.Ready(b.ctx); err != nil {
		return err
	}
	if d.HDR != "" && !job.HDR() {
		// The HDR encoder failed to start: the job tone-mapped instead.
		sdr := d.SDR()
		p.Reason = strings.Replace(p.Reason, d.Reason, sdr.Reason, 1)
		d, p.SDRFallback = sdr, false
	}
	p.Decision = d
	p.Reason = cmp.Or(p.Reason, d.Reason)
	p.Form = FormHLS
	p.MediaType = hlsMIME
	p.PlayType = airplay.MediaTypeFile
	p.Offset = job.Origin()
	if skip := math.Round(float64(b.opts.SeekSeconds) - p.Offset); skip > 0 && !p.Live {
		// A copy starts at the keyframe before the seek: start the receiver
		// at the target inside the first segment instead of replaying a GOP.
		// Whole receiver seconds, like native seeks: WebVTT cues are split
		// on them (macOS hides a cue already running at the start).
		p.Start = time.Duration(skip) * time.Second
	}
	p.Seekable = !p.Live
	if job.Subtitles() {
		p.SubtitleTrack = 0
	}
	return nil
}

// generate writes a finite output (still video, AAC audio) and serves it.
func (b *builder) generate(name, mimeType string, produce func(input any, out string) error) error {
	p := b.p
	dir, err := p.workDir()
	if err != nil {
		return err
	}
	input, err := b.input()
	if err != nil {
		return err
	}
	if c, ok := input.(io.Closer); ok {
		defer c.Close()
	}
	out := filepath.Join(dir, name)
	if err := produce(input, out); err != nil {
		return err
	}
	p.Form = FormFile
	p.Path = out
	p.open = nil
	p.ext = filepath.Ext(name)
	p.MediaType = mimeType
	p.PlayType = airplay.MediaTypeFile
	p.Start = seconds(b.req.SeekSeconds)
	p.Seekable = true
	return nil
}

// workDir creates the per-item output dir on first use.
func (p *Prepared) workDir() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dir != "" {
		return p.dir, nil
	}
	root := p.workRoot
	if root == "" {
		root = DefaultWorkRoot()
	}
	dir, remove, err := workdir.New(root, workDirPrefix)
	if err != nil {
		return "", fmt.Errorf("work dir: %w", err)
	}
	p.dir, p.removeDir = dir, remove
	return dir, nil
}

func (p *Prepared) addTemp(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.temps = append(p.temps, path)
}

// Cleanup unregisters the media, stops the HLS job and removes generated
// files. Idempotent and safe for concurrent use.
func (p *Prepared) Cleanup() {
	p.once.Do(func() {
		p.mu.Lock()
		p.cleaned = true
		srv, route, hls := p.srv, p.route, p.hls
		p.srv, p.route = nil, ""
		temps, removeDir, stdin := p.temps, p.removeDir, p.stdin
		p.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		// Routes first: in-flight reads must release files before removal.
		unregister(srv, route, hls)
		if p.Job != nil {
			_ = p.Job.Close()
		}
		for _, t := range temps {
			_ = os.Remove(t)
		}
		if removeDir != nil {
			removeDir()
		}
	})
}

func mediaKind(req Request, remote bool) string {
	if req.Kind != "" {
		return req.Kind
	}
	mediaType := strings.ToLower(req.MediaType)
	switch {
	case strings.HasPrefix(mediaType, "image/"):
		return string(mediamodel.MediaKindImage)
	case strings.HasPrefix(mediaType, "audio/"):
		return string(mediamodel.MediaKindAudio)
	case strings.HasPrefix(mediaType, "video/"):
		return string(mediamodel.MediaKindVideo)
	}
	ext := path.Ext(req.Media)
	if remote {
		ext = urlExt(req.Media)
	}
	if utils.AirPlayImageExt(ext) {
		// Wider than mediamodel's images: GIF, WebP and BMP too.
		return string(mediamodel.MediaKindImage)
	}
	return string(mediamodel.KindForPath("x" + ext))
}

// audioOverride drops an override naming the stream that plays anyway, so
// choosing the default track keeps direct play.
func audioOverride(s *utils.MediaStreams, track int) int {
	if track <= 0 {
		return 0
	}
	if s == nil {
		return track
	}
	if track > len(s.Audio) {
		return 0
	}
	def := 1
	for i, a := range s.Audio {
		if a.Default {
			def = i + 1
			break
		}
	}
	if track == def {
		return 0
	}
	return track
}

func hasTextSubtitle(s *utils.MediaStreams) bool {
	if s == nil {
		return false
	}
	for _, sub := range s.Subtitles {
		if !sub.Bitmap {
			return true
		}
	}
	return false
}

// directMIME is the Content-Type of a directly served file. AVPlayer picks
// its parser from it, so the extension wins over sniffed types.
func directMIME(ext, fallback string) string {
	switch strings.ToLower(ext) {
	case ".mp4":
		return "video/mp4"
	case ".m4v":
		return "video/x-m4v"
	case ".mov":
		return "video/quicktime"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".aac":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".aif", ".aiff":
		return "audio/aiff"
	case ".caf":
		return "audio/x-caf"
	default:
		return fallback
	}
}

func seconds(s int) time.Duration {
	return time.Duration(max(s, 0)) * time.Second
}
