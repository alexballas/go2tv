package utils

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// inputSeek is how a transcode in container time (-copyts) starts at a seek.
type inputSeek struct {
	// from is the media time in seconds the input is read from.
	from float64
	// video and audio are filters dropping what comes before the seek, empty
	// where FFmpeg does that itself.
	video, audio string
}

// args are the input options.
func (s inputSeek) args() []string {
	if s.from <= 0 && s.video == "" {
		return nil
	}
	return []string{"-ss", strconv.FormatFloat(s.from, 'f', -1, 64)}
}

// outputArgs are the audio options. They need an audio stream to be mapped
// straight from the input.
func (s inputSeek) outputArgs() []string {
	if s.audio == "" {
		return nil
	}
	return []string{"-af", s.audio}
}

// findInputSeek makes picture and sound start together at seek seconds.
func findInputSeek(ctx context.Context, ffmpegPath string, input any, in string, seek int, logger *slog.Logger) inputSeek {
	if in == "pipe:0" || seek <= 0 {
		return inputSeek{}
	}
	cut, ok := findDecodeStart(ctx, ffmpegPath, input, in, seek, logger)
	if !ok {
		return inputSeek{from: float64(seek)}
	}
	start := cut.start + float64(seek)
	return inputSeek{
		from:  cut.at,
		video: fmt.Sprintf("trim=start=%.6f", start),
		audio: fmt.Sprintf("atrim=start=%.6f", start),
	}
}

// findDecodeStart finds the keyframe to decode from for a transcode to start
// at seek seconds, where FFmpeg does not find it itself: MPEG-TS seeks land
// between keyframes. The sound would start there and the picture come, or
// stand still until, the next keyframe seconds later.
func findDecodeStart(ctx context.Context, ffmpegPath string, input any, in string, seek int, logger *slog.Logger) (copySeek, bool) {
	if in == "pipe:0" || seek <= 0 || !isMPEGTSInput(input, in) {
		return copySeek{}, false
	}
	limit := mediaProbeTimeout + copySeekSearch
	if isHTTPInput(in) {
		// Slow links and torrents: a late picture beats a longer wait.
		limit = copySeekSlow
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cut, err := findCopySeek(ctx, ffmpegPath, input, in, seek, decodeSeekSnap)
	if err != nil {
		if logger != nil {
			logger.DebugContext(ctx, "seek keyframe probe failed", "function", "findDecodeStart", "error", err)
		}
		return copySeek{}, false
	}
	return cut, cut.exact && cut.origin <= float64(seek)
}

// isMPEGTSInput reports MPEG-TS by name, or by content where reading a little
// cannot disturb FFmpeg: not over HTTP nor from a FIFO.
func isMPEGTSInput(input any, in string) bool {
	name := in
	f, opened := input.(*os.File)
	switch {
	case opened:
		name = f.Name()
	case isHTTPInput(in):
		if u, err := url.Parse(in); err == nil {
			name = u.Path
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ts", ".m2ts", ".mts", ".m2t":
		return true
	}
	if isHTTPInput(in) {
		return false
	}
	if !opened {
		if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
			return false
		}
		var err error
		if f, err = os.Open(name); err != nil {
			return false
		}
		defer f.Close()
	}
	// ReadAt leaves the offset of a shared descriptor alone.
	head := make([]byte, 3*188+1)
	n, _ := f.ReadAt(head, 0)
	return isMPEGTS(head[:n])
}
