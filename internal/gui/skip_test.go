//go:build !(android || ios)

package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/castprotocol/v2/application"
	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	pb "go2tv.app/go2tv/v3/castprotocol/v2/cast/proto"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/soapcalls"
)

func TestSkipButtonsFollowSeekAndPreviewTarget(t *testing.T) {
	screen, _ := newMediaCardTestScreen(t)
	screen.SlideBar = newTappableSlider(screen)
	screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()
	back, forward := widget.NewButton("", nil), widget.NewButton("", nil)
	screen.skips.buttons = []fyne.Disableable{back, forward}
	t.Cleanup(func() {
		if screen.skips.timer != nil {
			screen.skips.timer.Stop()
		}
	})

	screen.SlideBar.Enable()
	if !back.Disabled() || !forward.Disabled() {
		t.Fatal("skip enabled without a seekable session")
	}
	skipAction(screen, 30)
	if screen.skips.pending {
		t.Fatal("skip accepted without a seekable session")
	}

	screen.State, screen.activeDevice = "Playing", devType{addr: "renderer"}
	screen.tvdata = &soapcalls.TVPayload{ControlURL: "http://renderer/control", Transcode: true, MediaDuration: 1000}
	screen.SlideBar.Enable()
	if back.Disabled() || forward.Disabled() {
		t.Fatal("skip disabled for a seekable session")
	}

	tt := []struct {
		name   string
		start  float64 // slider percent
		deltas []int
		want   int
		label  string
	}{
		{"presses add up", 10, []int{30, 30, -10}, 150, "00:02:30"},
		{"back stops at start", 0.5, []int{-10}, 0, "00:00:00"},
		{"forward stops before end", 99.5, []int{30}, 999, "00:16:39"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			screen.skips.pending = false
			screen.SlideBar.SetValue(tc.start)
			for _, delta := range tc.deltas {
				skipAction(screen, delta)
			}
			label, _ := screen.CurrentPos.Get()
			if screen.skips.target != tc.want || label != tc.label {
				t.Fatalf("target = %d (%s), want %d (%s)", screen.skips.target, label, tc.want, tc.label)
			}
		})
	}
}

// castCommandConn is a Chromecast that notes the commands moving playback.
type castCommandConn struct {
	*radioCastReceiver
	commands chan string
	onLoad   func()
	onStatus func()
}

func (c *castCommandConn) Send(id int, payload cast.Payload, source, destination, namespace string) error {
	data, _ := json.Marshal(payload)
	var command cast.LoadMediaCommand
	_ = json.Unmarshal(data, &command)
	switch command.Type {
	case "LOAD":
		if c.onLoad != nil {
			c.onLoad()
		}
		c.commands <- "LOAD " + path.Base(command.Media.ContentId)
	case "SEEK":
		c.commands <- "SEEK"
	case "GET_STATUS":
		if c.onStatus != nil {
			c.onStatus()
		}
	}
	return c.radioCastReceiver.Send(id, payload, source, destination, namespace)
}

// newChromecastQueueTest returns a screen casting movie.mp4 with Transcode to a
// Chromecast, with other.mp4 next in the queue.
func newChromecastQueueTest(t *testing.T) (*FyneScreen, *castCommandConn) {
	t.Helper()
	s, movie, _ := newSeekMediaTestScreen(t)
	s.subsfile = ""
	other := filepath.Join(filepath.Dir(movie), "other.mp4")
	if err := os.WriteFile(other, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SessionQueue = newSessionQueue(testQueueItems(movie, other), 0)
	conn := &castCommandConn{
		radioCastReceiver: &radioCastReceiver{messages: make(chan *pb.CastMessage, 8), loaded: make(chan cast.MediaItem, 8)},
		commands:          make(chan string, 8),
	}
	device := devType{addr: "http://127.0.0.1:8009", deviceType: devices.DeviceTypeChromecast}
	app := application.NewApplication(application.WithConnection(conn), application.WithConnectionRetries(1))
	client := newConnectedCastClientForTest(t, device.addr)
	value := reflectValueElem(t, client)
	reflectNewAtField(value.FieldByName("conn")).Set(reflect.ValueOf(conn))
	reflectNewAtField(value.FieldByName("app")).Set(reflect.ValueOf(app))
	t.Cleanup(func() { stopActionSync(s); _ = app.Close(false) })
	s.chromecastClient, s.httpserver, s.mediaDuration = client, httphandlers.NewServer("127.0.0.1:0"), 120
	s.selectedDevice, s.selectedDeviceType = device, device.deviceType
	s.setActiveDevice(device)
	s.State = "Playing"
	s.chromecastTranscode = selectedChromecastSource(s, movie)
	s.serverStopCTX, s.cancelServerStop = context.WithCancel(context.Background())
	fyne.DoAndWait(func() { s.SlideBar.setChromecastDuration(client, s.nextChromecastActionID(), 120, true) })
	return s, conn
}

// A skip belongs to the item it was pressed for: once that has ended or gone on
// to the next one, it must neither load it again nor move the new one.
func TestSkipEndsWithItsItem(t *testing.T) {
	newDLNACast := func(t *testing.T) (*FyneScreen, chan string) {
		s, _, _, actions, _ := newSeekRestartTest(t, nil)
		next := filepath.Join(filepath.Dir(s.mediafile), "next.mp4")
		if err := os.WriteFile(next, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, next), 0)
		s.Transcode, s.tvdata.Transcode, s.tvdata.Seekable = false, false, true
		s.httpserver = httphandlers.NewServer("127.0.0.1:0")
		fyne.DoAndWait(func() { s.SlideBar.setDLNADuration(s.tvdata, 120) })
		return s, actions
	}
	newChromecastCast := func(t *testing.T) (*FyneScreen, chan string) {
		s, conn := newChromecastQueueTest(t)
		return s, conn.commands
	}
	newAirPlayCast := func(t *testing.T) (*FyneScreen, chan string) {
		return newAirPlayQueueTest(t, newFakeAirPlaySession())
	}
	nextPayload := func(s *FyneScreen, media string) *soapcalls.TVPayload {
		return &soapcalls.TVPayload{ControlURL: s.tvdata.ControlURL, EventURL: s.tvdata.EventURL, PinnedIP: s.tvdata.PinnedIP,
			MediaURL: "http://127.0.0.1:1/next.mp4", MediaPath: media, MediaType: "video/mp4", Seekable: true}
	}
	tt := []struct {
		name  string
		start func(*testing.T) (*FyneScreen, chan string)
		end   func(*FyneScreen)
		want  []string // commands that move playback
	}{
		{name: "Chromecast, Next", start: newChromecastCast, end: skipNextAction, want: []string{"LOAD other.mp4"}},
		{name: "Chromecast, autoplay", start: newChromecastCast, want: []string{"LOAD other.mp4"}, end: func(s *FyneScreen) {
			s.NextMediaCheck.SetChecked(true)
			finishChromecastMedia(s)
		}},
		{name: "Chromecast, nothing to go on to", start: newChromecastCast, end: skipPreviousAction, want: []string{"LOAD movie.mp4"}},
		{name: "DLNA, Next", start: newDLNACast, end: skipNextAction, want: []string{"SetAVTransportURI"}},
		{name: "DLNA, gapless", start: newDLNACast, end: func(s *FyneScreen) {
			session := s.prepareDLNAMonitor(context.Background(), s.tvdata)
			queue, _ := s.queueSnapshot()
			next, _ := queue.Item(1)
			queued := nextPayload(s, next.Path())
			session.queued.Store(queued)
			go session.promote(queued.MediaURL, session.monitorEpoch.Load())
		}},
		{name: "DLNA, Stop and another cast", start: newDLNACast, end: func(s *FyneScreen) {
			next := nextPayload(s, s.mediafile)
			stopAction(s)
			s.tvdata, s.State = next, "Playing"
			s.setActiveDevice(devType{addr: next.ControlURL, deviceType: devices.DeviceTypeDLNA})
		}},
		{name: "AirPlay, Next", start: newAirPlayCast, end: skipNextAction, want: []string{"LOAD other.mp4 at 0s"}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, commands := tc.start(t)
			fyne.DoAndWait(func() {
				skipAction(s, 30)
				if !s.skips.pending {
					t.Error("skip refused")
				}
				tc.end(s)
			})
			var got []string
			for deadline := time.After(skipSettle + 500*time.Millisecond); deadline != nil; {
				select {
				case command := <-commands:
					switch command, _, _ := strings.Cut(command, " "); command {
					case "LOAD", "SEEK", "Seek", "SetAVTransportURI":
					default:
						continue
					}
					got = append(got, command)
				case <-deadline:
					deadline = nil
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("renderer got %q, want %q", got, tc.want)
			}
		})
	}
}

// Of a skip and another seek right after it, the later one counts.
func TestLaterSeekReplacesWaitingSkip(t *testing.T) {
	for name, seek := range map[string]func(*FyneScreen){
		"slider":        func(s *FyneScreen) { s.SlideBar.SetValue(80); s.SlideBar.DragEnd() },
		"media control": func(s *FyneScreen) { go seekToPosition(s, 90) },
	} {
		t.Run(name, func(t *testing.T) {
			s, conn := newChromecastQueueTest(t)
			fyne.DoAndWait(func() {
				skipAction(s, 30)
				if !s.skips.pending {
					t.Error("skip refused")
				}
				seek(s)
			})
			awaitAction(t, conn.commands, "LOAD movie.mp4")
			select {
			case command := <-conn.commands:
				t.Fatalf("receiver then got %s", command)
			case <-time.After(skipSettle + 500*time.Millisecond):
			}
		})
	}
}

// The slider follows the new item at once, not after the dropped skip.
func TestNextFreesSliderHeldBySkip(t *testing.T) {
	s, _ := newChromecastQueueTest(t)
	fyne.DoAndWait(func() { skipAction(s, 30); skipNextAction(s) })
	fyne.DoAndWait(func() {
		if s.sliderActive {
			t.Error("slider still held for the previous item")
		}
	})
}

// Next pressed once the seek is on its way.
func TestNextOvertakesRunningSeek(t *testing.T) {
	t.Run("Chromecast restart", func(t *testing.T) {
		s, conn := newChromecastQueueTest(t)
		// The restart looks at the selection first, so it waits for Next.
		fyne.DoAndWait(func() { chromecastTranscodedSeek(s, 60); skipNextAction(s) })
		idle := make(chan struct{})
		go func() { s.workers.wait(); close(idle) }()
		select {
		case <-idle:
		case <-time.After(10 * time.Second):
			t.Fatal("seek and Next did not finish")
		}
		var got []string
		for len(conn.commands) > 0 {
			got = append(got, <-conn.commands)
		}
		if want := []string{"LOAD other.mp4"}; !slices.Equal(got, want) {
			t.Fatalf("receiver got %q, want %q", got, want)
		}
	})
	t.Run("Chromecast restart, next item as is", func(t *testing.T) {
		s, conn := newChromecastQueueTest(t)
		s.Transcode = false // the movie was cast with it
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s.httpserver = httphandlers.NewServer(listener.Addr().String())
		_ = listener.Close()
		want, err := os.ReadFile(filepath.Join(filepath.Dir(s.mediafile), "other.mp4"))
		if err != nil {
			t.Fatal(err)
		}
		fyne.DoAndWait(func() { chromecastTranscodedSeek(s, 60); skipNextAction(s) })
		var media cast.MediaItem
		select {
		case media = <-conn.loaded:
		case <-time.After(10 * time.Second):
			t.Fatal("next item did not load")
		}
		// The seek must not have taken the server away.
		waitUI(t, 5*time.Second, func() bool { return s.chromecastSkips.Load() == 0 })
		response, err := (&http.Client{Timeout: 5 * time.Second}).Get(media.ContentId)
		if err != nil {
			t.Fatalf("receiver cannot fetch the next item: %v", err)
		}
		defer response.Body.Close()
		if got, err := io.ReadAll(response.Body); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("receiver got %q (%v), want the next item", got, err)
		}
	})
	t.Run("AirPlay restart", func(t *testing.T) {
		session := &slowFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession(), asked: make(chan struct{}), answer: make(chan struct{})}
		s, commands := newAirPlayQueueTest(t, session)
		airplaySeekTo = airplaySeek
		answer := sync.OnceFunc(func() { close(session.answer) })
		t.Cleanup(answer)
		done := make(chan struct{})
		go func() { seekToPosition(s, 60); close(done) }()
		select {
		case <-session.asked:
		case <-time.After(5 * time.Second):
			t.Fatal("seek did not ask what the receiver can seek to")
		}
		fyne.DoAndWait(func() { skipNextAction(s) })
		awaitAction(t, commands, "LOAD other.mp4 at 0s")
		answer()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("seek did not end")
		}
		if len(commands) > 0 {
			t.Fatalf("receiver then got %q", <-commands)
		}
	})
}

// slowFakeAirPlaySession holds its playback info back until answer is closed.
type slowFakeAirPlaySession struct {
	*fakeAirPlaySession
	once          sync.Once
	asked, answer chan struct{}
}

func (s *slowFakeAirPlaySession) PlaybackInfo(context.Context) (airplay.Status, error) {
	s.once.Do(func() { close(s.asked) })
	<-s.answer
	return airplay.Status{}, nil
}

// newAirPlayQueueTest returns a screen casting movie.mp4 as growing HLS to an
// AirPlay receiver, with other.mp4 next in the queue. commands gets the loads
// and the seeks.
func newAirPlayQueueTest(t *testing.T, session airplaycast.Session) (s *FyneScreen, commands chan string) {
	t.Helper()
	s, movie, _ := newSeekMediaTestScreen(t)
	s.subsfile, s.Transcode = "", false
	s.SessionQueue = newSessionQueue(testQueueItems(movie, filepath.Join(filepath.Dir(movie), "other.mp4")), 0)
	commands = make(chan string, 8)
	oldPrepare, oldWatch, oldSeek := airplayPrepare, airplayWatchHook, airplaySeekTo
	t.Cleanup(func() {
		s.workers.stop()
		s.workers.wait() // a load may still read the hooks
		airplayPrepare, airplayWatchHook, airplaySeekTo = oldPrepare, oldWatch, oldSeek
	})
	airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		commands <- fmt.Sprintf("LOAD %s at %ds", filepath.Base(req.Media), req.SeekSeconds)
		return &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, URL: "http://127.0.0.1:1/" + filepath.Base(req.Media),
			PlayType: airplay.MediaTypeAuto, Seekable: true, SubtitleTrack: -1}, nil
	}
	airplayWatchHook = func(*FyneScreen, uint64, *airplaycast.Client) {}
	airplaySeekTo = func(*FyneScreen, int, uint64) error { commands <- "SEEK"; return nil }

	client := airplaycast.New(airplaycast.Config{
		Addr: testAirPlayDevice.addr, PairingID: testAirPlayDevice.id, Mode: airplay.PairingTransient,
		Dial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
			return session, nil
		},
	})
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = client.ForceClose() })
	s.airplayClient = client
	s.airplayMedia = &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Seekable: true}
	s.selectedDevice, s.selectedDeviceType = testAirPlayDevice, testAirPlayDevice.deviceType
	s.setActiveDevice(testAirPlayDevice)
	s.State = "Playing"
	rt := airplayRT(s)
	rt.mu.Lock()
	rt.item, rt.device, rt.hasItem = airplayPlayInput{MediaPath: movie, MediaType: "video/mp4"}, testAirPlayDevice, true
	rt.progClient, rt.progAction, rt.duration, rt.seekable = client, s.nextChromecastActionID(), 120, true
	rt.mu.Unlock()
	fyne.DoAndWait(s.SlideBar.Enable)
	return s, commands
}

// The next file can be gone. The playing item then plays on with its position
// still saved, and the next press goes on after the missing file.
func TestNextToMissingFileLeavesPlayingItem(t *testing.T) {
	tt := []struct {
		name  string
		start func(*testing.T) (*FyneScreen, chan string)
		load  string
	}{
		{name: "Chromecast", load: "LOAD last.mp4", start: func(t *testing.T) (*FyneScreen, chan string) {
			s, conn := newChromecastQueueTest(t)
			return s, conn.commands
		}},
		{name: "AirPlay", load: "LOAD last.mp4 at 0s", start: func(t *testing.T) (*FyneScreen, chan string) {
			return newAirPlayQueueTest(t, newFakeAirPlaySession())
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, commands := tc.start(t)
			dir := filepath.Dir(s.mediafile)
			missing, last := filepath.Join(dir, "missing.mp4"), filepath.Join(dir, "last.mp4")
			if err := os.WriteFile(last, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isommp42"), 0o600); err != nil {
				t.Fatal(err)
			}
			s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, missing, last), 0)
			playing := resumePlaybackSession{Identity: resumeIdentity{MediaPath: s.mediafile}, Eligible: true}
			s.keepResumeSession(playing)
			fyne.DoAndWait(func() { skipNextAction(s) })
			waitUI(t, 5*time.Second, func() bool {
				return s.mediafile == missing && s.currentResumeSession() == playing && !s.PlayPause.Disabled()
			})
			if s.getScreenState() != "Playing" || len(commands) > 0 {
				t.Fatalf("%s with %d commands sent, want the old item left alone", s.getScreenState(), len(commands))
			}
			fyne.DoAndWait(func() { skipNextAction(s) })
			awaitAction(t, commands, tc.load)
		})
	}
}

// Autoplay that finds the next file gone has nothing left to play.
func TestAutoplayToMissingFileEndsSession(t *testing.T) {
	s, conn := newChromecastQueueTest(t)
	missing := filepath.Join(filepath.Dir(s.mediafile), "missing.mp4")
	s.SessionQueue = newSessionQueue(testQueueItems(s.mediafile, missing), 0)
	fyne.DoAndWait(func() {
		s.NextMediaCheck.SetChecked(true)
		finishChromecastMedia(s)
	})
	waitUI(t, 5*time.Second, func() bool {
		return s.getActiveDevice().addr == "" && s.httpserver == nil && s.getScreenState() == "Stopped" && !s.PlayPause.Disabled()
	})
	if len(conn.commands) > 0 {
		t.Fatalf("receiver got %q", <-conn.commands)
	}
}

// stopOnRefresh presses Stop once the playing item is announced as media.
type stopOnRefresh struct {
	screen  *FyneScreen
	media   string
	stopped atomic.Bool
}

func (m *stopOnRefresh) refresh() {
	m.screen.mu.RLock()
	announced := m.screen.playingMediaPath == m.media
	m.screen.mu.RUnlock()
	if announced && m.stopped.CompareAndSwap(false, true) {
		stopAction(m.screen)
	}
}
func (*stopOnRefresh) volume(float64) {}
func (*stopOnRefresh) seeked(int64)   {}
func (*stopOnRefresh) close()         {}

// pausingAirPlaySession plays until onPause.
type pausingAirPlaySession struct {
	*fakeAirPlaySession
	onPause func()
}

func (s *pausingAirPlaySession) Pause(context.Context) error { s.onPause(); return nil }
func (s *pausingAirPlaySession) PlaybackInfo(context.Context) (airplay.Status, error) {
	return airplay.Status{State: "playing", Rate: 1, Started: true}, nil
}
func (s *pausingAirPlaySession) Status() airplay.Status {
	return airplay.Status{State: "playing", Rate: 1, Started: true}
}

// Stop is final: a command still under way to the receiver must not show its
// cast as playing or paused again.
func TestStopDuringCommandStaysStopped(t *testing.T) {
	tt := []struct {
		name string
		// press starts a command that Stop overtakes, and returns a report of that.
		press func(*testing.T) (s *FyneScreen, stopped func() bool)
	}{
		{name: "Chromecast, Next", press: func(t *testing.T) (*FyneScreen, func() bool) {
			s, _ := newChromecastQueueTest(t)
			bridge := &stopOnRefresh{screen: s, media: filepath.Join(filepath.Dir(s.mediafile), "other.mp4")}
			s.mpris = bridge
			fyne.DoAndWait(func() { skipNextAction(s) })
			return s, bridge.stopped.Load
		}},
		{name: "AirPlay, Pause", press: func(t *testing.T) (*FyneScreen, func() bool) {
			session := &pausingAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession()}
			s, _ := newAirPlayQueueTest(t, session)
			var stopped atomic.Bool
			session.onPause = func() { stopAction(s); stopped.Store(true) }
			fyne.DoAndWait(func() { playAction(s) })
			return s, stopped.Load
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, stopped := tc.press(t)
			waitUI(t, 5*time.Second, stopped)
			// Both hold the renderer until they are done.
			waitUI(t, 5*time.Second, func() bool {
				release, err := s.renderGate.acquireRemoteLease()
				if err == nil {
					release()
				}
				return err == nil
			})
			if state := s.getScreenState(); state != "Stopped" || s.nowPlayingPath() != "" || s.getActiveDevice().addr != "" {
				t.Fatalf("stopped cast shows %q on %q as %s", s.nowPlayingPath(), s.getActiveDevice().addr, state)
			}
		})
	}
}

// Pause asks the receiver first. A seek that starts the cast over meanwhile must
// not leave the button off.
func TestSeekDuringPauseKeepsButton(t *testing.T) {
	s, conn := newChromecastQueueTest(t)
	conn.media.ContentId = "movie.mp4"
	taken := make(chan struct{})
	conn.onStatus = sync.OnceFunc(func() {
		s.nextChromecastActionID() // as the seek does, without its own commands
		close(taken)
	})
	fyne.DoAndWait(func() { playAction(s) })
	select {
	case <-taken:
	case <-time.After(5 * time.Second):
		t.Fatal("Pause did not ask the receiver")
	}
	waitUI(t, 5*time.Second, func() bool { return !s.PlayPause.Disabled() })
}
