package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// mediaProbeTimeout bounds FFmpeg/FFprobe metadata reads, including slow
// torrent pieces, so a stalled source cannot pin a probe forever.
const mediaProbeTimeout = 45 * time.Second

type ffprobeInfo struct {
	Format struct {
		Duration   string `json:"duration"`
		FormatName string `json:"format_name"`
		BitRate    string `json:"bit_rate"`
	} `json:"format"`
	Streams []struct {
		CodecType  string `json:"codec_type"`
		CodecName  string `json:"codec_name"`
		Profile    string `json:"profile"`
		Channels   int    `json:"channels"`
		SampleRate string `json:"sample_rate"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
	} `json:"streams"`
}

type MediaCodecInfo struct {
	VideoCodec    string
	VideoProfile  string
	AudioCodec    string
	AudioChannels int
	Container     string
}

func DurationForMedia(ffmpeg string, f string) (string, error) {
	return DurationForMediaContext(context.Background(), ffmpeg, f)
}

func DurationForMediaContext(ctx context.Context, ffmpeg string, f string) (string, error) {
	seconds, err := DurationForMediaSecondsContext(ctx, ffmpeg, f)
	if err != nil {
		return "", err
	}

	duration := time.Duration(seconds * float64(time.Second))
	return formatDuration(duration), nil
}

// DurationForMediaSeconds returns the media duration in seconds.
// Transcoded streams use it to expose the source timeline.
func DurationForMediaSeconds(ffmpeg string, f string) (float64, error) {
	return DurationForMediaSecondsContext(context.Background(), ffmpeg, f)
}

// DurationForMediaSecondsContext allows pending media probes to be cancelled.
func DurationForMediaSecondsContext(ctx context.Context, ffmpeg string, f string) (float64, error) {
	if ctx == nil {
		return 0, errors.New("ffprobe context required")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f, err := mediaInput(f)
	if err != nil {
		return 0, err
	}

	if err := CheckFFmpegContext(ctx, ffmpeg); err != nil {
		return 0, err
	}

	ffprobePath, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		return 0, err
	}

	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx,
		ffprobePath,
		"-loglevel", "error",
		"-show_format",
		"-of", "json",
		f,
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second

	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, err
	}

	var info ffprobeInfo
	if err := json.Unmarshal(output, &info); err != nil {
		return 0, err
	}

	return strconv.ParseFloat(info.Format.Duration, 64)
}

// DurationForMediaReaderSeconds returns the media duration in seconds without
// requiring a filesystem path. Seekable files use ffmpeg's fd protocol;
// other readers fall back to stdin's pipe protocol. The input offset is
// restored when the reader supports seeking.
func DurationForMediaReaderSeconds(ctx context.Context, ffmpeg string, media io.ReadSeekCloser) (seconds float64, err error) {
	if ctx == nil {
		return 0, errors.New("ffprobe context required")
	}
	if media == nil {
		return 0, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()

	stopClosing := context.AfterFunc(ctx, func() { _ = media.Close() })
	defer stopClosing()
	ffprobePath, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		return 0, err
	}

	input := io.Reader(media)
	inputURL := "pipe:0"
	if url := progressiveReaderURL(media); url != "" {
		input, inputURL = nil, url
	} else if file, ok := underlyingOSFile(media); ok {
		input = file
		inputURL = ffmpegInputForFileContext(ctx, ffmpeg, file)
	}

	if seeker, ok := input.(io.Seeker); ok {
		offset, seekErr := seeker.Seek(0, io.SeekCurrent)
		if seekErr == nil {
			if _, seekErr = seeker.Seek(0, io.SeekStart); seekErr != nil {
				return 0, fmt.Errorf("rewind ffprobe input: %w", seekErr)
			}
			defer func() {
				if _, restoreErr := seeker.Seek(offset, io.SeekStart); err == nil && restoreErr != nil {
					err = fmt.Errorf("restore ffprobe input: %w", restoreErr)
				}
			}()
		}
	}

	cmd := exec.CommandContext(
		ctx,
		ffprobePath,
		"-loglevel", "error",
		"-show_format",
		"-of", "json",
		inputURL,
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	cmd.Stdin = input
	output, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if err != nil {
		return 0, fmt.Errorf("ffprobe duration: %w", err)
	}

	var info ffprobeInfo
	if err := json.Unmarshal(output, &info); err != nil {
		return 0, fmt.Errorf("decode ffprobe duration: %w", err)
	}
	seconds, err = strconv.ParseFloat(info.Format.Duration, 64)
	if err != nil {
		return 0, fmt.Errorf("parse ffprobe duration: %w", err)
	}
	return seconds, nil
}

func GetMediaCodecInfo(ffmpeg string, f string) (*MediaCodecInfo, error) {
	return GetMediaCodecInfoContext(context.Background(), ffmpeg, f)
}

// GetMediaCodecInfoContext lets selection changes interrupt progressive probes.
func GetMediaCodecInfoContext(ctx context.Context, ffmpeg string, f string) (*MediaCodecInfo, error) {
	if ctx == nil {
		return nil, errors.New("ffprobe context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := mediaInput(f)
	if err != nil {
		return nil, err
	}

	if err := CheckFFmpegContext(ctx, ffmpeg); err != nil {
		return nil, err
	}

	ffprobePath, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx,
		ffprobePath,
		"-loglevel", "error",
		"-show_format",
		"-show_streams",
		"-of", "json",
		f,
	)
	setSysProcAttr(cmd)

	output, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseMediaCodecInfo(output)
}

// parseMediaCodecInfo keeps the Chromecast view: the last video and audio
// streams win, cover art included.
func parseMediaCodecInfo(output []byte) (*MediaCodecInfo, error) {
	var info ffprobeInfo
	if err := json.Unmarshal(output, &info); err != nil {
		return nil, err
	}

	result := &MediaCodecInfo{
		Container: info.Format.FormatName,
	}

	for _, stream := range info.Streams {
		switch stream.CodecType {
		case "video":
			result.VideoCodec = stream.CodecName
			result.VideoProfile = stream.Profile
		case "audio":
			result.AudioCodec = stream.CodecName
			result.AudioChannels = stream.Channels
		}
	}

	return result, nil
}

type ffprobeRotation struct {
	Streams []struct {
		SideDataList []struct {
			Rotation int `json:"rotation"`
		} `json:"side_data_list"`
		Tags struct {
			Rotate string `json:"rotate"`
		} `json:"tags"`
	} `json:"streams"`
}

// videoRotationContext returns the first video stream's display rotation in
// degrees. in is the FFmpeg input URL; "fd:" and stdinPath probe the *os.File
// input.
func videoRotationContext(ctx context.Context, ffmpegPath string, input any, in string) (int, error) {
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return 0, fmt.Errorf("video rotation: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx,
		ffprobePath,
		"-loglevel", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream_side_data=rotation:stream_tags=rotate",
		"-of", "json",
		in,
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second

	switch in {
	case "fd:", stdinPath:
		// ffprobe shares the offset; runFFmpegTranscode rewinds again.
		f, ok := input.(*os.File)
		if !ok {
			return 0, ErrInvalidInput
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return 0, fmt.Errorf("video rotation: rewind input: %w", err)
		}
		cmd.Stdin = f
	case "pipe:0":
		// Probing would consume the stream FFmpeg still needs.
		return 0, ErrInvalidInput
	}

	output, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if err != nil {
		return 0, fmt.Errorf("video rotation: %w", err)
	}

	var info ffprobeRotation
	if err := json.Unmarshal(output, &info); err != nil {
		return 0, fmt.Errorf("video rotation: decode: %w", err)
	}
	if len(info.Streams) == 0 {
		return 0, nil
	}
	stream := info.Streams[0]
	for _, side := range stream.SideDataList {
		if side.Rotation != 0 {
			return side.Rotation, nil
		}
	}
	// FFmpeg before 5.0 also reported rotation as a stream tag.
	if stream.Tags.Rotate == "" {
		return 0, nil
	}
	rotation, err := strconv.Atoi(stream.Tags.Rotate)
	if err != nil {
		return 0, fmt.Errorf("video rotation: parse tag: %w", err)
	}
	return rotation, nil
}

func IsChromecastCompatible(info *MediaCodecInfo) bool {
	if info == nil {
		return false
	}

	supportedVideoCodecs := map[string]bool{
		"h264": true,
		"hevc": true,
		"vp8":  true,
		"vp9":  true,
		"av1":  true,
	}

	supportedAudioCodecs := map[string]bool{
		"aac":    true,
		"mp3":    true,
		"vorbis": true,
		"opus":   true,
		"flac":   true,
	}

	supportedContainers := map[string]bool{
		"mp4":      true,
		"mov":      true,
		"m4a":      true,
		"webm":     true,
		"matroska": true,
		"mkv":      true,
	}

	videoOK := info.VideoCodec == "" || supportedVideoCodecs[info.VideoCodec]
	audioOK := info.AudioCodec == "" || supportedAudioCodecs[info.AudioCodec]

	// ffprobe returns comma-separated format names (e.g., "matroska,webm" or "mov,mp4,m4a,3gp,3g2,mj2")
	// Check if any of the formats is supported
	containerOK := false
	for format := range strings.SplitSeq(info.Container, ",") {
		if supportedContainers[format] {
			containerOK = true
			break
		}
	}

	return videoOK && audioOK && containerOK
}

func formatDuration(t time.Duration) string {
	t /= time.Millisecond
	ms := t % 1000
	t /= 1000
	s := t % 60
	t /= 60
	m := t % 60
	t /= 60
	h := t
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
}

var (
	// ErrNoMediaStreams reports a probe without audio, video or subtitle streams.
	ErrNoMediaStreams = errors.New("no media streams")
	// ErrNoDuration reports FFmpeg output without an end time.
	ErrNoDuration = errors.New("no duration in FFmpeg output")
	// ErrUnreadableMedia reports a local file ffprobe rejected as invalid
	// data: FFmpeg cannot play it either. I/O, permission and protocol
	// errors are not it, nor URLs (the network) or pipes (an MP4 with a
	// trailing moov fails there yet plays from a file).
	ErrUnreadableMedia = errors.New("FFmpeg cannot read the media")
)

// MediaStreams is the per-stream ffprobe view used by the AirPlay decision.
type MediaStreams struct {
	// FormatNames is ffprobe's format_name split on commas, e.g. "mov", "mp4".
	FormatNames []string
	// Duration in seconds; 0 when unknown.
	Duration float64
	// DurationEstimated: FFmpeg guessed Duration from the bitrate, as for a
	// VBR MP3 without a Xing/VBRI header. Players then map seek times to byte
	// offsets with that guess and land in the wrong place. A local CBR MP3
	// is exempt: its guess is exact.
	DurationEstimated bool
	// BitRate (bits/s, all streams) and Size (bytes) are 0 when unknown.
	BitRate   int64
	Size      int64
	Video     *VideoStream
	Audio     []AudioStream
	Subtitles []SubtitleStream
}

// VideoStream describes the main video stream; cover art is never one.
type VideoStream struct {
	// Index is the absolute stream index.
	Index int
	Codec string
	// Tag is the MP4/MOV fourcc (avc1, hvc1, hev1, dvh1...); empty when the
	// container has none.
	Tag           string
	Profile       string
	PixFmt        string
	FieldOrder    string
	ColorTransfer string
	Level         int
	BitDepth      int
	Width         int
	Height        int
	// DVProfile is the Dolby Vision profile, 0 without a DOVI record.
	DVProfile int
	FPS       float64
	// ReorderFrames is how many frames decoding runs ahead of display, 0
	// without B-frames.
	ReorderFrames int
}

// HDR reports a PQ (HDR10) or HLG transfer.
func (v *VideoStream) HDR() bool {
	return v != nil && hdrTransfer(v.ColorTransfer)
}

func hdrTransfer(trc string) bool {
	return trc == "smpte2084" || trc == "arib-std-b67"
}

// AudioStream is one source audio stream. Index is the absolute stream index.
type AudioStream struct {
	Index      int
	Channels   int
	SampleRate int
	Codec      string
	Default    bool
}

// SubtitleStream is one embedded subtitle stream.
type SubtitleStream struct {
	Index  int
	Codec  string
	Bitmap bool
}

type ffprobeStreams struct {
	Format struct {
		Duration   string `json:"duration"`
		FormatName string `json:"format_name"`
		BitRate    string `json:"bit_rate"`
		Size       string `json:"size"`
	} `json:"format"`
	Streams []struct {
		Index            int    `json:"index"`
		CodecType        string `json:"codec_type"`
		CodecName        string `json:"codec_name"`
		CodecTag         string `json:"codec_tag_string"`
		Profile          string `json:"profile"`
		PixFmt           string `json:"pix_fmt"`
		FieldOrder       string `json:"field_order"`
		ColorTransfer    string `json:"color_transfer"`
		Level            int    `json:"level"`
		BitsPerRawSample string `json:"bits_per_raw_sample"`
		Width            int    `json:"width"`
		Height           int    `json:"height"`
		AvgFrameRate     string `json:"avg_frame_rate"`
		RFrameRate       string `json:"r_frame_rate"`
		HasBFrames       int    `json:"has_b_frames"`
		Channels         int    `json:"channels"`
		SampleRate       string `json:"sample_rate"`
		Disposition      struct {
			Default     int `json:"default"`
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		SideDataList []struct {
			SideDataType string `json:"side_data_type"`
			DVProfile    int    `json:"dv_profile"`
		} `json:"side_data_list"`
	} `json:"streams"`
}

// GetMediaStreamsContext probes every stream of a local path, progressive
// (torrent) source or http(s) URL.
func GetMediaStreamsContext(ctx context.Context, ffmpegPath, input string) (*MediaStreams, error) {
	if ctx == nil {
		return nil, errors.New("GetMediaStreamsContext: context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Check FFmpeg first: resolving a torrent source may start downloading.
	if err := CheckFFmpegContext(ctx, ffmpegPath); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("GetMediaStreamsContext: %w: %w", ErrFFmpegUnavailable, err)
	}
	in := input
	if !isHTTPInput(input) {
		var err error
		if in, err = mediaInput(input); err != nil {
			return nil, fmt.Errorf("GetMediaStreamsContext: %w", err)
		}
	}
	streams, err := probeMediaStreams(ctx, ffmpegPath, in, nil, !isHTTPInput(in))
	if err != nil {
		return nil, fmt.Errorf("GetMediaStreamsContext: %w", err)
	}
	return streams, nil
}

// GetMediaStreamsReaderContext probes a reader without a filesystem path,
// e.g. Android content:// descriptors. The reader offset is restored; an
// io.Closer reader is closed if ctx ends mid-probe.
func GetMediaStreamsReaderContext(ctx context.Context, ffmpegPath string, r io.ReadSeeker) (streams *MediaStreams, err error) {
	if ctx == nil {
		return nil, errors.New("GetMediaStreamsReaderContext: context required")
	}
	if r == nil {
		return nil, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	if closer, ok := r.(io.Closer); ok {
		stopClosing := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stopClosing()
	}

	input := io.Reader(r)
	inputURL := "pipe:0"
	// A seekable local file is complete, however FFmpeg reads it.
	localFile := false
	if url := progressiveReaderURL(r); url != "" {
		input, inputURL = nil, url
	} else if file, ok := underlyingOSFile(r); ok {
		input = file
		inputURL = ffmpegInputForFileContext(ctx, ffmpegPath, file)
		_, seekErr := file.Seek(0, io.SeekCurrent)
		localFile = seekErr == nil
	}
	if seeker, ok := input.(io.Seeker); ok {
		offset, seekErr := seeker.Seek(0, io.SeekCurrent)
		if seekErr == nil {
			if _, seekErr = seeker.Seek(0, io.SeekStart); seekErr != nil {
				return nil, fmt.Errorf("GetMediaStreamsReaderContext: rewind: %w", seekErr)
			}
			defer func() {
				if _, restoreErr := seeker.Seek(offset, io.SeekStart); err == nil && restoreErr != nil {
					err = fmt.Errorf("GetMediaStreamsReaderContext: restore: %w", restoreErr)
				}
			}()
		}
	}
	streams, err = probeMediaStreams(ctx, ffmpegPath, inputURL, input, localFile)
	if err != nil {
		return nil, fmt.Errorf("GetMediaStreamsReaderContext: %w", err)
	}
	return streams, nil
}

func isHTTPInput(input string) bool {
	lower := strings.ToLower(input)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// ffmpegInvalidData is FFmpeg's AVERROR_INVALIDDATA text: no demuxer can
// read the input.
const ffmpegInvalidData = "Invalid data found when processing input"

// ffmpegBitrateDuration is FFmpeg's warning for a duration estimated from
// the bitrate (AVFMT_DURATION_FROM_BITRATE).
const ffmpegBitrateDuration = "Estimating duration from bitrate"

// probeMediaStreams runs ffprobe on in. localFile marks a complete local
// file, whose invalid data means ErrUnreadableMedia.
func probeMediaStreams(ctx context.Context, ffmpegPath, in string, stdin io.Reader, localFile bool) (*MediaStreams, error) {
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return nil, fmt.Errorf("probeMediaStreams: %w: %w", ErrFFmpegUnavailable, err)
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx,
		ffprobePath,
		// Warnings tell a bitrate-estimated duration (DurationEstimated).
		"-loglevel", "warning",
		"-show_streams",
		"-show_format",
		"-of", "json",
		in,
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		streams, err := parseMediaStreams(output)
		if err != nil {
			return nil, err
		}
		streams.DurationEstimated = bytes.Contains(stderr.Bytes(), []byte(ffmpegBitrateDuration)) &&
			!localConstantBitrateMP3(streams, in, stdin, localFile)
		if streams.Video.mayHideTransfer() {
			// A failed frame probe keeps the stream-level result.
			if trc, err := probeFrameTransfer(ctx, ffprobePath, in, stdin, streams.Video.Index); err == nil {
				streams.Video.ColorTransfer = trc
			}
		}
		return streams, nil
	case errors.As(err, &exitErr) && localFile && bytes.Contains(stderr.Bytes(), []byte(ffmpegInvalidData)):
		return nil, fmt.Errorf("probeMediaStreams: %w: %w", ErrUnreadableMedia, err)
	default:
		return nil, fmt.Errorf("probeMediaStreams: %w", err)
	}
}

// localConstantBitrateMP3 reports a local CBR MP3, whose bitrate-guessed
// duration is exact. Other sources are not read again.
func localConstantBitrateMP3(s *MediaStreams, in string, stdin io.Reader, localFile bool) bool {
	if !localFile || !slices.Contains(s.FormatNames, "mp3") {
		return false
	}
	switch f := stdin.(type) {
	case *os.File:
		return mp3FileConstantBitrate("", f)
	case nil:
		return mp3FileConstantBitrate(in, nil)
	}
	return false
}

// parseMediaStreams decodes ffprobe -show_streams -show_format JSON.
func parseMediaStreams(output []byte) (*MediaStreams, error) {
	var info ffprobeStreams
	if err := json.Unmarshal(output, &info); err != nil {
		return nil, fmt.Errorf("parseMediaStreams: %w", err)
	}
	result := &MediaStreams{}
	if info.Format.FormatName != "" {
		result.FormatNames = strings.Split(info.Format.FormatName, ",")
	}
	if d, err := strconv.ParseFloat(info.Format.Duration, 64); err == nil && d > 0 {
		result.Duration = d
	}
	result.BitRate, _ = strconv.ParseInt(info.Format.BitRate, 10, 64)
	result.Size, _ = strconv.ParseInt(info.Format.Size, 10, 64)
	for _, s := range info.Streams {
		switch s.CodecType {
		case "video":
			if result.Video != nil || s.Disposition.AttachedPic == 1 {
				continue
			}
			v := &VideoStream{
				Index:         s.Index,
				Codec:         s.CodecName,
				Tag:           fourCC(s.CodecTag),
				Profile:       profileName(s.CodecName, s.Profile),
				PixFmt:        s.PixFmt,
				FieldOrder:    s.FieldOrder,
				ColorTransfer: s.ColorTransfer,
				Level:         s.Level,
				Width:         s.Width,
				Height:        s.Height,
				BitDepth:      videoBitDepth(s.BitsPerRawSample, s.PixFmt),
				FPS:           frameRate(s.AvgFrameRate),
				ReorderFrames: s.HasBFrames,
			}
			if v.FPS == 0 {
				v.FPS = frameRate(s.RFrameRate)
			}
			for _, sd := range s.SideDataList {
				if sd.SideDataType == "DOVI configuration record" {
					v.DVProfile = sd.DVProfile
				}
			}
			result.Video = v
		case "audio":
			rate, _ := strconv.Atoi(s.SampleRate)
			result.Audio = append(result.Audio, AudioStream{
				Index:      s.Index,
				Channels:   s.Channels,
				SampleRate: rate,
				Codec:      s.CodecName,
				Default:    s.Disposition.Default == 1,
			})
		case "subtitle":
			result.Subtitles = append(result.Subtitles, SubtitleStream{
				Index:  s.Index,
				Codec:  s.CodecName,
				Bitmap: bitmapSubtitleCodec(s.CodecName),
			})
		}
	}
	if result.Video == nil && len(result.Audio) == 0 && len(result.Subtitles) == 0 {
		return nil, fmt.Errorf("parseMediaStreams: %w", ErrNoMediaStreams)
	}
	return result, nil
}

// errNotRewindable reports a stdin input a second ffprobe cannot read again.
var errNotRewindable = errors.New("input not rewindable")

// mayHideTransfer reports a stream whose HDR transfer only its frames may
// show: FFmpeg 8.1 lets Matroska's partial colour tags (a bt2020nc matrix
// alone) hide the codec's. HDR needs more than 8 bits, so SDR 8-bit media
// is never decoded.
func (v *VideoStream) mayHideTransfer() bool {
	return v != nil && v.ColorTransfer == "" && v.BitDepth > 8
}

// probeFrameTransfer returns the color_transfer of the first decoded frame of
// stream index. A stdin input is rewound first. -select_streams limits the
// packet budget to that stream: mkvmerge writes audio before the first video
// keyframe.
func probeFrameTransfer(ctx context.Context, ffprobePath, in string, stdin io.Reader, index int) (string, error) {
	if stdin != nil {
		seeker, ok := stdin.(io.Seeker)
		if !ok {
			return "", fmt.Errorf("probeFrameTransfer: %w", errNotRewindable)
		}
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return "", fmt.Errorf("probeFrameTransfer: %w: %w", errNotRewindable, err)
		}
	}
	cmd := exec.CommandContext(ctx,
		ffprobePath,
		"-loglevel", "error",
		"-select_streams", strconv.Itoa(index),
		"-show_entries", "frame=color_transfer",
		"-read_intervals", "%+#1",
		"-of", "json",
		in,
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	cmd.Stdin = stdin
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("probeFrameTransfer: %w", err)
	}
	return parseFrameTransfer(output)
}

// parseFrameTransfer decodes ffprobe -show_entries frame=color_transfer JSON.
func parseFrameTransfer(output []byte) (string, error) {
	var info struct {
		Frames []struct {
			ColorTransfer string `json:"color_transfer"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(output, &info); err != nil {
		return "", fmt.Errorf("parseFrameTransfer: %w", err)
	}
	for _, f := range info.Frames {
		if f.ColorTransfer != "" {
			return f.ColorTransfer, nil
		}
	}
	return "", nil
}

// Profile names of FFmpeg's libavcodec/profiles.c by AV_PROFILE_* number.
var (
	h264Profiles = map[string]string{
		"66": "Baseline", "578": "Constrained Baseline", "77": "Main", "88": "Extended",
		"100": "High", "110": "High 10", "2158": "High 10 Intra", "122": "High 4:2:2",
		"2170": "High 4:2:2 Intra", "144": "High 4:4:4", "244": "High 4:4:4 Predictive",
		"2292": "High 4:4:4 Intra", "44": "CAVLC 4:4:4", "118": "Multiview High", "128": "Stereo High",
	}
	hevcProfiles = map[string]string{
		"1": "Main", "2": "Main 10", "3": "Main Still Picture", "4": "Rext", "6": "Multiview Main", "9": "Scc",
	}
)

// profileName names a numeric profile: FFmpeg built with --enable-small
// (the Android build) prints "100" for High.
func profileName(codec, profile string) string {
	var names map[string]string
	switch codec {
	case "h264":
		names = h264Profiles
	case "hevc":
		names = hevcProfiles
	}
	if name, ok := names[profile]; ok {
		return name
	}
	return profile
}

// fourCC drops placeholder tags such as "[0][0][0][0]" (Matroska, TS).
func fourCC(tag string) string {
	if tag == "" || strings.Contains(tag, "[") {
		return ""
	}
	return strings.ToLower(tag)
}

// videoBitDepth prefers bits_per_raw_sample, then the pix_fmt suffix
// (yuv420p10le -> 10); HEVC often lacks the former.
func videoBitDepth(raw, pixFmt string) int {
	if bits, err := strconv.Atoi(raw); err == nil && bits > 0 {
		return bits
	}
	if pixFmt == "" {
		return 0
	}
	name := strings.TrimSuffix(strings.TrimSuffix(pixFmt, "le"), "be")
	start := len(name)
	for start > 0 && name[start-1] >= '0' && name[start-1] <= '9' {
		start--
	}
	// Deep formats end in p<bits> (yuv420p10, p010); others are 8-bit.
	if start < len(name) && start > 0 && name[start-1] == 'p' {
		if bits, err := strconv.Atoi(name[start:]); err == nil && bits > 8 {
			return bits
		}
	}
	return 8
}

// frameRate parses ffprobe rationals such as "24000/1001"; 0 when unknown.
func frameRate(rational string) float64 {
	num, den, ok := strings.Cut(rational, "/")
	if !ok {
		return 0
	}
	n, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}
	d, err := strconv.ParseFloat(den, 64)
	if err != nil || d == 0 {
		return 0
	}
	return n / d
}

// StreamCopyDuration measures the first audio stream of the local file path
// by stream-copying it to FFmpeg's null muxer: the end time of its last
// packet. Use it when MediaStreams.DurationEstimated holds, as for an MP3
// without a Xing/VBRI header, whose probed duration is a bitrate guess.
// Copying reads the file without decoding it.
func StreamCopyDuration(ctx context.Context, ffmpegPath, path string) (float64, error) {
	d, err := streamCopyDuration(ctx, ffmpegPath, path, nil)
	if err != nil {
		return 0, fmt.Errorf("StreamCopyDuration: %w", err)
	}
	return d, nil
}

// StreamCopyDurationReader is StreamCopyDuration for a reader backed by a
// local file, e.g. server mode's confined opener. Other readers (torrents,
// HTTP) fail with ErrInvalidInput: measuring would read them to the end. The
// reader offset is restored.
func StreamCopyDurationReader(ctx context.Context, ffmpegPath string, r io.ReadSeeker) (d float64, err error) {
	file, ok := underlyingOSFile(r)
	if !ok {
		return 0, fmt.Errorf("StreamCopyDurationReader: %w", ErrInvalidInput)
	}
	offset, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, fmt.Errorf("StreamCopyDurationReader: %w: %w", ErrInvalidInput, err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("StreamCopyDurationReader: rewind: %w", err)
	}
	defer func() {
		if _, restoreErr := file.Seek(offset, io.SeekStart); err == nil && restoreErr != nil {
			err = fmt.Errorf("StreamCopyDurationReader: restore: %w", restoreErr)
		}
	}()
	d, err = streamCopyDuration(ctx, ffmpegPath, ffmpegInputForFileContext(ctx, ffmpegPath, file), file)
	if err != nil {
		return 0, fmt.Errorf("StreamCopyDurationReader: %w", err)
	}
	return d, nil
}

func streamCopyDuration(ctx context.Context, ffmpegPath, in string, stdin io.Reader) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-nostats", "-loglevel", "error",
		"-i", in,
		"-map", "0:a:0", "-c", "copy", "-f", "null",
		"-progress", "pipe:1", "-",
	)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	cmd.Stdin = stdin
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	seconds, ok := progressEndTime(output)
	if !ok {
		return 0, ErrNoDuration
	}
	return seconds, nil
}

// progressEndTime is the last out_time_us (out_time_ms on older FFmpeg, also
// microseconds) of FFmpeg -progress output, in seconds.
func progressEndTime(progress []byte) (float64, bool) {
	var micros int64
	found := false
	for line := range strings.SplitSeq(string(progress), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || key != "out_time_us" && key != "out_time_ms" {
			continue
		}
		if v, err := strconv.ParseInt(value, 10, 64); err == nil && v > 0 {
			micros, found = v, true
		}
	}
	return float64(micros) / 1e6, found
}
