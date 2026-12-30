//go:build !(android || ios)

package gui

import (
	"context"
	"slices"

	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/utils"
)

// airplayMediaRequest is the Prepare request of in. Generated output goes to
// a per-item dir under os.TempDir (Prepare's default).
func airplayMediaRequest(screen *FyneScreen, in airplayPlayInput) airplaymedia.Request {
	return airplayBaseRequest(screen, in)
}

// airplayInstallServer publishes srv as the media server and returns the
// one it replaces.
func airplayInstallServer(screen *FyneScreen, srv *httphandlers.HTTPserver) *httphandlers.HTTPserver {
	ctx, cancel := context.WithCancel(context.Background())
	screen.dlnaQueueMu.Lock()
	prev, prevCancel := screen.httpserver, screen.cancelServerStop
	screen.httpserver = srv
	screen.serverStopCTX, screen.cancelServerStop = ctx, cancel
	screen.dlnaQueueMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	return prev
}

// airplayClearServer unpublishes srv if it is still the media server.
func airplayClearServer(screen *FyneScreen, srv *httphandlers.HTTPserver) {
	screen.dlnaQueueMu.Lock()
	if screen.httpserver != srv {
		screen.dlnaQueueMu.Unlock()
		return
	}
	cancel := screen.cancelServerStop
	screen.httpserver = nil
	screen.serverStopCTX, screen.cancelServerStop = nil, nil
	screen.dlnaQueueMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func airplayServerInstalled(screen *FyneScreen, srv *httphandlers.HTTPserver) bool {
	return screen.currentHTTPServer() == srv
}

// airplayTeardownBarrier publishes the teardown barrier the next cast waits
// on (waitDLNATeardown); close done when the teardown finished.
func airplayTeardownBarrier(screen *FyneScreen) (prev <-chan struct{}, done chan struct{}) {
	done = make(chan struct{})
	screen.dlnaQueueMu.Lock()
	prev = screen.dlnaTeardownDone
	screen.dlnaTeardownDone = done
	screen.dlnaQueueMu.Unlock()
	return prev, done
}

// airplayContinuesAfterFinish reports that Fini starts another item.
func airplayContinuesAfterFinish(screen *FyneScreen) bool {
	return screen.Medialoop || (screen.NextMediaCheck != nil && screen.NextMediaCheck.Checked)
}

// airplayItemStarted arms (or cancels) the image auto-skip timer: an image
// never finishes on its own.
func airplayItemStarted(screen *FyneScreen, in airplayPlayInput) {
	mediaType := in.MediaType
	if in.Image && mediaType == "" {
		mediaType = "image/"
	}
	screen.configureImageAutoSkipTimer(mediaType, in.MediaPath)
}

// airplayCompatMediaKey is the selected media the compatibility check is for.
func airplayCompatMediaKey(screen *FyneScreen) string {
	return screen.mediafile
}

// airplayNoteInput is what desktopAirPlayInput would cast now of a file with
// streams s, as far as the format decision goes. It changes nothing.
func airplayNoteInput(screen *FyneScreen, s *utils.MediaStreams) airplayPlayInput {
	in := airplayPlayInput{MediaPath: screen.mediafile}
	audioMedia, _ := screen.audioTrackMedia()
	in.AudioTrack, in.Transcode = screen.airplayAudioChoice(audioMedia, screen.Transcode)
	torrent, automatic := torrentMediaSelected(screen), !screen.CustomSubsCheck.Checked
	selected := screen.SelectInternalSubs.SelectedIndex()
	switch {
	case selected >= 0 && !torrent:
		in.EmbeddedSubtitle = selected + 1
	case screen.subsfile != "":
		in.SubtitlePath = screen.subsfile
	case torrent:
		in.AutoSubtitles = automatic
	case automatic && slices.ContainsFunc(s.Subtitles, func(sub utils.SubtitleStream) bool { return !sub.Bitmap }):
		in.SubtitlePath = airplayExtractedSubtitle
	}
	return in
}

// airplayShowMuted sets the mute button when it differs: after a level change
// (which unmutes the receiver), a poll or the end of the session.
func airplayShowMuted(screen *FyneScreen, muted bool) {
	if screen.MuteUnmute == nil || screen.isMuted() == muted {
		return
	}
	setMuteUnmuteView(muted, screen)
}
