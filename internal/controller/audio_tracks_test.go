package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/utils"
)

func newAudioTrackController(t *testing.T, protocol string) (*Controller, *fakeServer) {
	t.Helper()
	log := &eventLog{}
	server := &fakeServer{log: log}
	c := New(Config{
		Discovery:        newFakeDiscovery(playback.Device{ID: "renderer", Protocol: protocol}),
		TransportFactory: &fakeFactory{log: log},
		MediaServer:      server,
		OperationTimeout: time.Second,
		AudioTracksProbe: func(context.Context, playback.SourceOpener) ([]utils.AudioTrack, error) {
			return []utils.AudioTrack{
				{Number: 1, Language: "jpn", Codec: "ac3", Channels: 6, Default: true},
				{Number: 2, Language: "eng", Codec: "aac", Channels: 2},
			}, nil
		},
	})
	t.Cleanup(c.Close)
	awaitDevices(t, c, 1)
	if result := c.SelectDevice(t.Context(), Mutation{}, "renderer"); !result.OK() {
		t.Fatal(result)
	}
	return c, server
}

func awaitAudioTracks(t *testing.T, c *Controller) Snapshot {
	t.Helper()
	return awaitSnapshotState(t, c, func(s Snapshot) bool { return len(s.AudioTracks) == 2 })
}

func TestAudioTrackSelectionAppliesToNextLoad(t *testing.T) {
	tt := []struct {
		name          string
		protocol      string
		track         int
		transcode     bool
		wantTrack     int
		wantTranscode bool
	}{
		{"dlna non-default transcodes", "DLNA", 2, false, 2, true},
		{"chromecast non-default transcodes", "Chromecast", 2, false, 2, true},
		{"transcode toggle keeps track", "DLNA", 2, true, 2, true},
		{"source default plays direct", "DLNA", 1, false, 0, false},
		// Transcoding would re-encode the video too, losing 4K and HDR.
		{"airplay non-default keeps the video", "AirPlay", 2, false, 2, false},
		{"airplay user transcode applies", "AirPlay", 2, true, 2, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, server := newAudioTrackController(t, tc.protocol)
			ctx := t.Context()
			c.SelectMedia(ctx, Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
			snapshot := awaitAudioTracks(t, c)
			if snapshot.AudioTracks[0].Label != "Japanese · AC3 5.1" || !snapshot.AudioTracks[0].Default {
				t.Fatalf("tracks = %+v", snapshot.AudioTracks)
			}
			c.SetTranscode(ctx, Mutation{}, tc.transcode)
			if result := c.SelectAudioTrack(ctx, Mutation{}, tc.track); !result.OK() {
				t.Fatal(result)
			}
			if result := c.Play(ctx, PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			server.mu.Lock()
			request := server.last
			server.mu.Unlock()
			if request.AudioTrack != tc.wantTrack || request.Transcode != tc.wantTranscode {
				t.Fatalf("server request audio=%d transcode=%v, want %d %v", request.AudioTrack, request.Transcode, tc.wantTrack, tc.wantTranscode)
			}
			if after, _ := c.Snapshot(ctx); after.Transcode != tc.wantTranscode {
				t.Fatalf("Transcode shown as %v, want %v", after.Transcode, tc.wantTranscode)
			}
		})
	}
}

func TestAudioTrackTranscodeFollowsDevice(t *testing.T) {
	log := &eventLog{}
	server := &fakeServer{log: log}
	c := New(Config{
		Discovery:        newFakeDiscovery(playback.Device{ID: "cast", Protocol: "Chromecast"}, playback.Device{ID: "atv", Protocol: "AirPlay"}),
		TransportFactory: &fakeFactory{log: log},
		MediaServer:      server,
		OperationTimeout: time.Second,
		AudioTracksProbe: func(context.Context, playback.SourceOpener) ([]utils.AudioTrack, error) {
			return []utils.AudioTrack{{Number: 1, Default: true}, {Number: 2}}, nil
		},
	})
	t.Cleanup(c.Close)
	awaitDevices(t, c, 2)
	ctx := t.Context()
	c.SelectDevice(ctx, Mutation{}, "cast")
	c.SelectMedia(ctx, Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
	awaitAudioTracks(t, c)
	c.SelectAudioTrack(ctx, Mutation{}, 2)
	for _, tc := range []struct {
		device        string
		wantTranscode bool
	}{{"cast", true}, {"atv", false}, {"cast", true}} {
		c.SelectDevice(ctx, Mutation{}, tc.device)
		if s, _ := c.Snapshot(ctx); s.Transcode != tc.wantTranscode || s.SelectedAudioTrack != 2 {
			t.Fatalf("%s: transcode=%v track=%d, want %v 2", tc.device, s.Transcode, s.SelectedAudioTrack, tc.wantTranscode)
		}
	}
	c.SelectDevice(ctx, Mutation{}, "atv")
	c.SetTranscode(ctx, Mutation{}, false)
	if s, _ := c.Snapshot(ctx); s.SelectedAudioTrack != 2 {
		t.Fatalf("Transcode off dropped the AirPlay track: %d", s.SelectedAudioTrack)
	}
}

func TestAudioTrackResetsWithMedia(t *testing.T) {
	c, server := newAudioTrackController(t, "DLNA")
	ctx := t.Context()
	c.SelectMedia(ctx, Mutation{}, testMedia("first.mkv", mediamodel.MediaKindVideo))
	awaitAudioTracks(t, c)
	if result := c.SelectAudioTrack(ctx, Mutation{}, 2); !result.OK() {
		t.Fatal(result)
	}
	if result := c.SelectAudioTrack(ctx, Mutation{}, 3); result.Code != CodeInvalid {
		t.Fatalf("missing track result = %+v", result)
	}
	c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
	if snapshot, _ := c.Snapshot(ctx); snapshot.SelectedAudioTrack != 0 {
		t.Fatalf("track carried to other media: %d", snapshot.SelectedAudioTrack)
	}
	awaitAudioTracks(t, c)
	if result := c.Play(ctx, PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	server.mu.Lock()
	request := server.last
	server.mu.Unlock()
	if request.AudioTrack != 0 || request.Transcode {
		t.Fatalf("second media loaded with audio=%d transcode=%v", request.AudioTrack, request.Transcode)
	}
}

func TestAudioTrackKeepsTranscodeSettingInSync(t *testing.T) {
	c, _ := newAudioTrackController(t, "DLNA")
	ctx := t.Context()
	state := func() Snapshot {
		snapshot, err := c.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	c.SelectMedia(ctx, Mutation{}, testMedia("first.mkv", mediamodel.MediaKindVideo))
	awaitAudioTracks(t, c)

	c.SelectAudioTrack(ctx, Mutation{}, 2)
	if s := state(); !s.Transcode {
		t.Fatal("other track did not turn Transcode on")
	}
	c.SelectAudioTrack(ctx, Mutation{}, 1)
	if s := state(); s.Transcode {
		t.Fatal("default track kept the Transcode it turned on")
	}

	c.SelectAudioTrack(ctx, Mutation{}, 2)
	c.SetTranscode(ctx, Mutation{}, false)
	if s := state(); s.SelectedAudioTrack != 0 {
		t.Fatalf("turning Transcode off kept track %d", s.SelectedAudioTrack)
	}

	c.SelectAudioTrack(ctx, Mutation{}, 2)
	c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
	if s := state(); s.Transcode {
		t.Fatal("Transcode turned on for a track survived a media change")
	}

	awaitAudioTracks(t, c)
	c.SetTranscode(ctx, Mutation{}, true)
	c.SelectAudioTrack(ctx, Mutation{}, 2)
	c.SelectAudioTrack(ctx, Mutation{}, 1)
	if s := state(); !s.Transcode {
		t.Fatal("default track turned off the user's Transcode")
	}
}

// awaitStaged waits until the next item staged on the renderer matches.
func awaitStaged(t *testing.T, server *fakeServer, match func(playback.ServerRequest) bool) {
	t.Helper()
	var staged playback.ServerRequest
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		server.mu.Lock()
		staged = server.queued
		server.mu.Unlock()
		if match(staged) {
			return
		}
	}
	t.Fatalf("staged audio=%d transcode=%v", staged.AudioTrack, staged.Transcode)
}

func TestGaplessPlaysSelectedAudioTrack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transcode bool
	}{{"track turns Transcode on", false}, {"Transcode already on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, server := newAudioTrackController(t, "DLNA")
			ctx := t.Context()
			addTestQueue(t, c, testMedia("first.mkv", mediamodel.MediaKindVideo), testMedia("second.mkv", mediamodel.MediaKindVideo))
			queued, _ := c.Snapshot(ctx)
			for _, result := range []Result{
				c.SetTranscode(ctx, Mutation{}, tc.transcode),
				c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true}}),
				c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}),
				c.SelectQueueItem(ctx, Mutation{}, queued.Queue[1].ID),
			} {
				if !result.OK() {
					t.Fatal(result)
				}
			}
			awaitAudioTracks(t, c)
			if result := c.SelectAudioTrack(ctx, Mutation{}, 2); !result.OK() {
				t.Fatal(result)
			}
			awaitStaged(t, server, func(r playback.ServerRequest) bool { return r.AudioTrack == 2 && r.Transcode })

			// The renderer moves on: the second item plays the chosen track, and
			// the choice does not leak into the item staged after it.
			playing, _ := c.Snapshot(ctx)
			after := awaitSnapshotState(t, c, func(s Snapshot) bool {
				if s.ActiveMediaName == "second.mkv" {
					return true
				}
				handleControllerMonitor(t, c, playback.MonitorEvent{Generation: playing.Generation, GaplessPromoted: true, GaplessURI: "http://127.0.0.1/media"})
				return false
			})
			if after.SelectedMedia != "second.mkv" || after.SelectedAudioTrack != 2 {
				t.Fatalf("promoted %q with track %d selected", after.SelectedMedia, after.SelectedAudioTrack)
			}
			awaitStaged(t, server, func(r playback.ServerRequest) bool { return r.AudioTrack == 0 && r.Transcode == tc.transcode })
		})
	}
}

// The staged item drops the choices made for it once another file is selected.
func TestGaplessFollowsSelectionAway(t *testing.T) {
	c, server := newAudioTrackController(t, "DLNA")
	ctx := t.Context()
	addTestQueue(t, c, testMedia("first.mkv", mediamodel.MediaKindVideo), testMedia("second.mkv", mediamodel.MediaKindVideo))
	queued, _ := c.Snapshot(ctx)
	c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true}})
	for _, away := range []struct {
		name      string
		transcode bool
		pick      func() Result
	}{
		{"file outside the queue", false, func() Result {
			return c.SelectMedia(ctx, Mutation{}, testMedia("other.mkv", mediamodel.MediaKindVideo))
		}},
		{"file outside the queue, Transcode on", true, func() Result {
			return c.SelectMedia(ctx, Mutation{}, testMedia("other.mkv", mediamodel.MediaKindVideo))
		}},
		{"file in the queue", false, func() Result {
			return c.AddQueueItem(ctx, QueueAddRequest{Media: testMedia("first.mkv", mediamodel.MediaKindVideo), Select: true}).Result
		}},
	} {
		t.Run(away.name, func(t *testing.T) {
			for _, result := range []Result{
				c.SetTranscode(ctx, Mutation{}, away.transcode),
				c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}),
				c.SelectQueueItem(ctx, Mutation{}, queued.Queue[1].ID),
			} {
				if !result.OK() {
					t.Fatal(result)
				}
			}
			awaitAudioTracks(t, c)
			if result := c.SelectAudioTrack(ctx, Mutation{}, 2); !result.OK() {
				t.Fatal(result)
			}
			awaitStaged(t, server, func(r playback.ServerRequest) bool { return r.AudioTrack == 2 && r.Transcode })
			if result := away.pick(); !result.OK() {
				t.Fatal(result)
			}
			awaitStaged(t, server, func(r playback.ServerRequest) bool { return r.AudioTrack == 0 && r.Transcode == away.transcode })
		})
	}
}

func TestClearQueueRestoresPlayingAudioTrack(t *testing.T) {
	for _, tc := range []struct {
		name           string
		playing, other int
	}{{"default plays", 0, 2}, {"chosen track plays", 2, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			c, server := newAudioTrackController(t, "DLNA")
			ctx := t.Context()
			addTestQueue(t, c, testMedia("first.mkv", mediamodel.MediaKindVideo), testMedia("second.mkv", mediamodel.MediaKindVideo))
			queued, _ := c.Snapshot(ctx)
			choose := func(item, track int) {
				t.Helper()
				if result := c.SelectQueueItem(ctx, Mutation{}, queued.Queue[item].ID); !result.OK() {
					t.Fatal(result)
				}
				awaitAudioTracks(t, c)
				if result := c.SelectAudioTrack(ctx, Mutation{}, track); !result.OK() {
					t.Fatal(result)
				}
			}
			c.SetPolicy(ctx, PolicyRequest{Policy: Policy{LoopSelected: true}})
			choose(0, tc.playing)
			if result := c.Play(ctx, PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			choose(1, tc.other)
			if result := c.ClearQueue(ctx, Mutation{}); !result.OK() {
				t.Fatal(result)
			}
			cleared := awaitAudioTracks(t, c)
			if cleared.SelectedMedia != "first.mkv" || cleared.SelectedAudioTrack != tc.playing {
				t.Fatalf("cleared queue shows %q track %d, want first.mkv %d", cleared.SelectedMedia, cleared.SelectedAudioTrack, tc.playing)
			}
			finishAndAwaitReplay(t, c)
			server.mu.Lock()
			request := server.last
			server.mu.Unlock()
			if request.AudioTrack != tc.playing || request.Transcode != (tc.playing > 0) {
				t.Fatalf("loop audio=%d transcode=%v, want track %d", request.AudioTrack, request.Transcode, tc.playing)
			}
		})
	}
}

// finishAndAwaitReplay ends the playing item and waits until the next plays.
func finishAndAwaitReplay(t *testing.T, c *Controller) Snapshot {
	t.Helper()
	playing, _ := c.Snapshot(t.Context())
	c.HandleMonitorEvent(t.Context(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	return awaitSnapshotState(t, c, func(s Snapshot) bool {
		return s.Generation > playing.Generation && s.HasSession && s.PlaybackState == PlaybackStatePlaying
	})
}

// A looped item keeps its own captions and audio track when another file is
// selected meanwhile; choices made for the item itself still apply.
func TestLoopKeepsPlayingSubtitleAndAudioTrack(t *testing.T) {
	for _, protocol := range []string{"DLNA", "Chromecast", "AirPlay"} {
		for _, tc := range []struct {
			name         string
			change       func(ctx context.Context, c *Controller) Result
			wantSubtitle string
		}{
			{"other file selected", func(ctx context.Context, c *Controller) Result {
				return c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
			}, "first.srt"},
			{"other file selected and back", func(ctx context.Context, c *Controller) Result {
				c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
				return c.SelectMedia(ctx, Mutation{}, testMedia("first.mkv", mediamodel.MediaKindVideo))
			}, "first.srt"},
			{"other file selected and back in the queue", func(ctx context.Context, c *Controller) Result {
				addTestQueue(t, c, testMedia("first.mkv", mediamodel.MediaKindVideo))
				c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
				return c.AddQueueItem(ctx, QueueAddRequest{Media: testMedia("first.mkv", mediamodel.MediaKindVideo), Select: true}).Result
			}, "first.srt"},
			{"other file selected and back as a new queue item", func(ctx context.Context, c *Controller) Result {
				c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
				return c.AddQueueItem(ctx, QueueAddRequest{Media: testMedia("first.mkv", mediamodel.MediaKindVideo), Select: true}).Result
			}, "first.srt"},
			{"captions cleared", func(ctx context.Context, c *Controller) Result {
				return c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{})
			}, ""},
			{"captions cleared, other file selected", func(ctx context.Context, c *Controller) Result {
				c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{})
				return c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
			}, ""},
			{"captions cleared, other file selected and back", func(ctx context.Context, c *Controller) Result {
				c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{})
				c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
				return c.SelectMedia(ctx, Mutation{}, testMedia("first.mkv", mediamodel.MediaKindVideo))
			}, ""},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				c, server := newAudioTrackController(t, protocol)
				ctx := t.Context()
				first := testMedia("first.mkv", mediamodel.MediaKindVideo)
				c.SelectMedia(ctx, Mutation{}, first)
				awaitAudioTracks(t, c)
				for _, result := range []Result{
					c.SelectAudioTrack(ctx, Mutation{}, 2),
					c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{RootID: "root", ID: "first-subs", Name: "first.srt", Open: first.OpenDirect}),
					c.SetPolicy(ctx, PolicyRequest{Policy: Policy{LoopSelected: true}}),
					c.Play(ctx, PlayRequest{}),
					tc.change(ctx, c),
				} {
					if !result.OK() {
						t.Fatal(result)
					}
				}
				for loop := range 2 {
					after := finishAndAwaitReplay(t, c)
					server.mu.Lock()
					request := server.last
					server.mu.Unlock()
					if after.ActiveMediaName != "first.mkv" || request.AudioTrack != 2 || (request.Subtitle != nil) != (tc.wantSubtitle != "") {
						t.Fatalf("loop %d: %q audio=%d captions=%v", loop, after.ActiveMediaName, request.AudioTrack, request.Subtitle != nil)
					}
					if after.SelectedMedia != "first.mkv" || after.SelectedSubtitle != tc.wantSubtitle || after.SelectedAudioTrack != 2 {
						t.Fatalf("loop %d shows %q captions %q track %d", loop, after.SelectedMedia, after.SelectedSubtitle, after.SelectedAudioTrack)
					}
				}
			})
		}
	}
}

// Playing the running item again from its queue row, with another one selected,
// starts it over as it was.
func TestPlayAgainKeepsSubtitleAndAudioTrack(t *testing.T) {
	c, server := newAudioTrackController(t, "DLNA")
	ctx := t.Context()
	first := testMedia("first.mkv", mediamodel.MediaKindVideo)
	addTestQueue(t, c, first, testMedia("second.mkv", mediamodel.MediaKindVideo))
	queued, _ := c.Snapshot(ctx)
	c.SelectQueueItem(ctx, Mutation{}, queued.Queue[0].ID)
	awaitAudioTracks(t, c)
	for _, result := range []Result{
		c.SelectAudioTrack(ctx, Mutation{}, 2),
		c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{RootID: "root", ID: "first-subs", Name: "first.srt", Open: first.OpenDirect}),
		c.Play(ctx, PlayRequest{}),
		c.SelectQueueItem(ctx, Mutation{}, queued.Queue[1].ID),
		c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	server.mu.Lock()
	request := server.last
	server.mu.Unlock()
	after, _ := c.Snapshot(ctx)
	if request.AudioTrack != 2 || request.Subtitle == nil || after.SelectedSubtitle != "first.srt" || !after.Transcode {
		t.Fatalf("played again with audio=%d captions=%v, shows captions %q Transcode %v", request.AudioTrack, request.Subtitle != nil, after.SelectedSubtitle, after.Transcode)
	}
}

// Captions survive a look at another file while their video still loads.
func TestLoadingItemKeepsSubtitle(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "renderer", Protocol: "DLNA"})
	defer c.Close()
	block := make(chan struct{})
	factory.loadBlock = block
	awaitDevices(t, c, 1)
	ctx := t.Context()
	first := testMedia("first.mkv", mediamodel.MediaKindVideo)
	for _, result := range []Result{
		c.SelectDevice(ctx, Mutation{}, "renderer"),
		c.SelectMedia(ctx, Mutation{}, first),
		c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{RootID: "root", ID: "first-subs", Name: "first.srt", Open: first.OpenDirect}),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	played := make(chan Result, 1)
	go func() { played <- c.Play(ctx, PlayRequest{}) }()
	awaitSnapshotState(t, c, func(Snapshot) bool { return count(log.snapshot(), "load:renderer") == 1 })
	c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo))
	c.SelectMedia(ctx, Mutation{}, first)
	close(block)
	if result := awaitResult(t, "play", played); !result.OK() {
		t.Fatal(result)
	}
	if after, _ := c.Snapshot(ctx); after.SelectedSubtitle != "first.srt" {
		t.Fatalf("playing item shows captions %q", after.SelectedSubtitle)
	}
}

func TestAirPlayRetryKeepsSubtitleAndAudioTrack(t *testing.T) {
	notStarted := fmt.Errorf("airplay load: %w", playback.ErrAirPlayNotStarted)
	for _, whileLoading := range []bool{true, false} {
		t.Run(fmt.Sprintf("refused while loading %v", whileLoading), func(t *testing.T) {
			block := make(chan struct{})
			a := newAirPlayTest(t, func(f *airplayFactory, _ *fakeServer, cfg *Config) {
				if whileLoading {
					f.loadBlock, f.loadErrs = block, []error{notStarted}
				}
				cfg.AudioTracksProbe = func(context.Context, playback.SourceOpener) ([]utils.AudioTrack, error) {
					return []utils.AudioTrack{{Number: 1, Default: true}, {Number: 2}}, nil
				}
			})
			ctx := t.Context()
			first := testMedia("first.mkv", mediamodel.MediaKindVideo)
			a.c.SelectMedia(ctx, Mutation{}, first)
			awaitAudioTracks(t, a.c)
			a.c.SelectAudioTrack(ctx, Mutation{}, 2)
			a.c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{RootID: "root", ID: "first-subs", Name: "first.srt", Open: first.OpenDirect})
			played := make(chan Result, 1)
			go func() { played <- a.c.Play(ctx, PlayRequest{}) }()
			awaitSnapshotState(t, a.c, func(s Snapshot) bool {
				return count(a.log.snapshot(), "load:ap") == 1 && (whileLoading || s.HasSession)
			})
			if result := a.c.SelectMedia(ctx, Mutation{}, testMedia("second.mkv", mediamodel.MediaKindVideo)); !result.OK() {
				t.Fatal(result)
			}
			if whileLoading {
				close(block)
			} else {
				playing, _ := a.c.Snapshot(ctx)
				a.c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalError, Err: notStarted})
			}
			if result := awaitResult(t, "play", played); !result.OK() {
				t.Fatal(result)
			}
			awaitSnapshotState(t, a.c, func(s Snapshot) bool {
				return s.PlaybackState == PlaybackStatePlaying && count(a.log.snapshot(), "load-existing:ap") == 1
			})
			if request := a.serverRequest(); !request.Transcode || request.Subtitle == nil || request.AudioTrack != 2 {
				t.Fatalf("retry transcode=%v captions=%v audio=%d", request.Transcode, request.Subtitle != nil, request.AudioTrack)
			}
		})
	}
}
