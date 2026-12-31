package utils

import (
	"context"
	"fmt"
	"log/slog"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// liveAudioBandwidth is the master BANDWIDTH fallback: 160k AAC plus
	// MPEG-TS overhead.
	liveAudioBandwidth = 200000
	// liveAudioMinSegments gives the receiver a buffer before it starts.
	liveAudioMinSegments = 2
)

// audioFileForm is what writeAudioFile produces.
type audioFileForm int

const (
	audioFileAAC     audioFileForm = iota // AAC in MP4
	audioFileCopyMP4                      // the track copied into MP4
	audioFileCopyMP3                      // MP3 copied with a Xing header
)

// TranscodeAudioFile encodes one audio track (one-based, 0 = first) of a
// finite file to a seekable AAC .m4a at outPath. input is a file path,
// torrent logical path, http(s) URL or reader; the caller keeps ownership of
// a reader. outPath appears only once complete.
func TranscodeAudioFile(ctx context.Context, ffmpegPath string, input any, audioTrack int, outPath string) error {
	if err := writeAudioFile(ctx, ffmpegPath, input, audioTrack, outPath, audioFileAAC); err != nil {
		return fmt.Errorf("TranscodeAudioFile: %w", err)
	}
	return nil
}

// RemuxAudioFile is TranscodeAudioFile copying the track instead (FLAC):
// the MP4 sample index makes it seek exactly.
func RemuxAudioFile(ctx context.Context, ffmpegPath string, input any, audioTrack int, outPath string) error {
	if err := writeAudioFile(ctx, ffmpegPath, input, audioTrack, outPath, audioFileCopyMP4); err != nil {
		return fmt.Errorf("RemuxAudioFile: %w", err)
	}
	return nil
}

// RemuxMP3File copies an MP3 track to an .mp3 with a Xing header, whose
// frame count and seek table replace the receiver's bitrate guess. macOS
// does not play MP3 in MP4.
func RemuxMP3File(ctx context.Context, ffmpegPath string, input any, audioTrack int, outPath string) error {
	if err := writeAudioFile(ctx, ffmpegPath, input, audioTrack, outPath, audioFileCopyMP3); err != nil {
		return fmt.Errorf("RemuxMP3File: %w", err)
	}
	return nil
}

func writeAudioFile(ctx context.Context, ffmpegPath string, input any, audioTrack int, outPath string, form audioFileForm) error {
	if ffmpegPath == "" || outPath == "" {
		return ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	input, in, err := airPlayFFmpegInput(ffmpegPath, input)
	if err != nil {
		return err
	}
	return writeAtomic(outPath, func(tmp string) error {
		var ff exec.Cmd
		return runFFmpegToDir(ctx, &ff, input, in, "", audioFileArgs(ffmpegPath, in, audioTrack, form, tmp))
	})
}

// audioFileArgs maps exactly the chosen track: FFmpeg's default picks the
// highest-channel stream, and cover art must not become a video track.
func audioFileArgs(ffmpegPath, in string, track int, form audioFileForm, out string) []string {
	args := []string{
		ffmpegPath, "-hide_banner", "-nostats", "-loglevel", "error",
		"-i", in,
		"-map", requiredAudioStreamMap(track),
		"-vn", "-sn", "-dn",
	}
	switch form {
	case audioFileCopyMP3:
		// The muxer writes the Xing header once it knows every frame.
		args = append(args, "-c:a", "copy", "-write_xing", "1", "-f", "mp3")
	case audioFileCopyMP4:
		// FFmpeg before 6.1 marks FLAC in MP4 experimental.
		args = append(args, "-c:a", "copy", "-strict", "experimental", "-movflags", "+faststart", "-f", "mp4")
	default:
		args = append(args, "-c:a", "aac", "-profile:a", "aac_low", "-b:a", "256k", "-ar", "48000", "-ac", "2",
			"-movflags", "+faststart", "-f", "mp4")
	}
	return append(args, "-y", out)
}

// AirPlayLiveAudioNeedsHLS reports whether an endless station with this
// Content-Type needs StartAirPlayLiveAudioHLS. MP3/AAC (and unknown types,
// best effort) play directly as mediaType "file"; Ogg, Opus, FLAC and WMA
// streams do not. HLS stations are passed through, so they report false.
func AirPlayLiveAudioNeedsHLS(mediaType string) bool {
	parsed, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		parsed = strings.ToLower(strings.TrimSpace(mediaType))
	}
	switch parsed {
	case "application/ogg", "audio/ogg", "audio/x-ogg", "audio/opus", "audio/vorbis",
		"audio/webm", "audio/flac", "audio/x-flac", "audio/x-ms-wma":
		return true
	default:
		return false
	}
}

// StartAirPlayLiveAudioHLS relays an endless station (Icecast/Shoutcast or
// HLS) as live AAC MPEG-TS HLS in dir, a sliding 6x4s window queued as
// mediaType "streaming". It is meant for codecs AirPlay cannot play directly
// (AirPlayLiveAudioNeedsHLS). ICY titles go to src.OnTitle on the sender.
//
// dir must be absent or empty; the job owns it. ctx bounds startup only:
// production runs until the station ends or Close. Ready waits for two
// segments. logger (nil discards) gets the FFmpeg command and job failures.
func StartAirPlayLiveAudioHLS(ctx context.Context, ffmpegPath string, src RemoteAudio, dir string, logger *slog.Logger) (*HLSJob, error) {
	if ffmpegPath == "" || dir == "" || (!strings.HasPrefix(src.URL, "http://") && !strings.HasPrefix(src.URL, "https://")) {
		return nil, fmt.Errorf("StartAirPlayLiveAudioHLS: %w", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("StartAirPlayLiveAudioHLS: %w", err)
	}
	if err := prepareHLSDir(dir); err != nil {
		return nil, fmt.Errorf("StartAirPlayLiveAudioHLS: %w", err)
	}

	jobCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopStartup := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	closeProxy := func() {}
	fail := func(err error) (*HLSJob, error) {
		stopStartup()
		cancel(err)
		closeProxy()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("StartAirPlayLiveAudioHLS: %w", err)
	}

	// The proxy gives FFmpeg Go's TLS (Android) and strips ICY metadata.
	proxy, in, err := newAudioStreamProxy(jobCtx, src.URL, src)
	if err != nil {
		return fail(err)
	}
	closeProxy = proxy.close
	hls, err := proxy.inputIsHLS(jobCtx, in)
	if err != nil {
		if jobCtx.Err() != nil {
			err = context.Cause(jobCtx)
		}
		return fail(err)
	}
	var demuxer []string
	if hls {
		demuxer, err = audioHLSDemuxerOptions(jobCtx, ffmpegPath)
		if err != nil {
			if jobCtx.Err() != nil {
				err = context.Cause(jobCtx)
			}
			return fail(err)
		}
		demuxer = append(demuxer, "-f", "hls")
	}
	if jobCtx.Err() != nil {
		return fail(context.Cause(jobCtx))
	}
	stopStartup()

	args := liveAudioHLSArgs(ffmpegPath, in, demuxer)
	if logger != nil {
		logger.DebugContext(ctx, "airplay live audio hls", "args", args)
	}
	var ff exec.Cmd
	run := func(ctx context.Context) error {
		reportAACOutput(ctx, "hls")
		return runFFmpegToDir(ctx, &ff, in, in, dir, args)
	}
	ready := func(*HLSJob) (bool, error) { return liveAudioHLSReady(dir) }
	return startHLSJob(jobCtx, cancel, hlsJobSpec{dir: dir, run: run, ready: ready, playlist: hlsStreamName, cleanup: proxy.close, log: logger, function: "StartAirPlayLiveAudioHLS"}), nil
}

// liveAudioHLSArgs builds the FFmpeg command; demuxer holds HLS input
// options (ending in -f hls) or nothing.
func liveAudioHLSArgs(ffmpegPath, in string, demuxer []string) []string {
	args := []string{ffmpegPath, "-hide_banner", "-nostats", "-loglevel", "error"}
	args = append(args, demuxer...)
	args = append(args,
		"-protocol_whitelist", "http,tcp,crypto,data",
		"-rw_timeout", "15000000",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
		"-i", in,
		"-map", "0:a:0",
		"-vn", "-sn", "-dn",
		"-c:a", "aac", "-profile:a", "aac_low", "-b:a", "160k", "-ar", "48000", "-ac", "2",
		"-f", "hls",
		"-hls_time", "4",
		"-hls_list_size", "6",
		"-hls_flags", "delete_segments+program_date_time+temp_file",
		"-hls_segment_type", "mpegts",
		// Bare names: FFmpeg runs in dir, whose % the template would expand.
		"-hls_segment_filename", hlsSegmentPrefix+"%05d.ts", hlsStreamName,
	)
	return args
}

// liveAudioHLSReady writes master.m3u8 once two segments are listed (one if
// the station already ended).
func liveAudioHLSReady(dir string) (bool, error) {
	playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
	if err != nil || len(playlist.segments) == 0 {
		// Read errors are transient while FFmpeg renames (Windows).
		return false, nil
	}
	if len(playlist.segments) < liveAudioMinSegments && !playlist.endList {
		return false, nil
	}
	first := playlist.segments[0]
	if filepath.Base(first.uri) != first.uri {
		return false, fmt.Errorf("liveAudioHLSReady: unexpected segment URI %q", first.uri)
	}
	bandwidth := liveAudioBandwidth
	if info, err := os.Stat(filepath.Join(dir, first.uri)); err == nil {
		bandwidth = segmentBandwidth(int(info.Size()), first.duration)
	}
	variant := hlsVariant{uri: hlsStreamName, codecs: "mp4a.40.2", bandwidth: bandwidth}
	if err := writeMasterPlaylist(dir, variant, nil); err != nil {
		return false, fmt.Errorf("liveAudioHLSReady: %w", err)
	}
	return true, nil
}
