//go:build !(android || ios)

package gui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
)

// airplayTeardown stops the AirPlay cast: client, media and server. It
// returns false when there is none. Without wait the network part runs in
// the background.
func airplayTeardown(screen *FyneScreen, wait bool) bool {
	teardown := airplayTeardownFunc(screen)
	if teardown == nil {
		return false
	}
	if wait {
		teardown()
	} else {
		go teardown()
	}
	return true
}

// startFakeAirPlaySession is a receiver session whose start verdict is set
// per dial.
type startFakeAirPlaySession struct {
	*fakeAirPlaySession
	waitStarted func() error
}

func (s *startFakeAirPlaySession) WaitStarted(context.Context) error { return s.waitStarted() }

func TestAirPlayPlayAction(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	const psi = "4D8A1C2E-psi"
	device := devType{id: psi, name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}

	tt := []struct {
		name string
		// verdicts are the start results of successive Loads; stale makes the
		// first Load end after a newer action began (Stop while loading).
		verdicts []error
		stale    bool
		// hdr prepares HDR output, retried as SDR.
		hdr          bool
		wantPrepares int
		wantPlaying  bool
	}{
		{name: "stale action after Load closes the client and frees the media",
			verdicts: []error{nil}, stale: true, wantPrepares: 1},
		{name: "refused start is retried transcoded",
			verdicts:     []error{fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout), nil},
			wantPrepares: 2, wantPlaying: true},
		{name: "refused HDR start is retried as SDR",
			verdicts: []error{fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout), nil},
			hdr:      true, wantPrepares: 2, wantPlaying: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			if err := store.Save(testAirPlayRecord(t, psi)); err != nil {
				t.Fatalf("Save: %v", err)
			}
			screen := newQueueMediaSelectionTestScreen()
			screen.airplayStore = store
			screen.Current = app.NewWindow("go2tv")
			screen.SlideBar = newTappableSlider(screen)
			screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()
			actionID := screen.nextChromecastActionID()

			var mu sync.Mutex
			var sessions []*startFakeAirPlaySession
			loads := 0
			withAirPlaySeams(t, func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
				s := &startFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession()}
				s.waitStarted = func() error {
					mu.Lock()
					defer mu.Unlock()
					verdict := tc.verdicts[loads]
					loads++
					if tc.stale {
						screen.nextChromecastActionID()
					}
					return verdict
				}
				mu.Lock()
				sessions = append(sessions, s)
				mu.Unlock()
				return s, nil
			}, nil)

			var prepared []*airplaymedia.Prepared
			var requests []airplaymedia.Request
			var watchers atomic.Int32
			srv := httphandlers.NewServer("127.0.0.1:0")
			oldPrepare, oldListen, oldServe, oldWatch := airplayPrepare, airplayListenAddr, airplayStartServe, airplayWatchHook
			t.Cleanup(func() {
				airplayPrepare, airplayListenAddr, airplayStartServe, airplayWatchHook = oldPrepare, oldListen, oldServe, oldWatch
			})
			airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				p := &airplaymedia.Prepared{
					Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "video/mp4",
					PlayType: airplay.MediaTypeFile, Seekable: true, SubtitleTrack: -1,
					TranscodeFallback: !req.ForceTranscode,
					SDRFallback:       tc.hdr && !req.ForceSDR,
				}
				requests, prepared = append(requests, req), append(prepared, p)
				return p, nil
			}
			airplayListenAddr = func(string) (string, func(), error) { return "127.0.0.1:0", func() {}, nil }
			airplayStartServe = func(string) (*httphandlers.HTTPserver, error) { return srv, nil }
			airplayWatchHook = func(s *FyneScreen, id uint64, _ *airplaycast.Client) {
				if id != actionID {
					t.Errorf("watcher for action %d, want %d", id, actionID)
				}
				watchers.Add(1)
			}

			// A warm client from an earlier cast is reused.
			client := newAirPlayClient(screen, device, nil)
			if err := client.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			screen.airplayClient = client

			airplayPlayAction(screen, actionID, device, context.Background(), airplayPlayInput{MediaPath: "/media/movie.mkv", MediaType: "video/x-matroska"})

			if len(prepared) != tc.wantPrepares {
				t.Fatalf("Prepare ran %d times, want %d", len(prepared), tc.wantPrepares)
			}
			last := prepared[len(prepared)-1]
			for i, p := range prepared {
				_, err := p.Register(srv, "")
				cleaned := errors.Is(err, airplaymedia.ErrCleanedUp)
				if wantCleaned := p != last || !tc.wantPlaying; cleaned != wantCleaned {
					t.Fatalf("prepared[%d] cleaned = %v, want %v", i, cleaned, wantCleaned)
				}
			}
			media, _ := screen.currentAirPlayMedia()
			if !tc.wantPlaying {
				if state := screen.getScreenState(); state != "" {
					t.Fatalf("screen state = %q, want untouched", state)
				}
				if media != nil || watchers.Load() != 0 {
					t.Fatalf("stale item published: media=%v watchers=%d", media, watchers.Load())
				}
				if client.IsConnected() || sessions[0].closed.Load() == 0 {
					t.Fatal("stale client still connected")
				}
				return
			}

			if retry := requests[1]; retry.ForceSDR != tc.hdr || retry.ForceTranscode == tc.hdr {
				t.Fatalf("retry ForceSDR=%v ForceTranscode=%v, want SDR %v", retry.ForceSDR, retry.ForceTranscode, tc.hdr)
			}
			// A new session would show macOS's accept prompt again.
			mu.Lock()
			dials := len(sessions)
			mu.Unlock()
			if dials != 1 {
				t.Fatalf("dialed %d sessions, want the retry on the first", dials)
			}
			if state := screen.getScreenState(); state != "Playing" {
				t.Fatalf("screen state = %q, want Playing", state)
			}
			if media != last || watchers.Load() != 1 {
				t.Fatalf("media installed = %v, watchers = %d", media == last, watchers.Load())
			}
			if !airplayTeardown(screen, true) {
				t.Fatal("teardown found no AirPlay cast")
			}
			if _, err := last.Register(srv, ""); !errors.Is(err, airplaymedia.ErrCleanedUp) {
				t.Fatalf("teardown left the media registered: %v", err)
			}
			if client.IsConnected() || screen.currentHTTPServer() != nil {
				t.Fatal("teardown left the client or the media server")
			}
		})
	}
}

// playFakeAirPlaySession records the URLs the receiver was asked to play.
type playFakeAirPlaySession struct {
	*fakeAirPlaySession
	mu     *sync.Mutex
	played *[]string
}

func (s *playFakeAirPlaySession) Play(_ context.Context, url string, _ airplay.PlayOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.played = append(*s.played, url)
	return nil
}
func (s *playFakeAirPlaySession) Clear(context.Context) error { return nil }

// promptFakeAirPlaySession asks the user to accept go2tv again on Play, as
// macOS does when a reused client reconnects for a later item.
type promptFakeAirPlaySession struct {
	*fakeAirPlaySession
	prompt func()
}

func (s *promptFakeAirPlaySession) Play(context.Context, string, airplay.PlayOptions) error {
	if s.prompt != nil {
		s.prompt()
	}
	return nil
}
func (s *promptFakeAirPlaySession) Clear(context.Context) error { return nil }

// An accept prompt of a later item on the connect-time client must not
// leave its hint behind once that item plays.
func TestAirPlayAcceptHintFollowsLaterAction(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	const psi = "4D8A1C2E-psi"
	device := devType{id: psi, name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
	if err := store.Save(testAirPlayRecord(t, psi)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	screen := newQueueMediaSelectionTestScreen()
	screen.airplayStore = store
	screen.Current = app.NewWindow("go2tv")
	screen.SlideBar = newTappableSlider(screen)
	screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()

	withAirPlaySeams(t, func(_ context.Context, _ string, _ airplay.Auth, opts airplay.Options) (airplaycast.Session, error) {
		return &promptFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession(), prompt: opts.OnAcceptPrompt}, nil
	}, nil)
	oldPrepare, oldWatch := airplayPrepare, airplayWatchHook
	t.Cleanup(func() { airplayPrepare, airplayWatchHook = oldPrepare, oldWatch })
	airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		return &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, URL: req.Media,
			PlayType: airplay.MediaTypeAuto, Seekable: true, SubtitleTrack: -1}, nil
	}
	airplayWatchHook = func(*FyneScreen, uint64, *airplaycast.Client) {}

	client, err := connectAirPlayForAction(context.Background(), screen, screen.nextChromecastActionID(), device)
	if err != nil {
		t.Fatalf("connectAirPlayForAction: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	screen.airplayClient = client

	actionID := screen.nextChromecastActionID()
	airplayRunItem(context.Background(), screen, actionID, device, client, airplayPlayInput{MediaURL: "http://media.example/movie.mp4", External: true})

	if media, _ := screen.currentAirPlayMedia(); media == nil {
		t.Fatal("item did not start")
	}
	if text := screen.airplayStatusText(); text != "" {
		t.Fatalf("status hint = %q after the item started, want none", text)
	}
}

func TestAirPlayStaleActionNeverLoads(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	device := devType{name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	const older, newer = "http://media.example/seek-30m.m3u8", "http://media.example/seek-10m.m3u8"

	tt := []struct {
		name string
		// skip starts the newer action as a Next press, not a seek restart.
		skip bool
	}{
		{name: "older seek restart prepared last"},
		{name: "skip while a seek restart prepares", skip: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			screen := newQueueMediaSelectionTestScreen()
			screen.Current = app.NewWindow("go2tv")
			screen.SlideBar = newTappableSlider(screen)
			screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()
			screen.State, screen.activeDevice = "Playing", device

			var mu sync.Mutex
			var played []string
			client := airplaycast.New(airplaycast.Config{
				Addr: device.addr, PairingID: "psi", Mode: airplay.PairingTransient,
				Dial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
					return &playFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession(), mu: &mu, played: &played}, nil
				},
			})
			if err := client.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			screen.airplayClient = client

			inPrepare, release := make(chan struct{}), make(chan struct{})
			var watched []uint64
			oldPrepare, oldWatch := airplayPrepare, airplayWatchHook
			t.Cleanup(func() { airplayPrepare, airplayWatchHook = oldPrepare, oldWatch })
			airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if req.Media == older {
					// ffmpeg waits for the first segments of a far restart.
					close(inPrepare)
					<-release
				}
				return &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, URL: req.Media,
					PlayType: airplay.MediaTypeAuto, Seekable: true, SubtitleTrack: -1}, nil
			}
			airplayWatchHook = func(_ *FyneScreen, id uint64, _ *airplaycast.Client) {
				mu.Lock()
				watched = append(watched, id)
				mu.Unlock()
			}

			olderID := screen.nextChromecastActionID()
			done := make(chan struct{})
			go func() {
				defer close(done)
				airplayRunItem(context.Background(), screen, olderID, device, client, airplayPlayInput{MediaURL: older, External: true})
			}()
			<-inPrepare
			newerID := screen.nextChromecastActionID()
			newerIn := airplayPlayInput{MediaURL: newer, External: true}
			if tc.skip {
				if !airplayReplaceForSkip(screen, newerID, newerIn) {
					t.Fatal("skip found no reusable client")
				}
			} else {
				airplayRunItem(context.Background(), screen, newerID, device, client, newerIn)
			}
			itemID := client.ItemID()
			close(release)
			<-done

			mu.Lock()
			defer mu.Unlock()
			if len(played) != 1 || played[0] != newer {
				t.Fatalf("receiver played %q, want only %q", played, newer)
			}
			if client.ItemID() != itemID {
				t.Fatal("stale action replaced the newer item")
			}
			if len(watched) != 1 || watched[0] != newerID {
				t.Fatalf("watchers for actions %v, want [%d]", watched, newerID)
			}
			media, _ := screen.currentAirPlayMedia()
			if media == nil || media.URL != newer {
				t.Fatalf("installed media = %+v, want the newer item", media)
			}
			if screen.airplayClient != client || !client.IsConnected() {
				t.Fatal("stale action dropped the shared client")
			}
		})
	}
}

func TestAirPlaySessionEndsWithoutNextItem(t *testing.T) {
	device := devType{name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tt := []struct {
		name     string
		autoPlay bool
		// image ends through the auto-skip timer (Fini) with its still and
		// server still held; video ends through the watcher.
		image bool
	}{
		{name: "nothing queued next"},
		{name: "auto-play at the end of the queue", autoPlay: true},
		{name: "single image auto-skip", autoPlay: true, image: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewApp()
			defer app.Quit()
			client, sess := connectedAirPlayClient(t, device.addr)
			media := "/videos/first.mp4"
			if tc.image {
				media = "/photos/first.jpg"
			}
			screen := &FyneScreen{
				mediafile:          media,
				mediaFormats:       []string{".mp4", ".jpg"},
				videoFormats:       []string{".mp4"},
				activeDevice:       device,
				selectedDevice:     device,
				NextMediaCheck:     widget.NewCheck("", nil),
				PlayPause:          widget.NewButton("", nil),
				SkipNextButton:     widget.NewButton("", nil),
				SkipPreviousButton: widget.NewButton("", nil),
				SlideBar:           &tappedSlider{Slider: widget.NewSlider(0, 100)},
				CurrentPos:         binding.NewString(),
				EndPos:             binding.NewString(),
				State:              "Playing",
			}
			screen.NextMediaCheck.Checked = tc.autoPlay
			screen.SessionQueue = newSessionQueue(testQueueItems(media), 0)
			screen.airplayClient = client
			still := &airplaymedia.Prepared{Form: airplaymedia.FormFile, Image: true}
			if tc.image {
				screen.airplayMedia, screen.airplayItemImage = still, true
			}
			actionID := screen.nextChromecastActionID()

			if tc.image {
				screen.Fini()
			} else {
				airplayEndItem(screen, actionID, client, airplayWatchFinished, nil)
			}
			fyne.DoAndWait(func() {})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := screen.waitDLNATeardown(ctx); err != nil {
				t.Fatalf("session end did not finish: %v", err)
			}

			if sess.closed.Load() == 0 {
				t.Fatal("receiver session left open on the last item")
			}
			if screen.airplayClient != client {
				t.Fatal("ended session dropped the reusable client")
			}
			if m, _ := screen.currentAirPlayMedia(); m != nil || screen.getScreenState() != "Stopped" {
				t.Fatalf("media = %v, state = %q; want released and Stopped", m, screen.getScreenState())
			}
			if _, err := still.Register(httphandlers.NewServer("127.0.0.1:0"), ""); tc.image && !errors.Is(err, airplaymedia.ErrCleanedUp) {
				t.Fatalf("image media not cleaned up: %v", err)
			}
		})
	}
}

// loadingFakeAirPlaySession holds the item's start until released and
// records the volume levels sent; it answers no volume read. With setting
// set, the first level sent waits for resume.
type loadingFakeAirPlaySession struct {
	*fakeAirPlaySession
	loading chan struct{}
	release chan struct{}
	setting chan struct{}
	resume  chan struct{}
	mu      sync.Mutex
	levels  []float64
}

func (s *loadingFakeAirPlaySession) Play(context.Context, string, airplay.PlayOptions) error {
	close(s.loading)
	return nil
}
func (s *loadingFakeAirPlaySession) Clear(context.Context) error { return nil }

func (s *loadingFakeAirPlaySession) WaitStarted(ctx context.Context) error {
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *loadingFakeAirPlaySession) SetVolume(_ context.Context, level float64) error {
	s.mu.Lock()
	s.levels = append(s.levels, level)
	first := len(s.levels) == 1
	s.mu.Unlock()
	if first && s.setting != nil {
		close(s.setting)
		<-s.resume
	}
	return nil
}

func (s *loadingFakeAirPlaySession) ReadVolumeDB(context.Context) (float64, error) {
	return 0, airplaycast.ErrVolumeUnsupported
}

// Volume and mute presses while an AirPlay item loads (before Playing) must
// not raise "No active AirPlay cast"; the item applies them once it plays,
// and a stopped startup drops them.
func TestAirPlayVolumePressWhileLoading(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	const psi = "4D8A1C2E-psi"
	device := devType{id: psi, name: "iMac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}

	tt := []struct {
		name    string
		presses []string // "mute" toggles the button, "up" steps the volume
		stop    bool     // Stop while loading
		// applying are presses made while the held ones are being applied.
		applying   []string
		wantLevels []float64
		wantMuted  bool
	}{
		{name: "mute applies once playing", presses: []string{"mute"},
			wantLevels: []float64{0}, wantMuted: true},
		{name: "volume up applies once playing", presses: []string{"up"},
			wantLevels: []float64{airplayDefaultVolume + airplayVolumeStep}},
		{name: "unmute takes the held mute back", presses: []string{"mute", "mute"}},
		{name: "stop while loading drops the held mute", presses: []string{"mute"}, stop: true},
		// The unmute must not overtake the held mute still being applied.
		{name: "unmute while held presses apply goes last", presses: []string{"up", "mute"}, applying: []string{"mute"},
			wantLevels: []float64{airplayDefaultVolume + airplayVolumeStep, 0, airplayDefaultVolume + airplayVolumeStep}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			if err := store.Save(testAirPlayRecord(t, psi)); err != nil {
				t.Fatalf("Save: %v", err)
			}
			screen := newQueueMediaSelectionTestScreen()
			screen.airplayStore = store
			screen.Current = app.NewWindow("go2tv")
			screen.SlideBar = newTappableSlider(screen)
			screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()
			screen.MuteUnmute = widget.NewButton("", nil)

			sess := &loadingFakeAirPlaySession{
				fakeAirPlaySession: newFakeAirPlaySession(),
				loading:            make(chan struct{}),
				release:            make(chan struct{}),
			}
			if len(tc.applying) > 0 {
				sess.setting, sess.resume = make(chan struct{}), make(chan struct{})
			}
			withAirPlaySeams(t, func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
				return sess, nil
			}, nil)
			srv := httphandlers.NewServer("127.0.0.1:0")
			oldPrepare, oldListen, oldServe, oldWatch := airplayPrepare, airplayListenAddr, airplayStartServe, airplayWatchHook
			t.Cleanup(func() {
				airplayPrepare, airplayListenAddr, airplayStartServe, airplayWatchHook = oldPrepare, oldListen, oldServe, oldWatch
			})
			airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				return &airplaymedia.Prepared{
					Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "video/mp4",
					PlayType: airplay.MediaTypeFile, Seekable: true, SubtitleTrack: -1,
				}, nil
			}
			airplayListenAddr = func(string) (string, func(), error) { return "127.0.0.1:0", func() {}, nil }
			airplayStartServe = func(string) (*httphandlers.HTTPserver, error) { return srv, nil }
			airplayWatchHook = func(*FyneScreen, uint64, *airplaycast.Client) {}

			client := newAirPlayClient(screen, device, nil)
			if err := client.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			screen.airplayClient = client
			t.Cleanup(func() { airplayTeardown(screen, true) })

			actionID := screen.nextChromecastActionID()
			endStartup := airplayBeginStartup(screen, actionID)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer endStartup()
				airplayPlayAction(screen, actionID, device, ctx, airplayPlayInput{MediaPath: "/media/movie.mp4", MediaType: "video/mp4"})
			}()
			pressAll := func(presses []string) {
				for _, press := range presses {
					switch press {
					case "mute":
						airplayMuteAction(screen, !screen.isMuted())
					case "up":
						airplayVolumeAction(screen, true)
					}
				}
			}
			<-sess.loading
			pressAll(tc.presses)
			wantState := "Playing"
			switch {
			case tc.stop:
				// stopPlaybackStartup cancels the startup context.
				screen.nextChromecastActionID()
				stop()
				wantState = ""
			default:
				close(sess.release)
			}
			if len(tc.applying) > 0 {
				<-sess.setting
				pressed := make(chan struct{})
				go func() {
					defer close(pressed)
					pressAll(tc.applying)
				}()
				var raced bool
				select {
				case <-pressed:
				case <-time.After(5 * time.Second):
					raced = true
				}
				close(sess.resume)
				if raced {
					<-pressed
					<-done
					t.Fatal("press while held presses apply raced them to the receiver")
				}
			}
			<-done
			fyne.DoAndWait(func() {})

			if state := screen.getScreenState(); state != wantState {
				t.Fatalf("screen state = %q, want %q", state, wantState)
			}
			var errorShown bool
			fyne.DoAndWait(func() { errorShown = screen.ErrorVisible })
			if errorShown {
				t.Fatal("press while loading raised an error dialog")
			}
			sess.mu.Lock()
			levels := sess.levels
			sess.mu.Unlock()
			if fmt.Sprint(levels) != fmt.Sprint(tc.wantLevels) {
				t.Fatalf("volume levels sent = %v, want %v", levels, tc.wantLevels)
			}
			if got := screen.isMuted(); got != tc.wantMuted {
				t.Fatalf("mute button muted = %v, want %v", got, tc.wantMuted)
			}
		})
	}
}

// An older skip or restart reaching its load after a newer item began must
// not keep the cast "starting" once the newer item plays (presses would be
// held, then dropped), nor close the newer item's client.
func TestAirPlayStaleLoadAfterNewerItem(t *testing.T) {
	screen := newQueueMediaSelectionTestScreen()
	client := airplaycast.New(airplaycast.Config{Addr: "192.0.2.10:7000", PairingID: "PSI"})
	t.Cleanup(func() { _ = client.ForceClose() })
	screen.airplayClient = client

	older := screen.nextChromecastActionID()
	newer := screen.nextChromecastActionID()
	if !airplayBeginLoad(screen, newer, client) {
		t.Fatal("newer item refused its load")
	}
	if airplayBeginLoad(screen, older, client) {
		t.Fatal("older item took over the newer load")
	}
	airplayAbandonClient(screen, older, client)
	airplayFinishStartup(screen, newer)

	if screen.airplayCastStarting() {
		t.Fatal("cast still starting after the newer item played")
	}
	if airplayDeferMute(screen, true) {
		t.Fatal("mute press held after the newer item played")
	}
	if screen.airplayClient != client {
		t.Fatal("stale item closed the newer item's client")
	}
}

// A receiver refusing the media and its transcoded retry must not leave the
// user told to enable Transcode.
func TestAirPlayRefusedRetryMessage(t *testing.T) {
	const (
		enable  = "The receiver could not play this media. Enable Transcode and try again. Receiver error: -12911."
		restart = "The receiver could not play this media. Restart the receiver and try again, or try another file. Receiver error: -12911."
	)
	tt := []struct {
		name string
		// transcode is the user's Transcode setting; fallback allows a retry.
		transcode, fallback bool
		want                string
	}{
		{name: "automatic transcode refused too", fallback: true, want: restart},
		{name: "Transcode on", transcode: true, want: restart},
		{name: "never transcoded", want: enable},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			screen := newQueueMediaSelectionTestScreen()
			device := devType{id: "psi", name: "TV", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			if err := store.Save(testAirPlayRecord(t, device.id)); err != nil {
				t.Fatalf("Save: %v", err)
			}
			screen.airplayStore = store
			withAirPlaySeams(t, func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
				s := &startFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession()}
				s.waitStarted = func() error {
					return fmt.Errorf("WaitStarted: %w (%w)", airplay.ErrCouldNotPlay, &airplay.ReceiverError{Code: -12911})
				}
				return s, nil
			}, nil)
			oldPrepare := airplayPrepare
			t.Cleanup(func() { airplayPrepare = oldPrepare })
			airplayPrepare = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				return &airplaymedia.Prepared{
					Form: airplaymedia.FormDirectURL, URL: "http://media.example/movie.mp4", MediaType: "video/mp4",
					PlayType: airplay.MediaTypeFile, SubtitleTrack: -1,
					TranscodeFallback: tc.fallback && !req.ForceTranscode,
				}, nil
			}
			client := newAirPlayClient(screen, device, nil)
			if err := client.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = client.ForceClose() })

			_, _, err := airplayStartItem(context.Background(), screen, screen.nextChromecastActionID(), device, client,
				airplayPlayInput{MediaURL: "http://media.example/movie.mp4", External: true, Transcode: tc.transcode})
			if got := airplayErrorMessage(err); got != tc.want {
				t.Fatalf("message = %q, want %q", got, tc.want)
			}
		})
	}
}
