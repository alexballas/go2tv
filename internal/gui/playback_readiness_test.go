//go:build !(android || ios)

package gui

import (
	"testing"
	"time"

	ttwidget "github.com/alexballas/fyne-tooltip/widget"
	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/soapcalls"
)

func TestAudioAndImageSubtitlesResetDisableAndRecover(t *testing.T) {
	s, card := newMediaCardTestScreen(t)
	for _, tc := range []struct {
		path     string
		disabled bool
	}{
		{"track.mp3", true}, {"movie.mkv", false}, {"photo.jpg", true}, {"track.flac", true}, {"poster.PNG", true}, {"", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			card.subtitles.SetSelected(lang.L(subtitleExternal))
			s.subsfile = "captions.srt"
			s.mediafile = tc.path
			card.refresh()
			if !card.subtitles.Visible() || card.subtitles.Disabled() != tc.disabled {
				t.Fatalf("subtitles visible=%v disabled=%v", card.subtitles.Visible(), card.subtitles.Disabled())
			}
			if tc.disabled && (card.subtitles.Selected != lang.L(subtitleAutomatic) || s.subsfile != "" || s.CustomSubsCheck.Checked) {
				t.Fatalf("disabled subtitles mode=%q file=%q custom=%v", card.subtitles.Selected, s.subsfile, s.CustomSubsCheck.Checked)
			}
		})
	}
}

func TestCastButtonTooltipExplainsMissingRequirement(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.playbackStatus = newPlaybackStatusLabel("")
	s.playPauseToolTip = ttwidget.NewButton("Cast", nil)
	s.PlayPause = &s.playPauseToolTip.Button

	tests := []struct {
		name, device, media, want string
	}{
		{"device and media missing", "", "", "Select a device"},
		{"device missing", "", "track.mp3", "Select a device"},
		{"media missing", "device", "", "Choose media to cast"},
		{"ready", "device", "track.mp3", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.selectedDevice = devType{addr: tt.device}
			s.mediafile = tt.media
			// Control recomputation enables Cast before applying readiness.
			s.PlayPause.Enable()
			s.refreshPlaybackReadiness()
			if got := s.playPauseToolTip.ToolTip(); got != tt.want {
				t.Fatalf("tooltip=%q, want %q", got, tt.want)
			}
			if s.PlayPause.Disabled() != (tt.want != "") {
				t.Fatalf("Cast disabled=%v, missing requirement=%q", s.PlayPause.Disabled(), tt.want)
			}
		})
	}
}

func TestPlaybackReadinessKeepsLayoutAndDisablesIdleActions(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.playbackStatus = newPlaybackStatusLabel("")
	renderer := test.WidgetRenderer(s.playbackStatus)
	renderer.Layout(fyne.NewSize(400, 30))
	s.playbackStatus.MinSize()
	caption := renderer.Objects()[0].(*widget.RichText)
	s.Stop = widget.NewButton("Stop", nil)
	s.SlideBar = newTappableSlider(s)
	s.tvdata = &soapcalls.TVPayload{ControlURL: "http://renderer/control", Seekable: true}
	s.SlideBar.setDLNADuration(s.tvdata, 120)
	for _, tc := range []struct {
		state, media, status string
		active               bool
	}{
		{"Stopped", "", "Choose media to cast", false},
		{"Stopped", "track.mp3", "Ready to cast", false},
		{"Playing", "track.mp3", "Playing", true},
		{"Paused", "track.mp3", "Paused", true},
		{"Stopped", "track.mp3", "Ready to cast", false},
	} {
		t.Run(tc.state+tc.media, func(t *testing.T) {
			s.selectedDevice = devType{addr: "device", name: "Living Room"}
			s.State, s.mediafile = tc.state, tc.media
			s.refreshPlaybackReadiness()
			if got := caption.Segments[0].Textual(); got != tc.status+" · Living Room" {
				t.Fatalf("rendered status=%q, want %q", got, tc.status+" · Living Room")
			}
			if s.Stop.Disabled() == tc.active || s.SlideBar.Disabled() == tc.active {
				t.Fatal("idle/active actions incorrect")
			}
			if !s.playbackStatus.Visible() {
				t.Fatal("playback information disappeared")
			}
		})
	}
}

func TestAirPlayVolumeControlsNeverDial(t *testing.T) {
	tt := []struct {
		name string
		// warm keeps an idle client from an earlier cast.
		warm   bool
		action func(*FyneScreen)
	}{
		{name: "volume up without a client", action: func(s *FyneScreen) { volumeAction(s, true) }},
		{name: "mute without a client", action: muteAction},
		{name: "volume down beside an idle client", warm: true, action: func(s *FyneScreen) { volumeAction(s, false) }},
		{name: "mute beside an idle client", warm: true, action: muteAction},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newMediaCardTestScreen(t)
			s.Current = fyne.CurrentApp().NewWindow("go2tv")
			_, dials := withConnectedAirPlayClient(t, s)
			if !tc.warm {
				s.airplayClient = nil
			}
			before := dials.Load()
			s.selectedDevice, s.selectedDeviceType = testAirPlayDevice, devices.DeviceTypeAirPlay
			s.State = "Stopped"

			tc.action(s)

			// A temporary session would seize the receiver; the user is told
			// there is no cast instead.
			waitUI(t, 2*time.Second, func() bool { return s.ErrorVisible })
			if got := dials.Load() - before; got != 0 {
				t.Fatalf("volume control opened %d AirPlay sessions", got)
			}
			if s.isMuted() {
				t.Fatal("mute shown without a cast to mute")
			}
		})
	}
}

func TestSelectionChangeClosesIdleAirPlayClient(t *testing.T) {
	tt := []struct {
		name      string
		state     string
		wantClose bool
	}{
		{name: "playing cast keeps its client", state: "Playing"},
		{name: "idle client is closed", state: "Stopped", wantClose: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newMediaCardTestScreen(t)
			client, _ := withConnectedAirPlayClient(t, s)
			s.State = tc.state
			if !tc.wantClose {
				s.activeDevice = testAirPlayDevice
			}

			s.closeIdleAirPlayClient(tc.state)

			if tc.wantClose {
				waitUI(t, 2*time.Second, func() bool { return !client.IsConnected() })
				if s.reusableAirPlayClientForDevice(testAirPlayDevice) != nil {
					t.Fatal("closed client still reusable")
				}
				return
			}
			if !client.IsConnected() || s.activeAirPlayClient() != client {
				t.Fatal("selection change closed the playing AirPlay cast")
			}
		})
	}
}

func TestPlaybackReadinessAirPlay(t *testing.T) {
	tt := []struct {
		name        string
		deviceType  string
		unsupported bool
		hint        string
		wantVolume  bool
		wantStatus  string
	}{
		{name: "receiver with volume control", deviceType: devices.DeviceTypeAirPlay, wantVolume: true, wantStatus: "Ready to cast · Den Mac"},
		{name: "receiver without volume control", deviceType: devices.DeviceTypeAirPlay, unsupported: true, wantStatus: "Ready to cast · Den Mac"},
		{name: "other protocols keep volume", deviceType: devices.DeviceTypeDLNA, unsupported: true, wantVolume: true, wantStatus: "Ready to cast · Den Mac"},
		// The hint names the device; it must not be repeated.
		{name: "approval prompt is shown", deviceType: devices.DeviceTypeAirPlay, hint: "Accept the AirPlay request on Den Mac",
			wantVolume: true, wantStatus: "Accept the AirPlay request on Den Mac"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newMediaCardTestScreen(t)
			s.playbackStatus = newPlaybackStatusLabel("")
			s.VolumeUp, s.VolumeDown, s.MuteUnmute = widget.NewButton("+", nil), widget.NewButton("-", nil), widget.NewButton("", nil)
			s.selectedDevice = devType{addr: testAirPlayDevice.addr, name: "Den Mac", deviceType: tc.deviceType}
			s.selectedDeviceType = tc.deviceType
			s.mediafile = "movie.mp4"
			s.airplayVolumeUnsupported = tc.unsupported
			s.airplayStatus = tc.hint

			s.refreshPlaybackReadiness()

			for _, button := range []*widget.Button{s.VolumeUp, s.VolumeDown, s.MuteUnmute} {
				if button.Disabled() == tc.wantVolume {
					t.Fatalf("volume button disabled = %v, want %v", button.Disabled(), !tc.wantVolume)
				}
			}
			if s.playbackStatus.Text != tc.wantStatus {
				t.Fatalf("status = %q, want %q", s.playbackStatus.Text, tc.wantStatus)
			}
		})
	}
}
