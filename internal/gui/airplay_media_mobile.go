//go:build android || ios

package gui

import (
	"context"
	"errors"
	"fmt"

	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/utils"
)

// airplayMediaRequest is the Prepare request of in. content:// media come
// through in.Open; generated output goes to the app cache (cleaned up at
// start by cleanupMobileCacheTempFiles).
func airplayMediaRequest(screen *FyneScreen, in airplayPlayInput) airplaymedia.Request {
	req := airplayBaseRequest(screen, in)
	if dir, err := mobileCacheDir(); err == nil {
		req.WorkDir = dir
	}
	return req
}

// airplayInstallServer publishes srv as the media server and returns the
// one it replaces.
func airplayInstallServer(screen *FyneScreen, srv *httphandlers.HTTPserver) *httphandlers.HTTPserver {
	prev, prevCancel := screen.httpserver, screen.cancelServerStop
	ctx, cancel := context.WithCancel(context.Background())
	screen.httpserver = srv
	screen.serverStopCTX, screen.cancelServerStop = ctx, cancel
	if prevCancel != nil {
		prevCancel()
	}
	return prev
}

// airplayClearServer unpublishes srv if it is still the media server.
func airplayClearServer(screen *FyneScreen, srv *httphandlers.HTTPserver) {
	if screen.httpserver != srv {
		return
	}
	cancel := screen.cancelServerStop
	screen.httpserver = nil
	screen.serverStopCTX, screen.cancelServerStop = nil, nil
	if cancel != nil {
		cancel()
	}
}

func airplayServerInstalled(screen *FyneScreen, srv *httphandlers.HTTPserver) bool {
	return screen.httpserver == srv
}

// airplayTeardownBarrier: mobile casts do not wait for a previous teardown.
func airplayTeardownBarrier(*FyneScreen) (<-chan struct{}, chan struct{}) {
	return nil, nil
}

// airplayContinuesAfterFinish reports that Fini starts another item.
func airplayContinuesAfterFinish(screen *FyneScreen) bool {
	return screen.Medialoop
}

// airplayItemStarted: mobile has no image auto-skip.
func airplayItemStarted(*FyneScreen, airplayPlayInput) {}

// airplayCompatMediaKey is the selected media the compatibility check is
// for: the path of a file:// URI (pass that to checkAirPlayCompatibility),
// else the URI, which the check skips.
func airplayCompatMediaKey(screen *FyneScreen) string {
	switch {
	case screen.mediafile == nil:
		return ""
	case screen.mediafile.Scheme() == "file":
		return screen.mediafile.Path()
	}
	return screen.mediafile.String()
}

// airplayNoteInput is what airplayMobileFileInput would cast now of a file
// with streams s, as far as the format decision goes. It changes nothing.
func airplayNoteInput(screen *FyneScreen, s *utils.MediaStreams) airplayPlayInput {
	in := airplayPlayInput{MediaPath: screen.mediafile.Path()}
	audioMedia, _ := screen.audioTrackMedia()
	audioFile := mediamodel.KindForPath(in.MediaPath) == mediamodel.MediaKindAudio
	in.AudioTrack, in.Transcode = screen.airplayAudioChoice(audioMedia, screen.Transcode && !audioFile)
	track, automatic := screen.tracks.track, mobileAutomaticSubtitles(screen)
	switch {
	case screen.subsfile != nil:
		in.SubtitlePath = screen.subsfile.Path()
	case automatic && torrentMediaSelected(screen):
		in.AutoSubtitles = true
	case (automatic || screen.tracks.mode == mobileSubsEmbedded) && track >= 0 && track < len(s.Subtitles) && !s.Subtitles[track].Bitmap:
		in.SubtitlePath = airplayExtractedSubtitle
	}
	return in
}

// airplayShowMuted sets the mute button: after a level change (which unmutes
// the receiver), a poll or the end of the session.
func airplayShowMuted(screen *FyneScreen, muted bool) {
	if screen.MuteUnmute == nil {
		return
	}
	if muted {
		setMuteUnmuteView("Unmute", screen)
		return
	}
	setMuteUnmuteView("Mute", screen)
}

// airplayScreencastPrepare: mobile has no desktop capture.
func airplayScreencastPrepare(context.Context, *FyneScreen, airplaymedia.Request) (*airplaymedia.Prepared, error) {
	return nil, fmt.Errorf("airplayScreencastPrepare: %w", errors.ErrUnsupported)
}

// airplayJobDied: mobile has no desktop capture.
func airplayJobDied(*FyneScreen, *airplaymedia.Prepared) {}
