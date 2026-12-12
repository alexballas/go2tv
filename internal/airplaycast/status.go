package airplaycast

import (
	"context"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"go2tv.app/go2tv/v2/airplay"
)

// Player states, in the Chromecast vocabulary consumers already handle.
const (
	StateBuffering = "BUFFERING"
	StatePlaying   = "PLAYING"
	StatePaused    = "PAUSED"
	StateIdle      = "IDLE"
)

// Idle reasons qualifying StateIdle.
const (
	IdleFinished  = "FINISHED"
	IdleError     = "ERROR"
	IdleCancelled = "CANCELLED"
)

// LoadRequest is one item to play.
type LoadRequest struct {
	// URL is the http(s) media URL the receiver fetches.
	URL string
	// MediaType is how the item is queued; Auto queues .m3u8 as streaming.
	MediaType airplay.MediaType
	// Start is the position to start from; ignored for live items.
	Start time.Duration
	// Live marks an endless stream (radio): no seek, receiver duration ignored.
	Live bool
	// Image marks a still image rendered as video; it is queued as a file.
	Image bool
	// SubtitleTrack is the HLS subtitle rendition to show; -1 for none.
	SubtitleTrack int
	// Transcoded marks media go2tv re-encodes while the receiver plays it:
	// the receiver gets TranscodeStartTimeout to start it.
	Transcoded bool

	// Speakers (Config.AudioOnly) only: go2tv decodes URL with FFmpeg and
	// streams the audio, unless PCM opens it. Duration is the media length,
	// 0 when unknown; AudioTrack the one-based track, 0 the first.
	Duration   time.Duration
	AudioTrack int
	PCM        PCMOpener
}

// PCMOpener opens speaker audio from start: interleaved s16le PCM at
// airplay.AudioSampleRate with airplay.AudioChannels channels.
type PCMOpener func(ctx context.Context, start time.Duration) (io.ReadCloser, error)

// Status is the receiver state shared by the GUI, CLI and server mode.
type Status struct {
	// PlayerState is BUFFERING, PLAYING, PAUSED or IDLE.
	PlayerState string
	// IdleReason is FINISHED, ERROR or CANCELLED when IDLE.
	IdleReason string
	// Current and Duration are seconds; Duration is 0 for live and growing
	// items (take it from ffprobe).
	Current, Duration float64
	// ItemID changes on every Load; 0 means nothing was loaded.
	ItemID uint64
	Live   bool
	// SeekableEnd is the end of the seekable range in seconds; 0 when the
	// item cannot be seeked.
	SeekableEnd float64
	// Volume is the level (0..100) set through this client or read from the
	// receiver; valid only when VolumeKnown. While Muted it is the level
	// unmute restores.
	Volume      int
	VolumeKnown bool
	// Muted is set when the receiver sits at its lowest level, muted by this
	// client or left so by an earlier session.
	Muted bool
}

// playerState maps a receiver status. Some receivers report a paused item as
// "playing" at rate 0, but macOS events may carry no rate at all, so rate 0
// means paused only after our own Pause or once the receiver reported a rate.
func playerState(st airplay.Status, pausedByUs, rateSeen bool) (state, reason string) {
	switch {
	case st.Failed:
		return StateIdle, IdleError
	case st.State == "stopped" && st.Reason == "ended":
		return StateIdle, IdleFinished
	case st.State == "stopped":
		return StateIdle, IdleCancelled
	case st.State == "paused":
		return StatePaused, ""
	case st.State == "playing" && st.Rate == 0 && (pausedByUs || rateSeen):
		return StatePaused, ""
	case st.State == "playing":
		return StatePlaying, ""
	}
	return StateBuffering, ""
}

// seekableEnd is where the item can be seeked to, in seconds.
func seekableEnd(st airplay.Status) float64 {
	switch {
	case st.Live:
		return 0
	case !st.Seekable.Empty():
		return st.Seekable.End.Seconds()
	}
	return st.Duration.Seconds()
}

// streamingHLS reports whether rawURL is queued as an HLS stream under mt.
func streamingHLS(rawURL string, mt airplay.MediaType) bool {
	switch mt {
	case airplay.MediaTypeStreaming:
		return true
	case airplay.MediaTypeFile:
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".m3u8", ".m3u":
		return true
	}
	return false
}
