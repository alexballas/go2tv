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
	// ErrSpeakerNeedsFFmpeg reports a speaker cast without FFmpeg, which
	// decodes all speaker audio. It matches ErrFFmpegRequired too.
	ErrSpeakerNeedsFFmpeg error = speakerFFmpegError{}
	// ErrSpeakerAudioOnly reports video or an image for a speaker.
	ErrSpeakerAudioOnly = errors.New("AirPlay speakers play audio only")
	// ErrNotMedia reports a local file or reader FFmpeg cannot read: no
	// direct play or transcode can play it.
	ErrNotMedia = errors.New("not a playable media file")
	// ErrNoMedia reports a Request without Media, Open or Stdin.
	ErrNoMedia = errors.New("airplaymedia: no media given")
	// ErrNoServer reports Register without an HTTP server.
	ErrNoServer = errors.New("airplaymedia: no HTTP server")
	// ErrCleanedUp reports Register after Cleanup.
	ErrCleanedUp = errors.New("airplaymedia: media already cleaned up")
)

type speakerFFmpegError struct{}

func (speakerFFmpegError) Error() string { return "AirPlay speakers need FFmpeg to play audio" }

func (speakerFFmpegError) Is(target error) bool { return target == ErrFFmpegRequired }
