package airplaymedia

import "errors"

var (
	// ErrFFmpegRequired reports media that only plays after a remux or
	// transcode while FFmpeg is missing.
	ErrFFmpegRequired = errors.New("AirPlay needs FFmpeg to play this file")
	// ErrImageNeedsFFmpeg reports an image without FFmpeg: the AirPlay play
	// queue has no image support, so images are rendered to a short video.
	ErrImageNeedsFFmpeg = errors.New("AirPlay needs FFmpeg to show images")
	// ErrDolbyVisionFFmpeg reports Dolby Vision profile 5 that needs a remux
	// while FFmpeg is older than 6.1: it drops the dvh1 tag and dvcC record,
	// and the receiver shows wrong colors without them.
	ErrDolbyVisionFFmpeg = errors.New("AirPlay needs FFmpeg 6.1 or newer to play this Dolby Vision file")
	// ErrNoMedia reports a Request without Media, Open or Stdin.
	ErrNoMedia = errors.New("airplaymedia: no media given")
	// ErrNoServer reports Register without an HTTP server.
	ErrNoServer = errors.New("airplaymedia: no HTTP server")
	// ErrCleanedUp reports Register after Cleanup.
	ErrCleanedUp = errors.New("airplaymedia: media already cleaned up")
)
