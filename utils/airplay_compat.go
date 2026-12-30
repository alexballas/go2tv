package utils

import (
	"cmp"
	"slices"
	"strings"
)

// AirPlayMode is how a local media item reaches an AirPlay receiver.
type AirPlayMode int

const (
	// AirPlayDirect serves the source as-is with Range.
	AirPlayDirect AirPlayMode = iota
	// AirPlayRemux copies video into fMP4 HLS; audio may be re-encoded.
	AirPlayRemux
	// AirPlayTranscode re-encodes video into fMP4 HLS.
	AirPlayTranscode
	// AirPlayAudioFile writes audio to a file served with Range: AAC .m4a,
	// or copied (AudioCopy): FLAC into .m4a, MP3 into .mp3 with a header.
	AirPlayAudioFile
	// AirPlayStill renders an image to a short H.264 MP4.
	AirPlayStill
)

func (m AirPlayMode) String() string {
	switch m {
	case AirPlayDirect:
		return "direct"
	case AirPlayRemux:
		return "remux"
	case AirPlayTranscode:
		return "transcode"
	case AirPlayAudioFile:
		return "audiofile"
	case AirPlayStill:
		return "still"
	default:
		return "unknown"
	}
}

// AirPlaySubtitleNeed is the subtitle the user wants shown.
type AirPlaySubtitleNeed int

const (
	AirPlaySubtitleNone AirPlaySubtitleNeed = iota
	// AirPlaySubtitleText is an external srt/vtt/ass or embedded text track.
	AirPlaySubtitleText
	// AirPlaySubtitleBitmap is PGS/DVD/DVB; it can only be burned in.
	AirPlaySubtitleBitmap
)

// AirPlayDecisionInput describes a local media item. Streams is nil when the
// probe failed or ffprobe is missing.
type AirPlayDecisionInput struct {
	Streams *MediaStreams
	// Ext is the file extension, with or without the dot.
	Ext string
	// Kind is a mediamodel.MediaKind ("video", "audio", "image"); empty infers.
	Kind string
	// AudioTrack is the one-based non-default track override, 0 = default.
	AudioTrack     int
	Subtitle       AirPlaySubtitleNeed
	Burn           bool
	ForceTranscode bool
	// ForceSDR transcodes HDR video tone-mapped to SDR H.264: the retry of
	// HDR output the receiver never started.
	ForceSDR bool
	// HDREncoder: a hardware HEVC Main 10 encoder is available
	// (AirPlayHDREncoderAvailable), so an HDR transcode can stay HDR.
	HDREncoder bool
	// LateBFrames: the source has no presentation times, B-frames later than
	// the probe saw, and an FFmpeg that cannot time a copy (AirPlayCheckCopy).
	LateBFrames bool
}

// AirPlayDecision tells the producer what to build.
type AirPlayDecision struct {
	Mode AirPlayMode
	// VideoCopy keeps the source video bitstream.
	VideoCopy bool
	// VideoTag is the output fourcc (-tag:v): avc1, hvc1 or dvh1.
	VideoTag  string
	AudioCopy bool
	// AudioCodec is the output audio codec; empty without audio.
	AudioCodec string
	// AudioChannels is the output channel count; 0 keeps the source layout.
	AudioChannels int
	// AudioTrack is the one-based track to map (FFmpeg 0:a:N-1), 0 = FFmpeg's
	// choice. HLS decisions name the checked track even when it is the
	// default, so FFmpeg cannot pick another (e.g. DTS 5.1) stream.
	AudioTrack int
	// Burn renders the subtitle into the video (Mode is AirPlayTranscode).
	Burn bool
	// Deinterlace: the transcoded source is interlaced.
	Deinterlace bool
	// VideoDelay is how many seconds late FFmpeg times the decoded picture
	// of a transcoded source without presentation times.
	VideoDelay float64
	// FindVideoDelay: the picture of a transcode may only fall behind later
	// on, which takes a look into the source (probeVideoSync).
	FindVideoDelay bool
	// FindKeyframe: seeks in the transcoded source land between keyframes
	// (MPEG-TS), so decoding must start at an earlier one (findCopySeek).
	FindKeyframe bool
	// DecodeLead is set for copied H.264 without presentation times: FFmpeg
	// derives them (copyTimesArgs), decoding this many seconds ahead.
	DecodeLead float64
	// WebVTT adds an HLS WebVTT rendition; select it with SelectSubtitle(0).
	WebVTT bool
	// HDR is the PQ/HLG transfer kept in HLS output (smpte2084 or
	// arib-std-b67), "" for SDR. Receivers start HDR HLS only from the media
	// playlist, so it never has WebVTT.
	HDR string
	// ToneMap maps HDR video to SDR H.264 (Mode is AirPlayTranscode).
	ToneMap bool
	// Reason is a short user-facing explanation.
	Reason string
}

// NeedsFFmpeg reports whether the decision needs FFmpeg to produce output.
func (d AirPlayDecision) NeedsFFmpeg() bool { return d.Mode != AirPlayDirect }

const (
	airPlayHDRKept     = ", keeping HDR"
	airPlayHDRToneMaps = ", tone-mapping HDR to SDR"
)

// SDR is an HDR transcode tone-mapped to SDR H.264 instead, for when the
// HEVC Main 10 encoder fails. Other decisions are returned as-is.
func (d AirPlayDecision) SDR() AirPlayDecision {
	if d.Mode != AirPlayTranscode || d.HDR == "" {
		return d
	}
	d.HDR, d.ToneMap, d.VideoTag = "", true, "avc1"
	d.Reason = strings.Replace(d.Reason, airPlayHDRKept, airPlayHDRToneMaps, 1)
	return d
}

const (
	airPlayMaxWidth    = 4096
	airPlayMaxHeight   = 2160
	airPlayMaxFPS      = 60.5
	airPlayMaxH264Lvl  = 51
	airPlayMaxChannels = 8
	// E-AC-3 640k carries at most 5.1.
	airPlayEAC3Channels = 6
)

// airPlayDirectExts are the containers AirPlay receivers open as-is.
var airPlayDirectExts = []string{"mp4", "m4v", "mov", "m4a", "mp3", "wav", "flac", "aac"}

// AirPlayDirectExt reports whether AirPlay receivers open files with
// extension ext (dot optional, any case) as-is, without a probe.
func AirPlayDirectExt(ext string) bool {
	return slices.Contains(airPlayDirectExts, strings.ToLower(strings.TrimPrefix(ext, ".")))
}

// AirPlayDecide picks how to cast a local media item; remote URLs are
// decided by the caller.
func AirPlayDecide(in AirPlayDecisionInput) AirPlayDecision {
	ext := strings.ToLower(strings.TrimPrefix(in.Ext, "."))
	s := in.Streams
	kind := in.Kind
	if kind == "" {
		kind = inferAirPlayKind(ext, s)
	}

	if kind == "image" {
		return AirPlayDecision{Mode: AirPlayStill, VideoTag: "avc1", Reason: "Image: rendering a still video"}
	}
	hasAudio := s != nil && len(s.Audio) > 0
	if (kind == "audio" && (s == nil || hasAudio)) || (s != nil && s.Video == nil && hasAudio) {
		return decideAirPlayAudio(in, ext)
	}

	audio, audioNum := airPlayAudioStream(s, in.AudioTrack)
	if s == nil {
		audioNum = max(in.AudioTrack, 0)
	}
	burn := in.Subtitle == AirPlaySubtitleBitmap || (in.Burn && in.Subtitle != AirPlaySubtitleNone)
	webVTT := in.Subtitle == AirPlaySubtitleText && !burn
	t := airPlayTranscoder{s: s, audio: audio, audioNum: audioNum, burn: burn, webVTT: webVTT}
	if s != nil && s.Video.HDR() {
		t.hdr = s.Video.ColorTransfer
		// WebVTT needs the master playlist, which HDR does not start from;
		// burned text would glare at HDR peak white.
		t.keepHDR = in.HDREncoder && !in.ForceSDR && !burn && !webVTT
	}
	forceSDR := in.ForceSDR && t.hdr != ""

	// User toggle, HDR retry or subtitles that only burn-in can show.
	if in.ForceTranscode || forceSDR || burn {
		reason := "Transcoding requested"
		switch {
		case forceSDR:
			reason = "HDR did not start: transcoding"
		case in.Subtitle == AirPlaySubtitleBitmap:
			reason = "Image-based subtitles: transcoding to burn them in"
		case burn:
			reason = "Burning in subtitles: transcoding"
		}
		return t.decide(in.ForceTranscode || forceSDR, reason)
	}

	// Probe failed or ffprobe missing.
	if s == nil || s.Video == nil {
		// Direct play has no say in the audio track.
		if AirPlayDirectExt(ext) && in.AudioTrack <= 0 {
			return AirPlayDecision{Mode: AirPlayDirect, Reason: "Media not probed: playing directly"}
		}
		return t.decide(true, "Unknown media format: transcoding")
	}

	v := s.Video
	tag, videoOK, why := airPlayVideoTarget(v)
	if !videoOK {
		return t.decide(false, why+": transcoding")
	}
	// Copied B-frames would have no presentation times, and FFmpeg's
	// generated ones (-fflags +genpts) follow decode order. The probe sees
	// only the first frames: DecodeLead covers later B-frames.
	if c := noPTSContainer(s); c != "" && (v.ReorderFrames > 0 || in.LateBFrames) {
		return t.decide(false, "B-frames in "+c+": transcoding")
	}

	mp4 := airPlayMP4Container(ext, s.FormatNames)
	directTag := v.Tag == tag || (tag == "hvc1" && v.Tag == "dvh1")
	directAudio := in.AudioTrack <= 0 && (audio == nil || airPlayDirectAudio(audio, ext == "mov"))
	if mp4 && directTag && directAudio && in.Subtitle == AirPlaySubtitleNone {
		d := AirPlayDecision{Mode: AirPlayDirect, VideoCopy: true, VideoTag: v.Tag, Reason: "Compatible: playing directly"}
		if audio != nil {
			d.AudioCopy, d.AudioCodec, d.AudioChannels = true, audio.Codec, audio.Channels
		}
		return d
	}

	if t.hdr != "" && webVTT {
		return t.decide(false, "Subtitles on HDR video: transcoding")
	}

	// Video copies into fMP4 HLS.
	d := AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: tag, WebVTT: webVTT, HDR: t.hdr}
	setAirPlayAudio(&d, s, audio, audioNum, false)
	d.DecodeLead = decodeLead(s)
	switch {
	case webVTT:
		d.Reason = "Subtitles: remuxing to HLS with WebVTT"
	case !mp4:
		d.Reason = airPlayContainerLabel(ext, s.FormatNames) + " container: remuxing to HLS"
	case !directTag:
		d.Reason = codecLabel(v.Codec) + " " + airPlayTagLabel(v.Tag) + " tag: remuxing as " + tag
	case in.AudioTrack > 0:
		d.Reason = "Selected audio track: remuxing to HLS"
	default:
		d.Reason = audioCodecName(audio.Codec) + " audio: converting to " + audioCodecName(d.AudioCodec)
	}
	if d.HDR != "" {
		d.Reason += airPlayHDRKept
	}
	return d
}

// AirPlayImageExt reports an extension (with or without the dot) AirPlay
// shows as a still video.
func AirPlayImageExt(ext string) bool {
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	return slices.Contains([]string{"jpg", "jpeg", "png", "gif", "webp", "bmp"}, ext)
}

func inferAirPlayKind(ext string, s *MediaStreams) string {
	switch {
	case AirPlayImageExt(ext):
		return "image"
	case s != nil && s.Video == nil && len(s.Audio) > 0:
		return "audio"
	case s == nil && slices.Contains([]string{"mp3", "m4a", "aac", "wav", "flac", "aiff", "aif", "caf", "ogg", "opus", "wma", "ape", "dsf", "mka"}, ext):
		return "audio"
	default:
		return "video"
	}
}

// decideAirPlayAudio covers audio files.
func decideAirPlayAudio(in AirPlayDecisionInput, ext string) AirPlayDecision {
	toAAC := AirPlayDecision{Mode: AirPlayAudioFile, AudioCodec: "aac", AudioTrack: in.AudioTrack}
	if in.Streams == nil {
		if slices.Contains([]string{"mp3", "m4a", "aac", "wav", "flac", "aiff", "aif", "caf"}, ext) {
			return AirPlayDecision{Mode: AirPlayDirect, Reason: "Media not probed: playing directly"}
		}
		toAAC.Reason = "Unknown audio format: converting to AAC"
		return toAAC
	}
	audio, _ := airPlayAudioStream(in.Streams, in.AudioTrack)
	switch {
	case in.ForceTranscode:
		toAAC.Reason = "Transcoding requested: converting to AAC"
		return toAAC
	case in.AudioTrack > 0:
		toAAC.Reason = "Selected audio track: converting to AAC"
		return toAAC
	}
	if audio.Codec == "flac" && audio.Channels <= airPlayMaxChannels {
		// Receivers seek raw FLAC by a byte estimate: the position runs ahead
		// of the audio and seeks near the end hit EOF. MP4 indexes samples.
		return AirPlayDecision{
			Mode:          AirPlayAudioFile,
			AudioCopy:     true,
			AudioCodec:    "flac",
			AudioChannels: audio.Channels,
			Reason:        "FLAC: remuxing to MP4 for accurate seeking",
		}
	}
	if in.Streams.DurationEstimated && audio.Codec == "mp3" && airPlayAudioFileCodecOK(ext, audio.Codec) {
		// No Xing/VBRI header: receivers guess the duration from the
		// bitrate, so seeks land wrong and items end early or right after
		// a seek. A copy with a Xing header carries the frame count.
		return AirPlayDecision{
			Mode:          AirPlayAudioFile,
			AudioCopy:     true,
			AudioCodec:    audio.Codec,
			AudioChannels: audio.Channels,
			Reason:        "MP3 without a seek header: adding one for accurate seeking",
		}
	}
	if audio.Channels <= airPlayMaxChannels && airPlayAudioFileCodecOK(ext, audio.Codec) {
		return AirPlayDecision{
			Mode:          AirPlayDirect,
			AudioCopy:     true,
			AudioCodec:    audio.Codec,
			AudioChannels: audio.Channels,
			Reason:        "Compatible: playing directly",
		}
	}
	toAAC.Reason = audioCodecName(audio.Codec) + " audio: converting to AAC"
	return toAAC
}

// airPlayAudioFileCodecOK lists the audio files the receiver opens natively.
func airPlayAudioFileCodecOK(ext, codec string) bool {
	pcm := strings.HasPrefix(codec, "pcm_")
	switch ext {
	case "mp3":
		return codec == "mp3"
	case "m4a", "m4b", "mp4":
		return codec == "aac" || codec == "alac"
	case "aac":
		return codec == "aac"
	case "wav", "aiff", "aif":
		return pcm
	case "caf":
		return pcm || codec == "aac" || codec == "alac"
	default:
		return false
	}
}

// airPlayVideoTarget returns the output tag for a copyable stream, or
// ok=false and a label of what forces a re-encode.
func airPlayVideoTarget(v *VideoStream) (tag string, ok bool, why string) {
	switch {
	case v.DVProfile == 7 || v.DVProfile == 4:
		return "", false, "Dolby Vision dual layer"
	// Long/short side, so portrait phone 4K stays copyable.
	case max(v.Width, v.Height) > airPlayMaxWidth || min(v.Width, v.Height) > airPlayMaxHeight:
		return "", false, "Resolution above 4K"
	case v.FPS > airPlayMaxFPS:
		return "", false, "Frame rate above 60 fps"
	case airPlayInterlaced(v.FieldOrder):
		return "", false, "Interlaced video"
	}

	profile := strings.ToLower(v.Profile)
	switch v.Codec {
	case "h264":
		switch {
		case !slices.Contains([]string{"", "baseline", "constrained baseline", "main", "high"}, profile),
			v.BitDepth > 8,
			!slices.Contains([]string{"", "yuv420p", "yuvj420p"}, v.PixFmt):
			return "", false, "H.264 " + h264ProfileLabel(v)
		case v.Level > airPlayMaxH264Lvl:
			return "", false, "H.264 level above 5.1"
		}
		return "avc1", true, ""
	case "hevc":
		if !slices.Contains([]string{"", "main", "main 10"}, profile) || v.BitDepth > 10 ||
			!slices.Contains([]string{"", "yuv420p", "yuv420p10le"}, v.PixFmt) {
			return "", false, "HEVC " + cmp.Or(v.Profile, v.PixFmt, "format")
		}
		if v.DVProfile == 5 {
			// No HDR10 base layer: the dvh1 tag is what makes it play.
			return "dvh1", true, ""
		}
		return "hvc1", true, ""
	default:
		return "", false, codecLabel(v.Codec) + " video"
	}
}

func airPlayInterlaced(fieldOrder string) bool {
	switch fieldOrder {
	case "", "progressive", "unknown":
		return false
	default:
		return true
	}
}

func h264ProfileLabel(v *VideoStream) string {
	switch {
	case v.BitDepth > 8 || strings.Contains(v.PixFmt, "10"):
		return "10-bit"
	case strings.HasPrefix(v.PixFmt, "yuv422"):
		return "4:2:2"
	case strings.HasPrefix(v.PixFmt, "yuv444"):
		return "4:4:4"
	}
	return cmp.Or(v.Profile, v.PixFmt, "format")
}

// airPlayMP4Container reports an MP4/MOV the receiver can open directly: the
// extension gives the HTTP MIME type, the probe guards misnamed files.
func airPlayMP4Container(ext string, formats []string) bool {
	if !slices.Contains([]string{"mp4", "m4v", "mov"}, ext) {
		return false
	}
	return len(formats) == 0 || slices.Contains(formats, "mov") || slices.Contains(formats, "mp4")
}

// airPlayDirectAudio is audio AVPlayer decodes inside MP4/MOV. MP3 is not:
// macOS receivers play the video silently.
func airPlayDirectAudio(a *AudioStream, mov bool) bool {
	if a.Channels > airPlayMaxChannels {
		return false
	}
	switch a.Codec {
	case "aac", "ac3", "eac3", "alac", "flac":
		return true
	default:
		return mov && strings.HasPrefix(a.Codec, "pcm_")
	}
}

// airPlayHLSAudio is audio that may be copied into fMP4 HLS segments.
func airPlayHLSAudio(a *AudioStream) bool {
	if a.Channels > airPlayMaxChannels {
		return false
	}
	switch a.Codec {
	case "aac", "ac3", "eac3", "alac", "flac":
		return true
	default:
		return false
	}
}

// airPlayAudioStream returns the stream that will play and its one-based
// number: the override, else the default-flagged, else the first stream.
func airPlayAudioStream(s *MediaStreams, track int) (*AudioStream, int) {
	if s == nil || len(s.Audio) == 0 {
		return nil, 0
	}
	if track > 0 && track <= len(s.Audio) {
		return &s.Audio[track-1], track
	}
	for i := range s.Audio {
		if s.Audio[i].Default {
			return &s.Audio[i], i + 1
		}
	}
	return &s.Audio[0], 1
}

// airPlayTranscoder builds the transcode decisions of one item.
type airPlayTranscoder struct {
	s            *MediaStreams
	audio        *AudioStream
	audioNum     int
	burn, webVTT bool
	// hdr is the source's HDR transfer, "" for SDR; keepHDR encodes it as
	// HEVC Main 10, else it is tone-mapped.
	hdr     string
	keepHDR bool
}

func (t airPlayTranscoder) decide(encodeAudio bool, reason string) AirPlayDecision {
	d := AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", Burn: t.burn, WebVTT: t.webVTT, Reason: reason}
	if t.s != nil && t.s.Video != nil {
		d.Deinterlace = airPlayInterlaced(t.s.Video.FieldOrder)
		d.VideoDelay = videoDelay(t.s)
		d.FindVideoDelay = mayReorderLate(t.s)
		d.FindKeyframe = slices.Contains(t.s.FormatNames, "mpegts")
	}
	switch {
	case t.keepHDR:
		d.VideoTag, d.HDR = "hvc1", t.hdr
		d.Reason += airPlayHDRKept
	case t.hdr != "":
		d.ToneMap = true
		d.Reason += airPlayHDRToneMaps
	}
	setAirPlayAudio(&d, t.s, t.audio, t.audioNum, encodeAudio)
	return d
}

// setAirPlayAudio copies HLS-safe audio, else picks AAC stereo or, for
// surround sources, E-AC-3 5.1. Unknown streams (no probe) get AAC.
func setAirPlayAudio(d *AirPlayDecision, s *MediaStreams, audio *AudioStream, audioNum int, encode bool) {
	switch {
	case s != nil && audio == nil:
		return
	case audio != nil && !encode && airPlayHLSAudio(audio):
		d.AudioCopy, d.AudioCodec, d.AudioChannels = true, audio.Codec, audio.Channels
	case audio != nil && audio.Channels > 2:
		d.AudioCodec, d.AudioChannels = "eac3", min(audio.Channels, airPlayEAC3Channels)
	default:
		d.AudioCodec, d.AudioChannels = "aac", 2
	}
	d.AudioTrack = audioNum
}

func airPlayContainerLabel(ext string, formats []string) string {
	switch {
	case slices.Contains(formats, "matroska"):
		if ext == "webm" {
			return "WebM"
		}
		return "MKV"
	case slices.Contains(formats, "mpegts"):
		return "MPEG-TS"
	case ext != "":
		return strings.ToUpper(ext)
	case len(formats) > 0:
		return strings.ToUpper(formats[0])
	default:
		return "Unknown"
	}
}

func airPlayTagLabel(tag string) string {
	if tag == "" {
		return "untagged"
	}
	return tag
}

func codecLabel(codec string) string {
	switch codec {
	case "h264":
		return "H.264"
	case "hevc":
		return "HEVC"
	case "mpeg4":
		return "MPEG-4 Part 2"
	case "mpeg2video":
		return "MPEG-2"
	case "mpeg1video":
		return "MPEG-1"
	case "vc1":
		return "VC-1"
	case "wmv1", "wmv2", "wmv3":
		return "WMV"
	case "":
		return "Unknown"
	default:
		return strings.ToUpper(codec)
	}
}
