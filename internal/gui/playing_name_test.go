//go:build !(android || ios)

package gui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/soapcalls"
)

// writeTestVideos creates name in dir for each of names and returns the paths.
func writeTestVideos(t *testing.T, dir string, names ...string) []string {
	t.Helper()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = filepath.Join(dir, name)
		if err := os.WriteFile(paths[i], []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// rememberTestPositions turns on the saved positions.
func rememberTestPositions(t *testing.T) {
	t.Helper()
	preferences := fyne.CurrentApp().Preferences()
	preferences.SetBool(rememberPlaybackPositionPref, true)
	t.Cleanup(func() { preferences.RemoveValue(rememberPlaybackPositionPref) })
}

func pickTestMedia(t *testing.T, s *FyneScreen, path string) {
	t.Helper()
	fyne.DoAndWait(func() {
		if err := setCurrentMediaPath(s, path); err != nil {
			t.Error(err)
		}
	})
}

// requirePlaying checks that all the user sees of the cast is about media, not
// about the file picked for later.
func requirePlaying(t *testing.T, s *FyneScreen, media, picked string) {
	t.Helper()
	fyne.DoAndWait(func() {
		if status := s.playbackStatus.Text; !strings.HasSuffix(status, " · "+filepath.Base(media)) {
			t.Errorf("status = %q, want it to name %s", status, filepath.Base(media))
		}
		if got := s.nowPlayingPath(); got != media {
			t.Errorf("now playing %q, want %q", got, media)
		}
		if s.mediafile != picked {
			t.Errorf("selected %q, want %q", s.mediafile, picked)
		}
	})
	want, _, err := resolveResumeIdentity(media, "video")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.currentResumeSession(); got.Identity != want {
		t.Errorf("position saved for %q, want %q", got.Identity.MediaPath, want.MediaPath)
	}
}

// A device can take long to start. What the user picks meanwhile is for later:
// the cast keeps the name and the saved position of its own file.
func TestPickWhileLoadingKeepsPlayingName(t *testing.T) {
	newDLNACast := func(t *testing.T, onAction func(string)) *FyneScreen {
		s, _, _ := newSeekMediaTestScreen(t)
		renderer, _ := dlnaTestRenderer(t, "PLAYING")
		device := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			onAction(action)
			renderer.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(func() { stopActionSync(s); device.Close() })
		s.selectedDevice = devType{addr: device.URL, name: "TV", deviceType: devices.DeviceTypeDLNA}
		s.controlURL, s.eventURL, s.pinnedIP = device.URL, device.URL, "127.0.0.1"
		return s
	}
	tt := []struct {
		name string
		// start returns a screen ready to cast, which calls pick while it loads.
		start func(t *testing.T, pick func()) *FyneScreen
	}{
		{name: "DLNA", start: func(t *testing.T, pick func()) *FyneScreen {
			return newDLNACast(t, func(action string) {
				if action == "SetAVTransportURI" {
					pick()
				}
			})
		}},
		{name: "DLNA, last cast still stopping", start: func(t *testing.T, pick func()) *FyneScreen {
			s := newDLNACast(t, func(string) {})
			stopped := make(chan struct{})
			s.dlnaTeardownDone = stopped
			go func() {
				defer close(stopped)
				for !s.playbackStartupPending() && t.Context().Err() == nil {
					time.Sleep(time.Millisecond)
				}
				pick()
			}()
			return s
		}},
		{name: "Chromecast", start: func(t *testing.T, pick func()) *FyneScreen {
			s, conn := newChromecastQueueTest(t)
			s.httpserver, s.chromecastTranscode = nil, nil
			conn.onLoad = pick
			return s
		}},
		{name: "AirPlay", start: func(t *testing.T, pick func()) *FyneScreen {
			s, _ := newAirPlayQueueTest(t, newFakeAirPlaySession())
			s.airplayMedia = nil
			prepare := airplayPrepare
			airplayPrepare = func(ctx context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				pick()
				return prepare(ctx, req)
			}
			t.Cleanup(func() { stopActionSync(s) })
			return s
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var s *FyneScreen
			var files []string
			s = tc.start(t, sync.OnceFunc(func() { pickTestMedia(t, s, files[1]) }))
			rememberTestPositions(t)
			files = writeTestVideos(t, t.TempDir(), "started.mp4", "picked.mp4")
			s.SessionQueue = newSessionQueue(testQueueItems(files...), 0)
			s.mediafile, s.subsfile, s.Transcode, s.State = files[0], "", false, "Stopped"

			fyne.DoAndWait(func() { playAction(s) })
			waitUI(t, 10*time.Second, func() bool { return s.getScreenState() == "Playing" && !s.playbackStartupPending() })
			requirePlaying(t, s, files[0], files[1])
		})
	}
}

// The renderer goes on to the next item by itself. A file picked for later stays
// selected, and Cast plays it once the playlist is stopped.
func TestGaplessKeepsPickedMedia(t *testing.T) {
	tt := []struct {
		name   string
		picked bool
	}{
		{name: "another file picked", picked: true},
		{name: "playing item selected"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, playing, _, _, _ := newSeekRestartTest(t, nil)
			rememberTestPositions(t)
			files := writeTestVideos(t, t.TempDir(), "first.mp4", "second.mp4", "third.mp4")
			s.SessionQueue = newSessionQueue(testQueueItems(files...), 0)
			s.mediafile, s.Transcode = files[0], false
			s.httpserver = httphandlers.NewServer("127.0.0.1:0")
			s.tvdata.MediaPath, s.tvdata.Transcode = files[0], false
			s.selectedDevice.addr, s.controlURL, s.eventURL = playing.URL, playing.URL, playing.URL
			s.prepareResumeSession(files[0], "video/mp4")
			session := s.prepareDLNAMonitor(context.Background(), s.tvdata)
			next := &soapcalls.TVPayload{ControlURL: playing.URL, EventURL: playing.URL, PinnedIP: "127.0.0.1",
				MediaURL: "http://127.0.0.1:1/second.mp4", MediaPath: files[1], MediaType: "video/mp4", Seekable: true}
			session.queued.Store(next)
			want := files[1]
			if tc.picked {
				want = files[2]
				pickTestMedia(t, s, want)
			}

			// Shown until the renderer reports the next item's position.
			_ = s.CurrentPos.Set("00:40:00")
			_ = s.EndPos.Set("02:00:00")
			session.promote(next.MediaURL, session.monitorEpoch.Load())
			requirePlaying(t, s, files[1], want)

			stopActionSync(s)
			if at := s.prepareResumeSession(files[1], "video/mp4"); at != 0 {
				t.Errorf("Stop saved %ds of the item before for the next one", at)
			}
			fyne.DoAndWait(func() { playAction(s) })
			waitUI(t, 10*time.Second, func() bool { return s.getScreenState() == "Playing" && !s.playbackStartupPending() })
			requirePlaying(t, s, want, want)
		})
	}
}
