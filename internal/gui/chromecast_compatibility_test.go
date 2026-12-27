//go:build !(android || ios)

package gui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
)

func TestChromecastCompatibilityDoesNotBlockWaitingTorrent(t *testing.T) {
	tt := []struct {
		name             string
		change           func(*FyneScreen)
		apply            bool
		cancel           bool
		initialTranscode bool
	}{
		{name: "same selection enables transcoding", apply: true},
		{name: "changed media ignores old result", change: func(s *FyneScreen) { s.mediafile = "replacement.mp4" }},
		{name: "changed device ignores old result", change: func(s *FyneScreen) { s.selectedDeviceType = devices.DeviceTypeDLNA }},
		{name: "changed ffmpeg ignores old result", change: func(s *FyneScreen) { s.ffmpegPath = "replacement-ffmpeg" }},
		{name: "shutdown cancels blocked probe", cancel: true},
		{name: "manual disable stays disabled", initialTranscode: true, change: func(s *FyneScreen) { s.TranscodeCheckBox.SetChecked(false) }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewApp()
			t.Cleanup(app.Quit)
			s := newQueueMediaSelectionTestScreen()
			parent, cancelParent := context.WithCancel(context.Background())
			t.Cleanup(cancelParent)
			s.torrent.ctx = parent
			session, path := newTestTorrentSession(t)
			s.mediafile = path
			s.selectedDeviceType = devices.DeviceTypeChromecast
			s.selectedDevice = devType{addr: "http://127.0.0.1:8009", deviceType: devices.DeviceTypeChromecast}
			ffmpeg, entered, release := torrentTestBlockedProbe(t)
			s.ffmpegPath = ffmpeg
			s.TranscodeCheckBox = widget.NewCheck("", func(checked bool) { s.Transcode = checked })
			s.TranscodeCheckBox.SetChecked(tc.initialTranscode)
			queue := &queuedUIDriver{Driver: app.Driver(), requests: make(chan queuedUIRequest, 16)}
			fyne.SetCurrentApp(&queuedUIApp{App: app, driver: queue})
			t.Cleanup(func() { fyne.SetCurrentApp(app) })
			nextUI := func() {
				t.Helper()
				select {
				case request := <-queue.requests:
					runQueuedUI(request)
				case <-time.After(5 * time.Second):
					t.Fatal("UI callback did not arrive")
				}
			}
			drainUI := func() {
				for {
					select {
					case request := <-queue.requests:
						runQueuedUI(request)
					default:
						return
					}
				}
			}

			returned := make(chan struct{})
			go func() {
				s.checkChromecastCompatibility()
				close(returned)
			}()
			t.Cleanup(func() { release(); <-returned })
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("device selection blocked on torrent codec probe")
			}
			nextUI()
			drainUI()
			waitForTorrentTestProbe(t, entered)
			if completed, _ := session.Progress(); completed != 0 {
				t.Fatal("test torrent unexpectedly downloaded data")
			}

			// Other user actions must run while the probe still needs data.
			responsive := false
			fyne.Do(func() {
				responsive = true
				if tc.change != nil {
					tc.change(s)
				}
			})
			drainUI()
			if !responsive || s.TranscodeCheckBox.Checked && !tc.initialTranscode {
				t.Fatal("pending codec probe blocked UI or changed transcoding early")
			}
			if tc.cancel {
				cancelParent()
			} else {
				release()
			}
			// Other tests' late updates can land in this queue too.
			for s.chromecastProbe != nil {
				nextUI()
			}
			if s.TranscodeCheckBox.Checked != tc.apply || s.Transcode != tc.apply {
				t.Fatalf("transcoding enabled = %v, want %v", s.TranscodeCheckBox.Checked, tc.apply)
			}
			drainUI()
			if s.PlayPause.Disabled() {
				t.Fatal("probe completion left Cast disabled")
			}
		})
	}
}

// Play stays disabled while the selected media is checked for the Chromecast.
// Next must start once the check ends instead of being dropped.
func TestSkipPlaysAfterCompatibilityCheck(t *testing.T) {
	tt := []struct {
		name     string
		stop     bool
		wantPlay bool
	}{
		{name: "plays when the check ends", wantPlay: true},
		{name: "Stop during the check cancels it", stop: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			current, next := filepath.Join(dir, "current.mp4"), filepath.Join(dir, "next.mp4")
			if err := os.WriteFile(next, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
				t.Fatal(err)
			}
			s, _ := newDLNAQueueStopTestScreen(t, current, next)
			ffmpeg, entered, release := torrentTestBlockedProbe(t)
			s.ffmpegPath, s.Transcode = ffmpeg, false
			s.videoFormats = []string{".mp4"}
			s.selectedDeviceType = devices.DeviceTypeChromecast
			s.TranscodeCheckBox = widget.NewCheck("", nil)
			played := make(chan struct{}, 1)
			renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if strings.Contains(r.Header.Get("SOAPAction"), "#Play\"") {
					played <- struct{}{}
				}
			}))
			t.Cleanup(renderer.Close)
			t.Cleanup(func() { stopActionSync(s) })
			s.tvdata.ControlURL = renderer.URL
			target := playbackTarget{
				device:     devType{addr: renderer.URL, deviceType: devices.DeviceTypeDLNA},
				controlURL: renderer.URL, eventURL: renderer.URL, pinnedIP: "127.0.0.1",
			}
			fyne.DoAndWait(func() { skipToMediaPathOnTargetAction(s, next, target) })
			waitForTorrentTestProbe(t, entered)
			if tc.stop {
				if err := s.waitDLNATeardown(context.Background()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
				fyne.DoAndWait(func() { stopAction(s) })
			}
			release()
			wait := 5 * time.Second
			if !tc.wantPlay {
				wait = 300 * time.Millisecond
			}
			select {
			case <-played:
				if !tc.wantPlay {
					t.Fatal("skip played after Stop")
				}
			case <-time.After(wait):
				if tc.wantPlay {
					t.Fatal("compatibility check dropped the skip")
				}
			}
			for s.playbackStartupPending() {
				time.Sleep(time.Millisecond)
			}
		})
	}
}
