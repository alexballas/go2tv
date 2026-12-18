package httphandlers

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go2tv.app/go2tv/v3/utils"
)

// PrepareDLNASubtitles makes direct-play receiver captions available as SRT.
// ASS override blocks are stripped from the served body. Only an unreadable
// sidecar (os.Open fails) falls back to casting without captions (URL path
// "/."); conversion and context errors remain fatal. Transcoded callers keep
// the original source so FFmpeg can burn ASS styling.
func PrepareDLNASubtitles(ctx context.Context, subtitleURL string, subtitles any, ffmpegPath string) (string, any, error) {
	parsed, err := url.Parse(subtitleURL)
	if err != nil {
		return "", nil, fmt.Errorf("parse subtitle URL: %w", err)
	}
	extension := strings.ToLower(filepath.Ext(parsed.Path))
	if subtitles == nil || extension == "" {
		return subtitleURL, subtitles, nil
	}
	if path, ok := subtitles.(string); ok && path == "" {
		return subtitleURL, subtitles, nil
	}
	switch extension {
	case ".srt", ".ass", ".ssa", ".vtt":
	default:
		return subtitleURL, subtitles, nil
	}

	var source io.Reader
	switch value := subtitles.(type) {
	case string:
		file, openErr := os.Open(value)
		if openErr != nil {
			// Cast without captions via the established no-caption path.
			parsed.Path = "/."
			parsed.RawPath = ""
			return parsed.String(), nil, nil
		}
		defer file.Close()
		source = file
	case io.ReadCloser:
		defer value.Close()
		source = value
	case io.Reader:
		source = value
	default:
		return "", nil, fmt.Errorf("unsupported subtitle source %T", subtitles)
	}
	converted, err := utils.SubtitlesReaderToSRT(ctx, source, extension, ffmpegPath)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, fmt.Errorf("convert DLNA subtitles: %w", err)
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, filepath.Ext(parsed.Path)) + ".srt"
	parsed.RawPath = ""
	return parsed.String(), converted, nil
}

// noSubtitlesSRT is a valid SRT whose only cue starts after any real media
// ends. DLNA has no "subtitles off" flag, so a direct-play TV shows the
// file's default embedded track unless an external one is advertised.
const noSubtitlesSRT = "1\n99:00:00,000 --> 99:00:01,000\n.\n\n"

// DLNANoSubtitles swaps the no-caption URL (path "/.") of a direct-play video
// for a route next to the media serving a never-shown SRT, so the TV hides
// its embedded tracks. ok is false when the URL stays: not video, or already
// captioned.
func DLNANoSubtitles(mediaURL, subtitleURL, mediaType string) (string, []byte, bool) {
	if !strings.HasPrefix(mediaType, "video/") {
		return subtitleURL, nil, false
	}
	subs, err := url.Parse(subtitleURL)
	if err != nil || subs.Path != "/." {
		return subtitleURL, nil, false
	}
	media, err := url.Parse(mediaURL)
	if err != nil {
		return subtitleURL, nil, false
	}
	subs.Path = path.Join(path.Dir(media.Path), "go2tv-no-subtitles.srt")
	subs.RawPath = ""
	return subs.String(), []byte(noSubtitlesSRT), true
}
