//go:build !(android || ios)

package gui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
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

				seek(s)

				deadline := time.After(5 * time.Second)
				for {
					select {
					case action := <-playingActions:
						if action != "SetAVTransportURI" {
							continue
						}
						waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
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
