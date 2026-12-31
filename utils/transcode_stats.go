package utils

import (
	"bytes"
	"context"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// TranscodeInfo is what a running FFmpeg reports about its own work.
type TranscodeInfo struct {
	// Input holds the source streams in use, Output the ones sent. FFmpeg
	// names no output profile or level.
	Input, Output MediaStreams
	// Encoder is the video encoder ("h264_nvenc"); empty for copied video.
	Encoder string
	// Copied reports streams repackaged without re-encoding any of them.
	Copied bool
	// AudioCopied reports the same of audio alone.
	AudioCopied bool
	// Bitrate (kb/s, average so far) and Speed (1 = real time) are 0 when
	// FFmpeg does not report them, as for HLS.
	Bitrate, Speed float64
	// Duplicated and Dropped count video frames FFmpeg repeated or left out
	// to keep the output frame rate; it only reports them once there are any.
	Duplicated, Dropped int
}

// Known reports whether FFmpeg described its output yet.
func (i TranscodeInfo) Known() bool { return i.Output.Video != nil || len(i.Output.Audio) > 0 }

// TranscodeStats collects TranscodeInfo from the FFmpeg processes of one
// stream; retries and seeks overwrite it. The zero value is ready to use.
type TranscodeStats struct {
	mu   sync.Mutex
	info TranscodeInfo
}

// Info returns the latest report. Its streams must not be modified.
func (s *TranscodeStats) Info() TranscodeInfo {
	if s == nil {
		return TranscodeInfo{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

func (s *TranscodeStats) set(info TranscodeInfo) {
	s.mu.Lock()
	s.info = info
	s.mu.Unlock()
}

type transcodeStatsKey struct{}

// WithTranscodeStats makes FFmpeg processes started with ctx report to s.
func WithTranscodeStats(ctx context.Context, s *TranscodeStats) context.Context {
	return context.WithValue(ctx, transcodeStatsKey{}, s)
}

// transcodeStatsWriter also feeds FFmpeg's stderr to the TranscodeStats of ctx.
func transcodeStatsWriter(ctx context.Context, stderr io.Writer) io.Writer {
	stats, _ := ctx.Value(transcodeStatsKey{}).(*TranscodeStats)
	if stats == nil {
		return stderr
	}
	return &transcodeStatsParser{next: stderr, stats: stats}
}

// reportAACOutput describes audio jobs, whose FFmpeg only logs errors.
func reportAACOutput(ctx context.Context, format string) {
	if stats, _ := ctx.Value(transcodeStatsKey{}).(*TranscodeStats); stats != nil {
		stats.set(TranscodeInfo{Output: MediaStreams{
			FormatNames: []string{format},
			Audio:       []AudioStream{{Codec: "aac", Channels: 2, SampleRate: 48000}},
		}})
	}
}

var (
	ffmpegStreamLine = regexp.MustCompile(`^Stream #(\d+:\d+)(?:\[\w+\])?(?:\([^)]*\))?: (Video|Audio): (.+)$`)
	// ffmpegMapLine: "Stream #0:0 -> #0:0 (hevc (native) -> h264 (libx264))".
	ffmpegMapLine = regexp.MustCompile(`^Stream #(\d+:\d+) -> #(\d+:\d+) \((.+)\)$`)
	// With -filter_complex: "Stream #0:0 (hevc) -> scale", "format -> Stream #0:0 (libx264)".
	ffmpegFilterInLine  = regexp.MustCompile(`^Stream #(\d+:\d+) \(.+\) -> `)
	ffmpegFilterOutLine = regexp.MustCompile(` -> Stream #(\d+:\d+) \((.+)\)$`)
	ffmpegEncoder       = regexp.MustCompile(`-> (\S+) \(([^()]+)\)$`)
	ffmpegProfile       = regexp.MustCompile(`^\S+ \(([^()/]+)\)`)
	ffmpegVideoSize     = regexp.MustCompile(`, (\d{2,5})x(\d{2,5})\b`)
	ffmpegFPS           = regexp.MustCompile(`, ([\d.]+) fps\b`)
	ffmpegAudioFormat   = regexp.MustCompile(`, (\d+) Hz, ([^,]+)`)
	ffmpegBitrate       = regexp.MustCompile(`bitrate=\s*([\d.]+)kbits/s`)
	ffmpegDuplicated    = regexp.MustCompile(`dup=\s*(\d+)`)
	ffmpegDropped       = regexp.MustCompile(`drop=\s*(\d+)`)
	ffmpegSpeed         = regexp.MustCompile(`speed=\s*([\d.]+)x`)
)

// ffmpegStream is one stream line; only one of the two is set.
type ffmpegStream struct {
	video *VideoStream
	audio *AudioStream
}

// transcodeStatsParser reads one FFmpeg run's stderr. exec writes it from a
// single goroutine.
type transcodeStatsParser struct {
	next  io.Writer
	stats *TranscodeStats

	line                 []byte
	output               bool
	inFormat, outFormat  string
	inStreams            map[string]ffmpegStream
	outStreams           map[string]ffmpegStream
	used                 map[string]bool   // mapped input streams
	encoders             map[string]string // by output stream; "copy" for copies
	bitrate, speed       float64
	duplicated, dropped  int
	inputOrder, outOrder []string
}

func (p *transcodeStatsParser) Write(b []byte) (int, error) {
	rest := b
	for {
		i := bytes.IndexAny(rest, "\r\n")
		if i < 0 {
			break
		}
		p.parse(string(append(p.line, rest[:i]...)))
		p.line, rest = p.line[:0], rest[i+1:]
	}
	if len(p.line)+len(rest) <= ffmpegStderrKeep {
		p.line = append(p.line, rest...)
	}
	return p.next.Write(b)
}

func (p *transcodeStatsParser) parse(line string) {
	line = strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "Input #"):
		p.output, p.inFormat = false, ffmpegFormat(line, ", from ")
	case strings.HasPrefix(line, "Output #"):
		p.output, p.outFormat = true, ffmpegFormat(line, ", to ")
	case strings.HasPrefix(line, "Stream #"), strings.Contains(line, "-> Stream #"):
		p.parseStream(line)
	case strings.Contains(line, "speed="):
		p.bitrate, p.speed = matchFloat(ffmpegBitrate, line), matchFloat(ffmpegSpeed, line)
		p.duplicated, p.dropped = int(matchFloat(ffmpegDuplicated, line)), int(matchFloat(ffmpegDropped, line))
	default:
		return
	}
	if len(p.outStreams) > 0 {
		p.stats.set(p.info())
	}
}

func (p *transcodeStatsParser) parseStream(line string) {
	if m := ffmpegStreamLine.FindStringSubmatch(line); m != nil {
		stream, ok := parseFFmpegStream(m[2], m[3])
		switch {
		case !ok:
		case p.output:
			putStream(&p.outStreams, &p.outOrder, m[1], stream)
		default:
			putStream(&p.inStreams, &p.inputOrder, m[1], stream)
		}
		return
	}
	if p.used == nil {
		p.used, p.encoders = map[string]bool{}, map[string]string{}
	}
	if m := ffmpegMapLine.FindStringSubmatch(line); m != nil {
		p.used[m[1]] = true
		p.encoders[m[2]] = m[3]
		if e := ffmpegEncoder.FindStringSubmatch(m[3]); e != nil {
			p.encoders[m[2]] = e[2]
			if e[2] == "native" {
				p.encoders[m[2]] = e[1]
			}
		}
		return
	}
	if m := ffmpegFilterInLine.FindStringSubmatch(line); m != nil {
		p.used[m[1]] = true
	}
	if m := ffmpegFilterOutLine.FindStringSubmatch(line); m != nil {
		p.encoders[m[1]] = m[2]
	}
}

func (p *transcodeStatsParser) info() TranscodeInfo {
	info := TranscodeInfo{Bitrate: p.bitrate, Speed: p.speed, Duplicated: p.duplicated, Dropped: p.dropped}
	info.Input.FormatNames = strings.Split(p.inFormat, ",")
	info.Output.FormatNames = strings.Split(p.outFormat, ",")
	for _, id := range p.inputOrder {
		if p.used[id] {
			info.Input.add(p.inStreams[id])
		}
	}
	for _, id := range p.outOrder {
		stream := p.outStreams[id]
		info.Output.add(stream)
		if encoder := p.encoders[id]; stream.video != nil && encoder != "copy" {
			info.Encoder = encoder
		}
		if stream.audio != nil {
			info.AudioCopied = p.encoders[id] == "copy"
		}
	}
	encoders := slices.Collect(maps.Values(p.encoders))
	info.Copied = len(encoders) > 0 && !slices.ContainsFunc(encoders, func(e string) bool { return e != "copy" })
	return info
}

func (m *MediaStreams) add(s ffmpegStream) {
	switch {
	case s.video != nil && m.Video == nil:
		m.Video = s.video
	case s.audio != nil:
		m.Audio = append(m.Audio, *s.audio)
	}
}

func putStream(streams *map[string]ffmpegStream, order *[]string, id string, s ffmpegStream) {
	if *streams == nil {
		*streams = map[string]ffmpegStream{}
	}
	if _, known := (*streams)[id]; !known {
		*order = append(*order, id)
	}
	(*streams)[id] = s
}

// ffmpegFormat is the format list of "Input #0, mov,mp4, from 'x':".
func ffmpegFormat(line, end string) string {
	_, format, _ := strings.Cut(line, ", ")
	format, _, _ = strings.Cut(format, end)
	return format
}

// parseFFmpegStream reads "hevc (Main 10), yuv420p10le(tv), 1280x720, 25 fps".
// Cover art is no stream.
func parseFFmpegStream(kind, desc string) (ffmpegStream, bool) {
	codec, _, _ := strings.Cut(desc, " ")
	codec = strings.TrimSuffix(codec, ",")
	if kind == "Audio" {
		audio := &AudioStream{Codec: codec}
		if m := ffmpegAudioFormat.FindStringSubmatch(desc); m != nil {
			audio.SampleRate, _ = strconv.Atoi(m[1])
			audio.Channels = ffmpegChannels(m[2])
		}
		return ffmpegStream{audio: audio}, true
	}
	if strings.Contains(desc, "(attached pic)") {
		return ffmpegStream{}, false
	}
	video := &VideoStream{Codec: codec, FPS: matchFloat(ffmpegFPS, desc)}
	if m := ffmpegProfile.FindStringSubmatch(desc); m != nil {
		video.Profile = profileName(codec, m[1])
	}
	if m := ffmpegVideoSize.FindStringSubmatch(desc); m != nil {
		video.Width, _ = strconv.Atoi(m[1])
		video.Height, _ = strconv.Atoi(m[2])
	}
	for _, trc := range []string{"smpte2084", "arib-std-b67"} {
		if strings.Contains(desc, trc) {
			video.ColorTransfer = trc
		}
	}
	return ffmpegStream{video: video}, true
}

// ffmpegChannels counts the channels of a layout: "stereo", "5.1(side)",
// "6 channels"; 0 when unknown.
func ffmpegChannels(layout string) int {
	layout, _, _ = strings.Cut(layout, "(")
	layout = strings.TrimSpace(layout)
	switch layout {
	case "mono":
		return 1
	case "stereo", "downmix":
		return 2
	case "quad":
		return 4
	}
	if count, ok := strings.CutSuffix(layout, " channels"); ok {
		n, _ := strconv.Atoi(count)
		return n
	}
	total := 0
	for part := range strings.SplitSeq(layout, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return 0
		}
		total += n
	}
	return total
}

func matchFloat(re *regexp.Regexp, s string) float64 {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	return f
}
