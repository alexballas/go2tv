package playback

import (
	"os"
	"path/filepath"
	"strings"

	"go2tv.app/go2tv/v3/utils"
)

type ChromecastURLPolicy struct {
	Transcode        bool
	DirectMediaURL   bool
	NeedsLocalServer bool
}

func ChromecastExternalURLPolicy(mediaURL, mediaType string, transcodeRequested bool, subtitlesPath string) ChromecastURLPolicy {
	transcode := ChromecastTranscodeEnabled(transcodeRequested, mediaURL, mediaType)
	// URL audio has an explicit AAC relay; local playback keeps its own policy.
	if transcodeRequested && strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "audio/") {
		transcode = true
	}
	_, hasSubtitles := ChromecastSubtitlePath(subtitlesPath)

	return ChromecastURLPolicy{
		Transcode:        transcode,
		DirectMediaURL:   !transcode,
		NeedsLocalServer: transcode || hasSubtitles,
	}
}

func ChromecastTranscodeEnabled(requested bool, mediaURL, mediaType string) bool {
	if !requested {
		return false
	}

	if utils.IsHLSStream(mediaURL, mediaType) {
		return false
	}

	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	// "/" is an undetected sniff (m2ts, raw AC-3...): the receiver can't take
	// it as-is, but FFmpeg can.
	return mediaType == "/" || strings.HasPrefix(mediaType, "video/")
}

func ChromecastSubtitlePath(subtitlesPath string) (string, bool) {
	if subtitlesPath == "" {
		return "", false
	}

	info, err := os.Stat(subtitlesPath)
	if err != nil || info.IsDir() {
		return "", false
	}

	switch strings.ToLower(filepath.Ext(subtitlesPath)) {
	case ".srt", ".vtt", ".ass", ".ssa":
		return subtitlesPath, true
	default:
		return "", false
	}
}
