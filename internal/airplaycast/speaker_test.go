package airplaycast

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/airplay"
)

// fakeAudio stands in for *airplay.AudioSession.
type fakeAudio struct {
	mu        sync.Mutex
	plays     []airplay.AudioOptions
	state     string
	waitErr   error
	done      chan struct{}
	closeOnce sync.Once
}

func (f *fakeAudio) Play(_ context.Context, src io.ReadCloser, opts airplay.AudioOptions) error {
	_ = src.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plays = append(f.plays, opts)
	f.state = "playing"
	return nil
}

func (f *fakeAudio) WaitStarted(context.Context) error { return f.waitErr }

func (f *fakeAudio) Pause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = "paused"
	return nil
}

func (f *fakeAudio) Resume(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = "playing"
	return nil
}

func (f *fakeAudio) SetVolume(context.Context, float64) error { return nil }
func (f *fakeAudio) Volume(context.Context) (float64, error)  { return 0, nil }

func (f *fakeAudio) Status() airplay.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return airplay.Status{State: f.state, Started: true}
}

func (f *fakeAudio) lastPlay() airplay.AudioOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.plays[len(f.plays)-1]
}

func (f *fakeAudio) Info() airplay.ReceiverInfo { return airplay.ReceiverInfo{} }
func (f *fakeAudio) Done() <-chan struct{}      { return f.done }
func (f *fakeAudio) Err() error                 { return nil }

func (f *fakeAudio) Close() error {
	f.closeOnce.Do(func() { close(f.done) })
	return nil
}

// opener records where the item's audio was (re)opened.
type opener struct {
	mu     sync.Mutex
	starts []time.Duration
}

func (o *opener) open(_ context.Context, start time.Duration) (io.ReadCloser, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.starts = append(o.starts, start)
	return io.NopCloser(strings.NewReader("")), nil
}

func (o *opener) last() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.starts[len(o.starts)-1]
}

// speakerClient is a speaker client whose audio sessions are fakes;
// WaitStarted answers waitErr.
func speakerClient(t *testing.T, waitErr error) (*Client, *[]*fakeAudio) {
	t.Helper()
	var sessions []*fakeAudio
	c := New(Config{
		Addr: "http://" + testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Probe: noProbe(t),
		AudioOnly: true,
		Dial: func(context.Context, string, airplay.Auth, airplay.Options) (Session, error) {
			t.Error("a speaker got a play queue session")
			return nil, errors.New("unexpected dial")
		},
		DialAudio: func(context.Context, string, airplay.Auth, airplay.Options) (AudioSession, error) {
			s := &fakeAudio{done: make(chan struct{}), waitErr: waitErr}
			sessions = append(sessions, s)
			return s, nil
		},
	})
	t.Cleanup(func() { _ = c.ForceClose() })
	return c, &sessions
}

func TestSpeakerPlaysEveryItemOnOneSession(t *testing.T) {
	c, sessions := speakerClient(t, nil)
	ctx := context.Background()
	var o opener
	for _, start := range []time.Duration{0, 30 * time.Second} {
		if err := c.Load(ctx, LoadRequest{PCM: o.open, Start: start, Duration: time.Minute}); err != nil {
			t.Fatalf("Load: %v", err)
		}
	}
	// A redial would raise macOS's accept prompt for every track.
	if len(*sessions) != 1 || (*sessions)[0].closed() {
		t.Fatalf("%d audio sessions, want one kept open", len(*sessions))
	}
	if got := (*sessions)[0].lastPlay(); got.Start != 30*time.Second || got.Duration != time.Minute {
		t.Fatalf("second item played with %+v", got)
	}
	st, err := c.GetStatus(ctx)
	if err != nil || st.PlayerState != StatePlaying {
		t.Fatalf("GetStatus = %+v, %v; want PLAYING", st, err)
	}
}

func (f *fakeAudio) closed() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func TestSpeakerSeekReopensAudio(t *testing.T) {
	tt := []struct {
		name      string
		live      bool
		pause     bool
		seek      int
		wantOpen  time.Duration
		wantState string
		wantErr   error
	}{
		{name: "playing", seek: 42, wantOpen: 42 * time.Second, wantState: "playing"},
		{name: "paused stays paused", pause: true, seek: 10, wantOpen: 10 * time.Second, wantState: "paused"},
		{name: "past the end clamps", seek: 500, wantOpen: time.Minute, wantState: "playing"},
		{name: "live refuses", live: true, seek: 10, wantErr: ErrNotSeekable},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, sessions := speakerClient(t, nil)
			ctx := context.Background()
			var o opener
			if err := c.Load(ctx, LoadRequest{PCM: o.open, Duration: time.Minute, Live: tc.live}); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if tc.pause {
				if err := c.Pause(ctx); err != nil {
					t.Fatalf("Pause: %v", err)
				}
			}
			err := c.Seek(ctx, tc.seek)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || len(o.starts) != 1 {
					t.Fatalf("Seek = %v after %d opens, want %v and no reopen", err, len(o.starts), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Seek: %v", err)
			}
			if got := o.last(); got != tc.wantOpen {
				t.Fatalf("reopened at %s, want %s", got, tc.wantOpen)
			}
			if got := (*sessions)[0].Status().State; got != tc.wantState {
				t.Fatalf("state after seek %q, want %q", got, tc.wantState)
			}
		})
	}
}

func TestSpeakerFailedLoadStopsAudio(t *testing.T) {
	tt := []struct {
		name    string
		waitErr error
	}{
		{name: "start timeout", waitErr: airplay.ErrStartTimeout},
		{name: "PTP-only speaker", waitErr: airplay.ErrNeedsPTP},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, sessions := speakerClient(t, tc.waitErr)
			var o opener
			if err := c.Load(context.Background(), LoadRequest{PCM: o.open}); !errors.Is(err, tc.waitErr) {
				t.Fatalf("Load = %v, want %v", err, tc.waitErr)
			}
			// The stream may still start: a failed Load must end it.
			if !(*sessions)[0].closed() || c.IsConnected() {
				t.Fatal("audio session left running after Load failed")
			}
		})
	}
}
