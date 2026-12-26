//go:build !(android || ios)

package gui

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/soapcalls"
)

// newSeekMediaTestScreen returns a screen with movie.mp4 and its subtitles
// selected, and the paths of both.
func newSeekMediaTestScreen(t *testing.T) (s *FyneScreen, movie, subs string) {
	t.Helper()
	s, _ = newMediaCardTestScreen(t)
	s.playbackStatus = newPlaybackStatusLabel("")
	s.Current = fyne.CurrentApp().NewWindow("Seek")
	t.Cleanup(s.Current.Close)
	s.TranscodeCheckBox = widget.NewCheck("", nil)
	s.Transcode = true
	s.CurrentPos, s.EndPos = binding.NewString(), binding.NewString()
	s.SlideBar = newTappableSlider(s)
	s.SlideBar.Max = 100
	dir := t.TempDir()
	movie, subs = filepath.Join(dir, "movie.mp4"), filepath.Join(dir, "movie.srt")
	for path, data := range map[string]string{
		movie:                           "movie",
		subs:                            "1\n00:01:01,000 --> 00:01:05,000\nMovie line\n",
		filepath.Join(dir, "other.mp4"): "other",
		filepath.Join(dir, "other.srt"): "1\n00:01:01,000 --> 00:01:05,000\nOther line\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.mediafile, s.subsfile = movie, subs
	return s, movie, subs
}

// The user picks what to watch next while a transcoded cast plays. Seeking must
// not switch to it, nor take its subtitles.
func TestDLNATranscodeSeekKeepsPlayingMedia(t *testing.T) {
	other := func(s *FyneScreen, name string) string { return filepath.Join(filepath.Dir(s.mediafile), name) }
	tt := []struct {
		name     string
		selected func(*FyneScreen)
		wantSubs string // relative to the movie, "" for its own
	}{
		{name: "another file", selected: func(s *FyneScreen) { s.subsfile, s.mediafile = other(s, "other.srt"), other(s, "other.mp4") }},
		{name: "nothing", selected: func(s *FyneScreen) { s.subsfile, s.mediafile = "", "" }},
		{name: "a URL", selected: func(s *FyneScreen) {
			s.ExternalMediaURL.SetChecked(true)
			s.MediaText.SetText("http://127.0.0.1:1/live.mp4")
		}},
		{name: "Cast Desktop", selected: func(s *FyneScreen) { s.Screencast = true }},
		// The same file stays selected: its new subtitles are meant for it.
		{name: "other subtitles", wantSubs: "other.srt", selected: func(s *FyneScreen) {
			s.CustomSubsCheck.SetChecked(true)
			s.subsfile = other(s, "other.srt")
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, movie, subs := newSeekMediaTestScreen(t)
			renderer, actions := dlnaTestRenderer(t, "PLAYING")
			t.Cleanup(func() { stopActionSync(s) })
			s.tvdata = &soapcalls.TVPayload{
				ControlURL: renderer.URL, EventURL: renderer.URL, PinnedIP: "127.0.0.1",
				MediaURL: "http://127.0.0.1:1/movie.mp4", SubtitlesURL: "http://127.0.0.1:1/movie.srt",
				MediaPath: movie, MediaType: "video/mp4", Transcode: true, MediaDuration: 120,
				FFmpegSubsPath: subs, FFmpegAudioTrack: 2,
			}
			device := devType{addr: renderer.URL, deviceType: devices.DeviceTypeDLNA}
			s.selectedDevice, s.selectedDeviceType = device, device.deviceType
			s.controlURL, s.eventURL, s.pinnedIP = renderer.URL, renderer.URL, "127.0.0.1"
			s.setActiveDevice(device)
			s.State = "Playing"
			fyne.DoAndWait(func() { tc.selected(s) })
			selected := s.mediafile

			seekToPosition(s, 60)

			deadline := time.After(5 * time.Second)
			for action := ""; action != "SetAVTransportURI"; {
				select {
				case action = <-actions:
				case <-deadline:
					t.Fatal("cast was not restarted")
				}
			}
			waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
			wantSubs := subs
			if tc.wantSubs != "" {
				wantSubs = filepath.Join(filepath.Dir(movie), tc.wantSubs)
			}
			if got := s.tvdata; got.MediaPath != movie || got.FFmpegSubsPath != wantSubs || got.FFmpegSeek != 60 || !got.Transcode {
				t.Fatalf("restarted media=%q subs=%q at %ds transcode=%v, want %q %q 60 true", got.MediaPath, got.FFmpegSubsPath, got.FFmpegSeek, got.Transcode, movie, wantSubs)
			}
			if tc.wantSubs == "" && s.tvdata.FFmpegAudioTrack != 2 {
				t.Fatalf("restarted with audio track %d, want 2", s.tvdata.FFmpegAudioTrack)
			}
			if s.mediafile != selected {
				t.Fatalf("selection changed from %q to %q", selected, s.mediafile)
			}
			if s.dlnaMonitor == nil {
				t.Fatal("nothing watches the restarted cast for its end")
			}
			s.updateScreenState("Playing")
			if got := s.nowPlayingPath(); got != movie {
				t.Fatalf("now playing %q, want %q", got, movie)
			}
		})
	}
}

// Autoplay goes on from the playing item, not from one picked meanwhile.
func TestDLNATranscodeSeekQueuesItemAfterPlayingOne(t *testing.T) {
	s, playing, _, actions, _ := newSeekRestartTest(t, nil)
	dir := filepath.Dir(s.mediafile)
	paths := []string{s.mediafile, filepath.Join(dir, "second.mp4"), filepath.Join(dir, "third.mp4")}
	for _, path := range paths[1:] {
		if err := os.WriteFile(path, []byte("movie"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.SessionQueue = newSessionQueue(testQueueItems(paths...), 0)
	s.NextMediaCheck.SetChecked(true)
	preferences := fyne.CurrentApp().Preferences()
	preferences.SetString("Gapless", "Enabled")
	t.Cleanup(func() { preferences.RemoveValue("Gapless") })
	s.mediafile = paths[1]

	seekToPosition(s, 60)
	awaitAction(t, actions, "SetNextAVTransportURI")
	waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
	if s.tvdata.ControlURL != playing.URL || s.tvdata.MediaPath != paths[0] {
		t.Fatalf("restarted %q on %q", s.tvdata.MediaPath, s.tvdata.ControlURL)
	}
	if next := s.dlnaMonitor.queued.Load(); next == nil || next.MediaPath != paths[1] {
		t.Fatalf("next item = %+v, want %q", next, paths[1])
	}
}

// The renderer may take seconds to stop, enough to pick another file.
func TestDLNATranscodeSeekKeepsMediaPickedOverDuringStop(t *testing.T) {
	stopping := make(chan struct{})
	s, _, _, actions, _ := newSeekRestartTest(t, stopping)
	movie := s.mediafile
	other := filepath.Join(filepath.Dir(movie), "other.mp4")
	if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	go seekToPosition(s, 60)
	awaitAction(t, actions, "Stop")
	fyne.DoAndWait(func() { s.mediafile = other })
	close(stopping)
	awaitAction(t, actions, "SetAVTransportURI")
	waitUI(t, 5*time.Second, func() bool { return !s.playbackStartupPending() })
	if s.tvdata.MediaPath != movie || s.tvdata.FFmpegSeek != 60 || s.mediafile != other {
		t.Fatalf("restarted %q at %ds with %q selected", s.tvdata.MediaPath, s.tvdata.FFmpegSeek, s.mediafile)
	}
}

// seekTestConn reports the first request to the receiver: the restarted media
// is served by then.
type seekTestConn struct {
	startupTestConn
	asked chan struct{}
	first sync.Once
}

func (c *seekTestConn) Send(int, cast.Payload, string, string, string) error {
	c.first.Do(func() { close(c.asked) })
	return net.ErrClosed
}

func TestChromecastTranscodeSeekKeepsPlayingMedia(t *testing.T) {
	s, movie, subs := newSeekMediaTestScreen(t)
	dir := filepath.Dir(movie)
	conn := &seekTestConn{asked: make(chan struct{})}
	client := newStartupTestCastClient(t, "http://127.0.0.1:8009", conn)
	app := reflectNewAtField(reflectValueElem(t, client).FieldByName("app")).Elem()
	reflectNewAtField(app.FieldByName("connectionRetries")).SetInt(1) // no 2s waits
	s.chromecastClient, s.mediaDuration = client, 120
	s.setActiveDevice(devType{addr: "http://127.0.0.1:8009", deviceType: devices.DeviceTypeChromecast})
	s.State = "Playing"
	s.chromecastTranscode = selectedChromecastSource(s, movie)
	s.mediafile, s.subsfile = filepath.Join(dir, "other.mp4"), filepath.Join(dir, "other.srt")

	chromecastTranscodedSeek(s, 60)
	select {
	case <-conn.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("seek did not reach the receiver")
	}
	host := s.httpserver.GetAddr()
	get := func(name string) (int, string) {
		response, err := http.Get("http://" + host + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	if code, _ := get("other.mp4"); code != http.StatusNotFound {
		t.Fatalf("selected file is served: %d", code)
	}
	if code, _ := get("movie.mp4"); code == http.StatusNotFound {
		t.Fatal("playing file is not served")
	}
	if _, captions := get("subtitles.vtt"); !strings.Contains(captions, "00:00:01.000") || !strings.Contains(captions, "Movie line") {
		t.Fatalf("captions = %q, want the playing file's, shifted to the seek", captions)
	}
	_ = client.Close(false) // ends the LOAD retries
	s.workers.wait()
	s.httpserver.StopServer()

	// Back on the playing file, its new subtitles apply.
	s.mediafile, s.subsfile = movie, filepath.Join(dir, "other.srt")
	if source := s.chromecastSeekSource(); source.path != movie || source.captions == subs {
		t.Fatalf("new subtitles ignored: %q with %q", source.path, source.captions)
	}
}
