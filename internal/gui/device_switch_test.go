//go:build !(android || ios)

package gui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"

	"go2tv.app/go2tv/v3/devices"
)

// Clicking another device drops the DLNA session of an idle app. Doing so while
// a cast loads crashed the app, or left it loading with Stop out of reach.
func TestStartingDLNACastOwnsSession(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.State = "Stopped"
	s.playbackStatus = newPlaybackStatusLabel("")
	s.Current = fyne.CurrentApp().NewWindow("Switch")
	t.Cleanup(s.Current.Close)
	s.CurrentPos, s.EndPos = binding.NewString(), binding.NewString()
	s.SlideBar = newTappableSlider(s)

	asked, answer := make(chan struct{}), make(chan struct{})
	ask, release := sync.OnceFunc(func() { close(asked) }), sync.OnceFunc(func() { close(answer) })
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == "SUBSCRIBE" {
			w.Header().Set("SID", "uuid:switch")
			w.Header().Set("TIMEOUT", "Second-300")
		}
		if strings.Contains(r.Header.Get("SOAPAction"), "#Play\"") {
			ask()
			<-answer
		}
	}))
	t.Cleanup(func() { release(); stopActionSync(s); renderer.Close() })
	s.controlURL, s.eventURL = renderer.URL, renderer.URL
	s.selectedDevice = devType{addr: renderer.URL, deviceType: devices.DeviceTypeDLNA}
	s.mediafile = filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(s.mediafile, []byte("movie"), 0o600); err != nil {
		t.Fatal(err)
	}

	if s.castInProgress() {
		t.Fatal("idle app claims a cast")
	}
	playAction(s)
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("renderer was not asked to play")
	}
	if !s.castInProgress() {
		t.Fatal("cast the renderer has not accepted yet counts as idle")
	}
	release()
	waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
	if state := s.getScreenState(); state == "Playing" || !s.castInProgress() {
		t.Fatalf("accepted but unconfirmed cast counts as idle (state %q)", state)
	}
	s.EmitMsg("Playing")
	if !s.castInProgress() {
		t.Fatal("playing cast counts as idle")
	}
	stopActionSync(s)
	if s.castInProgress() {
		t.Fatal("stopped cast still owns the session")
	}
}
