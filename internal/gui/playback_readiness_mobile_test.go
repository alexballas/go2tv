//go:build android || ios

package gui

import (
	"testing"
	"time"

	"github.com/alexballas/refyne/v2/storage"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
)

// Mobile hides the status row while playback is active; startup must still
// tell the user something is happening instead of showing an empty bar.
func TestMobilePlaybackStatusShowsLoadingDuringStartup(t *testing.T) {
	tt := []struct {
		name          string
		state         string
		airplayStatus string
		wantStatus    string
		wantVisible   bool
	}{
		{name: "starting", state: "Stopped", wantStatus: "Loading media… · Living Room", wantVisible: true},
		{name: "switching while playing", state: "Playing", wantVisible: false},
		// macOS holds the connect until its prompt is answered.
		{name: "airplay accept prompt", state: "Stopped", airplayStatus: "Accept the AirPlay request on Living Room",
			wantStatus: "Accept the AirPlay request on Living Room", wantVisible: true},
		{name: "airplay pairing", state: "Stopped", airplayStatus: "Pairing with Living Room…",
			wantStatus: "Pairing with Living Room…", wantVisible: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s := newMobileTorrentTestScreen(t)
			s.playbackStatus = widget.NewLabel("")
			s.timeline = widget.NewSlider(0, 100)
			s.radioSong.label = widget.NewLabel("")
			s.radioDetail = widget.NewLabel("")
			s.radioRow = widget.NewLabel("")
			s.selectedDevice = devType{name: "Living Room", addr: "http://tv"}
			s.State = tc.state
			s.playbackStarting = true
			s.airplayStatus = tc.airplayStatus

			s.refreshPlaybackStatus()

			if s.playbackStatus.Visible() != tc.wantVisible {
				t.Fatalf("status visible=%v, want %v", s.playbackStatus.Visible(), tc.wantVisible)
			}
			if tc.wantVisible && s.playbackStatus.Text != tc.wantStatus {
				t.Fatalf("status=%q, want %q", s.playbackStatus.Text, tc.wantStatus)
			}
		})
	}
}

// AirPlay volume needs the playing cast's session; a receiver that refused
// volume control must not keep offering the buttons.
func TestMobileVolumeAvailableForAirPlay(t *testing.T) {
	mac := devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tt := []struct {
		name        string
		state       string
		active      devType
		unsupported bool
		want        bool
	}{
		{name: "playing", state: "Playing", active: mac, want: true},
		{name: "volume unsupported", state: "Playing", active: mac, unsupported: true},
		{name: "no session", state: "Stopped"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := connectedAirPlayClient(t, mac.addr)
			s := &FyneScreen{
				State:              tc.state,
				activeDevice:       tc.active,
				selectedDevice:     mac,
				selectedDeviceType: devices.DeviceTypeAirPlay,
			}
			s.airplayClient = client
			s.airplayVolumeUnsupported = tc.unsupported

			if got := s.volumeAvailable(); got != tc.want {
				t.Fatalf("volumeAvailable = %v, want %v", got, tc.want)
			}
		})
	}
}

// Discovery reselects the selected row every few seconds; that must not
// reset the device or drop the AirPlay connection a cast is using.
func TestMobileDeviceReselection(t *testing.T) {
	mac := devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tv := devType{name: "TV", addr: "http://192.0.2.11:1400", deviceType: devices.DeviceTypeDLNA}
	tt := []struct {
		name       string
		selected   devType
		controlURL string
		pick       devType
		want       bool
	}{
		{name: "same airplay receiver", selected: mac, pick: mac, want: true},
		{name: "other device", selected: mac, pick: tv},
		{name: "same dlna renderer", selected: tv, controlURL: "http://192.0.2.11:1400/ctl", pick: tv, want: true},
		// Tapping a renderer whose lookup failed retries it.
		{name: "dlna lookup failed", selected: tv, pick: tv},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s := &FyneScreen{selectedDevice: tc.selected, selectedDeviceType: tc.selected.deviceType, controlURL: tc.controlURL}
			if got := s.keepsDeviceSelection(tc.pick); got != tc.want {
				t.Fatalf("keepsDeviceSelection = %v, want %v", got, tc.want)
			}
		})
	}
}

// Switching devices closes an idle AirPlay connection but never the one a
// cast is starting or playing on.
func TestMobileSelectionClosesIdleAirPlayClient(t *testing.T) {
	mac := devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tt := []struct {
		name       string
		state      string
		active     devType
		wantClosed bool
	}{
		{name: "idle after playback", state: "Stopped", wantClosed: true},
		{name: "starting on its receiver", state: "Stopped", active: mac},
		{name: "playing", state: "Playing", active: mac},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := connectedAirPlayClient(t, mac.addr)
			s := &FyneScreen{State: tc.state, activeDevice: tc.active}
			s.airplayClient = client

			s.closeIdleAirPlayClient(tc.state)

			if detached := s.airplayClient == nil; detached != tc.wantClosed {
				t.Fatalf("client detached = %v, want %v", detached, tc.wantClosed)
			}
			deadline := time.Now().Add(2 * time.Second)
			for tc.wantClosed && client.IsConnected() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if connected := client.IsConnected(); connected == tc.wantClosed {
				t.Fatalf("client connected = %v, want %v", connected, !tc.wantClosed)
			}
		})
	}
}

// The AirPlay check only feeds the note: Cast must not wait for it.
func TestMobileCastAvailableDuringAirPlayCheck(t *testing.T) {
	s := newMobileTorrentTestScreen(t)
	s.playbackStatus = widget.NewLabel("")
	s.timeline = widget.NewSlider(0, 100)
	s.radioSong.label, s.radioDetail, s.radioRow = widget.NewLabel(""), widget.NewLabel(""), widget.NewLabel("")
	s.mediafile = storage.NewFileURI("/media/movie.mkv")
	s.selectedDevice = devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	s.selectedDeviceType = devices.DeviceTypeAirPlay
	airplayRT(s).compatProbe = &airplayCompatProbe{key: airplayCompatKey{airplayCompatMediaKey(s), s.ffmpegPath}}

	setPlayPauseView("", s)

	if want := "Checking media compatibility… · Mac"; s.playbackStatus.Text != want {
		t.Fatalf("status = %q, want %q", s.playbackStatus.Text, want)
	}
	if s.PlayPause.Disabled() {
		t.Fatal("Cast waits for the check")
	}
}
