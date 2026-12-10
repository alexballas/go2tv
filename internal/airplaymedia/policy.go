package airplaymedia

import (
	"mime"
	"net/url"
	"path"
	"slices"
	"strings"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/utils"
)

// URLPolicy is how a remote http(s) URL reaches the receiver (decision
// table rows 1-3).
type URLPolicy struct {
	// Form is FormDirectURL or FormLiveHLS.
	Form     Form
	PlayType airplay.MediaType
	Live     bool
	Seekable bool
	// Probe: finite media the receiver may not open by name; Prepare probes
	// the URL and runs the local decision table (FFmpeg required).
	Probe bool
	// Transcodable: FFmpeg can remux/transcode the URL (finite, not HLS), so a
	// refused direct play can retry with Request.ForceTranscode.
	Transcodable bool
	Reason       string
}

// Remote files AVPlayer opens as-is (row 2).
var (
	directURLExts  = []string{".mp4", ".m4v", ".mov", ".m4a", ".mp3", ".aac", ".wav", ".flac"}
	directURLTypes = []string{
		"video/mp4", "video/quicktime", "video/x-m4v",
		"audio/mp4", "audio/x-m4a", "audio/mpeg", "audio/mp3", "audio/aac", "audio/x-aac",
		"audio/wav", "audio/x-wav", "audio/flac", "audio/x-flac",
	}
)

// ExternalURLPolicy decides how to play a remote URL with Content-Type
// mediaType. HLS is never transcoded. Endless MP3/AAC radio plays directly
// as a file; only codecs AirPlay cannot play are relayed as live HLS, and
// only with FFmpeg.
func ExternalURLPolicy(mediaURL, mediaType string, live, haveFFmpeg bool) URLPolicy {
	switch {
	case utils.IsHLSStream(mediaURL, mediaType):
		return URLPolicy{Form: FormDirectURL, PlayType: airplay.MediaTypeStreaming, Live: live, Seekable: !live,
			Reason: "HLS stream: playing directly"}
	case live && haveFFmpeg && utils.AirPlayLiveAudioNeedsHLS(mediaType):
		return URLPolicy{Form: FormLiveHLS, PlayType: airplay.MediaTypeStreaming, Live: true,
			Reason: "Station format not supported by AirPlay: relaying as AAC"}
	case live:
		return URLPolicy{Form: FormDirectURL, PlayType: airplay.MediaTypeFile, Live: true,
			Reason: "Live stream: playing directly"}
	case directURL(mediaURL, mediaType):
		return URLPolicy{Form: FormDirectURL, PlayType: airplay.MediaTypeFile, Seekable: true, Transcodable: haveFFmpeg,
			Reason: "Compatible: playing directly"}
	case haveFFmpeg:
		return URLPolicy{Form: FormDirectURL, PlayType: airplay.MediaTypeFile, Seekable: true, Probe: true, Transcodable: true,
			Reason: "Checking remote media"}
	default:
		return URLPolicy{Form: FormDirectURL, PlayType: airplay.MediaTypeFile, Seekable: true,
			Reason: "FFmpeg missing: playing directly"}
	}
}

func directURL(mediaURL, mediaType string) bool {
	if slices.Contains(directURLExts, urlExt(mediaURL)) {
		return true
	}
	parsed, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		parsed = strings.ToLower(strings.TrimSpace(mediaType))
	}
	return slices.Contains(directURLTypes, parsed)
}

// urlExt is the lowercased extension of the URL path, with the dot.
func urlExt(mediaURL string) string {
	u, err := url.Parse(strings.TrimSpace(mediaURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(path.Ext(u.Path))
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}
