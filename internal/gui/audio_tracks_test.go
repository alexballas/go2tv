//go:build !(android || ios)

package gui

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/radiobrowser"
	"go2tv.app/go2tv/v3/utils"
)

func TestMediaCardAudioPickerChoosesTrackForNextCast(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	movie := filepath.Join(t.TempDir(), "movie.mkv")
	if err := selectTestMedia(s, movie); err != nil {
		t.Fatal(err)
	}
	row := s.audioPicker.objects[0]
	if row.Visible() {
		t.Fatal("picker shown before tracks are known")
	}
	s.audio.mu.Lock()
	s.audio.tracks = []utils.AudioTrack{
		{Number: 1, Language: "jpn", Codec: "ac3", Channels: 6, Default: true},
		{Number: 2, Language: "eng", Codec: "aac", Channels: 2},
	}
	s.audio.mu.Unlock()
	s.refreshAudioPicker()
	picker := s.audioPicker.selectWidget
	if !row.Visible() || picker.Disabled() || picker.Selected != "Japanese · AC3 5.1 (default)" {
		t.Fatalf("picker visible=%v disabled=%v selected=%q", row.Visible(), picker.Disabled(), picker.Selected)
	}
	if track, transcode := s.audioCast(movie, false); track != 0 || transcode {
		t.Fatalf("source default re-streams: track=%d transcode=%v", track, transcode)
	}

	picker.SetSelectedIndex(1)
	for _, userTranscode := range []bool{false, true} {
		if track, transcode := s.audioCast(movie, userTranscode); track != 2 || !transcode {
			t.Fatalf("audioCast(transcode=%v) = %d %v, want 2 true", userTranscode, track, transcode)
		}
	}
	if s.castAudio() != 2 {
		t.Fatal("session lost the track needed for seek restarts")
	}

	s.State = "Playing"
	s.refreshAudioPicker()
	if !picker.Disabled() {
		t.Fatal("track changed during playback")
	}

	if err := selectTestMedia(s, filepath.Join(t.TempDir(), "other.mkv")); err != nil {
		t.Fatal(err)
	}
	if row.Visible() {
		t.Fatal("previous media's tracks shown for new media")
	}
	if track, transcode := s.audioCast(movie, false); track != 0 || transcode {
		t.Fatal("choice survived a media change")
	}
}

func TestAudioTrackFollowsTranscodeAndFFmpeg(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.TranscodeCheckBox = widget.NewCheck("", func(on bool) {
		s.Transcode = on
		s.audioTranscodeToggled(on)
	})
	movie := filepath.Join(t.TempDir(), "movie.mkv")
	if err := selectTestMedia(s, movie); err != nil {
		t.Fatal(err)
	}
	s.audio.mu.Lock()
	s.audio.tracks = []utils.AudioTrack{{Number: 1, Default: true}, {Number: 2}}
	s.audio.mu.Unlock()
	s.refreshAudioPicker()
	picker, transcode := s.audioPicker.selectWidget, s.TranscodeCheckBox

	picker.SetSelectedIndex(1)
	if !transcode.Checked || !s.Transcode {
		t.Fatal("other track did not turn Transcode on")
	}
	picker.SetSelectedIndex(0)
	if transcode.Checked {
		t.Fatal("default track kept the Transcode it turned on")
	}

	picker.SetSelectedIndex(1)
	transcode.SetChecked(false)
	if picker.SelectedIndex() != 0 || s.castAudioFor(movie) != 0 {
		t.Fatal("turning Transcode off kept the other track")
	}

	transcode.SetChecked(true)
	picker.SetSelectedIndex(1)
	picker.SetSelectedIndex(0)
	if !transcode.Checked {
		t.Fatal("default track turned off the user's Transcode")
	}

	transcode.SetChecked(false)
	picker.SetSelectedIndex(1)
	s.ffmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
	s.refreshAudioPicker()
	if s.audioPicker.objects[0].Visible() || transcode.Checked || s.castAudioFor(movie) != 0 {
		t.Fatal("track probed with the previous FFmpeg survived a path change")
	}
}

// A full re-encode costs AirPlay casts their 4K and HDR, so only the user's own
// Transcode may cause one, not one go2tv turned on.
func TestAirPlayTranscodesOnlyOnRequest(t *testing.T) {
	newScreen := func(t *testing.T, device string) *FyneScreen {
		s, _ := newMediaCardTestScreen(t)
		s.TranscodeCheckBox = widget.NewCheck("", func(on bool) {
			s.Transcode = on
			s.audioTranscodeToggled(on)
		})
		movie := filepath.Join(t.TempDir(), "movie.mkv")
		if err := selectTestMedia(s, movie); err != nil {
			t.Fatal(err)
		}
		s.audio.mu.Lock()
		s.audio.tracks = []utils.AudioTrack{{Number: 1, Default: true}, {Number: 2}}
		s.audio.mu.Unlock()
		s.selectedDeviceType = device
		s.refreshAudioPicker()
		return s
	}
	selectDevice := func(s *FyneScreen, device string) {
		s.selectedDeviceType = device
		s.syncTranscodeForDevice()
	}
	want := func(t *testing.T, s *FyneScreen, box bool, track int, transcode bool) {
		t.Helper()
		// The movie need not exist: its audio and Transcode come first.
		in, _ := desktopAirPlayInput(t.Context(), s)
		if s.TranscodeCheckBox.Checked != box || in.AudioTrack != track || in.Transcode != transcode {
			t.Fatalf("box=%v track=%d transcode=%v, want %v %d %v", s.TranscodeCheckBox.Checked, in.AudioTrack, in.Transcode, box, track, transcode)
		}
	}

	t.Run("another audio track", func(t *testing.T) {
		s := newScreen(t, devices.DeviceTypeAirPlay)
		s.audioPicker.selectWidget.SetSelectedIndex(1)
		want(t, s, false, 2, false)
		s.TranscodeCheckBox.SetChecked(true)
		want(t, s, true, 2, true)
		s.TranscodeCheckBox.SetChecked(false)
		want(t, s, false, 2, false)
	})
	t.Run("audio track chosen for another device", func(t *testing.T) {
		s := newScreen(t, devices.DeviceTypeDLNA)
		s.audioPicker.selectWidget.SetSelectedIndex(1)
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, false, 2, false)
		selectDevice(s, devices.DeviceTypeDLNA)
		if !s.TranscodeCheckBox.Checked {
			t.Fatal("DLNA does not show the Transcode its audio track needs")
		}
	})
	t.Run("Chromecast needed Transcode", func(t *testing.T) {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("ffmpeg not installed")
		}
		s := newScreen(t, devices.DeviceTypeChromecast)
		s.ffmpegPath, s.videoFormats = "ffmpeg", []string{".mkv"}
		movie := filepath.Join(t.TempDir(), "mpeg4.mkv")
		if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-c:v", "mpeg4", movie).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
		if err := selectTestMedia(s, movie); err != nil {
			t.Fatal(err)
		}
		s.checkChromecastCompatibility()
		s.workers.wait()
		fyne.DoAndWait(func() {})
		if !s.TranscodeCheckBox.Checked {
			t.Fatal("Chromecast check did not turn Transcode on")
		}
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, false, 0, false)

		selectDevice(s, devices.DeviceTypeChromecast)
		s.checkChromecastCompatibility()
		s.workers.wait()
		fyne.DoAndWait(func() {})
		if !s.TranscodeCheckBox.Checked {
			t.Fatal("back on Chromecast, the file it cannot play lost Transcode")
		}
		// Unticked and ticked again: now it is the user's.
		s.TranscodeCheckBox.SetChecked(false)
		s.TranscodeCheckBox.SetChecked(true)
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, true, 0, true)
	})
	turnOn := map[string]func(*testing.T, *FyneScreen){
		"audio track": func(_ *testing.T, s *FyneScreen) { s.audioPicker.selectWidget.SetSelectedIndex(1) },
		"Chromecast check": func(t *testing.T, s *FyneScreen) {
			if err := os.WriteFile(s.mediafile, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			s.selectedDeviceType = devices.DeviceTypeChromecast
			s.ffmpegPath, s.videoFormats = incompatibleMediaFFmpeg(t), []string{".mkv"}
			s.checkChromecastCompatibility()
			waitUI(t, 5*time.Second, func() bool { return s.TranscodeCheckBox.Checked })
		},
		"user": func(_ *testing.T, s *FyneScreen) { s.TranscodeCheckBox.SetChecked(true) },
	}
	otherSources := map[string]func(*FyneScreen){
		"MP3 station": func(s *FyneScreen) {
			s.selectRadioStation(radiobrowser.Station{UUID: "mp3", URL: "https://radio.test/live.mp3"})
		},
		"HLS station": func(s *FyneScreen) {
			s.selectRadioStation(radiobrowser.Station{UUID: "hls", URL: "https://radio.test/live.m3u8", HLS: 1})
		},
		// What the Cast Desktop toggle does, on and off.
		"Cast Desktop": func(s *FyneScreen) {
			before := s.transcodeChoice()
			s.Screencast = true
			s.TranscodeCheckBox.SetChecked(true)
			s.refreshAudioPicker()
			s.Screencast = false
			s.restoreTranscode(before)
		},
	}
	for by, turnOn := range turnOn {
		for source, use := range otherSources {
			t.Run("turned on by "+by+" before "+source, func(t *testing.T) {
				s := newScreen(t, devices.DeviceTypeDLNA)
				s.MediaText.OnChanged = s.mediaTextChanged
				turnOn(t, s)
				if !s.TranscodeCheckBox.Checked {
					t.Fatal("Transcode is off")
				}
				fyne.DoAndWait(func() { use(s) })
				if err := selectTestMedia(s, filepath.Join(t.TempDir(), "later.mkv")); err != nil {
					t.Fatal(err)
				}
				fyne.DoAndWait(func() { selectDevice(s, devices.DeviceTypeAirPlay) })
				want(t, s, by == "user", 0, by == "user")
			})
		}
	}
	t.Run("TV selected during Cast Desktop drops the Chromecast's Transcode", func(t *testing.T) {
		s := newScreen(t, devices.DeviceTypeChromecast)
		s.toggleTranscode(true)
		s.audio.mu.Lock()
		s.audio.compatTranscode = true
		s.audio.mu.Unlock()
		fyne.DoAndWait(func() {
			before := s.transcodeChoice()
			s.Screencast = true
			s.TranscodeCheckBox.SetChecked(true)
			selectDevice(s, devices.DeviceTypeDLNA)
			if !s.TranscodeCheckBox.Checked {
				t.Error("Transcode is off during Cast Desktop")
			}
			s.Screencast = false
			s.restoreTranscode(before)
		})
		if s.TranscodeCheckBox.Checked {
			t.Fatal("Transcode is on for the TV")
		}
	})
	t.Run("user's choice survives a device change", func(t *testing.T) {
		s := newScreen(t, devices.DeviceTypeDLNA)
		s.TranscodeCheckBox.SetChecked(true)
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, true, 0, true)
	})
	t.Run("running cast keeps its setting", func(t *testing.T) {
		s := newScreen(t, devices.DeviceTypeDLNA)
		s.audioPicker.selectWidget.SetSelectedIndex(1)
		s.setActiveDevice(devType{addr: "http://tv", deviceType: devices.DeviceTypeDLNA})
		s.State = "Playing"
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, true, 2, false)
		// Between two items of the running cast.
		s.State = "Stopped"
		selectDevice(s, devices.DeviceTypeAirPlay)
		want(t, s, true, 2, false)
	})
	for name, end := range map[string]func(*FyneScreen){
		"stopped":  stopAction,
		"finished": startAfreshPlayButton,
		// The renderer reported the end and nothing follows.
		"finished on DLNA": func(s *FyneScreen) {
			fyne.DoAndWait(func() { s.beginDLNAFollowup(playbackTarget{}, "", nil, false) })
		},
	} {
		t.Run("device changed during a cast that was "+name, func(t *testing.T) {
			s := newScreen(t, devices.DeviceTypeDLNA)
			s.SlideBar, s.CurrentPos, s.EndPos = newTappableSlider(s), binding.NewString(), binding.NewString()
			cast := func(from, to string) {
				s.setActiveDevice(devType{addr: "http://tv", deviceType: from})
				s.State = "Playing"
				selectDevice(s, to)
				end(s)
				fyne.DoAndWait(func() {})
			}
			s.audioPicker.selectWidget.SetSelectedIndex(1)
			cast(devices.DeviceTypeDLNA, devices.DeviceTypeAirPlay)
			// A ticked box that does nothing would hide how to force it.
			waitUI(t, 5*time.Second, func() bool { return !s.TranscodeCheckBox.Checked })
			want(t, s, false, 2, false)
			cast(devices.DeviceTypeAirPlay, devices.DeviceTypeDLNA)
			waitUI(t, 5*time.Second, func() bool { return s.TranscodeCheckBox.Checked })
		})
	}
}

// castAudioFor resolves a cast without the user's Transcode choice.
func (s *FyneScreen) castAudioFor(media string) int {
	track, _ := s.audioCast(media, false)
	return track
}
