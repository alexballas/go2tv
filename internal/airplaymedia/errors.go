package airplaymedia

import "errors"

var (
	// ErrFFmpegRequired reports media that only plays after a remux or
	// transcode while FFmpeg is missing.
	ErrFFmpegRequired = errors.New("AirPlay needs FFmpeg to play this file")
	// ErrImageNeedsFFmpeg reports an image without FFmpeg: the AirPlay play
	// queue has no image support, so images are rendered to a short video.
	ErrImageNeedsFFmpeg = errors.New("AirPlay needs FFmpeg to show images")
	// ErrNoMedia reports a Request without Media, Open or Stdin.
	ErrNoMedia = errors.New("airplaymedia: no media given")
	// ErrNoServer reports Register without an HTTP server.
	ErrNoServer = errors.New("airplaymedia: no HTTP server")
	// ErrCleanedUp reports Register after Cleanup.
	ErrCleanedUp = errors.New("airplaymedia: media already cleaned up")
)
