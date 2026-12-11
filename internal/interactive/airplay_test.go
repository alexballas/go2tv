package interactive

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycli"
)

// fakeAirPlay is a receiver session of model that answers volume reads
// with db.
type fakeAirPlay struct {
	mu       sync.Mutex
	model    string
	db       float64
	levelErr error
	set      []float64
	pauses   int
	done     chan struct{}
	// played is told of each Play; hold, when set, delays the start.
	played chan struct{}
	hold   chan struct{}
}

func (f *fakeAirPlay) Play(context.Context, string, airplay.PlayOptions) error {
	if f.played != nil {
		f.played <- struct{}{}
	}
	return nil
}
func (f *fakeAirPlay) WaitStarted(ctx context.Context) error {
	if f.hold == nil {
		return nil
	}
	select {
	case <-f.hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (f *fakeAirPlay) Pause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses++
	return nil
}
func (f *fakeAirPlay) Resume(context.Context) error              { return nil }
func (f *fakeAirPlay) Seek(context.Context, time.Duration) error { return nil }
func (f *fakeAirPlay) SetVolume(_ context.Context, pct float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set = append(f.set, pct)
	return nil
}
func (f *fakeAirPlay) ReadVolumeDB(context.Context) (float64, error) {
	return f.db, f.levelErr
}
func (f *fakeAirPlay) SelectSubtitle(context.Context, int) error {
	return nil
}
func (f *fakeAirPlay) PlaybackInfo(context.Context) (airplay.Status, error) {
	return airplay.Status{}, nil
}
func (f *fakeAirPlay) Status() airplay.Status     { return airplay.Status{} }
func (f *fakeAirPlay) Info() airplay.ReceiverInfo { return airplay.ReceiverInfo{Model: f.model} }
func (f *fakeAirPlay) Done() <-chan struct{}      { return f.done }
func (f *fakeAirPlay) Err() error                 { return nil }
func (f *fakeAirPlay) Close() error               { return nil }

// newFakeAirPlayScreen is a screen on a client connected to rcv.
func newFakeAirPlayScreen(t *testing.T, rcv *fakeAirPlay) *AirPlayScreen {
	t.Helper()
	rcv.done = make(chan struct{})
	c := airplaycast.New(airplaycast.Config{Addr: "192.0.2.1:7000", PairingID: "psi-1", Mode: airplay.PairingTransient,
		Dial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
			return rcv, nil
		}})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	p := newAirPlayScreen(scr, nil)
	p.ctx, p.sess = context.Background(), &airplaycli.Session{Client: c}
	return p
}

func TestAirPlayVolumeStepsFromReceiverLevel(t *testing.T) {
	tt := []struct {
		name     string
		model    string
		db       float64
		levelErr error
		delta    int
		want     float64
	}{
		{name: "quiet receiver steps down", db: airplay.VolumeDB(13), delta: -airplayVolumeStep, want: 8},
		{name: "quiet receiver steps up", db: airplay.VolumeDB(13), delta: airplayVolumeStep, want: 18},
		{name: "unreadable level steps from default", levelErr: errors.New("no volume"), delta: -airplayVolumeStep, want: airplayDefaultVolume - airplayVolumeStep},
		// macOS reports a mute as -30: steps leave mute from the unmute level.
		{name: "muted Apple receiver steps down", model: "iMac19,1", db: -30, delta: -airplayVolumeStep, want: airplayDefaultVolume - airplayVolumeStep},
		{name: "muted Apple receiver steps up", model: "iMac19,1", db: -30, delta: airplayVolumeStep, want: airplayDefaultVolume + airplayVolumeStep},
		{name: "lowest level on other receiver steps up", model: "ShairportSync", db: -30, delta: airplayVolumeStep, want: airplayVolumeStep},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rcv := &fakeAirPlay{model: tc.model, db: tc.db, levelErr: tc.levelErr}
			p := newFakeAirPlayScreen(t, rcv)
			p.changeVolume(tc.delta)
			rcv.mu.Lock()
			defer rcv.mu.Unlock()
			if len(rcv.set) != 1 || rcv.set[0] != tc.want {
				t.Fatalf("volume set to %v, want [%v]", rcv.set, tc.want)
			}
		})
	}
}

func TestAirPlayPauseWhileRestartLoads(t *testing.T) {
	rcv := &fakeAirPlay{played: make(chan struct{}, 1), hold: make(chan struct{})}
	p := newFakeAirPlayScreen(t, rcv)
	loaded := make(chan error, 1)
	go func() {
		loaded <- p.sess.Client.Load(context.Background(), airplaycast.LoadRequest{URL: "http://192.0.2.2/a.mp4", SubtitleTrack: -1})
	}()
	<-rcv.played // the restart holds the client until its item starts
	p.last.PlayerState = airplaycast.StateBuffering
	paused := make(chan struct{})
	go func() {
		p.togglePause()
		close(paused)
	}()
	deadline := time.Now().Add(time.Second)
	for p.note.get() != "Pausing after buffering…" {
		if time.Now().After(deadline) {
			t.Fatalf("note %q while the restart loads, want the pause acknowledged", p.note.get())
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(rcv.hold)
	if err := <-loaded; err != nil {
		t.Fatalf("Load: %v", err)
	}
	<-paused
	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	if rcv.pauses != 1 {
		t.Fatalf("receiver paused %d times after the load, want 1", rcv.pauses)
	}
}

func TestAirPlayScreenEndDetection(t *testing.T) {
	// Steps: "STATE:item" receiver statuses ("IDLE" means FINISHED),
	// "restart" (a skip reload begins), "loaded:item" (it queued item).
	tt := []struct {
		name     string
		steps    []string
		wantFini int
	}{
		{name: "finished on current item exits once", steps: []string{"PLAYING:1", "IDLE:1", "IDLE:1"}, wantFini: 1},
		{name: "idle while restart loads is ignored", steps: []string{"PLAYING:1", "restart", "IDLE:1", "BUFFERING:2"}, wantFini: 0},
		{name: "stale item idle after restart is ignored", steps: []string{"PLAYING:1", "restart", "loaded:2", "IDLE:1", "PLAYING:2"}, wantFini: 0},
		{name: "restarted item finishing exits", steps: []string{"PLAYING:1", "restart", "loaded:2", "IDLE:1", "PLAYING:2", "IDLE:2"}, wantFini: 1},
		{name: "failed restart keeps watching the old item", steps: []string{"PLAYING:1", "restart", "loaded:0", "IDLE:1"}, wantFini: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			scr := tcell.NewSimulationScreen("UTF-8")
			if err := scr.Init(); err != nil {
				t.Fatalf("Init: %v", err)
			}
			fini := 0
			p := newAirPlayScreen(scr, func() { fini++ })
			p.sess = &airplaycli.Session{}
			p.sess.Watch.LoadDone(1)
			for _, step := range tc.steps {
				kind, arg, _ := strings.Cut(step, ":")
				item, _ := strconv.ParseUint(arg, 10, 64)
				switch kind {
				case "restart":
					p.sess.Watch.BeginLoad()
				case "loaded":
					p.sess.Watch.LoadDone(item)
				default:
					st := airplaycast.Status{PlayerState: kind, ItemID: item}
					if kind == airplaycast.StateIdle {
						st.IdleReason = airplaycast.IdleFinished
					}
					p.handleStatus(st, nil)
				}
			}
			if fini != tc.wantFini {
				t.Fatalf("screen exited %d times, want %d", fini, tc.wantFini)
			}
		})
	}
}
