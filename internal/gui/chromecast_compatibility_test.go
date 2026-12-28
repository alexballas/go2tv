//go:build !(android || ios)

package gui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
			s.TranscodeCheckBox = widget.NewCheck("", func(on bool) { s.Transcode = on; s.audioTranscodeToggled(on) })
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

// incompatibleMediaFFmpeg is an FFmpeg whose probe finds video no Chromecast
// plays in any file.
func incompatibleMediaFFmpeg(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake probe requires a shell")
	}
	dir := t.TempDir()
	for name, script := range map[string]string{
		"ffmpeg":  "exit 0",
		"ffprobe": `sleep 0.1; printf '%s' '{"format":{"format_name":"avi"},"streams":[{"codec_type":"video","codec_name":"mpeg4"}]}'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "ffmpeg")
}

// Autoplay goes on on the Chromecast that plays, whatever is selected for
// later: a file it cannot play needs Transcode there.
func TestChromecastAutoplayChecksNextItem(t *testing.T) {
	for _, selected := range []string{devices.DeviceTypeDLNA, devices.DeviceTypeAirPlay, devices.DeviceTypeChromecast} {
		t.Run(selected+" selected", func(t *testing.T) {
			s, conn := newChromecastQueueTest(t)
			next := filepath.Join(filepath.Dir(s.mediafile), "next.avi")
			if err := os.WriteFile(next, []byte("RIFF\x00\x00\x00\x00AVI LIST"), 0o600); err != nil {
				t.Fatal(err)
			}
			s.ffmpegPath = incompatibleMediaFFmpeg(t)
			s.videoFormats = []string{".mp4", ".avi"}
			s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, next), 0)
			s.Transcode = false
			s.TranscodeCheckBox = widget.NewCheck("", func(on bool) { s.Transcode = on; s.audioTranscodeToggled(on) })
			s.selectedDevice, s.selectedDeviceType = devType{addr: "http://192.0.2.7:7000", deviceType: selected}, selected
			fyne.DoAndWait(func() {
				s.NextMediaCheck.SetChecked(true)
				finishChromecastMedia(s)
			})
			select {
			case media := <-conn.loaded:
				if media.ContentType != "video/mp4" {
					t.Fatalf("receiver got %s, want it transcoded", media.ContentType)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("next item did not play")
			}
		})
	}
}

// newCheckedSkipTest returns a screen casting movie.mp4 to a Chromecast with a
// device of type selected for later. The check of next.avi, which is next and
// which no Chromecast plays, blocks until release.
func newCheckedSkipTest(t *testing.T, selected string) (s *FyneScreen, conn *castCommandConn, entered string, release func()) {
	t.Helper()
	s, conn = newChromecastQueueTest(t)
	next := filepath.Join(filepath.Dir(s.mediafile), "next.avi")
	if err := os.WriteFile(next, []byte("RIFF\x00\x00\x00\x00AVI LIST"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ffmpegPath, entered, release = torrentTestBlockedProbe(t)
	// A last check may still start its probe, which writes to a folder that
	// is removed before the screen's own cleanup waits.
	t.Cleanup(func() { s.workers.stop(); s.workers.wait() })
	script := "#!/bin/sh\n" + torrentTestProbeGate + `printf '%s' '{"format":{"format_name":"avi"},"streams":[{"codec_type":"video","codec_name":"mpeg4"}]}'` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.ffmpegPath), "ffprobe"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s.videoFormats = []string{".mp4", ".avi"}
	s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, next), 0)
	s.Transcode = false
	s.TranscodeCheckBox = widget.NewCheck("", func(on bool) { s.Transcode = on; s.audioTranscodeToggled(on) })
	s.selectedDevice, s.selectedDeviceType = devType{addr: "http://192.0.2.7:7000", deviceType: selected}, selected
	return s, conn, entered, release
}

// The check of the next item is for the Chromecast that plays it. Once that cast
// is stopped, the device selected for later neither waits nor gets its Transcode.
func TestStopEndsCheckOfNextItem(t *testing.T) {
	for _, selected := range []string{devices.DeviceTypeDLNA, devices.DeviceTypeAirPlay} {
		t.Run(selected, func(t *testing.T) {
			s, conn, entered, release := newCheckedSkipTest(t, selected)
			fyne.DoAndWait(func() { skipNextAction(s) })
			waitForTorrentTestProbe(t, entered)
			fyne.DoAndWait(func() { stopAction(s) })
			waitUI(t, 3*time.Second, func() bool { return !s.PlayPause.Disabled() })
			release()
			s.workers.wait()
			fyne.DoAndWait(func() {
				if s.TranscodeCheckBox.Checked {
					t.Error("ended cast turned Transcode on")
				}
			})
			if len(conn.commands) > 0 {
				t.Fatalf("receiver got %q after Stop", <-conn.commands)
			}
		})
	}
}

// Transcode turned on for a Chromecast ends with its cast when a TV is selected.
func TestChromecastTranscodeEndsWithCast(t *testing.T) {
	s, conn, _, release := newCheckedSkipTest(t, devices.DeviceTypeDLNA)
	release()
	fyne.DoAndWait(func() { skipNextAction(s) })
	awaitAction(t, conn.commands, "LOAD next.avi")
	waitUI(t, 5*time.Second, func() bool { return s.getScreenState() == "Playing" && s.TranscodeCheckBox.Checked })
	fyne.DoAndWait(func() { stopAction(s) })
	waitUI(t, 5*time.Second, func() bool { return !s.TranscodeCheckBox.Checked })
}

// During the check of the next item, a seek must not bring the old one back, and
// other media picked for later must not be cast with it.
func TestActionsDuringCheckOfNextItem(t *testing.T) {
	t.Run("seek", func(t *testing.T) {
		s, conn, entered, release := newCheckedSkipTest(t, devices.DeviceTypeChromecast)
		fyne.DoAndWait(func() { skipNextAction(s) })
		waitForTorrentTestProbe(t, entered)
		fyne.DoAndWait(func() { chromecastTranscodedSeek(s, 60) })
		release()
		s.workers.wait()
		var got []string
		for len(conn.commands) > 0 {
			got = append(got, <-conn.commands)
		}
		if want := []string{"LOAD next.avi"}; !slices.Equal(got, want) {
			t.Fatalf("receiver got %q, want only the next item", got)
		}
	})
	t.Run("other media selected", func(t *testing.T) {
		s, conn, entered, release := newCheckedSkipTest(t, devices.DeviceTypeDLNA)
		other := filepath.Join(filepath.Dir(s.mediafile), "other.mp4")
		third := filepath.Join(filepath.Dir(s.mediafile), "third.avi")
		if err := os.WriteFile(third, []byte("RIFF\x00\x00\x00\x00AVI LIST"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, filepath.Join(filepath.Dir(s.mediafile), "next.avi"), third), 0)
		playing := resumePlaybackSession{Identity: resumeIdentity{MediaPath: s.mediafile}, Eligible: true}
		s.keepResumeSession(playing)
		fyne.DoAndWait(func() { skipNextAction(s) })
		waitForTorrentTestProbe(t, entered)
		fyne.DoAndWait(func() { skipNextAction(s) })
		fyne.DoAndWait(func() {
			if err := setCurrentMediaPath(s, other); err != nil {
				t.Error(err)
			}
		})
		release()
		waitUI(t, 5*time.Second, func() bool { return s.chromecastSkips.Load() == 0 && !s.PlayPause.Disabled() })
		if len(conn.commands) > 0 {
			t.Fatalf("receiver got %q with the captions and Transcode of other media", <-conn.commands)
		}
		fyne.DoAndWait(func() {
			if s.getScreenState() != "Playing" || s.mediafile != other {
				t.Errorf("%s with %q selected, want the old item playing on", s.getScreenState(), s.mediafile)
			}
			if s.currentResumeSession() != playing {
				t.Error("position of the old item is no longer saved")
			}
		})
	})
	t.Run("other media selected after a seek stopped the server", func(t *testing.T) {
		s, _, entered, release := newCheckedSkipTest(t, devices.DeviceTypeDLNA)
		fyne.DoAndWait(func() { skipNextAction(s) })
		waitForTorrentTestProbe(t, entered)
		s.cancelServerStop() // what the end of the old item's server does
		fyne.DoAndWait(func() {
			if err := setCurrentMediaPath(s, filepath.Join(filepath.Dir(s.mediafile), "other.mp4")); err != nil {
				t.Error(err)
			}
		})
		release()
		waitUI(t, 5*time.Second, func() bool {
			return s.chromecastSkips.Load() == 0 && s.getScreenState() == "Stopped" && s.getActiveDevice().addr == ""
		})
	})
	t.Run("other media selected after autoplay lost the receiver", func(t *testing.T) {
		s, _, entered, release := newCheckedSkipTest(t, devices.DeviceTypeDLNA)
		s.chromecastClient = nil
		fyne.DoAndWait(func() { s.NextMediaCheck.SetChecked(true); s.Fini() })
		waitForTorrentTestProbe(t, entered)
		time.Sleep(50 * time.Millisecond) // autoplay waits for the check now
		fyne.DoAndWait(func() {
			if err := setCurrentMediaPath(s, filepath.Join(filepath.Dir(s.mediafile), "other.mp4")); err != nil {
				t.Error(err)
			}
		})
		release()
		waitUI(t, 5*time.Second, func() bool { return s.getActiveDevice().addr == "" && s.httpserver == nil && !s.PlayPause.Disabled() })
	})
}

// The next item leaves the audio track behind that had turned Transcode on. That
// must not hide that it needs Transcode itself.
func TestNextItemTranscodedAfterAudioTrack(t *testing.T) {
	s, conn, entered, release := newCheckedSkipTest(t, devices.DeviceTypeChromecast)
	fyne.DoAndWait(func() {
		s.CustomSubsCheck.SetChecked(true)
		s.toggleTranscode(true)
		s.audio.mu.Lock()
		s.audio.media, s.audio.autoTranscode = "movie", true
		s.audio.mu.Unlock()
		skipNextAction(s)
	})
	waitForTorrentTestProbe(t, entered)
	release()
	select {
	case media := <-conn.loaded:
		if media.ContentType != "video/mp4" {
			t.Fatalf("receiver got %s, want it transcoded", media.ContentType)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("next item did not play")
	}
}
