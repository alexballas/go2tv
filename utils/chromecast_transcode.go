package utils

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"go2tv.app/go2tv/v3/internal/mediasource"
)

// escapeFFmpegPath escapes special characters in paths for FFmpeg filtergraph syntax.
// FFmpeg filtergraph requires escaping: \ ' : [ ]
// Relative paths become absolute: AirPlay HLS runs FFmpeg in its job dir.
func escapeFFmpegPath(path string) string {
	path = absLocalPath(path)
	// Order matters: escape backslashes first
	path = strings.ReplaceAll(path, "\\", "\\\\")
	// Out of the quotes and back, escaped for the filter and its option alike.
	path = strings.ReplaceAll(path, "'", `\'\''`)
	path = strings.ReplaceAll(path, ":", "\\:")
	path = strings.ReplaceAll(path, "[", "\\[")
	path = strings.ReplaceAll(path, "]", "\\]")
	return path
}

// chromecastMinFragment (us): 8s validated on device; 4s still stalled.
const chromecastMinFragment = "8000000"

// chromecastFragInterleave: without it each fragment holds all its video
// before its audio (~10MB per 8s at 10M VBR); receiver then buffers whole
// file, plays at ~0.4x. Fragment length also follows the GOP (libx264 default
// ~8.3s), so every A/V output interleaves, whatever encoder or input.
// 30 samples per run (~1s video): 1 made libx264 runs one sample each and the
// receiver stopped answering media status ~20s in, dropping the session.
var chromecastFragInterleave = []string{"-frag_interleave", "30"}

// ServeChromecastTranscodedStream transcodes media to Chromecast-compatible format.
// Output: fragmented MP4 with H.264 video and AAC audio for HTTP streaming.
// The context is used to kill ffmpeg when the HTTP request is cancelled.
//
// Parameters:
//   - ctx: Context for cancellation (pass r.Context() from HTTP handler)
//   - w: HTTP response writer to stream transcoded output
//   - input: Media source - either string (filepath) or io.Reader
//   - ff: fresh exec.Cmd per call; receives the running FFmpeg command
//   - opts: TranscodeOptions containing FFmpeg path, subtitles, seek position, and logger
func ServeChromecastTranscodedStream(
	ctx context.Context,
	w io.Writer,
	input any,
	ff *exec.Cmd,
	opts *TranscodeOptions,
) error {
	if opts == nil || opts.FFmpegPath == "" {
		return ErrInvalidInput
	}

	isRawInput := opts.RawInput != nil
	if !isRawInput {
		if url := progressiveReaderURL(input); url != "" {
			input = url
		}
	}

	// Readers backed by a real file (e.g. Android content:// descriptors) are
	// handed to ffmpeg as a seekable fd rather than an unseekable pipe.
	if r, ok := input.(io.Reader); ok && !isRawInput {
		if f, ok := underlyingOSFile(r); ok {
			input = f
		}
	}

	var in string
	// fileInput: bounded media FFmpeg reads faster than real time.
	var fileInput bool
	switch f := input.(type) {
	case string:
		in = mediasource.Input(f)
		input = in
		fileInput = true
	case *os.File:
		in = ffmpegInputForFile(opts.FFmpegPath, f)
		// Even one FFmpeg can only read as a pipe (filePathInput).
		_, err := f.Seek(0, io.SeekCurrent)
		fileInput = err == nil
	case io.Reader:
		in = "pipe:0"
	default:
		return ErrInvalidInput
	}

	// Build video filter chain.
	// Raw screencast input doesn't carry subtitle tracks.
	burn := &subtitleBurn{cleanup: func() {}}
	if !isRawInput {
		var err error
		burn, err = prepareSubtitleBurn(ctx, opts)
		defer burn.cleanup()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err != nil && opts.LogOutput != nil {
			// Log error but continue without subtitles
			opts.LogError("ServeChromecastTranscodedStream", "subtitle burn-in skipped", err)
		}
	}

	profile := videoEncoderProfileChromecastFile
	if isRawInput {
		profile = videoEncoderProfileChromecastRaw
	}
	encoderPlan, err := selectTranscodeVideoEncoder(opts.FFmpegPath, profile)
	if err != nil {
		return err
	}
	if in != "pipe:0" && opts.SeekSeconds > 0 {
		if err := burn.matchCopyTS(ctx, opts.FFmpegPath, input, in); err != nil {
			opts.Log().WarnContext(ctx, "subtitles may be off after the seek", "error", err)
		}
	}
	var correction videoSync
	if !isRawInput {
		correction = probeVideoSync(ctx, opts.FFmpegPath, input, in, opts.Log())
	}
	from := findInputSeek(ctx, opts.FFmpegPath, input, in, opts.SeekSeconds, opts.Log())
	buildArgs := func(plan videoEncoderPlan, hw string) []string {
		copyTS := (in != "pipe:0" && opts.SeekSeconds > 0) || burn.overlay != ""
		var seek float64
		if in != "pipe:0" {
			seek = float64(opts.SeekSeconds)
		}
		sync := joinVideoFilters(correction.filter(seek, copyTS), from.video)
		var vf string
		switch hw {
		case "cuda":
			vf = joinVideoFilters(sync, cudaTranscodeScaleFilter)
		case "vaapi":
			vf = joinVideoFilters(sync, vaapiTranscodeScaleFilter)
		default:
			vf = joinVideoFilters(sync, burn.videoFilter(copyTS), softwareTranscodeScaleFilter, plan.filterTail)
		}

		// For piped input, skip -ss parameter entirely (even -ss 0) as it can cause issues.
		// File transcoding is deliberately unpaced so the renderer can build a
		// startup buffer instead of waiting on exactly real-time FFmpeg output.
		args := []string{opts.FFmpegPath}

		args = append(args, from.args()...)
		if copyTS {
			args = append(args, "-copyts")
		}
		args = append(args, transcodeInputArgs(plan, hw)...)

		if isRawInput {
			pixelFormat := strings.ToLower(opts.RawInput.PixelFormat)
			if pixelFormat == "" {
				pixelFormat = "bgra"
			}
			frameRate := opts.RawInput.FrameRate
			if frameRate == 0 {
				frameRate = 60
			}
			args = append(
				args,
				"-f", "rawvideo",
				"-pix_fmt", pixelFormat,
				"-s", fmt.Sprintf("%dx%d", opts.RawInput.Width, opts.RawInput.Height),
				"-r", strconv.FormatUint(uint64(frameRate), 10),
			)
		}

		args = append(args, "-i", in)
		if burn.overlay != "" || burn.bitmap != nil {
			args = append(args, burn.videoArgs(sync, softwareTranscodeScaleFilter, plan.filterTail, opts.AudioTrack)...)
		} else {
			args = append(args, "-vf", vf)
			args = append(args, selectedStreamMaps(opts.AudioTrack)...)
		}
		args = append(args, from.outputArgs()...)
		args = append(args, plan.codecArgs...)

		if isRawInput {
			args = append(args, "-frag_duration", "250000")

			// Screen capture stream contains video only.
			args = append(args, "-an")
		} else {
			switch {
			case opts.TorrentSource != nil:
				// Flush fragments without waiting for the next keyframe, which may
				// otherwise require downloading the entire low-frame-rate file.
				// Exactly 8s, not 1s: short fragments stall the receiver (below).
				args = append(args, "-frag_duration", chromecastMinFragment, "-min_frag_duration", chromecastMinFragment)
			case fileInput:
				// Chromecast intermittently stalls for good at the first fragment
				// boundary when it falls within ~5s of the start (1s GOP: stuck at
				// 3.1s, any receiver). Keep 1s keyframes, cut fragments >= 8s.
				// libx264's 250-frame GOP is 8.3s at 30fps but 4.2s at 60fps.
				args = append(args, "-min_frag_duration", chromecastMinFragment)
			}
			args = append(args, chromecastFragInterleave...)
			args = append(
				args,
				"-c:a", "aac",
				"-b:a", "192k",
				"-ar", "48000",
				"-ac", "2",
			)
		}

		args = append(
			args,
			// MKV chapters become an extra mp4 text track; Chromecast then
			// loads slowly and plays below 1x.
			"-map_chapters", "-1",
			"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
			"-f", "mp4",
			"pipe:1",
		)
		return append(args, burn.outputArgs()...)
	}

	if isRawInput && (opts.RawInput.Width == 0 || opts.RawInput.Height == 0) {
		return ErrInvalidInput
	}

	hw := selectTranscodeVideoDecoder(opts.FFmpegPath, encoderPlan, burn.enabled(), in, isRawInput)
	return runTranscodeWithFallback(ctx, ff, input, in, w, encoderPlan, profile, hw, buildArgs, opts.Log())
}
