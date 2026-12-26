package playback

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type manualTicker struct{ ch chan time.Time }

func (t *manualTicker) C() <-chan time.Time { return t.ch }
func (*manualTicker) Stop()                 {}

type manualTimer struct{ ch chan time.Time }

func (t *manualTimer) C() <-chan time.Time { return t.ch }
func (*manualTimer) Stop() bool            { return true }

type manualClock struct {
	tick  *manualTicker
	timer *manualTimer
}

func newManualClock() *manualClock {
	return &manualClock{tick: &manualTicker{make(chan time.Time, 16)}, timer: &manualTimer{make(chan time.Time, 1)}}
}

func (c *manualClock) NewTicker(time.Duration) Ticker {
	return c.tick
}
func (c *manualClock) NewTimer(time.Duration) Timer {
	return c.timer
}

type monitorCollector struct{ ch chan MonitorEvent }

func (c monitorCollector) HandleMonitorEvent(_ context.Context, e MonitorEvent) { c.ch <- e }

type failingPositionDLNA struct {
	seekDLNA
	polled chan struct{}
}

type gaplessMonitorDLNA struct {
	seekDLNA
	nextURI string
	polls   int
}

func (*gaplessMonitorDLNA) SetNext(context.Context, LoadRequest) error { return nil }
func (d *gaplessMonitorDLNA) NextURI(context.Context) (string, error) {
	d.polls++
	return d.nextURI, nil
}
func (*gaplessMonitorDLNA) ClearNext(context.Context) error { return nil }

func (d *failingPositionDLNA) Position(context.Context) (Position, error) {
	d.polled <- struct{}{}
	return Position{}, errors.New("position unavailable")
}

func waitMonitor(t *testing.T, ch <-chan MonitorEvent) MonitorEvent {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(time.Second):
		t.Fatal("monitor timeout")
		return MonitorEvent{}
	}
}

func TestDLNAMonitorProgressCompletionAndCancellation(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 8)
	callbacks := make(chan DLNACallbackEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	d := &seekDLNA{pos: Position{Current: 3, Duration: 10}}
	go RunDLNAMonitor(ctx, MonitorConfig{Generation: 7, SeekOffset: 2, Clock: clock, Sink: monitorCollector{events}}, d, callbacks)
	clock.tick.ch <- time.Time{}
	e := waitMonitor(t, events)
	if e.Position != 5 || e.Duration != 10 {
		t.Fatalf("progress %#v", e)
	}
	callbacks <- DLNACallbackEvent{Generation: 7, TransportState: "PLAYING"}
	e = waitMonitor(t, events)
	if e.State != "PLAYING" {
		t.Fatalf("state %q", e.State)
	}
	callbacks <- DLNACallbackEvent{Generation: 7, TransportState: "STOPPED"}
	e = waitMonitor(t, events)
	if e.Terminal != TerminalFinished {
		t.Fatalf("terminal %q", e.Terminal)
	}
	cancel()

	clock = newManualClock()
	events = make(chan MonitorEvent, 2)
	replacementCtx, cancelReplacement := context.WithCancelCause(context.Background())
	go RunDLNAMonitor(replacementCtx, MonitorConfig{Clock: clock, Sink: monitorCollector{events}}, d, nil)
	cancelReplacement(TerminalReplacement)
	e = waitMonitor(t, events)
	if e.Terminal != TerminalReplacement {
		t.Fatalf("cancel %q", e.Terminal)
	}
}

func TestDLNAMonitorUsesExpectedTranscodeDuration(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 1)
	dlna := &seekDLNA{pos: Position{Current: 3}}
	go RunDLNAMonitor(t.Context(), MonitorConfig{
		ExpectedDuration: 100,
		Clock:            clock,
		Sink:             monitorCollector{events},
	}, dlna, nil)

	clock.tick.ch <- time.Time{}
	event := waitMonitor(t, events)
	if event.Position != 3 || event.Duration != 100 {
		t.Fatalf("progress = %#v", event)
	}
}

func TestDLNAMonitorReportsUnknownDurationAndRecovers(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 1)
	dlna := &seekDLNA{}
	go RunDLNAMonitor(t.Context(), MonitorConfig{Clock: clock, Sink: monitorCollector{events}}, dlna, nil)
	tt := []struct {
		name               string
		position, duration int
		valid              bool
	}{
		{"previous file duration", 3, 25, true},
		{"single empty duration is transient", 4, 0, false},
		{"advancing without duration is live", 5, 0, true},
		{"live restarts at zero", 0, 0, true},
		{"file duration recovers", 1, 40, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dlna.pos = Position{Current: tc.position, Duration: tc.duration}
			clock.tick.ch <- time.Time{}
			event := waitMonitor(t, events)
			if event.PositionValid != tc.valid || event.Position != tc.position || event.Duration != tc.duration {
				t.Fatalf("timeline sample = %#v", event)
			}
		})
	}
}

func TestDLNAMonitorObservesConsumedNextURIOnlyWhileGaplessActive(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 2)
	dlna := &gaplessMonitorDLNA{posErr: errors.New("position unavailable")}
	var active atomic.Bool
	go RunDLNAMonitor(t.Context(), MonitorConfig{
		Generation: 2, Clock: clock, Sink: monitorCollector{events},
		GaplessActive: active.Load,
	}, dlna, nil)
	clock.tick.ch <- time.Time{}
	select {
	case event := <-events:
		t.Fatalf("inactive gapless observation = %#v", event)
	case <-time.After(10 * time.Millisecond):
	}
	active.Store(true)
	clock.tick.ch <- time.Time{}
	event := waitMonitor(t, events)
	if !event.NextURIObserved || event.NextURI != "" || dlna.polls != 1 {
		t.Fatalf("gapless observation = %#v, polls=%d", event, dlna.polls)
	}
}

func TestDLNAMonitorDefersBoundaryStopWhileGaplessActive(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 4)
	callbacks := make(chan DLNACallbackEvent, 2)
	dlna := &gaplessMonitorDLNA{posErr: errors.New("stopped"), nextURI: "NOT_IMPLEMENTED"}
	var active atomic.Bool
	active.Store(true)
	go RunDLNAMonitor(t.Context(), MonitorConfig{
		Generation: 5, Clock: clock, Sink: monitorCollector{events},
		GaplessActive: active.Load,
	}, dlna, callbacks)

	// Arm the stop gate so the boundary STOPPED isn't taken for the initial one.
	callbacks <- DLNACallbackEvent{Generation: 5, TransportState: "PLAYING"}
	if event := waitMonitor(t, events); event.State != "PLAYING" {
		t.Fatalf("playing = %#v", event)
	}
	// A track-boundary STOPPED while a gapless next is staged must not complete
	// playback. The follow-up tick still observes NextURI, proving the monitor
	// kept running instead of exiting on the STOPPED.
	callbacks <- DLNACallbackEvent{Generation: 5, TransportState: "STOPPED"}
	clock.tick.ch <- time.Time{}
	if event := waitMonitor(t, events); event.Terminal != "" || !event.NextURIObserved {
		t.Fatalf("boundary stop not deferred: %#v", event)
	}
	// Once gapless disengages without a promotion, the deferred stop surfaces as
	// end-of-media rather than being lost.
	active.Store(false)
	clock.tick.ch <- time.Time{}
	if event := waitMonitor(t, events); event.Terminal != TerminalFinished {
		t.Fatalf("deferred completion = %#v", event)
	}
}

func TestDLNAMonitorProgressArmsCompletionWithoutPlayingCallback(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 2)
	callbacks := make(chan DLNACallbackEvent, 1)
	ctx := t.Context()
	dlna := &seekDLNA{pos: Position{Current: 1, Duration: 10}}
	go RunDLNAMonitor(ctx, MonitorConfig{Generation: 3, Clock: clock, Sink: monitorCollector{events}}, dlna, callbacks)
	clock.tick.ch <- time.Time{}
	_ = waitMonitor(t, events)
	callbacks <- DLNACallbackEvent{Generation: 3, TransportState: "STOPPED"}
	if event := waitMonitor(t, events); event.Terminal != TerminalFinished {
		t.Fatalf("terminal = %#v", event)
	}
}

func TestDLNAMonitorPositionErrorsRemainNonterminal(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 4)
	callbacks := make(chan DLNACallbackEvent, 2)
	ctx := t.Context()
	dlna := &failingPositionDLNA{polled: make(chan struct{})}
	go RunDLNAMonitor(ctx, MonitorConfig{Generation: 8, Clock: clock, Sink: monitorCollector{events}}, dlna, callbacks)

	for range 5 {
		clock.tick.ch <- time.Time{}
		select {
		case <-dlna.polled:
		case <-time.After(time.Second):
			t.Fatal("position polling stopped after errors")
		}
	}

	callbacks <- DLNACallbackEvent{Generation: 8, TransportState: "PLAYING"}
	if event := waitMonitor(t, events); event.State != "PLAYING" {
		t.Fatalf("state = %#v", event)
	}
	callbacks <- DLNACallbackEvent{Generation: 8, TransportState: "STOPPED"}
	if event := waitMonitor(t, events); event.Terminal != TerminalFinished {
		t.Fatalf("terminal = %#v", event)
	}
}

func TestDLNAMonitorSuppressesFirstPrePlayStopped(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 2)
	callbacks := make(chan DLNACallbackEvent)
	ctx := t.Context()
	go RunDLNAMonitor(ctx, MonitorConfig{Generation: 4, Clock: clock, Sink: monitorCollector{events}}, &seekDLNA{}, callbacks)

	send := func() {
		t.Helper()
		select {
		case callbacks <- DLNACallbackEvent{Generation: 4, TransportState: "STOPPED"}:
		case <-time.After(time.Second):
			t.Fatal("callback not consumed")
		}
	}
	send()
	send()
	if event := waitMonitor(t, events); event.Terminal != TerminalFinished {
		t.Fatalf("terminal %q", event.Terminal)
	}
}

func TestDLNAStopGateSurvivesMonitorRestart(t *testing.T) {
	gate := &DLNAStopGate{}
	firstEvents := make(chan MonitorEvent, 2)
	firstCallbacks := make(chan DLNACallbackEvent, 1)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	go RunDLNAMonitor(firstCtx, MonitorConfig{
		Generation:   1,
		Clock:        newManualClock(),
		Sink:         monitorCollector{firstEvents},
		DLNAStopGate: gate,
	}, &seekDLNA{}, firstCallbacks)
	firstCallbacks <- DLNACallbackEvent{Generation: 1, TransportState: "PLAYING"}
	if event := waitMonitor(t, firstEvents); event.State != "PLAYING" {
		t.Fatalf("state = %#v", event)
	}
	cancelFirst()
	_ = waitMonitor(t, firstEvents)

	secondEvents := make(chan MonitorEvent, 1)
	secondCallbacks := make(chan DLNACallbackEvent, 1)
	secondCtx := t.Context()
	go RunDLNAMonitor(secondCtx, MonitorConfig{
		Generation:   2,
		Clock:        newManualClock(),
		Sink:         monitorCollector{secondEvents},
		DLNAStopGate: gate,
	}, &seekDLNA{}, secondCallbacks)
	secondCallbacks <- DLNACallbackEvent{Generation: 2, TransportState: "STOPPED"}
	if event := waitMonitor(t, secondEvents); event.Terminal != TerminalFinished {
		t.Fatalf("terminal = %#v", event)
	}
}

func TestChromecastMonitorStallAndLoss(t *testing.T) {
	t.Run("stall", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, 16)
		cast := &seekCast{statuses: []CastStatus{{PlayerState: "PLAYING", Current: 9, Duration: 10}}}
		go RunChromecastMonitor(context.Background(), ChromecastMonitorConfig{Clock: clock, Sink: monitorCollector{events}, PlayingStallTicks: 2}, cast)
		for range 4 {
			clock.tick.ch <- time.Time{}
			e := waitMonitor(t, events)
			if e.Terminal == TerminalFinished {
				return
			}
		}
		t.Fatal("stall did not finish")
	})
	t.Run("loss", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, 4)
		cast := &seekCast{statusErr: errors.New("lost")}
		go RunChromecastMonitor(context.Background(), ChromecastMonitorConfig{Clock: clock, Sink: monitorCollector{events}, LostPolls: 2}, cast)
		clock.tick.ch <- time.Time{}
		clock.tick.ch <- time.Time{}
		e := waitMonitor(t, events)
		if e.Terminal != TerminalError {
			t.Fatalf("terminal %q", e.Terminal)
		}
	})
	t.Run("near-end loss after buffering", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, 4)
		lost := errors.New("lost")
		cast := &seekCast{statuses: []CastStatus{
			{PlayerState: "PLAYING", Current: 9, Duration: 10},
			{PlayerState: "BUFFERING"},
		}}
		go RunChromecastMonitor(context.Background(), ChromecastMonitorConfig{
			Clock: clock, Sink: monitorCollector{events},
			LostPolls: 2,
		}, cast)

		clock.tick.ch <- time.Time{}
		if event := waitMonitor(t, events); event.Position != 9 || event.Duration != 10 {
			t.Fatalf("playing event %#v", event)
		}
		clock.tick.ch <- time.Time{}
		if event := waitMonitor(t, events); event.State != "BUFFERING" || event.Position != 0 || event.Duration != 0 {
			t.Fatalf("buffering event %#v", event)
		}
		cast.statusErr = lost
		clock.tick.ch <- time.Time{}
		clock.tick.ch <- time.Time{}
		event := waitMonitor(t, events)
		if event.Terminal != TerminalFinished || !errors.Is(event.Err, lost) {
			t.Fatalf("terminal event %#v", event)
		}
	})
	t.Run("transcoded seek uses original duration", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, 4)
		lost := errors.New("lost")
		cast := &seekCast{statuses: []CastStatus{{PlayerState: "PLAYING", Current: 84, Duration: 10}}}
		go RunChromecastMonitor(context.Background(), ChromecastMonitorConfig{
			SeekOffset: 15, ExpectedDuration: 100, Clock: clock, Sink: monitorCollector{events},
			LostPolls: 2,
		}, cast)

		clock.tick.ch <- time.Time{}
		if event := waitMonitor(t, events); event.Position != 99 || event.Duration != 100 {
			t.Fatalf("seek event %#v", event)
		}
		cast.statusErr = lost
		clock.tick.ch <- time.Time{}
		clock.tick.ch <- time.Time{}
		if event := waitMonitor(t, events); event.Terminal != TerminalFinished || !errors.Is(event.Err, lost) {
			t.Fatalf("terminal event %#v", event)
		}
	})
	t.Run("startup idle is retryable completion", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, 2)
		cast := &seekCast{statuses: []CastStatus{{PlayerState: "IDLE"}}}
		go RunChromecastMonitor(context.Background(), ChromecastMonitorConfig{
			Clock: clock, Sink: monitorCollector{events},
			StartupIdleTicks: 2,
		}, cast)

		clock.tick.ch <- time.Time{}
		if event := waitMonitor(t, events); event.State != "IDLE" || event.Terminal != "" {
			t.Fatalf("initial event %#v", event)
		}
		clock.tick.ch <- time.Time{}
		event := waitMonitor(t, events)
		if event.Terminal != TerminalFinished || event.Err == nil {
			t.Fatalf("terminal event %#v", event)
		}
	})
	for _, state := range []string{"PLAYING", "PAUSED"} {
		t.Run("image "+state+" is immediately ready", func(t *testing.T) {
			clock := newManualClock()
			events := make(chan MonitorEvent, 1)
			ctx := t.Context()
			cast := &seekCast{statuses: []CastStatus{{PlayerState: state}}}
			go RunChromecastMonitor(ctx, ChromecastMonitorConfig{
				Clock: clock, Sink: monitorCollector{events},
			}, cast)

			clock.tick.ch <- time.Time{}
			if event := waitMonitor(t, events); !event.ImageReady {
				t.Fatalf("%s event %#v", state, event)
			}
		})
	}
	t.Run("image buffering metadata stabilizes", func(t *testing.T) {
		for name, status := range map[string]CastStatus{
			"content type": {PlayerState: "BUFFERING", ContentType: "image/jpeg"},
			"media title":  {PlayerState: "BUFFERING", MediaTitle: "Photo"},
		} {
			t.Run(name, func(t *testing.T) {
				clock := newManualClock()
				events := make(chan MonitorEvent, 2)
				ctx := t.Context()
				cast := &seekCast{statuses: []CastStatus{status}}
				go RunChromecastMonitor(ctx, ChromecastMonitorConfig{
					Clock: clock, Sink: monitorCollector{events},
				}, cast)

				clock.tick.ch <- time.Time{}
				if event := waitMonitor(t, events); event.ImageReady {
					t.Fatalf("first metadata event %#v", event)
				}
				clock.tick.ch <- time.Time{}
				if event := waitMonitor(t, events); !event.ImageReady {
					t.Fatalf("stable metadata event %#v", event)
				}
			})
		}
	})
	t.Run("image readiness falls back", func(t *testing.T) {
		clock := newManualClock()
		events := make(chan MonitorEvent, chromecastImageFallbackTicks)
		ctx := t.Context()
		cast := &seekCast{statuses: []CastStatus{{PlayerState: "IDLE"}}}
		go RunChromecastMonitor(ctx, ChromecastMonitorConfig{
			Clock: clock, Sink: monitorCollector{events},
			StartupIdleTicks: chromecastImageFallbackTicks + 1,
		}, cast)

		for tick := 1; tick <= chromecastImageFallbackTicks; tick++ {
			clock.tick.ch <- time.Time{}
			event := waitMonitor(t, events)
			if got, want := event.ImageReady, tick == chromecastImageFallbackTicks; got != want {
				t.Fatalf("tick %d readiness = %t, want %t: %#v", tick, got, want, event)
			}
		}
	})
}

func TestImageTimer(t *testing.T) {
	clock := newManualClock()
	events := make(chan MonitorEvent, 1)
	go RunImageTimer(context.Background(), MonitorConfig{Generation: 9, TimerEpoch: 4, Clock: clock, Sink: monitorCollector{events}}, time.Second)
	clock.timer.ch <- time.Time{}
	e := waitMonitor(t, events)
	if e.Terminal != TerminalFinished || e.Generation != 9 || e.TimerEpoch != 4 {
		t.Fatalf("event %#v", e)
	}
}

// scriptedAirPlay replays statuses; once exhausted it reports errScriptDone.
type scriptedAirPlay struct {
	steps []airplayStep
	i     int
}

type airplayStep struct {
	status AirPlayStatus
	err    error
}

var errScriptDone = errors.New("script done")

func (*scriptedAirPlay) LoadOnExisting(context.Context, LoadRequest) error { return nil }
func (*scriptedAirPlay) Seek(context.Context, int) error                   { return nil }
func (a *scriptedAirPlay) Status(context.Context) (AirPlayStatus, error) {
	if a.i >= len(a.steps) {
		return AirPlayStatus{}, errScriptDone
	}
	step := a.steps[a.i]
	a.i++
	return step.status, step.err
}

func TestAirPlayMonitor(t *testing.T) {
	playing := func(item uint64, current, duration int) airplayStep {
		return airplayStep{status: AirPlayStatus{PlayerState: "PLAYING", ItemID: item, Current: current, Duration: duration}}
	}
	idle := func(item uint64, reason string) airplayStep {
		return airplayStep{status: AirPlayStatus{PlayerState: "IDLE", IdleReason: reason, ItemID: item}}
	}
	buffering := airplayStep{status: AirPlayStatus{PlayerState: "BUFFERING", ItemID: 1}}
	lost := airplayStep{err: errors.New("connection reset")}
	tt := []struct {
		name         string
		cfg          AirPlayMonitorConfig
		steps        []airplayStep
		wantTerminal TerminalReason
		wantErr      error
		wantEnded    bool
		// wantLast is the last progress event, when checked.
		wantLast  *MonitorEvent
		wantImage bool
	}{
		{
			name:         "plays to end",
			steps:        []airplayStep{playing(1, 98, 100), playing(1, 99, 100), idle(1, "FINISHED"), idle(1, "FINISHED")},
			wantTerminal: TerminalFinished, wantEnded: true,
			wantLast: &MonitorEvent{State: "PLAYING", Position: 99, Duration: 100, PositionValid: true},
		},
		{
			name:      "replacement item ends monitor silently",
			steps:     []airplayStep{playing(1, 10, 100), idle(2, "FINISHED")},
			wantEnded: true,
		},
		{
			name:         "never ready before start fails",
			cfg:          AirPlayMonitorConfig{StartupTicks: 3},
			steps:        []airplayStep{buffering, idle(1, ""), buffering},
			wantTerminal: TerminalError, wantErr: ErrAirPlayNotStarted, wantEnded: true,
		},
		{
			name:  "running transcode extends startup budget",
			cfg:   AirPlayMonitorConfig{StartupTicks: 2, Transcoding: func() bool { return true }},
			steps: []airplayStep{buffering, buffering, buffering, buffering},
		},
		{
			name:         "receiver error fails",
			steps:        []airplayStep{playing(1, 5, 100), idle(1, "ERROR")},
			wantTerminal: TerminalError, wantErr: ErrAirPlayFailed, wantEnded: true,
		},
		{
			name:         "stop on receiver is a user stop",
			steps:        []airplayStep{playing(1, 5, 100), idle(1, "CANCELLED")},
			wantTerminal: TerminalUserStop, wantEnded: true,
		},
		{
			name:         "loss near end finishes",
			steps:        []airplayStep{playing(1, 96, 100), lost, lost, lost},
			wantTerminal: TerminalFinished, wantEnded: true,
		},
		{
			name:         "loss mid item fails",
			steps:        []airplayStep{playing(1, 50, 100), lost, lost, lost},
			wantTerminal: TerminalError, wantEnded: true,
		},
		{
			name: "live hides bogus duration and never finishes",
			steps: []airplayStep{
				{status: AirPlayStatus{PlayerState: "PLAYING", ItemID: 1, Current: 64798, Duration: 64800, Live: true}},
				lost, lost, lost,
			},
			wantTerminal: TerminalError, wantEnded: true,
			wantLast: &MonitorEvent{State: "PLAYING", Position: 64798, PositionValid: true},
		},
		{
			name:     "restart offset and probed duration shape growing stream timeline",
			cfg:      AirPlayMonitorConfig{MonitorConfig: MonitorConfig{SeekOffset: 60, ExpectedDuration: 120}},
			steps:    []airplayStep{playing(1, 5, 0)},
			wantLast: &MonitorEvent{State: "PLAYING", Position: 65, Duration: 120, PositionValid: true},
		},
		{
			// A receiver left muted by an earlier session.
			name:     "receiver mute reaches the controller",
			steps:    []airplayStep{{status: AirPlayStatus{PlayerState: "PLAYING", ItemID: 1, Current: 5, Duration: 100, Volume: 50, VolumeKnown: true, Muted: true}}},
			wantLast: &MonitorEvent{State: "PLAYING", Position: 5, Duration: 100, PositionValid: true, Volume: 50, VolumeKnown: true, Muted: true},
		},
		{
			name:      "image is ready and ignores end of still video",
			cfg:       AirPlayMonitorConfig{Image: true},
			steps:     []airplayStep{buffering, playing(1, 0, 5), idle(1, "FINISHED"), idle(1, "FINISHED")},
			wantImage: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			// Unbuffered ticks: each send returns only once the previous poll
			// was fully handled.
			clock := &manualClock{tick: &manualTicker{make(chan time.Time)}}
			events := make(chan MonitorEvent, 64)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := tc.cfg
			cfg.Clock, cfg.Sink, cfg.Generation = clock, monitorCollector{events}, 9
			done := make(chan struct{})
			go func() {
				RunAirPlayMonitor(ctx, cfg, &scriptedAirPlay{steps: tc.steps})
				close(done)
			}()
			ended := false
			// One extra tick flushes the last scripted step.
			for i := 0; i <= len(tc.steps) && !ended; i++ {
				select {
				case clock.tick.ch <- time.Time{}:
				case <-done:
					ended = true
				}
			}
			if !ended {
				cancel()
				<-done
			}
			close(events)
			var terminals []MonitorEvent
			var last *MonitorEvent
			imageReady := false
			for e := range events {
				if e.Generation != 9 {
					t.Fatalf("event generation = %d", e.Generation)
				}
				imageReady = imageReady || e.ImageReady
				switch {
				case e.Terminal == TerminalShutdown && !ended:
				case e.Terminal != "":
					terminals = append(terminals, e)
				case e.State != "":
					e.Generation, e.ImageReady = 0, false
					last = &e
				}
			}
			if ended != tc.wantEnded {
				t.Fatalf("monitor ended = %v, want %v", ended, tc.wantEnded)
			}
			switch {
			case tc.wantTerminal == "" && len(terminals) > 0:
				t.Fatalf("unexpected terminals %#v", terminals)
			case tc.wantTerminal != "" && len(terminals) != 1:
				t.Fatalf("terminals = %#v, want exactly one %q", terminals, tc.wantTerminal)
			case tc.wantTerminal != "" && (terminals[0].Terminal != tc.wantTerminal || !errors.Is(terminals[0].Err, tc.wantErr) && tc.wantErr != nil):
				t.Fatalf("terminal = %#v, want %q (%v)", terminals[0], tc.wantTerminal, tc.wantErr)
			}
			if tc.wantLast != nil && (last == nil || *last != *tc.wantLast) {
				t.Fatalf("last progress = %#v, want %#v", last, tc.wantLast)
			}
			if imageReady != tc.wantImage {
				t.Fatalf("image ready = %v, want %v", imageReady, tc.wantImage)
			}
		})
	}
}
