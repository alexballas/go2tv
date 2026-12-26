//go:build !(android || ios)

package gui

import (
	"sync"
	"testing"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/soapcalls"
)

// Clicking another device drops the DLNA session of an idle app. Doing so while
// a cast loads crashed the app, or left it loading with Stop out of reach.
func TestStartingCastOwnsSession(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.State = "Stopped"
	s.playbackStatus = newPlaybackStatusLabel("")
	s.SlideBar = newTappableSlider(s)
	want := func(phase string, inProgress bool) {
		t.Helper()
		if got := s.castInProgress(); got != inProgress {
			t.Fatalf("%s: cast in progress = %v, want %v", phase, got, inProgress)
		}
	}

	want("idle", false)
	_, finish, ok := s.beginPlaybackStartup("movie.mp4")
	if !ok {
		t.Fatal("startup refused")
	}
	finishStartup := sync.OnceFunc(finish)
	t.Cleanup(func() { finishStartup(); s.updateScreenState("Stopped") }) // workers end on failure too
	want("waiting for the renderer's reply", true)
	// The renderer took the media; playback is not confirmed yet.
	s.watchDLNAStartup(&soapcalls.TVPayload{}, defaultDLNAStartupWait)
	finishStartup()
	want("loading on the renderer", true)
	s.updateScreenState("Playing")
	want("playing", true)
	s.updateScreenState("Paused")
	want("paused", true)
	s.updateScreenState("Stopped")
	fyne.DoAndWait(func() {})
	want("stopped", false)
}
