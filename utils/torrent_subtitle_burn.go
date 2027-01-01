package utils

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/mkvsubs"
	"go2tv.app/go2tv/v3/internal/processutil"
)

const (
	torrentCaptionWindow = 10
	torrentCaptionFPS    = 25
	// bitmapCueLead is how many seconds before a seek bitmap cues are read, to
	// show one that is still on screen without reading the file from its start.
	bitmapCueLead = 60
)

type subtitleBurn struct {
	filter       string
	filterOrigin float64
	overlay      string
	bitmap       *EmbeddedSubtitle
	bitmapSeek   bool
	origin       float64
	// outputSeek is the source second at video time 0 when the output is not
	// in container time (-copyts): subtitles shift there instead.
	outputSeek float64
	// external subtitles count from the start of the media, which is at
	// mediaStart in container time (matchCopyTS).
	external   bool
	mediaStart float64
	cleanup    func()
}

// matchCopyTS prepares external subtitles for video in container time
// (-copyts). Embedded ones share that already.
func (b *subtitleBurn) matchCopyTS(ctx context.Context, ffmpegPath string, input any, in string) error {
	if !b.external {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, videoSyncProbeTimeout)
	defer cancel()
	start, err := formatTimeContext(ctx, ffmpegPath, input, in, "start_time")
	if err != nil {
		return fmt.Errorf("matchCopyTS: %w", err)
	}
	b.mediaStart = start
	return nil
}

// fromZero matches subtitles to video starting at 0 at source second seek.
func (b *subtitleBurn) fromZero(seek int) {
	b.outputSeek = float64(seek)
	// The caption stream starts at the seek too.
	b.origin = 0
}

// startEarlier matches subtitles to video that starts lead seconds before
// the seek of fromZero.
func (b *subtitleBurn) startEarlier(lead float64) {
	b.outputSeek -= lead
	b.origin += lead
}

// prepareSubtitleBurn keeps external captions on the existing file-filter path.
// Embedded torrent captions are rendered in bounded windows: FFmpeg's subtitles
// filter otherwise reads the entire track before producing its first frame.
func prepareSubtitleBurn(ctx context.Context, opts *TranscodeOptions) (*subtitleBurn, error) {
	burn := &subtitleBurn{cleanup: func() {}}
	if selected := opts.EmbeddedSubtitle; selected != nil && opts.SubsPath == "" {
		if selected.Track < 0 || selected.Path == "" {
			return burn, fmt.Errorf("invalid embedded subtitle source")
		}
		if selected.Bitmap {
			for _, filter := range []string{"overlay", "scale2ref"} {
				if !ffmpegFilterAvailable(opts.FFmpegPath, filter) {
					return burn, fmt.Errorf("bitmap subtitles require FFmpeg's %s filter", filter)
				}
			}
			burn.bitmap = selected
			burn.bitmapSeek = opts.SeekSeconds > 0
			return burn, nil
		}
		if ffmpegFilterAvailable(opts.FFmpegPath, "subtitles") {
			// Read local Matroska captions in windows too: libass's container
			// filter scans the entire movie before producing the first frame.
			if selected.PlainText {
				if source := localTextBurnSource(selected); source != nil {
					windowed, err := prepareWindowedSubtitleBurn(ctx, opts, source, selected.Track)
					if err == nil && windowed.overlay != "" {
						return windowed, nil
					}
					if ctx.Err() != nil {
						return burn, ctx.Err()
					}
				}
			}
			burn.filter = fmt.Sprintf("subtitles='%s':si=%d", escapeFFmpegPath(selected.Path), selected.Track)
			if selected.PlainText {
				burn.filter += subtitleBurnStyle(opts.SubtitleSize)
			}
			burn.filterOrigin = selected.StartTime
		}
		return burn, nil
	}
	if opts.SubsPath != "" || opts.TorrentSource == nil {
		if opts.SubsPath == "" || !ffmpegFilterAvailable(opts.FFmpegPath, "subtitles") {
			return burn, nil
		}
		fontsDir := ""
		if styledSubtitlePath(opts.SubsPath) {
			dir := opts.SubtitleFontsDir
			if dir == "" {
				dir = filepath.Dir(opts.SubsPath)
			}
			var err error
			fontsDir, err = copySubtitleFonts(ctx, dir)
			if err != nil {
				return burn, fmt.Errorf("prepare subtitle fonts: %w", err)
			}
		}
		subsPath, err := utf8SubtitleFile(opts.SubsPath)
		burn.cleanup = func() {
			if fontsDir != "" {
				_ = os.RemoveAll(fontsDir)
			}
			if subsPath != opts.SubsPath {
				_ = os.Remove(subsPath)
			}
		}
		if err != nil {
			return burn, fmt.Errorf("prepare subtitles: %w", err)
		}
		if ffmpegRefusesSubtitles(ctx, opts.FFmpegPath, subsPath) {
			return burn, errors.New("prepare subtitles: FFmpeg cannot read the file")
		}
		burn.filter = subtitleBurnFilter(subsPath, opts.SubtitleSize, fontsDir)
		burn.external = true
		return burn, nil
	}
	return prepareWindowedSubtitleBurn(ctx, opts, opts.TorrentSource, -1)
}

func prepareWindowedSubtitleBurn(ctx context.Context, opts *TranscodeOptions, source mediasource.Source, track int) (*subtitleBurn, error) {
	burn := &subtitleBurn{cleanup: func() {}}
	for _, filter := range []string{"subtitles", "overlay", "scale2ref"} {
		if !ffmpegFilterAvailable(opts.FFmpegPath, filter) {
			return burn, nil
		}
	}
	newParser := func(ctx context.Context) (*mkvsubs.Parser, float64, error) {
		parser := mkvsubs.NewForSubtitle(source, track)
		if track >= 0 {
			origin, err := parser.PrepareBurnForSeek(ctx, float64(opts.SeekSeconds))
			return parser, origin, err
		}
		origin, err := parser.PrepareBurn(ctx)
		return parser, origin, err
	}
	parser, origin, err := newParser(ctx)
	if errors.Is(err, mkvsubs.ErrNoSubtitles) {
		return burn, nil
	}
	if err != nil {
		return burn, fmt.Errorf("prepare torrent subtitles: %w", err)
	}
	assets, err := os.MkdirTemp("", "go2tv-torrent-captions-*")
	if err != nil {
		return burn, err
	}
	if err := parser.ExtractFonts(ctx, assets); err != nil {
		_ = os.RemoveAll(assets)
		return burn, fmt.Errorf("extract subtitle fonts: %w", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(assets)
		return burn, fmt.Errorf("listen for torrent captions: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var requests sync.WaitGroup
	var requestMu sync.Mutex
	closing := false
	firstParser := parser
	server := &http.Server{ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
		// Large socket buffers could let compressed blank frames pull many
		// future windows before the main encoder consumes the current one.
		if tcp, ok := conn.(*net.TCPConn); ok {
			if err := tcp.SetWriteBuffer(4 << 10); err != nil {
				opts.LogError("prepareSubtitleBurn", "limit caption buffer", err)
			}
		}
		return ctx
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMu.Lock()
		if closing {
			requestMu.Unlock()
			return
		}
		requests.Add(1)
		parser := firstParser
		firstParser = nil
		requestMu.Unlock()
		defer requests.Done()
		requestCtx, cancelRequest := context.WithCancel(r.Context())
		stop := context.AfterFunc(ctx, cancelRequest)
		defer stop()
		defer cancelRequest()
		// A fresh parser and zero-based image sequence make startup retries
		// deterministic. Only the current window reaches the renderer.
		written := &countingWriter{w: w}
		render := func() error {
			if parser == nil {
				var err error
				parser, _, err = newParser(requestCtx)
				if err != nil {
					return err
				}
			}
			return renderTorrentCaptions(requestCtx, written, opts, origin, assets, parser)
		}
		if err := render(); err != nil && requestCtx.Err() == nil {
			opts.LogError("renderTorrentCaptions", "torrent subtitle rendering failed", err)
			if written.n == 0 {
				// image2pipe needs dimensions even when caption preparation
				// fails. One transparent frame lets eof_action=pass preserve
				// the base video instead of aborting before its first frame.
				if err := png.Encode(w, image.NewNRGBA(image.Rect(0, 0, 640, 360))); err != nil {
					opts.LogError("renderTorrentCaptions", "caption fallback failed", err)
				}
			}
		}
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	burn.overlay = "http://" + listener.Addr().String() + "/captions"
	burn.origin = origin + float64(opts.SeekSeconds)
	burn.cleanup = func() {
		requestMu.Lock()
		closing = true
		requestMu.Unlock()
		cancel()
		_ = server.Close()
		<-done
		requests.Wait()
		_ = os.RemoveAll(assets)
	}
	return burn, nil
}

func (b *subtitleBurn) enabled() string {
	if b.overlay != "" || b.bitmap != nil {
		return "overlay"
	}
	return b.filter
}

// videoFilter evaluates text in its own timeline (embedded: the container's),
// then restores the video's timestamps. Seeks using -copyts already share the
// container's timeline.
func (b *subtitleBurn) videoFilter(copyTS bool) string {
	shift := b.filterOrigin + b.outputSeek
	if copyTS {
		shift = -b.mediaStart
	}
	if b.filter == "" || shift == 0 {
		return b.filter
	}
	origin := strconv.FormatFloat(shift, 'f', -1, 64)
	return joinVideoFilters("setpts=PTS+("+origin+")/TB", b.filter, "setpts=PTS-("+origin+")/TB")
}

// videoArgs overlays local bitmap tracks or adds a progressive torrent PNG input.
// Preserve input PTS, including nonzero media origins and transcoded seeks.
// pre filters the source video before the subtitle is composed (deinterlace).
func (b *subtitleBurn) videoArgs(pre, base, tail string, audioTrack int) []string {
	if b.bitmap != nil {
		// Match the subtitle canvas before scaling the composed video. Both
		// streams use the same input timestamps, including after a seek.
		input := 0
		shift := b.outputSeek
		var args []string
		if b.bitmapSeek {
			// Input seeking discards bitmap cues that started before the seek.
			// Read the subtitle track separately to retain an active cue; only
			// the primary input's video/audio is decoded and encoded.
			input = 1
			if from := b.outputSeek - bitmapCueLead; from > 0 {
				args = append(args, "-ss", strconv.FormatFloat(from, 'f', 6, 64))
				shift = bitmapCueLead
			}
			args = append(args, "-i", absLocalPath(b.bitmap.Path))
		}
		video := "[0:v:0]"
		var graph string
		if pre != "" {
			graph, video = "[0:v:0]"+pre+"[pre];", "[pre]"
		}
		subs := fmt.Sprintf("[%d:s:%d]", input, b.bitmap.Track)
		if b.bitmapSeek && b.outputSeek > 0 {
			// Not -itsoffset: FFmpeg takes a shift over 10s in MPEG-TS for a
			// discontinuity and undoes it.
			graph += subs + "setpts=PTS-" + strconv.FormatFloat(shift, 'f', -1, 64) + "/TB[cues];"
			subs = "[cues]"
		}
		graph += subs + video + "scale2ref[sub][video];[video][sub]overlay=eof_action=pass"
		graph = joinVideoFilters(graph, base, tail) + "[out]"
		return append(args, "-filter_complex", graph, "-map", "[out]", "-map", audioStreamMap(audioTrack))
	}
	graph := fmt.Sprintf("[0:v]%s[base];[1:v]setpts=PTS+%s/TB[sub];[sub][base]scale2ref[scaled][video];[video][scaled]overlay=eof_action=pass", joinVideoFilters(pre, base), strconv.FormatFloat(b.origin, 'f', -1, 64))
	graph = joinVideoFilters(graph, tail) + "[out]"
	return []string{
		"-f", "image2pipe", "-framerate", strconv.Itoa(torrentCaptionFPS),
		"-c:v", "png", "-probesize", "32", "-analyzeduration", "0",
		"-i", b.overlay, "-filter_complex", graph,
		"-map", "[out]", "-map", audioStreamMap(audioTrack),
	}
}

func (b *subtitleBurn) outputArgs() []string {
	if b.bitmap == nil || !b.bitmapSeek {
		return nil
	}
	// FFmpeg 8 can stall the separate bitmap input while the sought input's
	// audio waits for video. Keep its packets draining so subtitle heartbeats
	// and EOF reach the overlay. Stream copy avoids decoding duplicate A/V;
	// the null muxer writes no bytes to the renderer's stdout.
	return []string{
		"-map", "1:v:0?", "-map", "1:a:0?",
		"-map", fmt.Sprintf("1:s:%d", b.bitmap.Track),
		"-c", "copy", "-f", "null", "-",
	}
}

func renderTorrentCaptions(ctx context.Context, w io.Writer, opts *TranscodeOptions, origin float64, fontsDir string, parser *mkvsubs.Parser) error {
	metadata := parser.BurnMetadata()
	ext := ".srt"
	width, height := subtitleCanvasSize(metadata.Width, metadata.Height)
	if metadata.Styled() {
		ext = ".ass"
	}
	file, err := os.CreateTemp("", "go2tv-torrent-sub-*"+ext)
	if err != nil {
		return err
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	defer os.Remove(path)
	// Parser validates UTF-8. Keep the same styling as external burn-in.
	filter := fmt.Sprintf("subtitles='%s':fontsdir='%s'%s:alpha=1", escapeFFmpegPath(path), escapeFFmpegPath(fontsDir), subtitleBurnStyle(opts.SubtitleSize))
	if metadata.Styled() {
		filter = fmt.Sprintf("subtitles='%s':fontsdir='%s':alpha=1", escapeFFmpegPath(path), escapeFFmpegPath(fontsDir))
	}
	for start := origin + float64(opts.SeekSeconds); ; start += torrentCaptionWindow {
		if err := ctx.Err(); err != nil {
			return err
		}
		cues, err := parser.Window(ctx, start, start+torrentCaptionWindow)
		if err != nil {
			return err
		}
		var captions bytes.Buffer
		windowFilter := filter
		if metadata.Styled() {
			if err := writeASSWindow(&captions, metadata, cues); err != nil {
				return err
			}
			// Evaluate the original event timeline, even for a caption that
			// started before this window/seek. Clipping its start would restart
			// fades, karaoke, transforms and movement every ten seconds.
			windowFilter = fmt.Sprintf("setpts=PTS+%.9f/TB,%s,setpts=PTS-STARTPTS", start, filter)
		} else {
			for i, cue := range cues {
				from := max(0, cue.Start-start)
				until := min(torrentCaptionWindow, cue.End-start)
				fmt.Fprintf(&captions, "%d\n%s --> %s\n%s\n\n", i+1,
					strings.ReplaceAll(webVTTTimestamp(int64(from*1000)), ".", ","),
					strings.ReplaceAll(webVTTTimestamp(int64(until*1000)), ".", ","), cue.Text)
			}
			if len(cues) == 0 {
				// A future, invisible cue lets libass open an empty caption window.
				captions.WriteString("1\n00:00:11,000 --> 00:00:12,000\n_\n")
			}
		}
		if err := os.WriteFile(path, captions.Bytes(), 0600); err != nil {
			return err
		}
		command := exec.CommandContext(ctx, opts.FFmpegPath,
			"-nostdin", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("color=c=black@0:size=%dx%d:rate=%d:duration=%d,format=rgba", width, height, torrentCaptionFPS, torrentCaptionWindow),
			"-vf", windowFilter, "-c:v", "png", "-threads", "1", "-compression_level", "1", "-f", "image2pipe", "pipe:1")
		setSysProcAttr(command)
		command.Stdout = w
		var stderr bytes.Buffer
		command.Stderr = &stderr
		if err := processutil.Run(command); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("render torrent captions: %w: %s", err, tailFFmpegStderr(stderr.String()))
		}
	}
}

func subtitleCanvasSize(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return 640, 360
	}
	scale := min(1.0, 1920/float64(width), 1080/float64(height))
	return max(2, int(float64(width)*scale)/2*2), max(2, int(float64(height)*scale)/2*2)
}

func writeASSWindow(w io.Writer, metadata mkvsubs.BurnMetadata, cues []mkvsubs.Cue) error {
	header := metadata.Header
	if i := strings.Index(strings.ToLower(header), "[events]"); i >= 0 {
		header = header[:i]
	}
	ssa := metadata.Codec == "S_TEXT/SSA" || (strings.Contains(strings.ToLower(header), "[v4 styles]") && !strings.Contains(strings.ToLower(header), "[v4+ styles]"))
	first := "Layer"
	if ssa {
		first = "Marked"
	}
	if _, err := fmt.Fprintf(w, "%s\n[Events]\nFormat: %s, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n", header, first); err != nil {
		return err
	}
	// ASS collision handling depends on file read order, not packet timestamp.
	type event struct {
		cue    mkvsubs.Cue
		fields []string
		order  int
	}
	events := make([]event, 0, len(cues))
	for _, cue := range cues {
		fields := strings.SplitN(cue.Text, ",", 9)
		if len(fields) != 9 {
			return fmt.Errorf("invalid ASS subtitle packet")
		}
		order, err := strconv.Atoi(fields[0])
		if err != nil || order < 0 {
			return fmt.Errorf("invalid ASS subtitle read order: %q", fields[0])
		}
		events = append(events, event{cue, fields, order})
	}
	slices.SortStableFunc(events, func(a, b event) int { return cmp.Compare(a.order, b.order) })
	for _, event := range events {
		cue, fields := event.cue, event.fields
		layer := fields[1]
		if ssa {
			layer = "Marked=0"
		}
		if _, err := fmt.Fprintf(w, "Dialogue: %s,%s,%s,%s\n", layer, assTimestamp(cue.Start), assTimestamp(cue.End), strings.Join(fields[2:], ",")); err != nil {
			return err
		}
	}
	return nil
}

func assTimestamp(seconds float64) string {
	centiseconds := int64(seconds*100 + 0.5)
	return fmt.Sprintf("%d:%02d:%02d.%02d", centiseconds/360000, centiseconds/6000%60, centiseconds/100%60, centiseconds%100)
}
