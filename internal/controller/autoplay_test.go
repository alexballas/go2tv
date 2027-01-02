package controller

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/metadata"
)

type autoplayTimer struct {
	ch      chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func (t *autoplayTimer) C() <-chan time.Time { return t.ch }
func (t *autoplayTimer) Stop() bool {
	t.once.Do(func() { close(t.stopped) })
	return true
}

type autoplayTicker struct{ ch chan time.Time }

func (t *autoplayTicker) C() <-chan time.Time { return t.ch }
func (*autoplayTicker) Stop()                 {}

type autoplayClock struct{ timers chan *autoplayTimer }

func newAutoplayClock() *autoplayClock {
	return &autoplayClock{timers: make(chan *autoplayTimer, 4)}
}

func (*autoplayClock) NewTicker(time.Duration) playback.Ticker {
	return &autoplayTicker{ch: make(chan time.Time)}
}
func (c *autoplayClock) NewTimer(time.Duration) playback.Timer {
	timer := &autoplayTimer{ch: make(chan time.Time, 1), stopped: make(chan struct{})}
	c.timers <- timer
	return timer
}

func waitAutoplayTimer(t *testing.T, clock *autoplayClock) *autoplayTimer {
	t.Helper()
	select {
	case timer := <-clock.timers:
		return timer
	case <-time.After(time.Second):
		t.Fatal("image timer not armed")
		return nil
	}
}

func awaitAutoplaySnapshot(t *testing.T, c *Controller, match func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	var last Snapshot
	for {
		snapshot, err := c.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		last = snapshot
		if match(snapshot) {
			return snapshot
		}
		select {
		case <-deadline.C:
			t.Fatalf("autoplay timeout: %#v", last)
		case <-ticker.C:
		}
	}
}

func TestAutoplayQueueTraversalMatchesDesktop(t *testing.T) {
	protocols := []string{"DLNA", "Chromecast"}
	for _, protocol := range protocols {
		t.Run(protocol, func(t *testing.T) {
			t.Run("tail wraps to first", func(t *testing.T) {
				device := playback.Device{ID: "renderer", Protocol: protocol}
				c, _, _ := newTestController(device)
				defer c.Close()
				awaitDevices(t, c, 1)
				c.SelectDevice(context.Background(), Mutation{}, device.ID)
				addTestQueue(t, c,
					testMedia("a.mp3", mediamodel.MediaKindAudio),
					testMedia("b.mp3", mediamodel.MediaKindAudio),
				)
				queued, _ := c.Snapshot(context.Background())
				if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
					t.Fatal(result)
				}
				if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[1].ID}); !result.OK() {
					t.Fatal(result)
				}
				playing, _ := c.Snapshot(context.Background())
				c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
				after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
					return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[0].IsActive
				})
				if !after.Queue[0].IsSelected || after.Queue[0].ID != queued.Queue[0].ID {
					t.Fatalf("wrapped queue = %#v", after.Queue)
				}
			})

			t.Run("same type wraps", func(t *testing.T) {
				device := playback.Device{ID: "renderer", Protocol: protocol}
				c, _, _ := newTestController(device)
				defer c.Close()
				awaitDevices(t, c, 1)
				c.SelectDevice(context.Background(), Mutation{}, device.ID)
				addTestQueue(t, c,
					testMedia("a.mp3", mediamodel.MediaKindAudio),
					testMedia("b.mp4", mediamodel.MediaKindVideo),
					testMedia("c.mp3", mediamodel.MediaKindAudio),
				)
				queued, _ := c.Snapshot(context.Background())
				policy := Policy{AutoPlayNext: true, AutoPlaySameType: true, ImageDurationSeconds: 10}
				if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
					t.Fatal(result)
				}
				if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[2].ID}); !result.OK() {
					t.Fatal(result)
				}
				playing, _ := c.Snapshot(context.Background())
				c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
				after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
					return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[0].IsActive
				})
				if !after.Queue[0].IsSelected || after.Queue[0].ID != queued.Queue[0].ID {
					t.Fatalf("same-type queue = %#v", after.Queue)
				}
			})

			t.Run("only current candidate stops", func(t *testing.T) {
				device := playback.Device{ID: "renderer", Protocol: protocol}
				c, log, _ := newTestController(device)
				defer c.Close()
				awaitDevices(t, c, 1)
				c.SelectDevice(context.Background(), Mutation{}, device.ID)
				addTestQueue(t, c,
					testMedia("a.mp3", mediamodel.MediaKindAudio),
					testMedia("b.mp4", mediamodel.MediaKindVideo),
				)
				queued, _ := c.Snapshot(context.Background())
				policy := Policy{AutoPlayNext: true, AutoPlaySameType: true, ImageDurationSeconds: 10}
				if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
					t.Fatal(result)
				}
				if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
					t.Fatal(result)
				}
				playing, _ := c.Snapshot(context.Background())
				c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
				after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
					return !snapshot.HasSession && snapshot.TerminalReason == playback.TerminalFinished
				})
				if after.Generation != playing.Generation || after.Queue[0].IsActive || count(log.snapshot(), "open:renderer") != 1 {
					t.Fatalf("unexpected replay: %#v %v", after, log.snapshot())
				}
			})
		})
	}
}

func TestDLNATerminalCleanupHonorsVerifiedStop(t *testing.T) {
	tt := []struct {
		name     string
		terminal playback.TerminalReason
		verified bool
		stops    int
		loop     bool
	}{
		{"verified EOF", playback.TerminalFinished, true, 0, false},
		{"unverified EOF still stops", playback.TerminalFinished, false, 1, false},
		{"startup failure never advances", playback.TerminalError, true, 0, false},
		{"startup failure never loops", playback.TerminalError, true, 0, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			device := playback.Device{ID: "renderer", Protocol: "DLNA"}
			c, log, _ := newTestController(device)
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(t.Context(), Mutation{}, device.ID)
			addTestQueue(t, c, testMedia("a.mp4", mediamodel.MediaKindVideo), testMedia("b.mp4", mediamodel.MediaKindVideo))
			if result := c.SetPolicy(t.Context(), PolicyRequest{Policy: Policy{AutoPlayNext: !tc.loop, LoopSelected: tc.loop, ImageDurationSeconds: 10}}); !result.OK() {
				t.Fatal(result)
			}
			queued, _ := c.Snapshot(t.Context())
			if result := c.Play(t.Context(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			before, _ := c.Snapshot(t.Context())
			event := playback.MonitorEvent{Generation: before.Generation, Terminal: tc.terminal, DLNAStopped: tc.verified}
			if tc.terminal == playback.TerminalError {
				event.Err = errors.New("DLNA playback did not start")
			}
			c.HandleMonitorEvent(t.Context(), event)
			if tc.terminal == playback.TerminalError {
				after := awaitAutoplaySnapshot(t, c, func(s Snapshot) bool { return !s.HasSession && s.PlaybackState == PlaybackStateStopped })
				if after.Generation != before.Generation || after.TerminalReason != playback.TerminalError || count(log.snapshot(), "open:renderer") != 1 {
					t.Fatalf("failed startup advanced queue: %#v", after)
				}
			} else {
				awaitAutoplaySnapshot(t, c, func(s Snapshot) bool {
					return s.HasSession && s.Generation > before.Generation && s.PlaybackState == PlaybackStatePlaying
				})
			}
			events := log.snapshot()
			if count(events, "stop:renderer") != tc.stops || count(events, "close:renderer") != 1 || count(events, "server:stop") != 1 {
				t.Fatalf("cleanup calls = %v, want remote stops=%d and local cleanup", events, tc.stops)
			}
		})
	}
}

func TestDLNAGaplessPromotesQueuedNextWithoutReload(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	c, log, factory := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	next := testMedia("b.mp3", mediamodel.MediaKindAudio)
	artworkLoads := 0
	next.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		artworkLoads++
		return &metadata.ArtworkAsset{ID: "b-cover", Data: []byte("art"), MIMEType: "image/jpeg", Width: 20, Height: 30}, nil
	}
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		next,
		testMedia("c.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	policy := Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
		t.Fatal(result)
	}
	if artworkLoads != 0 {
		t.Fatalf("queue add resolved artwork: %d", artworkLoads)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	if !slices.Contains(log.snapshot(), "next:b.mp3") {
		t.Fatalf("next URI not queued: %v", log.snapshot())
	}
	staged := factory.opened[0].next
	if artworkLoads != 1 || staged.Metadata.Artwork == nil || staged.Metadata.Artwork.URL != "http://127.0.0.1/artwork.jpg" || string(staged.ArtworkData) != "art" {
		t.Fatalf("staged artwork = %#v loads=%d", staged, artworkLoads)
	}
	handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, NextURIObserved: true})
	unverified, _ := c.Snapshot(context.Background())
	if !unverified.Queue[0].IsActive {
		t.Fatal("empty next URI promoted an unverified resource")
	}
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, NextURIObserved: true, GaplessPromoted: true, GaplessURI: staged.MediaURL})
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation == playing.Generation && snapshot.Queue[1].IsActive
	})
	if !after.Queue[1].IsSelected || after.ActiveMediaName != "b.mp3" || after.ArtworkID != "b-cover" {
		t.Fatalf("gapless promotion = %#v", after)
	}
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(log.snapshot(), "next:c.mp3") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	events := log.snapshot()
	if !slices.Contains(events, "next:c.mp3") {
		t.Fatalf("following URI not queued: %v", events)
	}
	loads := 0
	for _, event := range events {
		if event == "load:renderer" {
			loads++
		}
	}
	if loads != 1 {
		t.Fatalf("gapless transition reloaded renderer: %v", events)
	}
}

// A transcoded seek restarts the media server, which drops the staged item's route.
func TestDLNAGaplessStagesNextAgainAfterTranscodedSeek(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	c, log, _ := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(t.Context(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	c.SetTranscode(t.Context(), Mutation{}, true)
	policy := Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}
	if result := c.SetPolicy(t.Context(), PolicyRequest{Policy: policy}); !result.OK() {
		t.Fatal(result)
	}
	queued, _ := c.Snapshot(t.Context())
	if result := c.Play(t.Context(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(t.Context())
	c.HandleMonitorEvent(t.Context(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 60})
	awaitAutoplaySnapshot(t, c, func(s Snapshot) bool { return s.Duration == 60 })
	if !slices.Contains(log.snapshot(), "next:b.mp3") {
		t.Fatalf("next URI not queued: %v", log.snapshot())
	}
	if result := c.Seek(t.Context(), SeekRequest{Seconds: 12}); !result.OK() {
		t.Fatal(result)
	}
	deadline := time.Now().Add(time.Second)
	for {
		events := log.snapshot()
		if restart := slices.Index(events, "server:stop"); restart >= 0 && slices.Contains(events[restart:], "next:b.mp3") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next URI not queued again after the restart: %v", events)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestChromecastIgnoresGaplessAndUsesOrdinaryAutoplay(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "Chromecast"}
	c, log, _ := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	policy := Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	if slices.Contains(log.snapshot(), "next:b.mp3") {
		t.Fatalf("Chromecast queued DLNA NextURI: %v", log.snapshot())
	}
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.Queue[1].IsActive
	})
	if !after.Queue[1].IsSelected {
		t.Fatalf("ordinary autoplay = %#v", after.Queue)
	}
}

func TestDLNAGaplessFallsBackWhenRendererCannotStageNext(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	c, log, _ := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	policy := Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	if !slices.Contains(log.snapshot(), "next:b.mp3") {
		t.Fatalf("next URI not staged: %v", log.snapshot())
	}
	// The renderer reports it cannot track a staged next URI: the staged next is
	// cleared and the device is remembered as gapless-incapable.
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, NextURIObserved: true, NextURI: gaplessUnsupportedURI})
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(log.snapshot(), "next:clear") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !slices.Contains(log.snapshot(), "next:clear") {
		t.Fatalf("staged next not cleared: %v", log.snapshot())
	}
	// End-of-media now advances via ordinary autoplay instead of gapless promotion.
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.Queue[1].IsActive
	})
	if !after.Queue[1].IsSelected || after.ActiveMediaName != "b.mp3" {
		t.Fatalf("ordinary autoplay after not-implemented = %#v", after)
	}
	// A renderer known to be gapless-incapable is not re-attempted on later tracks.
	if slices.Contains(log.snapshot(), "next:a.mp3") {
		t.Fatalf("gapless re-attempted on unsupported renderer: %v", log.snapshot())
	}
}

// A Transcode change made while an item loads reaches the item staged after
// it, and leaves the session being replaced alone.
func TestTranscodeChangeDuringLoadRestagesNext(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "renderer", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	ctx := t.Context()
	c.SelectDevice(ctx, Mutation{}, "renderer")
	addTestQueue(t, c, testMedia("a.mp4", mediamodel.MediaKindVideo), testMedia("b.mp4", mediamodel.MediaKindVideo))
	queued, _ := c.Snapshot(ctx)
	c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true}})
	if result := c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	block := make(chan struct{})
	factory.loadBlock = block
	played := make(chan Result, 1)
	go func() { played <- c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[1].ID}) }()
	awaitSnapshotState(t, c, func(Snapshot) bool { return count(log.snapshot(), "load:renderer") == 2 })
	if result := c.SetTranscode(ctx, Mutation{}, true); !result.OK() {
		t.Fatal(result)
	}
	close(block)
	if result := awaitResult(t, "play", played); !result.OK() {
		t.Fatal(result)
	}
	awaitStaged(t, c.cfg.MediaServer.(*fakeServer), func(r playback.ServerRequest) bool {
		return r.Transcode && count(log.snapshot(), "next:a.mp4") == 2
	})
	if events := log.snapshot(); count(events, "next:b.mp4") != 1 {
		t.Fatalf("staged on the replaced session: %v", events)
	}
}

// A renderer that refused the next item is asked again only for a change to it.
func TestRefusedGaplessNotRetriedUnchanged(t *testing.T) {
	c, _, factory := newTestController(playback.Device{ID: "renderer", Protocol: "DLNA"})
	defer c.Close()
	factory.nextErr = errors.New("refused")
	awaitDevices(t, c, 1)
	ctx := t.Context()
	c.SelectDevice(ctx, Mutation{}, "renderer")
	addTestQueue(t, c, testMedia("a.mp4", mediamodel.MediaKindVideo), testMedia("b.mp4", mediamodel.MediaKindVideo))
	queued, _ := c.Snapshot(ctx)
	c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true}})
	for _, result := range []Result{
		c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}),
		c.SelectMedia(ctx, Mutation{}, testMedia("c.mp4", mediamodel.MediaKindVideo)),
		c.AddQueueItem(ctx, QueueAddRequest{Media: testMedia("a.mp4", mediamodel.MediaKindVideo), Select: true}).Result,
		c.SetTranscode(ctx, Mutation{}, true),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	server := c.cfg.MediaServer.(*fakeServer)
	awaitStaged(t, server, func(r playback.ServerRequest) bool { return r.Transcode })
	server.mu.Lock()
	defer server.mu.Unlock()
	// The playing item has a route too.
	if offers := server.routes - 1; offers != 2 {
		t.Fatalf("next item offered %d times, want once per setting", offers)
	}
}

// Gapless turned off and on again while the renderer still drops the next item.
func TestGaplessBackOnRestagesNext(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "renderer", Protocol: "DLNA"})
	defer c.Close()
	block := make(chan struct{})
	factory.clearBlock = block
	awaitDevices(t, c, 1)
	ctx := t.Context()
	c.SelectDevice(ctx, Mutation{}, "renderer")
	addTestQueue(t, c, testMedia("a.mp4", mediamodel.MediaKindVideo), testMedia("b.mp4", mediamodel.MediaKindVideo))
	queued, _ := c.Snapshot(ctx)
	gapless := func(on bool) Result {
		return c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: on}})
	}
	for _, result := range []Result{gapless(true), c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}), gapless(false)} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	awaitSnapshotState(t, c, func(Snapshot) bool { return count(log.snapshot(), "next:clear") == 1 })
	gapless(true)
	close(block)
	awaitSnapshotState(t, c, func(Snapshot) bool { return count(log.snapshot(), "next:b.mp4") == 2 })
}

// A renderer that refuses to clear its staged next may play it anyway. Playback
// must follow the current settings, not the leftover item.
func TestDLNAGaplessRejectsUnwantedNextAfterFailedClear(t *testing.T) {
	stopped := func(s Snapshot) bool {
		return !s.HasSession && s.PlaybackState == PlaybackStateStopped && s.TerminalReason == playback.TerminalFinished
	}
	promoted := func(s Snapshot) bool {
		return s.HasSession && s.PlaybackState == PlaybackStatePlaying && s.Queue[1].IsActive
	}
	tt := []struct {
		name   string
		change func(c *Controller, nextID string) Result
		want   func(Snapshot) bool
		stops  int
		loads  int
	}{
		{"autoplay off stops", func(c *Controller, _ string) Result {
			return c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{ImageDurationSeconds: 10}})
		}, stopped, 1, 1},
		{"removed next stops", func(c *Controller, nextID string) Result {
			return c.RemoveQueueItem(context.Background(), Mutation{}, nextID)
		}, stopped, 1, 1},
		{"replaced next plays the new one", func(c *Controller, nextID string) Result {
			added := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("c.mp3", mediamodel.MediaKindAudio)})
			if !added.OK() {
				return added.Result
			}
			return c.RemoveQueueItem(context.Background(), Mutation{}, nextID)
		}, func(s Snapshot) bool {
			return s.HasSession && s.PlaybackState == PlaybackStatePlaying && s.ActiveMediaName == "c.mp3"
		}, 1, 2},
		{"gapless off keeps wanted next", func(c *Controller, _ string) Result {
			return c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
		}, promoted, 0, 1},
		{"autoplay back on keeps next", func(c *Controller, _ string) Result {
			if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{ImageDurationSeconds: 10}}); !result.OK() {
				return result
			}
			return c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}})
		}, promoted, 0, 1},
		{"loop repeats current", func(c *Controller, _ string) Result {
			return c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{LoopSelected: true, ImageDurationSeconds: 10}})
		}, func(s Snapshot) bool {
			return s.HasSession && s.PlaybackState == PlaybackStatePlaying && s.Queue[0].IsActive
		}, 1, 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			device := playback.Device{ID: "renderer", Protocol: "DLNA"}
			c, log, factory := newTestController(device)
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("a.mp3", mediamodel.MediaKindAudio),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			policy := Policy{AutoPlayNext: true, GaplessEnabled: true, ImageDurationSeconds: 10}
			if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: policy}); !result.OK() {
				t.Fatal(result)
			}
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			factory.mu.Lock()
			transport := factory.opened[0]
			factory.mu.Unlock()
			transport.nextErr = errors.New("UPnP error 501")
			transport.clearErr = transport.nextErr
			if result := tc.change(c, queued.Queue[1].ID); !result.OK() {
				t.Fatal(result)
			}
			awaitGaplessSettled(t, c)
			if !slices.Contains(log.snapshot(), "next:clear") {
				t.Fatalf("staged next not cleared: %v", log.snapshot())
			}
			// The renderer kept b.mp3 and starts it at the end of a.mp3.
			handleControllerMonitor(t, c, playback.MonitorEvent{
				Generation: playing.Generation, State: PlaybackStatePlaying,
				GaplessPromoted: true, GaplessURI: transport.next.MediaURL,
			})
			awaitAutoplaySnapshot(t, c, tc.want)
			events := log.snapshot()
			if count(events, "stop:renderer") != tc.stops || count(events, "load:renderer") != tc.loads {
				t.Fatalf("renderer calls = %v, want %d stops and %d loads", events, tc.stops, tc.loads)
			}
		})
	}
}

// awaitGaplessSettled waits for the running update of the staged next item.
func awaitGaplessSettled(t *testing.T, c *Controller) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var settled bool
		if _, err := c.callActor(context.Background(), nil, func(s *actorState) {
			settled = s.active != nil && !s.active.gaplessQueueing
		}); err == nil && settled {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("gapless update did not settle")
}

func TestAutoplayTransitionAnchorsActiveQueueID(t *testing.T) {
	for _, protocol := range []string{"DLNA", "Chromecast"} {
		t.Run(protocol, func(t *testing.T) {
			device := playback.Device{ID: "renderer", Protocol: protocol}
			c, _, _ := newTestController(device)
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("a.mp3", mediamodel.MediaKindAudio),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
				testMedia("c.mp3", mediamodel.MediaKindAudio),
				testMedia("d.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			activeID := queued.Queue[1].ID
			wantID := queued.Queue[3].ID
			if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
				t.Fatal(result)
			}
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: activeID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			if result := c.SelectQueueItem(context.Background(), Mutation{}, queued.Queue[0].ID); !result.OK() {
				t.Fatal(result)
			}
			if result := c.MoveQueueItem(context.Background(), Mutation{}, activeID, 1); !result.OK() {
				t.Fatal(result)
			}
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
				return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.PlaybackState == "PLAYING" && snapshot.Queue[3].IsActive
			})
			if len(after.Queue) != 4 || !after.Queue[3].IsActive || !after.Queue[3].IsSelected || after.Queue[3].ID != wantID {
				t.Fatalf("transition queue = %#v", after.Queue)
			}
		})
	}
}

func TestAutoplayKeepsActiveRenderer(t *testing.T) {
	for _, protocol := range []string{"DLNA", "Chromecast"} {
		t.Run(protocol, func(t *testing.T) {
			otherProtocol := "DLNA"
			if protocol == "DLNA" {
				otherProtocol = "Chromecast"
			}
			active := playback.Device{ID: "active", Protocol: protocol}
			other := playback.Device{ID: "other", Protocol: otherProtocol}
			c, log, _ := newTestController(active, other)
			defer c.Close()
			awaitDevices(t, c, 2)
			c.SelectDevice(context.Background(), Mutation{}, active.ID)
			addTestQueue(t, c,
				testMedia("a.mp3", mediamodel.MediaKindAudio),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			c.SelectDevice(context.Background(), Mutation{}, other.ID)
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
				return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
			})
			if after.ActiveDeviceID != active.ID || after.SelectedDeviceID != other.ID || count(log.snapshot(), "open:other") != 0 {
				t.Fatalf("renderer changed: %#v %v", after, log.snapshot())
			}
		})
	}
}

func TestReceiverAutoplayLostStatusOpensFreshConnection(t *testing.T) {
	tt := []string{"Chromecast", "AirPlay"}
	for _, protocol := range tt {
		t.Run(protocol, func(t *testing.T) {
			device := playback.Device{ID: "cast", Protocol: protocol}
			c, log, factory := newTestController(device)
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("a.mp3", mediamodel.MediaKindAudio),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
				t.Fatal(result)
			}
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			factory.mu.Lock()
			factory.opened[0].closeErr = errors.New("connection lost")
			factory.mu.Unlock()
			playing, _ := c.Snapshot(context.Background())
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{
				Generation: playing.Generation,
				Terminal:   playback.TerminalFinished,
				Err:        errors.New("status lost"),
			})
			awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
				return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
			})
			events := log.snapshot()
			if count(events, "open:cast") != 2 || count(events, "load-existing:cast") != 0 || count(events, "stop:cast") != 0 {
				t.Fatalf("dead connection reused: %v", events)
			}
		})
	}
}

// AirPlay prepares media per item, so the session is kept but the media
// server restarts rather than adding a route.
func TestAirPlayAutoplayLoadsOnExistingSession(t *testing.T) {
	device := playback.Device{ID: "ap", Protocol: "AirPlay"}
	c, log, factory := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.jpg", mediamodel.MediaKindImage),
		testMedia("b.mp4", mediamodel.MediaKindVideo),
	)
	queued, _ := c.Snapshot(context.Background())
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	factory.mu.Lock()
	opened, title := len(factory.opened), factory.opened[0].load.Metadata.Title
	factory.mu.Unlock()
	events := log.snapshot()
	if opened != 1 || count(events, "load-existing:ap") != 1 || count(events, "close:ap") != 0 || title != "b.mp4" {
		t.Fatalf("session not reused: opened=%d title=%q events=%v", opened, title, events)
	}
	stopIndex, loadIndex := slices.Index(events, "server:stop"), slices.Index(events, "load-existing:ap")
	if count(events, "server:start:ap") != 2 || count(events, "server:add-media:ap") != 0 || stopIndex < 0 || stopIndex > loadIndex {
		t.Fatalf("media server not restarted per item: %v", events)
	}
}

func TestChromecastImageAutoplayKeepsMediaServer(t *testing.T) {
	device := playback.Device{ID: "cast", Protocol: "Chromecast"}
	c, log, factory := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.jpg", mediamodel.MediaKindImage),
		testMedia("b.jpg", mediamodel.MediaKindImage),
	)
	queued, _ := c.Snapshot(context.Background())
	c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	factory.mu.Lock()
	opened := len(factory.opened)
	factory.mu.Unlock()
	events := log.snapshot()
	if opened != 1 || count(events, "server:start:cast") != 1 || count(events, "server:add-media:cast") != 1 {
		t.Fatalf("server not reused: %v", events)
	}
	if count(events, "server:stop") != 0 || !slices.Contains(events, "server:remove:route-1") {
		t.Fatalf("route transition = %v", events)
	}
	if loadIndex, removeIndex := slices.Index(events, "load-existing:cast"), slices.Index(events, "server:remove:route-1"); loadIndex < 0 || removeIndex <= loadIndex {
		t.Fatalf("old route removed before replacement load: %v", events)
	}
}

func TestChromecastImageAutoplayRetriesFreshConnection(t *testing.T) {
	device := playback.Device{ID: "cast", Protocol: "Chromecast"}
	c, log, factory := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.jpg", mediamodel.MediaKindImage),
		testMedia("b.jpg", mediamodel.MediaKindImage),
	)
	queued, _ := c.Snapshot(context.Background())
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	factory.mu.Lock()
	factory.opened[0].reloadErr = errors.New("media session unavailable")
	factory.mu.Unlock()
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	factory.mu.Lock()
	opened := len(factory.opened)
	secondTitle := ""
	if opened > 1 {
		secondTitle = factory.opened[1].load.Metadata.Title
	}
	factory.mu.Unlock()
	events := log.snapshot()
	if opened != 2 || count(events, "load-existing:cast") != 1 || count(events, "load:cast") != 2 {
		t.Fatalf("fresh retry missing: %v", events)
	}
	if after.LastError != "" || secondTitle != "b.jpg" {
		t.Fatalf("transition = %#v title = %q", after, secondTitle)
	}
}

func TestDLNAAutoplayIgnoresAlreadyStoppedRenderer(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	c, _, factory := newTestController(device)
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	factory.mu.Lock()
	factory.opened[0].stopErr = errors.New("already stopped")
	factory.mu.Unlock()
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	if after.LastError != "" || after.PlaybackState != "PLAYING" {
		t.Fatalf("transition = %#v", after)
	}
}

func TestAutoplayDefersFinishDuringPause(t *testing.T) {
	for _, protocol := range []string{"DLNA", "Chromecast"} {
		t.Run(protocol, func(t *testing.T) {
			device := playback.Device{ID: "renderer", Protocol: protocol}
			c, log, factory := newTestController(device)
			defer c.Close()
			factory.pauseBlock = make(chan struct{})
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("a.mp3", mediamodel.MediaKindAudio),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			pauseResult := make(chan Result, 1)
			go func() { pauseResult <- c.Pause(context.Background(), Mutation{}) }()
			deadline := time.Now().Add(time.Second)
			for !slices.Contains(log.snapshot(), "pause:renderer") && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if !slices.Contains(log.snapshot(), "pause:renderer") {
				t.Fatal("pause did not start")
			}
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			for !controllerHasDeferredMonitor(t, c) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if !controllerHasDeferredMonitor(t, c) {
				t.Fatal("finish was not deferred")
			}
			close(factory.pauseBlock)
			if result := <-pauseResult; !result.OK() {
				t.Fatal(result)
			}
			after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
				return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
			})
			if after.PlaybackState != "PLAYING" || !after.Queue[1].IsSelected {
				t.Fatalf("deferred transition = %#v", after)
			}
		})
	}
}

func TestDeferredFinishKeepsChromecastStatusLoss(t *testing.T) {
	device := playback.Device{ID: "cast", Protocol: "Chromecast"}
	c, log, factory := newTestController(device)
	defer c.Close()
	factory.pauseBlock = make(chan struct{})
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	pauseResult := make(chan Result, 1)
	go func() { pauseResult <- c.Pause(context.Background(), Mutation{}) }()
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(log.snapshot(), "pause:cast") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !slices.Contains(log.snapshot(), "pause:cast") {
		t.Fatal("pause did not start")
	}
	lost := errors.New("status lost")
	handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished, Err: lost})
	handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalError})
	close(factory.pauseBlock)
	select {
	case result := <-pauseResult:
		if !result.OK() {
			t.Fatal(result)
		}
	case <-time.After(time.Second):
		t.Fatal("pause did not finish")
	}
	awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	events := log.snapshot()
	if count(events, "open:cast") != 2 || count(events, "load-existing:cast") != 0 {
		t.Fatalf("dead deferred connection reused: %v", events)
	}
}

func TestTerminalCleanupFencesReplay(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	c, _, factory := newTestController(device)
	defer c.Close()
	factory.stopBlock = make(chan struct{})
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	stopping, _ := c.Snapshot(context.Background())
	if stopping.PlaybackState != "STOPPING" || stopping.HasSession {
		t.Fatalf("cleanup state = %#v", stopping)
	}
	// Commands during cleanup wait for it, then run in order.
	stopped, replayed := make(chan Result, 1), make(chan Result, 1)
	go func() { stopped <- c.Stop(context.Background(), Mutation{}) }()
	awaitParked(t, c, 1)
	go func() { replayed <- c.Play(context.Background(), PlayRequest{}) }()
	awaitParked(t, c, 2)
	if snapshot, _ := c.Snapshot(context.Background()); snapshot.PlaybackState != "STOPPING" || snapshot.HasSession {
		t.Fatalf("replay started during cleanup: %#v", snapshot)
	}
	close(factory.stopBlock)
	if result := <-stopped; !result.OK() {
		t.Fatalf("stop after cleanup = %#v", result)
	}
	if result := <-replayed; !result.OK() {
		t.Fatalf("replay after cleanup = %#v", result)
	}
	if snapshot, _ := c.Snapshot(context.Background()); snapshot.PlaybackState != "PLAYING" {
		t.Fatalf("state after replay = %q", snapshot.PlaybackState)
	}
}

// awaitParked waits until n commands wait for the running mutation.
func awaitParked(t *testing.T, c *Controller, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var got int
		if _, err := c.callActor(context.Background(), nil, func(s *actorState) { got = len(s.parked) }); err == nil && got >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%d commands did not park", n)
}

func TestReplacementIgnoresCanceledSessionTerminal(t *testing.T) {
	device := playback.Device{ID: "renderer", Protocol: "DLNA"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	monitorStarted := make(chan uint64, 2)
	monitorStopped := make(chan uint64, 2)
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: factory,
		MediaServer:      &fakeServer{log: log},
		OperationTimeout: time.Second,
		RunMonitor: func(ctx context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			generation, sink := cfg.Generation, cfg.Sink
			monitorStarted <- generation
			<-ctx.Done()
			sink.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: generation, Terminal: playback.TerminalFinished})
			monitorStopped <- generation
		},
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
	)
	queued, _ := c.Snapshot(context.Background())
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	select {
	case <-monitorStarted:
	case <-time.After(time.Second):
		t.Fatal("first monitor not started")
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[1].ID}); !result.OK() {
		t.Fatal(result)
	}
	select {
	case generation := <-monitorStopped:
		if generation != 1 {
			t.Fatalf("stopped generation = %d", generation)
		}
	case <-time.After(time.Second):
		t.Fatal("old monitor did not stop")
	}
	for range 20 {
		after, _ := c.Snapshot(context.Background())
		if !after.HasSession || !after.Queue[1].IsActive || after.PlaybackState != "PLAYING" || count(log.snapshot(), "load:renderer") != 2 {
			t.Fatalf("replacement corrupted: %#v %v", after, log.snapshot())
		}
		time.Sleep(time.Millisecond)
	}
}

func controllerHasDeferredMonitor(t *testing.T, c *Controller) bool {
	t.Helper()
	var deferred bool
	done := make(chan struct{})
	if err := c.enqueue(message{done: done, fn: func(s *actorState) { deferred = s.deferred != nil }}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		return deferred
	case <-time.After(time.Second):
		t.Fatal("controller barrier timeout")
		return false
	}
}

func controllerImageTimerArmed(t *testing.T, c *Controller) bool {
	t.Helper()
	var armed bool
	done := make(chan struct{})
	if err := c.enqueue(message{done: done, fn: func(s *actorState) {
		armed = s.active != nil && s.active.imageTimer != nil
	}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		return armed
	case <-time.After(time.Second):
		t.Fatal("controller barrier timeout")
		return false
	}
}

func controllerImageEpoch(t *testing.T, c *Controller) uint64 {
	t.Helper()
	var epoch uint64
	done := make(chan struct{})
	if err := c.enqueue(message{done: done, fn: func(s *actorState) {
		if s.active != nil {
			epoch = s.active.imageEpoch
		}
	}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		return epoch
	case <-time.After(time.Second):
		t.Fatal("controller barrier timeout")
		return 0
	}
}

func handleControllerMonitor(t *testing.T, c *Controller, event playback.MonitorEvent) {
	t.Helper()
	done := make(chan struct{})
	if err := c.enqueue(message{done: done, fn: func(s *actorState) { s.monitor(event) }}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("controller barrier timeout")
	}
}

func TestChromecastAutoplayUsesPerItemTranscodePolicy(t *testing.T) {
	tests := []struct {
		name      string
		kind      mediamodel.MediaKind
		file      string
		mediaType string
		seekable  bool
	}{
		{name: "audio direct", kind: mediamodel.MediaKindAudio, file: "next.mp3", mediaType: "audio/*", seekable: true},
		{name: "image direct", kind: mediamodel.MediaKindImage, file: "next.jpg", mediaType: "image/*", seekable: true},
		{name: "video transcodes", kind: mediamodel.MediaKindVideo, file: "next.mkv", mediaType: "video/mp4", seekable: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := playback.Device{ID: "cast", Protocol: "Chromecast"}
			c, _, factory := newTestController(device)
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("first.mkv", mediamodel.MediaKindVideo),
				testMedia(tt.file, tt.kind),
			)
			queued, _ := c.Snapshot(context.Background())
			c.SetTranscode(context.Background(), Mutation{}, true)
			c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
				return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.Queue[1].IsActive
			})
			factory.mu.Lock()
			load := factory.opened[0].load
			factory.mu.Unlock()
			if load.MediaType != tt.mediaType || load.Seekable != tt.seekable {
				t.Fatalf("next load = %#v", load)
			}
		})
	}
}

func TestChromecastTranscodeDurationProbedPerQueueItem(t *testing.T) {
	device := playback.Device{ID: "cast", Protocol: "Chromecast"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	var probeMu sync.Mutex
	probeCount := 0
	monitorConfigs := make(chan playback.MonitorConfig, 2)
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: factory,
		MediaServer:      &fakeServer{log: log},
		OperationTimeout: time.Second,
		DurationProbe: func(context.Context, playback.SourceOpener) (float64, error) {
			probeMu.Lock()
			defer probeMu.Unlock()
			probeCount++
			return 100.25 + float64(probeCount), nil
		},
		RunMonitor: func(_ context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			monitorConfigs <- cfg
		},
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("first.mkv", mediamodel.MediaKindVideo),
		testMedia("second.mkv", mediamodel.MediaKindVideo),
	)
	queued, _ := c.Snapshot(context.Background())
	c.SetTranscode(context.Background(), Mutation{}, true)
	c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	factory.mu.Lock()
	firstDuration := factory.opened[0].load.Duration
	factory.mu.Unlock()
	if firstDuration != 101.25 {
		t.Fatalf("first duration = %v", firstDuration)
	}
	if cfg := <-monitorConfigs; cfg.ExpectedDuration != 101 || cfg.SeekOffset != 0 {
		t.Fatalf("first monitor = %#v", cfg)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.Generation > playing.Generation && snapshot.HasSession && snapshot.PlaybackState == "PLAYING" && snapshot.Queue[1].IsActive
	})
	factory.mu.Lock()
	secondDuration := factory.opened[0].load.Duration
	factory.mu.Unlock()
	probeMu.Lock()
	probes := probeCount
	probeMu.Unlock()
	if secondDuration != 102.25 || probes != 2 {
		t.Fatalf("second duration/probes = %v/%d", secondDuration, probes)
	}
	if cfg := <-monitorConfigs; cfg.ExpectedDuration != 102 || cfg.SeekOffset != 0 {
		t.Fatalf("second monitor = %#v", cfg)
	}
}

func TestImageAutoplayTimerFollowsPolicy(t *testing.T) {
	device := playback.Device{ID: "image", Protocol: "DLNA"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	clock := newAutoplayClock()
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: factory,
		MediaServer:      &fakeServer{log: log},
		Clock:            clock,
		OperationTimeout: time.Second,
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	addTestQueue(t, c,
		testMedia("a.jpg", mediamodel.MediaKindImage),
		testMedia("b.jpg", mediamodel.MediaKindImage),
	)
	queued, _ := c.Snapshot(context.Background())
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{ImageDurationSeconds: 5}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	if controllerImageTimerArmed(t, c) {
		t.Fatal("image timer armed with autoplay off")
	}

	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 5}}); !result.OK() {
		t.Fatal(result)
	}
	firstTimer := waitAutoplayTimer(t, clock)
	firstEpoch := controllerImageEpoch(t, c)
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, AutoPlaySameType: true, ImageDurationSeconds: 5}}); !result.OK() {
		t.Fatal(result)
	}
	select {
	case <-firstTimer.stopped:
		t.Fatal("unrelated policy change restarted image timer")
	default:
	}
	select {
	case <-clock.timers:
		t.Fatal("unrelated policy change created image timer")
	default:
	}
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{ImageDurationSeconds: 5}}); !result.OK() {
		t.Fatal(result)
	}
	select {
	case <-firstTimer.stopped:
	case <-time.After(time.Second):
		t.Fatal("image timer not canceled")
	}
	playing, _ := c.Snapshot(context.Background())
	handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, TimerEpoch: firstEpoch, Terminal: playback.TerminalFinished})
	stillPlaying, _ := c.Snapshot(context.Background())
	if !stillPlaying.HasSession || !stillPlaying.Queue[0].IsActive {
		t.Fatalf("stale timer advanced: %#v", stillPlaying)
	}
	firstTimer.ch <- time.Time{}
	stillPlaying, _ = c.Snapshot(context.Background())
	if !stillPlaying.HasSession || !stillPlaying.Queue[0].IsActive {
		t.Fatalf("disabled timer advanced: %#v", stillPlaying)
	}

	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 5}}); !result.OK() {
		t.Fatal(result)
	}
	secondTimer := waitAutoplayTimer(t, clock)
	secondTimer.ch <- time.Time{}
	after := awaitAutoplaySnapshot(t, c, func(snapshot Snapshot) bool {
		return snapshot.HasSession && snapshot.Queue[1].IsActive
	})
	if !after.Queue[1].IsSelected {
		t.Fatalf("image transition = %#v", after.Queue)
	}
}

func TestReceiverImageTimerWaitsForRenderer(t *testing.T) {
	tt := []string{"Chromecast", "AirPlay"}
	for _, protocol := range tt {
		t.Run(protocol, func(t *testing.T) {
			device := playback.Device{ID: "image", Protocol: protocol}
			log := &eventLog{}
			clock := newAutoplayClock()
			c := New(Config{
				Discovery:        newFakeDiscovery(device),
				TransportFactory: &fakeFactory{log: log},
				MediaServer:      &fakeServer{log: log},
				Clock:            clock,
				OperationTimeout: time.Second,
			})
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			addTestQueue(t, c,
				testMedia("a.jpg", mediamodel.MediaKindImage),
				testMedia("b.mp3", mediamodel.MediaKindAudio),
			)
			queued, _ := c.Snapshot(context.Background())
			c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 5}})
			if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			if controllerImageTimerArmed(t, c) {
				t.Fatal("image timer armed before renderer status")
			}
			handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, State: "BUFFERING"})
			if controllerImageTimerArmed(t, c) {
				t.Fatal("bare buffering armed image timer")
			}
			handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, State: "BUFFERING", ImageReady: true})
			if !controllerImageTimerArmed(t, c) {
				t.Fatal("ready image timer not armed")
			}
			_ = waitAutoplayTimer(t, clock)
		})
	}
}
