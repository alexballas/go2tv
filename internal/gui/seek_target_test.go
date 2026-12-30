//go:build !(android || ios)

package gui

import (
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
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/soapcalls"
)

// A transcoded DLNA cast seeks by starting over. It must stay on its TV when
// the user has selected another device meanwhile.
func TestDLNATranscodeSeekStaysOnPlayingDevice(t *testing.T) {
	seeks := map[string]func(*FyneScreen){
		"skip button": func(s *FyneScreen) { seekToPosition(s, 60) },
		"slider": func(s *FyneScreen) {
			fyne.DoAndWait(func() {
				s.SlideBar.Value = 50
				s.SlideBar.seekDLNAAsync()
			})
		},
	}
	for name, seek := range seeks {
		for _, selected := range []string{devices.DeviceTypeDLNA, devices.DeviceTypeChromecast} {
			t.Run(name+" with "+selected+" selected", func(t *testing.T) {
				s, _ := newMediaCardTestScreen(t)
				s.playbackStatus = newPlaybackStatusLabel("")
				s.Current = fyne.CurrentApp().NewWindow("Seek")
				t.Cleanup(s.Current.Close)
				s.TranscodeCheckBox = widget.NewCheck("", nil)
				s.Transcode = true
				s.CurrentPos, s.EndPos = binding.NewString(), binding.NewString()
				s.SlideBar = newTappableSlider(s)
				s.SlideBar.Max = 100
				movie := filepath.Join(t.TempDir(), "movie.mp4")
				if err := os.WriteFile(movie, []byte("not really a movie"), 0o600); err != nil {
					t.Fatal(err)
				}
				s.mediafile = movie

				playing, playingActions := dlnaTestRenderer(t, "PLAYING")
				other, otherActions := dlnaTestRenderer(t, "STOPPED")
				t.Cleanup(func() { stopActionSync(s) })
				s.tvdata = &soapcalls.TVPayload{ControlURL: playing.URL, EventURL: playing.URL, PinnedIP: "127.0.0.1", Transcode: true, MediaDuration: 120}
				s.setActiveDevice(devType{addr: playing.URL, deviceType: devices.DeviceTypeDLNA})
				s.State = "Playing"
				s.selectedDevice = devType{addr: other.URL, deviceType: selected}
				s.selectedDeviceType = selected
				s.controlURL, s.eventURL, s.pinnedIP = other.URL, other.URL, "127.0.0.1"

				old := s.tvdata
				seek(s)
				awaitRestart(t, s, old)

				deadline := time.After(5 * time.Second)
				for {
					select {
					case action := <-playingActions:
						if action != "SetAVTransportURI" {
							continue
						}
						if got := s.getActiveDevice().addr; got != playing.URL {
							t.Fatalf("active device = %q, want the playing one", got)
						}
						if s.tvdata.FFmpegSeek != 60 {
							t.Fatalf("restarted at %ds, want 60", s.tvdata.FFmpegSeek)
						}
						return
					case action := <-otherActions:
						t.Fatalf("selected device got %s", action)
					case <-deadline:
						t.Fatal("playing device was not restarted")
					}
				}
			})
		}
	}
}

// newSeekRestartTest returns a screen casting movie.mp4 with Transcode to
// playing while other is selected. stopping blocks playing's Stop reply until
// it is closed.
func newSeekRestartTest(t *testing.T, stopping chan struct{}) (s *FyneScreen, playing, other *httptest.Server, playingActions, otherActions chan string) {
	t.Helper()
	ended := make(chan struct{})
	s, _ = newMediaCardTestScreen(t)
	s.playbackStatus = newPlaybackStatusLabel("")
	s.Stop = widget.NewButton("Stop", func() { stopAction(s) })
	s.Current = fyne.CurrentApp().NewWindow("Seek")
	t.Cleanup(s.Current.Close)
	s.TranscodeCheckBox = widget.NewCheck("", nil)
	s.Transcode = true
	s.CurrentPos, s.EndPos = binding.NewString(), binding.NewString()
	s.SlideBar = newTappableSlider(s)
	s.SlideBar.Max = 100
	s.mediafile = filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(s.mediafile, []byte("movie"), 0o600); err != nil {
		t.Fatal(err)
	}
	renderer, playingActions := dlnaTestRenderer(t, "PLAYING")
	playing = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stop := strings.Contains(r.Header.Get("SOAPAction"), "#Stop\"")
		renderer.Config.Handler.ServeHTTP(w, r)
		if stop && stopping != nil {
			select {
			case <-stopping:
			case <-ended: // a failed test never closes stopping
			}
		}
	}))
	t.Cleanup(playing.Close)
	other, otherActions = dlnaTestRenderer(t, "STOPPED")
	t.Cleanup(func() { stopActionSync(s) })
	t.Cleanup(func() { close(ended) })
	s.tvdata = &soapcalls.TVPayload{ControlURL: playing.URL, EventURL: playing.URL, PinnedIP: "127.0.0.1", MediaPath: s.mediafile, Transcode: true, MediaDuration: 120}
	s.setActiveDevice(devType{addr: playing.URL, deviceType: devices.DeviceTypeDLNA})
	s.State = "Playing"
	s.selectedDevice = devType{addr: other.URL, deviceType: devices.DeviceTypeDLNA}
	s.selectedDeviceType = devices.DeviceTypeDLNA
	s.controlURL, s.eventURL, s.pinnedIP = other.URL, other.URL, "127.0.0.1"
	return s, playing, other, playingActions, otherActions
}

// awaitRestart waits until the cast that replaces old's has started and all its
// startup work is over, UI updates included. Call it right after the seek.
func awaitRestart(t *testing.T, s *FyneScreen, old *soapcalls.TVPayload) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Microsecond) {
		s.torrent.mu.Lock()
		startup := s.torrent.startup
		s.torrent.mu.Unlock()
		if startup != nil {
			select {
			case <-startup.done:
				return
			case <-time.After(10 * time.Second):
				t.Fatal("restart did not finish")
			}
		}
		s.dlnaQueueMu.Lock()
		replaced := s.tvdata != nil && s.tvdata != old
		s.dlnaQueueMu.Unlock()
		if replaced && !s.playbackStartupPending() {
			fyne.DoAndWait(func() {})
			return
		}
	}
	t.Fatal("cast was not restarted")
}

func awaitAction(t *testing.T, actions chan string, want string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-actions:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("no %s", want)
		}
	}
}

// Until the renderer accepts the restarted stream there is no active device: a
// further seek must not take the selected one instead.
func TestDLNASeekDuringRestartStaysOnPlayingDevice(t *testing.T) {
	s, playing, _, actions, otherActions := newSeekRestartTest(t, nil)
	tv := s.tvdata
	s.dlnaCastDevice = s.getActiveDevice()
	s.clearActiveDevice()
	restartDLNATranscode(s, tv, 60, s.seekEpoch.Load())
	awaitRestart(t, s, tv)
	awaitAction(t, actions, "SetAVTransportURI")
	waitUI(t, 5*time.Second, func() bool { return s.getActiveDevice().addr == playing.URL })
	select {
	case action := <-otherActions:
		t.Fatalf("selected device got %s", action)
	default:
	}
}

func TestStopDuringSeekRestartEndsCast(t *testing.T) {
	stopping := make(chan struct{})
	s, _, _, actions, _ := newSeekRestartTest(t, stopping)
	fyne.DoAndWait(func() { s.SlideBar.SetValue(50) })
	done := make(chan struct{})
	go func() { restartDLNATranscode(s, s.tvdata, 60, s.seekEpoch.Load()); close(done) }()
	awaitAction(t, actions, "Stop")
	fyne.DoAndWait(func() {})
	fyne.DoAndWait(func() { test.Tap(s.Stop) })
	// The next cast need not wait for the old renderer.
	next := devType{addr: "http://next:8009", deviceType: devices.DeviceTypeChromecast}
	s.setActiveDevice(next)
	nextAction := s.nextChromecastActionID()
	close(stopping)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not end")
	}
	waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
	for len(actions) > 0 {
		if action := <-actions; action == "SetAVTransportURI" || action == "Play" {
			t.Fatalf("cast went on after Stop: %s", action)
		}
	}
	fyne.DoAndWait(func() {})
	if s.getActiveDevice() != next || !s.isChromecastActionCurrent(nextAction) {
		t.Fatal("the ended restart stopped the next cast")
	}
	if s.dlnaSeekRestart.Load() || s.ffmpegSeek.Load() != 0 || s.SlideBar.Value != 0 {
		t.Fatalf("next cast would start at %ds, slider at %v", s.ffmpegSeek.Load(), s.SlideBar.Value)
	}
}

// Another cast started while the TV still answers the restart's Stop replaces
// it: the old cast must not come back, nor get the next item.
func TestCastDuringSeekRestartReplacesIt(t *testing.T) {
	stopping := make(chan struct{})
	s, playing, _, actions, _ := newSeekRestartTest(t, stopping)
	s.selectedDevice, s.selectedDeviceType = devType{addr: "http://127.0.0.1:1", deviceType: devices.DeviceTypeChromecast}, devices.DeviceTypeChromecast
	done := make(chan struct{})
	go func() { restartDLNATranscode(s, s.tvdata, 60, s.seekEpoch.Load()); close(done) }()
	awaitAction(t, actions, "Stop")
	waitUI(t, 5*time.Second, func() bool { return s.PlayPause.Disabled() && !s.Stop.Disabled() })
	fyne.DoAndWait(func() { playAction(s) })
	close(stopping)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not end")
	}
	if target := traversalPlaybackTarget(s); target.device.addr == playing.URL {
		t.Fatal("Next would go to the replaced cast's TV")
	}
	fyne.DoAndWait(func() { stopAction(s) })
	waitUI(t, 10*time.Second, func() bool { return !s.playbackStartupPending() })
	for len(actions) > 0 {
		if action := <-actions; action == "SetAVTransportURI" || action == "Play" {
			t.Fatalf("replaced cast went on: %s", action)
		}
	}
}

// Selecting a TV while the running cast starts over must not take the Transcode
// away that go2tv turned on for it: the item after it needs it too.
func TestSeekRestartKeepsAutomaticTranscode(t *testing.T) {
	stopping := make(chan struct{})
	s, _, _, actions, _ := newSeekRestartTest(t, stopping)
	s.TranscodeCheckBox = widget.NewCheck("", func(on bool) { s.Transcode = on; s.audioTranscodeToggled(on) })
	fyne.DoAndWait(func() { s.toggleTranscode(true) })
	s.audio.mu.Lock()
	s.audio.compatTranscode = true
	s.audio.mu.Unlock()
	old := s.tvdata
	go restartDLNATranscode(s, old, 60, s.seekEpoch.Load())
	awaitAction(t, actions, "Stop")
	waitUI(t, 5*time.Second, func() bool { return s.getScreenState() == "Stopped" })
	fyne.DoAndWait(s.syncTranscodeForDevice)
	close(stopping)
	awaitRestart(t, s, old)
	if got := s.tvdata; !s.Transcode || !got.Transcode || got.FFmpegSeek != 60 {
		t.Fatalf("restarted with Transcode %v from %ds, Transcode is %v for the next item", got.Transcode, got.FFmpegSeek, s.Transcode)
	}
}

// Cast on another TV during a restart starts that cast from the beginning, not at
// the position the old one was seeking to.
func TestCastOnOtherTVDuringSeekRestart(t *testing.T) {
	stopping := make(chan struct{})
	s, playing, other, actions, _ := newSeekRestartTest(t, stopping)
	old := s.tvdata
	go restartDLNATranscode(s, old, 60, s.seekEpoch.Load())
	awaitAction(t, actions, "Stop")
	waitUI(t, 5*time.Second, func() bool { return s.getScreenState() == "Stopped" })
	fyne.DoAndWait(func() { playAction(s) })
	close(stopping)
	awaitRestart(t, s, old)
	if got := s.tvdata; got.ControlURL != other.URL || got.FFmpegSeek != 0 {
		t.Fatalf("cast on %s from %ds, want the selected TV from the start (old: %s)", got.ControlURL, got.FFmpegSeek, playing.URL)
	}
}

// Nothing is left to stop once a restart could not start.
func TestFailedSeekRestartDisablesStop(t *testing.T) {
	s, _, _, _, _ := newSeekRestartTest(t, nil)
	s.tvdata.PinnedIP = "not an address"
	restartDLNATranscode(s, s.tvdata, 60, s.seekEpoch.Load())
	waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() && s.Stop.Disabled() })
}

// Next pressed while the TV still answers the restart's own Stop.
func TestNextDuringSeekRestartPlaysNextItem(t *testing.T) {
	stopping := make(chan struct{})
	s, playing, _, actions, _ := newSeekRestartTest(t, stopping)
	next := filepath.Join(filepath.Dir(s.mediafile), "next.mp4")
	if err := os.WriteFile(next, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, next), 0)
	old := s.tvdata
	go seekToPosition(s, 60)
	awaitAction(t, actions, "Stop")
	fyne.DoAndWait(func() { skipNextAction(s) })
	close(stopping)
	awaitRestart(t, s, old)
	awaitAction(t, actions, "SetAVTransportURI")
	if got := s.tvdata; got.MediaPath != next || got.FFmpegSeek != 0 || got.ControlURL != playing.URL {
		t.Fatalf("cast %q from %ds on %s, want the next item on the playing TV", got.MediaPath, got.FFmpegSeek, got.ControlURL)
	}
}

// Next pressed while the TV still buffers the restarted cast, before it reports
// that it plays.
func TestNextAfterSeekRestartStaysOnPlayingDevice(t *testing.T) {
	s, playing, other, actions, otherActions := newSeekRestartTest(t, nil)
	next := filepath.Join(filepath.Dir(s.mediafile), "next.mp4")
	if err := os.WriteFile(next, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, next), 0)
	old := s.tvdata
	restartDLNATranscode(s, old, 60, s.seekEpoch.Load())
	awaitRestart(t, s, old)
	awaitAction(t, actions, "SetAVTransportURI")
	s.updateScreenState("Waiting")
	fyne.DoAndWait(func() { skipNextAction(s) })
	awaitAction(t, actions, "SetAVTransportURI")
	if got := s.tvdata; got.MediaPath != next || got.ControlURL != playing.URL || len(otherActions) > 0 {
		t.Fatalf("cast %q on %s with %s selected, want the next item on the playing TV", got.MediaPath, got.ControlURL, other.URL)
	}
}

// Losing the playing device must not unselect the one picked for later.
func TestFailedSeekRestartKeepsSelectedDevice(t *testing.T) {
	s, _, other, _, _ := newSeekRestartTest(t, nil)
	s.DeviceList = newDeviceList(s, &[]devType{})
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("SOAPAction"), "#SetAVTransportURI\"") {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(refuse.Close)
	s.tvdata.ControlURL, s.tvdata.EventURL = refuse.URL, refuse.URL
	s.setActiveDevice(devType{addr: refuse.URL, deviceType: devices.DeviceTypeDLNA})
	refused := s.tvdata
	restartDLNATranscode(s, refused, 60, s.seekEpoch.Load())
	awaitRestart(t, s, refused)
	waitUI(t, 10*time.Second, func() bool { return !s.playbackStartupPending() && s.getScreenState() == "Stopped" })
	fyne.DoAndWait(func() {})
	if s.controlURL != other.URL || s.selectedDevice.addr != other.URL {
		t.Fatalf("selected device lost: %q %q", s.controlURL, s.selectedDevice.addr)
	}
}

// The TV of a cast that has ended is no longer the one Next plays on, even while
// something else holds up the controls.
func TestNextAfterSeekedCastEndedUsesSelectedDevice(t *testing.T) {
	s, _, other, _, _ := newSeekRestartTest(t, nil)
	old := s.tvdata
	restartDLNATranscode(s, old, 60, s.seekEpoch.Load())
	awaitRestart(t, s, old)
	fyne.DoAndWait(func() {
		s.beginDLNAFollowup(autoPlayPlaybackTarget(s), "", s.dlnaMonitor, false) // the end of the last item
		s.torrent.mu.Lock()
		s.torrent.cancelDone = make(chan struct{})
		s.torrent.mu.Unlock()
		got := traversalPlaybackTarget(s).device.addr
		s.torrent.mu.Lock()
		s.torrent.cancelDone = nil
		s.torrent.mu.Unlock()
		if got != other.URL {
			t.Errorf("Next plays on %s, want the selected %s", got, other.URL)
		}
	})
}

// startingMedia runs started while a cast of it starts.
type startingMedia struct {
	mediasource.Source
	started func()
}

func (m *startingMedia) MIME() string { m.started(); return "video/mp4" }
func (m *startingMedia) URL() string  { return "http://127.0.0.1:1/movie.mp4" }

// A second seek while the first one starts the cast over goes where it was asked.
func TestSeekDuringSeekRestartStartup(t *testing.T) {
	s, _, _, _, _ := newSeekRestartTest(t, nil)
	old, first, second := s.tvdata, sync.Once{}, make(chan struct{})
	t.Cleanup(mediasource.Register(s.mediafile, &startingMedia{started: func() {
		first.Do(func() {
			startup := s.playbackStartupContext()
			go func() { defer close(second); restartDLNATranscode(s, old, 90, s.seekEpoch.Load()) }()
			<-startup.Done() // the second seek has begun
		})
	}}))
	restartDLNATranscode(s, old, 60, s.seekEpoch.Load())
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("second seek did not end")
	}
	awaitRestart(t, s, old)
	if s.tvdata.FFmpegSeek != 90 {
		t.Fatalf("cast from %ds, want 90", s.tvdata.FFmpegSeek)
	}
}

// A seek back to the start must not land on the position remembered for the file.
func TestDLNATranscodeSeekToStartIgnoresSavedPosition(t *testing.T) {
	s, _, _, _, _ := newSeekRestartTest(t, nil)
	if err := os.WriteFile(s.mediafile, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
		t.Fatal(err)
	}
	fyne.CurrentApp().Preferences().SetBool(rememberPlaybackPositionPref, true)
	if s.prepareResumeSession(s.mediafile, "video/mp4"); !s.resumeSession.Eligible {
		t.Fatal("position of the movie is not remembered")
	}
	s.persistResumeProgress(60, 120, true)
	old := s.tvdata
	seekToPosition(s, 0)
	awaitRestart(t, s, old)
	if s.tvdata.FFmpegSeek != 0 {
		t.Fatalf("cast from %ds, want the start", s.tvdata.FFmpegSeek)
	}
}
