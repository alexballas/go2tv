package playback

import "errors"

var (
	// ErrPairingRequired: receiver needs a stored pairing before it accepts sessions.
	ErrPairingRequired = errors.New("pairing required")
	// ErrNotAccepted: the receiver's "would like to AirPlay" prompt was
	// declined or left unanswered.
	ErrNotAccepted = errors.New("request not accepted on the receiver")
	// ErrUnsupported: the renderer does not offer the requested operation.
	ErrUnsupported = errors.New("operation unsupported by renderer")
	// ErrFFmpegRequired: media needs FFmpeg (remux/transcode/still) and none is
	// available. Returned wrapped with ErrUnsupported.
	ErrFFmpegRequired = errors.New("FFmpeg required")
	// ErrNotMedia: a local file FFmpeg cannot read; neither the receiver nor
	// a transcode can play it. Returned wrapped with ErrUnsupported.
	ErrNotMedia = errors.New("not a playable media file")
	// ErrAirPlayNotStarted: item never became ready. AirPlay receivers send no
	// error for unplayable media; they stay unready forever.
	ErrAirPlayNotStarted = errors.New("airplay receiver could not play the media")
	// ErrAirPlayCannotFetch: receiver could not fetch the media URL, e.g. a
	// firewall blocks the media server. A transcode does not help.
	ErrAirPlayCannotFetch = errors.New("airplay receiver could not fetch the media")
	// ErrAirPlayFailed: receiver reported a playback error for the item.
	ErrAirPlayFailed = errors.New("airplay receiver reported a playback error")
	// ErrAirPlayPTPPorts: a PTP speaker needs UDP 319 and 320, which go2tv
	// could not open.
	ErrAirPlayPTPPorts = errors.New("airplay speaker needs UDP ports 319 and 320")
	// ErrAirPlayNoPTPReply: a PTP speaker never answered, e.g. a firewall.
	ErrAirPlayNoPTPReply = errors.New("airplay speaker did not answer PTP timing")
	// ErrAirPlaySetupRefused: a non-Apple receiver refused the session it
	// was asked for (no accept prompt), e.g. video on a speaker.
	ErrAirPlaySetupRefused = errors.New("airplay receiver refused the session setup")
)
