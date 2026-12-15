package airplaycast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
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
	finished  bool // ended by Finish, not Close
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

func (f *fakeAudio) SetVolume(context.Context, float64) error      { return nil }
func (f *fakeAudio) ReadVolumeDB(context.Context) (float64, error) { return 0, nil }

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

func (f *fakeAudio) Finish() error {
	f.mu.Lock()
	f.finished = true
	f.mu.Unlock()
	return f.Close()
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
	// Appended: it plays right after the last sample of an item that ended.
	if got := (*sessions)[0].lastPlay(); got.Start != 30*time.Second || got.Duration != time.Minute || !got.Append {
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
			// A seek replaces what plays; appending would play the rest first.
			if (*sessions)[0].lastPlay().Append {
				t.Fatal("seek appended its audio")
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

// A speaker that needs PTP is dialed again with PTP, once. Only one that
// then played is remembered, so later sessions skip the NTP attempt; one
// that fails or stays silent on PTP gets NTP again next time.
func TestSpeakerFallsBackToPTP(t *testing.T) {
	needsPTP := fmt.Errorf("DialAudio: %w: setupRequest: 400", airplay.ErrNeedsPTP)
	silentNTP := fmt.Errorf("DialAudio: awaitNTP: %w: %w", airplay.ErrNeedsPTP, airplay.ErrNoNTPRequest)
	ptpFeatures := func() airplay.Features {
		var f airplay.Features
		f[airplay.FeaturePTP/64] |= 1 << (airplay.FeaturePTP % 64)
		return f
	}()
	tt := []struct {
		name       string
		remembered bool
		// model with ptpFeatures announced; "" announces nothing.
		model      string
		ntpDialErr error
		ptpDialErr error
		ptpWaitErr error
		wantErr    error
		// wantNTPHint: the error says NTP timing never came (maybe a
		// firewall), not only that PTP failed.
		wantNTPHint bool
		// wantDials is Options.PTP of each dial; wantLater of the next
		// session's first dial.
		wantDials []bool
		wantLater bool
	}{
		{name: "refuses NTP session", ntpDialErr: needsPTP, wantDials: []bool{false, true}, wantLater: true},
		// Linux without the port capability: NTP may work next time.
		{name: "PTP ports taken", ntpDialErr: needsPTP, ptpDialErr: fmt.Errorf("usePTP: %w", airplay.ErrPTPPorts),
			wantErr: airplay.ErrPTPPorts, wantDials: []bool{false, true}},
		// Its NTP timing got lost (firewall): not a PTP speaker after all.
		{name: "silent on PTP", ntpDialErr: needsPTP, ptpWaitErr: fmt.Errorf("WaitStarted: %w", airplay.ErrNoPTPReply),
			wantErr: airplay.ErrNoPTPReply, wantDials: []bool{false, true}},
		// Silent on NTP may be a firewall: PTP failures must say so.
		{name: "silent on NTP, PTP ports taken", ntpDialErr: silentNTP, ptpDialErr: fmt.Errorf("usePTP: %w", airplay.ErrPTPPorts),
			wantErr: airplay.ErrPTPPorts, wantNTPHint: true, wantDials: []bool{false, true}},
		{name: "silent on NTP and PTP", ntpDialErr: silentNTP, ptpWaitErr: fmt.Errorf("WaitStarted: %w", airplay.ErrNoPTPReply),
			wantErr: airplay.ErrNoPTPReply, wantNTPHint: true, wantDials: []bool{false, true}},
		{name: "silent on NTP, plays on PTP", ntpDialErr: silentNTP, wantDials: []bool{false, true}, wantLater: true},
		{name: "known PTP speaker", remembered: true, wantDials: []bool{true}, wantLater: true},
		{name: "known PTP speaker goes silent", remembered: true, ptpWaitErr: airplay.ErrNoPTPReply,
			wantErr: airplay.ErrNoPTPReply, wantDials: []bool{true}},
		// Announced PTP spares the NTP attempt.
		{name: "announces PTP", model: "ShairportSync", ntpDialErr: needsPTP, wantDials: []bool{true}, wantLater: true},
		{name: "announces PTP, ports taken, plays on NTP", model: "ShairportSync",
			ptpDialErr: fmt.Errorf("usePTP: %w", airplay.ErrPTPPorts), wantDials: []bool{true, false}, wantLater: true},
		{name: "announces PTP, ports taken, refuses NTP", model: "ShairportSync", ntpDialErr: needsPTP,
			ptpDialErr: fmt.Errorf("usePTP: %w", airplay.ErrPTPPorts), wantErr: airplay.ErrPTPPorts, wantDials: []bool{true, false}, wantLater: true},
		// Announced yet silent on PTP: next time NTP first, as before.
		{name: "announces PTP, silent on it", model: "ShairportSync", ptpWaitErr: fmt.Errorf("WaitStarted: %w", airplay.ErrNoPTPReply),
			wantErr: airplay.ErrNoPTPReply, wantDials: []bool{true}},
		// Apple receivers keep NTP even when they announce PTP.
		{name: "Apple speaker announces PTP", model: "AudioAccessory5,1", wantDials: []bool{false}},
		// Apple receivers refuse SETUP when the user declines: no PTP.
		{name: "declined accept prompt", ntpDialErr: airplay.ErrNotAccepted, wantErr: airplay.ErrNotAccepted,
			wantDials: []bool{false}},
	}
	for i, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var dials []bool
			var sessions []*fakeAudio
			cfg := Config{
				Addr: "http://" + testAddr, PairingID: fmt.Sprintf("PTP-%d", i), Mode: airplay.PairingTransient,
				Probe: noProbe(t), AudioOnly: true, Model: tc.model,
				DialAudio: func(_ context.Context, _ string, _ airplay.Auth, opts airplay.Options) (AudioSession, error) {
					dials = append(dials, opts.PTP)
					dialErr, waitErr := tc.ntpDialErr, error(nil)
					if opts.PTP {
						dialErr, waitErr = tc.ptpDialErr, tc.ptpWaitErr
					}
					if dialErr != nil {
						return nil, dialErr
					}
					s := &fakeAudio{done: make(chan struct{}), waitErr: waitErr}
					sessions = append(sessions, s)
					return s, nil
				},
			}
			if tc.model != "" {
				cfg.Features = ptpFeatures
			}
			c := New(cfg)
			t.Cleanup(func() {
				_ = c.ForceClose()
				ptpSpeakers.Delete(c.speakerKey())
				ptpSilent.Delete(c.speakerKey())
			})
			if tc.remembered {
				ptpSpeakers.Store(c.speakerKey(), true)
			}
			var o opener
			err := c.Load(t.Context(), LoadRequest{PCM: o.open, Start: 30 * time.Second, Duration: time.Minute})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("Load = %v, want %v", err, tc.wantErr)
			}
			if got := errors.Is(err, airplay.ErrNoNTPRequest); got != tc.wantNTPHint {
				t.Fatalf("Load = %v, NTP hint %v, want %v", err, got, tc.wantNTPHint)
			}
			if !slices.Equal(dials, tc.wantDials) {
				t.Fatalf("dials with PTP %v, want %v", dials, tc.wantDials)
			}
			dials = nil
			later := New(cfg)
			defer later.ForceClose()
			_ = later.Connect(t.Context())
			if len(dials) == 0 || dials[0] != tc.wantLater {
				t.Fatalf("next session dials with PTP %v, want first %v", dials, tc.wantLater)
			}
		})
	}
}

// A user's Stop cuts the speaker at once; Finish, after the queue ran out,
// lets it play the last seconds it buffered.
func TestSpeakerStopCutsFinishPlaysOut(t *testing.T) {
	tt := []struct {
		name         string
		end          func(c *Client) error
		wantFinished bool
	}{
		{"stop", (*Client).Stop, false},
		{"finish", (*Client).Finish, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, sessions := speakerClient(t, nil)
			var o opener
			if err := c.Load(t.Context(), LoadRequest{PCM: o.open, Duration: time.Minute}); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if err := tc.end(c); err != nil {
				t.Fatalf("end: %v", err)
			}
			s := (*sessions)[0]
			select {
			case <-s.done:
			default:
				t.Fatal("session still open")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.finished != tc.wantFinished {
				t.Fatalf("played out = %v, want %v", s.finished, tc.wantFinished)
			}
		})
	}
}
