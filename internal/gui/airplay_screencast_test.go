//go:build !(android || ios)

package gui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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

// fakeScreencastSource is a capture whose FFmpeg exit the test controls.
type fakeScreencastSource struct {
	dir    string
	done   chan error
	once   sync.Once
	closed atomic.Int32
}

func newFakeScreencastSource(t *testing.T) *fakeScreencastSource {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "playlist.m3u8"), []byte("#EXTM3U\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return &fakeScreencastSource{dir: dir, done: make(chan error, 1)}
}

// exit ends FFmpeg with err, as pipeline.Session does: send, then close.
func (s *fakeScreencastSource) exit(err error) {
	s.once.Do(func() {
		s.done <- err
		close(s.done)
	})
}

func (s *fakeScreencastSource) Dir() string           { return s.dir }
func (s *fakeScreencastSource) Done() <-chan error    { return s.done }
func (s *fakeScreencastSource) StderrTail(int) string { return "" }
func (s *fakeScreencastSource) Close() error {
	s.closed.Add(1)
	s.exit(errors.New("signal: killed"))
	return nil
}

// screencastFakeAirPlaySession records what the receiver was asked to play;
// with gate set, the receiver starts only once gate closes.
type screencastFakeAirPlaySession struct {
	*fakeAirPlaySession
	gate    chan struct{}
	entered chan struct{}
	mu      sync.Mutex
	url     string
	opts    airplay.PlayOptions
}

func (s *screencastFakeAirPlaySession) Play(_ context.Context, url string, opts airplay.PlayOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.url, s.opts = url, opts
	return nil
}

func (s *screencastFakeAirPlaySession) WaitStarted(ctx context.Context) error {
	if s.gate == nil {
		return nil
	}
	close(s.entered)
	select {
	case <-s.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitFor polls cond for up to 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAirPlayScreencast(t *testing.T) {
	const psi = "4D8A1C2E-psi"
	device := devType{id: psi, name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}

	const (
		gateNone    = ""
		gateCapture = "capture" // capture start pending (screen-share prompt)
		gateLoad    = "load"    // receiver starting the stream
	)
	untick := func(s *FyneScreen) {
		fyne.DoAndWait(func() { s.ScreencastCheckBox.SetChecked(false) })
		s.Screencast = false
		endScreencast(s)
	}
	tt := []struct {
		name string
		gate string
		// during runs while gate holds the start.
		during func(*FyneScreen)
		// after runs once the start returned.
		after       func(*testing.T, *FyneScreen, *fakeScreencastSource)
		wantPlaying bool
		wantError   bool
		wantTicked  bool
	}{
		{name: "Stop ends the capture", wantPlaying: true, wantTicked: true,
			after: func(t *testing.T, s *FyneScreen, _ *fakeScreencastSource) {
				if !airplayTeardown(s, true) {
					t.Fatal("teardown found no AirPlay cast")
				}
			}},
		{name: "untick while the capture starts casts nothing", gate: gateCapture, during: untick},
		{name: "untick while the receiver starts ends quietly", gate: gateLoad, during: untick},
		{name: "capture death is reported and leaves screencast mode", wantPlaying: true, wantError: true,
			after: func(t *testing.T, s *FyneScreen, src *fakeScreencastSource) {
				media, _ := s.currentAirPlayMedia()
				src.exit(errors.New("exit status 1"))
				<-media.Job.Done()
				if err := airplayJobFailure(media); err == nil || strings.HasPrefix(err.Error(), "video transcode") {
					t.Fatalf("capture failure = %v, want a screencast error", err)
				}
			}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewApp()
			t.Cleanup(app.Quit)
			// The real event loop serializes UI updates; the test driver does not.
			fyne.SetCurrentApp(&queuedUIApp{App: app, driver: &serialUIDriver{Driver: app.Driver()}})
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			if err := store.Save(testAirPlayRecord(t, psi)); err != nil {
				t.Fatalf("Save: %v", err)
			}
			screen := newQueueMediaSelectionTestScreen()
			t.Cleanup(func() { screen.workers.stop(); screen.workers.wait() })
			// Stop cancels startup in a goroutine that still updates the UI; it
			// must finish before the next subtest installs a new UI driver.
			t.Cleanup(func() {
				if done := screen.torrentCancellationDone(); done != nil {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("startup cancellation did not finish")
					}
				}
			})
			screen.airplayStore = store
			screen.Current = app.NewWindow("go2tv")
			screen.SlideBar = newTappableSlider(screen)
			screen.CurrentPos, screen.EndPos = binding.NewString(), binding.NewString()
			screen.ScreencastCheckBox = widget.NewCheck("", nil)
			screen.ScreencastCheckBox.SetChecked(true)
			screen.Screencast = true

			sess := &screencastFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession()}
			if tc.gate == gateLoad {
				sess.gate, sess.entered = make(chan struct{}), make(chan struct{})
			}
			withAirPlaySeams(t, func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
				return sess, nil
			}, nil)
			src := newFakeScreencastSource(t)
			captureGate, captureEntered := make(chan struct{}), make(chan struct{})
			srv := httphandlers.NewServer("127.0.0.1:0")
			oldStart, oldListen, oldServe, oldWatch := startAirPlayScreencastHLS, airplayListenAddr, airplayStartServe, airplayWatchHook
			t.Cleanup(func() {
				startAirPlayScreencastHLS, airplayListenAddr, airplayStartServe, airplayWatchHook = oldStart, oldListen, oldServe, oldWatch
			})
			startAirPlayScreencastHLS = func(string, io.Writer) (airplayScreencastSource, error) {
				if tc.gate == gateCapture {
					close(captureEntered)
					<-captureGate
				}
				return src, nil
			}
			airplayListenAddr = func(string) (string, func(), error) { return "127.0.0.1:0", func() {}, nil }
			airplayStartServe = func(string) (*httphandlers.HTTPserver, error) { return srv, nil }
			airplayWatchHook = nil

			// As playAction starts an AirPlay screencast.
			ctx, finishStartup, ok := screen.beginPlaybackStartupContext(context.Background(), "")
			if !ok {
				t.Fatal("startup did not begin")
			}
			actionID := screen.nextChromecastActionID()
			endStartup := airplayBeginStartup(screen, actionID)
			airplayBeginScreencast(screen, actionID)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer finishStartup()
				defer endStartup()
				airplayPlayAction(screen, actionID, device, ctx,
					airplayPlayInput{Screencast: true, Live: true, MediaType: "application/vnd.apple.mpegurl"})
			}()
			switch tc.gate {
			case gateCapture:
				<-captureEntered
				tc.during(screen)
				close(captureGate)
			case gateLoad:
				<-sess.entered
				tc.during(screen)
				close(sess.gate)
			}
			<-done

			if playing := screen.getScreenState() == "Playing"; playing != tc.wantPlaying {
				t.Fatalf("playing after start = %v, want %v", playing, tc.wantPlaying)
			}
			if tc.wantPlaying {
				sess.mu.Lock()
				url, opts := sess.url, sess.opts
				sess.mu.Unlock()
				if !opts.Live || opts.MediaType != airplay.MediaTypeStreaming || !strings.HasSuffix(url, "/playlist.m3u8") {
					t.Fatalf("receiver played %q with %+v, want the live capture playlist as a stream", url, opts)
				}
			}
			if tc.after != nil {
				tc.after(t, screen, src)
			}

			// The desktop must never stay captured once the cast is over.
			waitFor(t, "the cast to end with the capture closed", func() bool {
				media, _ := screen.currentAirPlayMedia()
				var ticked bool
				fyne.DoAndWait(func() { ticked = screen.ScreencastCheckBox.Checked })
				return media == nil && src.closed.Load() > 0 && ticked == tc.wantTicked
			})
			screen.screencastMu.Lock()
			leftover := screen.screencastSession
			screen.screencastMu.Unlock()
			if leftover != nil {
				t.Fatal("the capture stays published as the screencast session")
			}
			var shown bool
			fyne.DoAndWait(func() { shown = screen.ErrorVisible })
			if shown != tc.wantError {
				t.Fatalf("error shown = %v, want %v", shown, tc.wantError)
			}
		})
	}
}

func TestAirPlayScreencastJobFailure(t *testing.T) {
	tt := []struct {
		name string
		// end ends the capture; nil keeps it running.
		end func(*airplayScreencastJob, *fakeScreencastSource)
		// wantFail: the watcher reports an error and ends the cast.
		wantFail bool
	}{
		{name: "capturing"},
		{name: "stopped by go2tv is no failure", end: func(j *airplayScreencastJob, _ *fakeScreencastSource) { _ = j.Close() }},
		{name: "ffmpeg died", end: func(_ *airplayScreencastJob, s *fakeScreencastSource) { s.exit(errors.New("exit status 1")) }, wantFail: true},
		{name: "ffmpeg exited cleanly", end: func(_ *airplayScreencastJob, s *fakeScreencastSource) { s.exit(nil) }, wantFail: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			src := newFakeScreencastSource(t)
			j := newAirPlayScreencastJob(&FyneScreen{}, src)
			if tc.end != nil {
				tc.end(j, src)
				<-j.Done()
			}
			err := airplayJobFailure(airplaymedia.LiveHLS(j, ""))
			if (err != nil) != tc.wantFail {
				t.Fatalf("airplayJobFailure = %v, want failure %v", err, tc.wantFail)
			}
		})
	}
}
