package utils

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/radiometadata"
)

// AudioTranscodeMediaType matches the ADTS stream emitted by the native AAC
// encoder, available in bundled mobile FFmpeg builds too.
const AudioTranscodeMediaType = "audio/aac"

const audioHLSProbeTimeout = 2 * time.Second

// RemoteAudio is a station URL whose ICY titles are reported while relaying.
type RemoteAudio struct {
	URL     string
	OnTitle func(string)
	// Country is the station's ISO 3166 code, if known. It helps to decode
	// titles that are not UTF-8.
	Country string
}

func (a RemoteAudio) station() radiometadata.Station {
	return radiometadata.Station{URL: a.URL, Country: a.Country}
}

// ServeAudioTranscodedStream converts a station/file to stereo AAC without
// video filters or subtitles. URL inputs use a Go HTTP proxy for TLS and HLS segments.
func ServeAudioTranscodedStream(ctx context.Context, w io.Writer, input any, ff *exec.Cmd, opts *TranscodeOptions) error {
	reportAACOutput(ctx, "adts")
	return serveAudio(ctx, w, input, ff, opts, false,
		"-map", "0:a:0", "-vn", "-sn", "-dn", "-c:a", "aac", "-profile:a", "aac_low", "-b:a", "192k", "-ar", "48000", "-ac", "2", "-f", "adts", "-flush_packets", "1", "pipe:1")
}

// ServeAudioPCMStream decodes the opts.AudioTrack audio of a station, file
// or reader from opts.SeekSeconds to AirPlay speaker PCM: interleaved s16le,
// 44.1 kHz, stereo. Reader input is decoded from its start and cut.
func ServeAudioPCMStream(ctx context.Context, w io.Writer, input any, ff *exec.Cmd, opts *TranscodeOptions) error {
	if opts == nil {
		return ErrInvalidInput
	}
	return serveAudio(ctx, w, input, ff, opts, true,
		"-map", requiredAudioStreamMap(opts.AudioTrack), "-vn", "-sn", "-dn", "-c:a", "pcm_s16le", "-ar", "44100", "-ac", "2", "-f", "s16le", "pipe:1")
}

// OpenAudioPCM runs ServeAudioPCMStream in the background and returns its
// output. Reads fail with FFmpeg's error when it fails; Close stops it.
func OpenAudioPCM(input any, opts *TranscodeOptions) io.ReadCloser {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	go func() {
		var ff exec.Cmd
		_ = pw.CloseWithError(ServeAudioPCMStream(ctx, pw, input, &ff, opts))
	}()
	return &pcmStream{PipeReader: pr, cancel: cancel}
}

type pcmStream struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (s *pcmStream) Close() error {
	s.cancel()
	return s.PipeReader.Close()
}

// serveAudio runs an audio-only FFmpeg into w; output is the output
// arguments. readerSeek seeks reader input by decoding (output -ss).
func serveAudio(ctx context.Context, w io.Writer, input any, ff *exec.Cmd, opts *TranscodeOptions, readerSeek bool, output ...string) error {
	if opts == nil || opts.FFmpegPath == "" || ff == nil {
		return ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var in string
	var station RemoteAudio
	switch source := input.(type) {
	case RemoteAudio:
		in = mediasource.Input(source.URL)
		input, station = in, source
	case string:
		in = mediasource.Input(source)
		input = in
	case *os.File:
		in = ffmpegInputForFile(opts.FFmpegPath, source)
	case io.Reader:
		in = "pipe:0"
	default:
		return ErrInvalidInput
	}
	var hls bool
	if strings.HasPrefix(in, "http://") || strings.HasPrefix(in, "https://") {
		proxy, inputURL, err := newAudioStreamProxy(ctx, in, station)
		if err != nil {
			return err
		}
		defer proxy.close()
		in = inputURL
		hls, err = proxy.inputIsHLS(ctx, inputURL)
		if err != nil {
			return err
		}
	}
	args := []string{opts.FFmpegPath, "-hide_banner", "-loglevel", "error"}
	if hls {
		hlsOptions, err := audioHLSDemuxerOptions(ctx, opts.FFmpegPath)
		if err != nil {
			return err
		}
		args = append(args, hlsOptions...)
		args = append(args, "-f", "hls")
	}
	if strings.HasPrefix(in, "http://") || strings.HasPrefix(in, "https://") {
		args = append(args, "-protocol_whitelist", "http,tcp,crypto,data", "-rw_timeout", "15000000", "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5")
	}
	if in != "pipe:0" && opts.SeekSeconds > 0 {
		args = append(args, "-ss", strconv.Itoa(opts.SeekSeconds))
	}
	args = append(args, "-i", in)
	if in == "pipe:0" && readerSeek && opts.SeekSeconds > 0 {
		args = append(args, "-ss", strconv.Itoa(opts.SeekSeconds))
	}
	args = append(args, output...)
	opts.Log().DebugContext(ctx, "audio transcode", "args", args)
	_, err := runFFmpegTranscode(ctx, ff, input, in, w, args)
	return err
}

// Signed HTTP proxy routes restrict upstream access. Let HLS probe the media
// instead of rejecting script/opaque segment names. Query supported options
// so older desktop FFmpeg builds keep working too.
func audioHLSDemuxerOptions(ctx context.Context, ffmpegPath string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, audioHLSProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-h", "demuxer=hls")
	setSysProcAttr(cmd)
	help, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("audio HLS options: %w", err)
	}
	var options []string
	for _, option := range []struct{ name, value string }{
		{"allowed_extensions", "ALL"},
		{"allowed_segment_extensions", "ALL"},
		{"extension_picky", "0"},
	} {
		if bytes.Contains(help, []byte("-"+option.name+" ")) {
			options = append(options, "-"+option.name, option.value)
		}
	}
	return options, nil
}
