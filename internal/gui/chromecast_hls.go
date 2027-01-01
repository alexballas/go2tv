package gui

import (
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/utils"
)

// startChromecastHLS serves a transcode as HLS when media is eligible (a
// path to a local file or torrent of known length) and returns the playlist
// URL, "" for a progressive stream. The receiver seeks HLS natively, to
// startSeconds first, and reports source positions, so the restart-on-seek
// state (mediaDuration, ffmpegSeek) is cleared like for direct play.
// FFmpeg encodes from now on: stop ends it when the cast does not load.
func startChromecastHLS(screen *FyneScreen, server *httphandlers.HTTPserver, media any, sourceType string, tcOpts *utils.TranscodeOptions, startSeconds int) (hlsURL string, stop func()) {
	hlsURL = server.StartChromecastHLS(utils.ChromecastHLSCandidate{
		Media: media, MediaType: sourceType, Transcode: tcOpts != nil, Duration: screen.mediaDuration,
	}, tcOpts, startSeconds)
	if hlsURL == "" {
		return "", func() {}
	}
	screen.mediaDuration = 0
	screen.ffmpegSeek.Store(0)
	return hlsURL, server.StopChromecastHLS
}
