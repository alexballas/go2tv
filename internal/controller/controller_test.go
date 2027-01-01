package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediaserver"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/metadata"
)

type testReadSeekCloser struct{ *bytes.Reader }

func (testReadSeekCloser) Close() error { return nil }
func testMedia(id string, kind mediamodel.MediaKind) MediaRef {
	opener := func(context.Context) (io.ReadSeekCloser, time.Time, error) {
		return testReadSeekCloser{bytes.NewReader(nil)}, time.Time{}, nil
	}
	return MediaRef{RootID: "root", ID: id, Name: id, Kind: kind, OpenDirect: opener, OpenTranscode: opener}
}

func addTestQueue(t *testing.T, c *Controller, media ...MediaRef) {
	t.Helper()
	for _, ref := range media {
		if result := c.AddQueueItem(context.Background(), QueueAddRequest{Media: ref}); !result.OK() {
			t.Fatal(result)
		}
	}
}

type fakeDiscovery struct {
	mu      sync.Mutex
	devices []playback.Device
	updates chan []playback.Device
}

func newFakeDiscovery(devices ...playback.Device) *fakeDiscovery {
	return &fakeDiscovery{devices: devices, updates: make(chan []playback.Device, 4)}
}
func (d *fakeDiscovery) Start(context.Context)         {}
func (d *fakeDiscovery) Refresh(context.Context) error { return nil }
func (d *fakeDiscovery) Snapshot() []playback.Device {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.devices)
}
func (d *fakeDiscovery) Subscribe(int) (<-chan []playback.Device, func()) {
	d.updates <- d.Snapshot()
	return d.updates, func() {}
}

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}
func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

type fakeFactory struct {
	// finishing makes transports finishers (as AirPlay speakers).
	finishing  bool
	log        *eventLog
	mu         sync.Mutex
	opened     []*fakeTransport
	loadBlock  chan struct{}
	stopBlock  chan struct{}
	pauseBlock chan struct{}
	playBlock  chan struct{}
	nextErr    error
	clearBlock chan struct{}
	nextBlock  chan struct{}
	seekBlock  chan struct{}
	volume     int
}

func (f *fakeFactory) Open(_ context.Context, device playback.Device) (Transport, error) {
	f.log.add("open:" + device.ID)
	t := &fakeTransport{id: device.ID, log: f.log, loadBlock: f.loadBlock, stopBlock: f.stopBlock, pauseBlock: f.pauseBlock, playBlock: f.playBlock, nextErr: f.nextErr, clearBlock: f.clearBlock, nextBlock: f.nextBlock, seekBlock: f.seekBlock, volume: f.volume}
	f.mu.Lock()
	f.opened = append(f.opened, t)
	f.mu.Unlock()
	if f.finishing {
		return finishingTransport{t}, nil
	}
	return t, nil
}

// finishingTransport plays out its buffer on Finish, as an AirPlay speaker.
type finishingTransport struct{ *fakeTransport }

func (t finishingTransport) Finish(context.Context) error {
	t.log.add("finish:" + t.id)
	return nil
}

type fakeTransport struct {
	id         string
	log        *eventLog
	loadBlock  chan struct{}
	stopBlock  chan struct{}
	pauseBlock chan struct{}
	playBlock  chan struct{}
	stopErr    error
	closeErr   error
	reloadErr  error
	nextErr    error // refuses gapless items
	clearBlock chan struct{}
	nextBlock  chan struct{}
	seekBlock  chan struct{}
	clearErr   error
	load       playback.LoadRequest
	next       playback.LoadRequest
	volume     int
}

func (t *fakeTransport) Load(ctx context.Context, request playback.LoadRequest) error {
	t.load = request
	t.log.add("load:" + t.id)
	if t.loadBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.loadBlock:
		}
	}
	return nil
}
func (t *fakeTransport) LoadOnExisting(ctx context.Context, request playback.LoadRequest) error {
	t.load = request
	t.log.add("load-existing:" + t.id)
	if t.reloadErr != nil {
		return t.reloadErr
	}
	if t.loadBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.loadBlock:
		}
	}
	return nil
}
func (t *fakeTransport) ActivateCallbacks(generation uint64) error {
	t.log.add("callbacks:" + strconv.FormatUint(generation, 10))
	return nil
}
func (t *fakeTransport) SuppressCallbackStops(generation uint64, suppress bool) error {
	t.log.add("callbacks:suppress:" + strconv.FormatUint(generation, 10) + ":" + strconv.FormatBool(suppress))
	return nil
}
func (t *fakeTransport) Play(ctx context.Context) error {
	t.log.add("play:" + t.id)
	if t.playBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.playBlock:
		}
	}
	return nil
}
func (t *fakeTransport) Pause(ctx context.Context) error {
	t.log.add("pause:" + t.id)
	if t.pauseBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.pauseBlock:
		}
	}
	return nil
}
func (t *fakeTransport) Stop(ctx context.Context) error {
	t.log.add("stop:" + t.id)
	if t.stopBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.stopBlock:
		}
	}
	return t.stopErr
}
func (t *fakeTransport) Close(context.Context) error {
	t.log.add("close:" + t.id)
	return t.closeErr
}
func (t *fakeTransport) Volume(context.Context) (int, error) {
	t.log.add("volume:get:" + t.id)
	return t.volume, nil
}
func (t *fakeTransport) SetVolume(_ context.Context, volume int) error {
	t.volume = volume
	t.log.add("volume:set:" + t.id + ":" + strconv.Itoa(volume))
	return nil
}
func (t *fakeTransport) SetMute(context.Context, bool) error { t.log.add("mute:" + t.id); return nil }
func (t *fakeTransport) Seek(_ context.Context, value string) error {
	t.log.add("seek:" + value)
	if t.seekBlock != nil {
		<-t.seekBlock
	}
	return nil
}
func (t *fakeTransport) Position(context.Context) (playback.Position, error) {
	return playback.Position{}, nil
}
func (t *fakeTransport) SetNext(ctx context.Context, request playback.LoadRequest) error {
	t.next = request
	t.log.add("next:" + request.Metadata.Title)
	if t.nextBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.nextBlock:
		}
	}
	return t.nextErr
}
func (t *fakeTransport) NextURI(context.Context) (string, error) { return "", nil }
func (t *fakeTransport) ClearNext(ctx context.Context) error {
	t.log.add("next:clear")
	if t.clearBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.clearBlock:
		}
	}
	return t.clearErr
}

type fakeServer struct {
	log    *eventLog
	mu     sync.Mutex
	routes int
	last   playback.ServerRequest
	queued playback.ServerRequest
	// form is the media form Start reports, as an AirPlay server does.
	form playback.MediaRoute
	// startErr fails Start.
	startErr error
	// transcodeErr is the failure of the server's HLS encoder.
	transcodeErr error
	// stopBlock holds Stop until closed.
	stopBlock chan struct{}
}

func (s *fakeServer) Start(_ context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	s.mu.Lock()
	s.routes++
	s.last = request
	id := "route-" + strconv.Itoa(s.routes)
	form, startErr := s.form, s.startErr
	s.mu.Unlock()
	s.log.add("server:start:" + request.Target.ID)
	if startErr != nil {
		return playback.MediaRoute{}, startErr
	}
	// Like the AirPlay server, a tone-mapped retry is no longer HDR.
	hdr := form.HDR && !request.ForceSDR
	return playback.MediaRoute{URL: "http://127.0.0.1/media", ID: id, MediaType: form.MediaType, Duration: form.Duration, Seekable: form.Seekable, HDR: hdr, VODHLS: form.VODHLS}, nil
}
func (s *fakeServer) TranscodeError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcodeErr
}
func (s *fakeServer) Stop(ctx context.Context) error {
	s.log.add("server:stop")
	if s.stopBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stopBlock:
		}
	}
	return nil
}
func (s *fakeServer) Add(context.Context, playback.RouteRequest) (playback.MediaRoute, error) {
	s.mu.Lock()
	s.routes++
	id := "route-" + strconv.Itoa(s.routes)
	s.mu.Unlock()
	return playback.MediaRoute{URL: "http://127.0.0.1/artwork.jpg", ID: id}, nil
}
func (s *fakeServer) AddMedia(_ context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	s.mu.Lock()
	s.routes++
	s.queued = request
	id := "route-" + strconv.Itoa(s.routes)
	s.mu.Unlock()
	s.log.add("server:add-media:" + request.Target.ID)
	return playback.MediaRoute{URL: "http://127.0.0.1/media", ID: id}, nil
}
func (s *fakeServer) Remove(_ context.Context, id string) error {
	s.log.add("server:remove:" + id)
	return nil
}

func newTestController(devices ...playback.Device) (*Controller, *eventLog, *fakeFactory) {
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	c := New(Config{Discovery: newFakeDiscovery(devices...), TransportFactory: factory, MediaServer: &fakeServer{log: log}, OperationTimeout: time.Second})
	return c, log, factory
}

func awaitDevices(t *testing.T, c *Controller, count int) Snapshot {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := c.Snapshot(context.Background())
		if err == nil && len(snapshot.Devices) == count {
			return snapshot
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("devices not received")
	return Snapshot{}
}

func awaitSnapshotState(t *testing.T, c *Controller, match func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := c.Snapshot(context.Background())
		if err == nil && match(snapshot) {
			return snapshot
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("snapshot state not reached")
	return Snapshot{}
}

func TestPolicyAtomicAndExpectedRevision(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	snapshot := awaitDevices(t, c, 1)
	result := c.SetPolicy(context.Background(), PolicyRequest{RequestID: "bad", ExpectedRevision: &snapshot.Revision, Policy: Policy{LoopSelected: true, AutoPlayNext: true, ImageDurationSeconds: 10}})
	if result.Code != CodeInvalid {
		t.Fatalf("invalid policy code = %q", result.Code)
	}
	after, _ := c.Snapshot(context.Background())
	if after.Policy != DefaultPolicy() || after.Revision != snapshot.Revision {
		t.Fatalf("invalid mutation committed: %#v", after)
	}
	stale := snapshot.Revision - 1
	result = c.SelectDevice(context.Background(), Mutation{RequestID: "stale", ExpectedRevision: &stale}, "one")
	if result.Code != CodeConflict || result.RequestID != "stale" || result.Revision != snapshot.Revision {
		t.Fatalf("conflict result = %#v", result)
	}
}

func TestRepeatedObservableStateDoesNotAdvanceRevision(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	state := actorState{
		controller: &Controller{},
		revision:   7,
		devices:    []playback.Device{device},
		generation: 1,
		active:     &activeSession{generation: 1},
		state:      PlaybackStatePlaying,
		position:   5,
		duration:   60,
	}
	state.setDevices([]playback.Device{device})
	state.monitor(playback.MonitorEvent{Generation: 1, State: PlaybackStatePlaying, Position: 5, Duration: 60})
	if state.revision != 7 {
		t.Fatalf("unchanged state revision = %d", state.revision)
	}
	state.monitor(playback.MonitorEvent{Generation: 1, State: PlaybackStatePlaying, Position: 6, Duration: 60})
	if state.revision != 8 {
		t.Fatalf("changed state revision = %d", state.revision)
	}
}

func TestCanceledQueuedMutationDoesNotCommit(t *testing.T) {
	c := New(Config{})
	defer c.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	if err := c.enqueueInternal(message{fn: func(*actorState) {
		close(entered)
		<-release
	}}); err != nil {
		t.Fatal(err)
	}
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan Result, 1)
	go func() { result <- c.SetTranscode(ctx, Mutation{RequestID: "canceled"}, true) }()
	deadline := time.Now().Add(time.Second)
	for len(c.queue) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(c.queue) == 0 {
		close(release)
		t.Fatal("mutation was not queued")
	}
	cancel()
	select {
	case got := <-result:
		if got.OK() {
			t.Fatalf("canceled mutation succeeded: %#v", got)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("canceled queued mutation did not return")
	}
	close(release)
	snapshot, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Transcode || snapshot.Revision != 0 {
		t.Fatalf("canceled mutation committed: %#v", snapshot)
	}
}

func TestStartedMutationWinsCancellation(t *testing.T) {
	c := New(Config{})
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	result := make(chan Result, 1)
	go func() {
		result <- c.mutate(ctx, Mutation{RequestID: "started"}, func(s *actorState) Result {
			close(started)
			<-release
			s.transcode = true
			s.commit()
			return Result{RequestID: "started", Revision: s.revision}
		})
	}()
	<-started
	cancel()
	close(release)
	if got := <-result; !got.OK() {
		t.Fatalf("started mutation lost to cancellation: %#v", got)
	}
	snapshot, err := c.Snapshot(context.Background())
	if err != nil || !snapshot.Transcode || snapshot.Revision != 1 {
		t.Fatalf("snapshot = %#v, err=%v", snapshot, err)
	}
}

func TestPolicyImageDurationBounds(t *testing.T) {
	for _, tt := range []struct {
		seconds int
		valid   bool
	}{
		{seconds: -1},
		{seconds: 1},
		{seconds: 4},
		{seconds: 0, valid: true},
		{seconds: 5, valid: true},
		{seconds: 300, valid: true},
		{seconds: 301},
	} {
		t.Run(strconv.Itoa(tt.seconds), func(t *testing.T) {
			c, _, _ := newTestController()
			defer c.Close()
			result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{ImageDurationSeconds: tt.seconds}})
			if result.OK() != tt.valid {
				t.Fatalf("result = %#v", result)
			}
		})
	}
}

func TestTwoClientExpectedRevisionConflict(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	snapshot := awaitDevices(t, c, 1)
	results := make(chan Result, 2)
	for i := range 2 {
		go func(enabled bool) {
			results <- c.SetTranscode(context.Background(), Mutation{RequestID: "client", ExpectedRevision: &snapshot.Revision}, enabled)
		}(i == 0)
	}
	first, second := <-results, <-results
	if first.OK() == second.OK() {
		t.Fatalf("results = %#v %#v", first, second)
	}
	if !first.OK() && first.Code != CodeConflict || !second.OK() && second.Code != CodeConflict {
		t.Fatalf("results = %#v %#v", first, second)
	}
}

func TestActiveTargetUnaffectedBySelection(t *testing.T) {
	c, log, _ := newTestController(
		playback.Device{ID: "one", Protocol: "DLNA"},
		playback.Device{ID: "two", Protocol: "Chromecast"},
	)
	defer c.Close()
	awaitDevices(t, c, 2)
	if result := c.SelectDevice(context.Background(), Mutation{}, "one"); !result.OK() {
		t.Fatal(result)
	}
	if result := c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio)); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.SelectDevice(context.Background(), Mutation{}, "two"); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Pause(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if snapshot.ActiveDeviceID != "one" || snapshot.SelectedDeviceID != "two" {
		t.Fatalf("targets = active %q selected %q", snapshot.ActiveDeviceID, snapshot.SelectedDeviceID)
	}
	if !slices.Contains(log.snapshot(), "pause:one") || slices.Contains(log.snapshot(), "pause:two") {
		t.Fatalf("events = %v", log.snapshot())
	}
	if !slices.Contains(log.snapshot(), "server:start:one") {
		t.Fatalf("media server target missing: %v", log.snapshot())
	}
}

func TestAdjustVolumeReadsDeviceAndStepsByOne(t *testing.T) {
	tests := []struct {
		name  string
		delta int
		want  int
	}{
		{name: "down", delta: -1, want: 36},
		{name: "up", delta: 1, want: 38},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
			defer c.Close()
			factory.volume = 37
			awaitDevices(t, c, 1)
			if result := c.SelectDevice(context.Background(), Mutation{}, "one"); !result.OK() {
				t.Fatal(result)
			}
			if result := c.AdjustVolume(context.Background(), Mutation{}, tt.delta); !result.OK() {
				t.Fatal(result)
			}
			snapshot, err := c.Snapshot(context.Background())
			if err != nil || snapshot.Volume != tt.want {
				t.Fatalf("volume = %d, err = %v", snapshot.Volume, err)
			}
			events := log.snapshot()
			if !slices.Contains(events, "volume:get:one") || !slices.Contains(events, "volume:set:one:"+strconv.Itoa(tt.want)) {
				t.Fatalf("events = %v", events)
			}
		})
	}
}

func TestQueueAddPreservesIDsAndSelectsByID(t *testing.T) {
	c, _, _ := newTestController()
	defer c.Close()
	first := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("a.mp3", mediamodel.MediaKindAudio)})
	second := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("b.mp3", mediamodel.MediaKindAudio)})
	if !first.OK() || !second.OK() || first.ItemID == "" || first.ItemID == second.ItemID {
		t.Fatalf("adds = %#v %#v", first, second)
	}
	if result := c.SelectQueueItem(context.Background(), Mutation{}, first.ItemID); !result.OK() {
		t.Fatal(result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if len(snapshot.Queue) != 2 || snapshot.Queue[0].ID != first.ItemID || !snapshot.Queue[0].IsSelected || snapshot.SelectedMedia != "a.mp3" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestQueueAddDeduplicatesAbsolutePath(t *testing.T) {
	c, _, _ := newTestController()
	defer c.Close()
	path := filepath.Join(t.TempDir(), "song.mp3")
	firstMedia := testMedia("first.mp3", mediamodel.MediaKindAudio)
	firstMedia.AbsolutePath = path
	duplicate := testMedia("duplicate.mp3", mediamodel.MediaKindAudio)
	duplicate.AbsolutePath = path

	first := c.AddQueueItem(context.Background(), QueueAddRequest{Media: firstMedia})
	before, _ := c.Snapshot(context.Background())
	second := c.AddQueueItem(context.Background(), QueueAddRequest{Media: duplicate})
	after, _ := c.Snapshot(context.Background())
	if !first.OK() || !second.OK() || second.ItemID != first.ItemID {
		t.Fatalf("adds = %#v %#v", first, second)
	}
	if len(after.Queue) != 1 || after.Queue[0].ID != first.ItemID || after.Revision != before.Revision {
		t.Fatalf("queue = %#v, revisions = %d/%d", after.Queue, before.Revision, after.Revision)
	}
}

func TestQueueAddManyPreservesOrderAndCounts(t *testing.T) {
	c, _, _ := newTestController()
	defer c.Close()
	if result := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("b.mp3", mediamodel.MediaKindAudio)}); !result.OK() {
		t.Fatal(result.Result)
	}
	before, _ := c.Snapshot(context.Background())
	result := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: []MediaRef{
		testMedia("a.mp3", mediamodel.MediaKindAudio),
		testMedia("b.mp3", mediamodel.MediaKindAudio),
		testMedia("c.mp3", mediamodel.MediaKindAudio),
	}})
	if !result.OK() || result.Added != 2 || result.Duplicates != 1 || result.Dropped != 0 {
		t.Fatalf("result = %#v", result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	names := make([]string, 0, len(snapshot.Queue))
	for _, item := range snapshot.Queue {
		names = append(names, item.Name)
	}
	if !slices.Equal(names, []string{"b.mp3", "a.mp3", "c.mp3"}) {
		t.Fatalf("names = %v", names)
	}
	if snapshot.Revision != before.Revision+1 {
		t.Fatalf("revisions = %d/%d", before.Revision, snapshot.Revision)
	}
}

func TestQueueAddManyFillsToCapacityThenFails(t *testing.T) {
	c, _, _ := newTestController()
	defer c.Close()
	items := make([]MediaRef, 0, MaxQueueItems+2)
	for i := range MaxQueueItems + 2 {
		items = append(items, testMedia("item-"+strconv.Itoa(i)+".mp3", mediamodel.MediaKindAudio))
	}
	result := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: items})
	if !result.OK() || result.Added != MaxQueueItems || result.Dropped != 2 || result.Duplicates != 0 {
		t.Fatalf("result = %#v", result.Result)
	}
	full := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: []MediaRef{testMedia("overflow.mp3", mediamodel.MediaKindAudio)}})
	if full.Code != CodeQueueLimit || full.Added != 0 || full.Dropped != 1 {
		t.Fatalf("full = %#v", full.Result)
	}
	duplicateOnly := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: []MediaRef{testMedia("item-0.mp3", mediamodel.MediaKindAudio)}})
	if !duplicateOnly.OK() || duplicateOnly.Added != 0 || duplicateOnly.Duplicates != 1 || duplicateOnly.Dropped != 0 {
		t.Fatalf("duplicateOnly = %#v", duplicateOnly.Result)
	}
}

func TestQueueAddManyValidationAndConflict(t *testing.T) {
	c, _, _ := newTestController()
	defer c.Close()
	if result := c.AddQueueItems(context.Background(), QueueAddManyRequest{}); result.Code != CodeInvalid {
		t.Fatalf("empty = %#v", result.Result)
	}
	invalid := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: []MediaRef{testMedia("a.mp3", mediamodel.MediaKindAudio), {}}})
	if invalid.Code != CodeInvalid || invalid.Added != 0 {
		t.Fatalf("invalid = %#v", invalid.Result)
	}
	after, _ := c.Snapshot(context.Background())
	if len(after.Queue) != 0 {
		t.Fatalf("queue mutated: %#v", after.Queue)
	}
	stale := after.Revision + 1
	conflict := c.AddQueueItems(context.Background(), QueueAddManyRequest{ExpectedRevision: &stale, Items: []MediaRef{testMedia("a.mp3", mediamodel.MediaKindAudio)}})
	if conflict.Code != CodeConflict {
		t.Fatalf("conflict = %#v", conflict.Result)
	}
}

func TestQueueAddManyDefersArtworkUntilPlayback(t *testing.T) {
	c, _, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	media := testMedia("bulk.mp3", mediamodel.MediaKindAudio)
	loads := 0
	media.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		loads++
		return &metadata.ArtworkAsset{ID: "bulk-cover", Data: []byte("art"), MIMEType: "image/jpeg"}, nil
	}
	if result := c.AddQueueItems(context.Background(), QueueAddManyRequest{Items: []MediaRef{media}}); !result.OK() {
		t.Fatal(result.Result)
	}
	queued, _ := c.Snapshot(context.Background())
	if loads != 0 || queued.ArtworkID != "" {
		t.Fatalf("bulk add resolved artwork: loads=%d snapshot=%#v", loads, queued)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	if loads != 1 || playing.ArtworkID != "bulk-cover" || factory.opened[0].load.Metadata.Artwork == nil {
		t.Fatalf("playback artwork: loads=%d snapshot=%#v load=%#v", loads, playing, factory.opened[0].load)
	}
}

func TestSelectedQueueItemTopCardPlayPreservesIdentity(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	added := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("a.mp3", mediamodel.MediaKindAudio), Select: true})
	if !added.OK() {
		t.Fatal(added.Result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if len(snapshot.Queue) != 1 || snapshot.Queue[0].ID != added.ItemID || !snapshot.Queue[0].IsSelected || snapshot.SelectedMedia != "a.mp3" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	if !playing.Queue[0].IsActive || playing.Queue[0].ID != added.ItemID {
		t.Fatalf("top-card play lost queue identity: %#v", playing.Queue)
	}
}

func TestQueueAndPlayAppendsAndReplaces(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	first := c.AddQueueItem(context.Background(), QueueAddRequest{Media: testMedia("a.mp3", mediamodel.MediaKindAudio)})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: first.ItemID}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.QueueAndPlay(context.Background(), Mutation{}, testMedia("b.mp3", mediamodel.MediaKindAudio)); !result.OK() {
		t.Fatal(result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if len(snapshot.Queue) != 2 || snapshot.Queue[0].IsActive || !snapshot.Queue[1].IsActive || !snapshot.Queue[1].IsSelected || snapshot.SelectedMedia != "b.mp3" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if count(log.snapshot(), "load:one") != 2 {
		t.Fatalf("events = %v", log.snapshot())
	}
}

func TestQueueAndPlayReusesAbsolutePath(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	path := filepath.Join(t.TempDir(), "song.mp3")
	firstMedia := testMedia("first.mp3", mediamodel.MediaKindAudio)
	firstMedia.AbsolutePath = path
	first := c.AddQueueItem(context.Background(), QueueAddRequest{Media: firstMedia})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: first.ItemID}); !result.OK() {
		t.Fatal(result)
	}
	duplicate := testMedia("duplicate.mp3", mediamodel.MediaKindAudio)
	duplicate.AbsolutePath = path
	if result := c.QueueAndPlay(context.Background(), Mutation{}, duplicate); !result.OK() {
		t.Fatal(result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if len(snapshot.Queue) != 1 || snapshot.Queue[0].ID != first.ItemID || !snapshot.Queue[0].IsSelected || !snapshot.Queue[0].IsActive {
		t.Fatalf("queue = %#v", snapshot.Queue)
	}
	if count(log.snapshot(), "load:one") != 2 {
		t.Fatalf("events = %v", log.snapshot())
	}
}

func TestReplacementTeardownBeforeLoad(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	c.SelectMedia(context.Background(), Mutation{}, testMedia("b.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	events := log.snapshot()
	secondOpen := slices.Index(events[1:], "open:one") + 1
	stop := slices.Index(events, "stop:one")
	serverStop := slices.Index(events, "server:stop")
	closeIndex := slices.Index(events, "close:one")
	if stop < 0 || serverStop < stop || closeIndex < serverStop || secondOpen < closeIndex {
		t.Fatalf("replacement order = %v", events)
	}
}

func TestSeekValidatesAndUsesActiveProtocol(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 60})
	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := c.Snapshot(context.Background())
		if snapshot.Duration == 60 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("duration update missing")
		}
		time.Sleep(time.Millisecond)
	}
	if result := c.Seek(context.Background(), SeekRequest{Seconds: 61}); result.Code != CodeInvalid {
		t.Fatalf("past duration = %#v", result)
	}
	if result := c.Seek(context.Background(), SeekRequest{Seconds: 12}); !result.OK() {
		t.Fatal(result)
	}
	if !slices.Contains(log.snapshot(), "seek:00:00:12") {
		t.Fatalf("events = %v", log.snapshot())
	}
	events := log.snapshot()
	callbackIndex := slices.Index(events, "callbacks:2")
	seekIndex := slices.Index(events, "seek:00:00:12")
	if callbackIndex < 0 || seekIndex <= callbackIndex {
		t.Fatalf("seek callback generation order = %v", events)
	}
}

func TestReceiverLoadDoesNotPlayBeforeMediaStatus(t *testing.T) {
	tt := []string{"Chromecast", "AirPlay"}
	for _, protocol := range tt {
		t.Run(protocol, func(t *testing.T) {
			c, log, _ := newTestController(playback.Device{ID: "cast", Protocol: protocol})
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, "cast")
			c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
			if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			events := log.snapshot()
			if count(events, "load:cast") != 1 || slices.Contains(events, "play:cast") {
				t.Fatalf("load must start playback alone: %v", events)
			}
		})
	}
}

func TestDLNACallbacksActivateBeforePlay(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	events := log.snapshot()
	loadIndex := slices.Index(events, "load:one")
	callbackIndex := slices.Index(events, "callbacks:1")
	playIndex := slices.Index(events, "play:one")
	if callbackIndex < 0 || loadIndex <= callbackIndex || playIndex <= loadIndex {
		t.Fatalf("callback activation order = %v", events)
	}
}

func TestChromecastAutoplayReusesConnection(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "cast", Protocol: "Chromecast"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "cast")
	addTestQueue(t, c, testMedia("a.mp3", mediamodel.MediaKindAudio), testMedia("b.mp3", mediamodel.MediaKindAudio))
	before, _ := c.Snapshot(context.Background())
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: before.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		after, _ := c.Snapshot(context.Background())
		if after.HasSession && after.Queue[1].IsActive {
			if len(factory.opened) != 1 || count(log.snapshot(), "load-existing:cast") != 1 || count(log.snapshot(), "stop:cast") != 0 || count(log.snapshot(), "close:cast") != 0 {
				t.Fatalf("connection not reused: %v", log.snapshot())
			}
			if title := factory.opened[0].load.Metadata.Title; title != "b.mp3" {
				t.Fatalf("replacement title = %q", title)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("autoplay did not advance: %v", log.snapshot())
}

func TestLoopSelectedReplaysMediaOutsideQueue(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "cast", Protocol: "Chromecast"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "cast")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("standalone.mp3", mediamodel.MediaKindAudio))
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{LoopSelected: true, ImageDurationSeconds: 10}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		after, _ := c.Snapshot(context.Background())
		// Generation advances before the replacement load completes; the old session remains meanwhile.
		if after.HasSession && after.Generation > playing.Generation && after.PlaybackState == PlaybackStatePlaying {
			if after.SelectedMedia != "standalone.mp3" || len(factory.opened) != 1 || count(log.snapshot(), "load-existing:cast") != 1 {
				t.Fatalf("loop did not reuse active media: %#v %v", after, log.snapshot())
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("loop did not restart: %v", log.snapshot())
}

func TestLoopSelectedPreservesQueueIdentity(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "cast", Protocol: "Chromecast"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "cast")
	addTestQueue(t, c, testMedia("queued.mp3", mediamodel.MediaKindAudio))
	queued, _ := c.Snapshot(context.Background())
	id := queued.Queue[0].ID
	c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{LoopSelected: true, ImageDurationSeconds: 10}})
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: id}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		after, _ := c.Snapshot(context.Background())
		if after.Generation > playing.Generation && after.HasSession && after.PlaybackState == PlaybackStatePlaying {
			if len(after.Queue) != 1 || after.Queue[0].ID != id || !after.Queue[0].IsActive || !after.Queue[0].IsSelected {
				t.Fatalf("queue identity changed: %#v", after.Queue)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("queued loop did not restart")
}

func TestChromecastPauseResumeKeepsSession(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "cast", Protocol: "Chromecast"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "cast")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Pause(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	paused, _ := c.Snapshot(context.Background())
	if paused.PlaybackState != "PAUSED" {
		t.Fatalf("state = %q", paused.PlaybackState)
	}
	if result := c.Resume(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	resumed, _ := c.Snapshot(context.Background())
	if resumed.PlaybackState != PlaybackStatePlaying {
		t.Fatalf("resumed state = %q", resumed.PlaybackState)
	}
	if len(factory.opened) != 1 || count(log.snapshot(), "play:cast") != 1 || count(log.snapshot(), "stop:cast") != 0 || count(log.snapshot(), "close:cast") != 0 {
		t.Fatalf("events = %v", log.snapshot())
	}
}

func TestChromecastTranscodeLoadsMP4(t *testing.T) {
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	server := &fakeServer{log: log}
	c := New(Config{Discovery: newFakeDiscovery(playback.Device{ID: "cast", Protocol: "Chromecast"}), TransportFactory: factory, MediaServer: server, OperationTimeout: time.Second})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "cast")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
	c.SetTranscode(context.Background(), Mutation{}, true)
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if got := factory.opened[0].load.MediaType; got != "video/mp4" {
		t.Fatalf("load media type = %q, want video/mp4", got)
	}
	server.mu.Lock()
	serverRequest := server.last
	server.mu.Unlock()
	if serverRequest.MediaExt != ".mp4" || serverRequest.MediaType != "video/mp4" {
		t.Fatalf("server request format = %q %q, want .mp4 video/mp4", serverRequest.MediaExt, serverRequest.MediaType)
	}
}

func TestDLNATranscodeDurationKeepsRestartSeek(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	server := &fakeServer{log: log}
	monitorConfigs := make(chan playback.MonitorConfig, 2)
	probeCount := 0
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: factory,
		MediaServer:      server,
		OperationTimeout: time.Second,
		DurationProbe: func(context.Context, playback.SourceOpener) (float64, error) {
			probeCount++
			return 100, nil
		},
		RunMonitor: func(_ context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			monitorConfigs <- cfg
			cfg.Sink.HandleMonitorEvent(context.Background(), playback.MonitorEvent{
				Generation: cfg.Generation,
				Duration:   cfg.ExpectedDuration,
			})
		},
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
	c.SetTranscode(context.Background(), Mutation{}, true)
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if cfg := <-monitorConfigs; cfg.ExpectedDuration != 100 {
		t.Fatalf("initial monitor = %#v", cfg)
	}
	server.mu.Lock()
	serverRequest := server.last
	server.mu.Unlock()
	if serverRequest.Duration != 100 || serverRequest.MediaExt != ".mkv" || serverRequest.MediaType != "video/*" {
		t.Fatalf("server request = %#v", serverRequest)
	}
	factory.mu.Lock()
	loadRequest := factory.opened[0].load
	factory.mu.Unlock()
	if loadRequest.Duration != 100 || !loadRequest.Transcode || loadRequest.MediaType != "video/*" {
		t.Fatalf("load request = %#v", loadRequest)
	}
	awaitSnapshotState(t, c, func(snapshot Snapshot) bool { return snapshot.Duration == 100 })
	if result := c.Seek(context.Background(), SeekRequest{Seconds: 12}); !result.OK() {
		t.Fatal(result)
	}
	if cfg := <-monitorConfigs; cfg.ExpectedDuration != 100 || cfg.SeekOffset != 12 {
		t.Fatalf("seek monitor = %#v", cfg)
	}
	if probeCount != 1 {
		t.Fatalf("duration probes = %d", probeCount)
	}
}

func TestLoadUsesDisplayNameAndArtwork(t *testing.T) {
	c, _, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	media := testMedia("opaque-id", mediamodel.MediaKindAudio)
	media.Name = "Actual Song.mp3"
	media.MIMEType = "audio/mpeg"
	loads := 0
	media.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		loads++
		return &metadata.ArtworkAsset{ID: "cover", Data: []byte("art"), MIMEType: "image/jpeg", Width: 20, Height: 30}, nil
	}
	c.SelectMedia(context.Background(), Mutation{}, media)
	selected, _ := c.Snapshot(context.Background())
	if selected.ArtworkID != "" || loads != 0 {
		t.Fatalf("selection resolved artwork: %#v loads=%d", selected, loads)
	}
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	load := factory.opened[0].load
	if load.MediaType != "audio/mpeg" || load.Metadata.Title != "Actual Song.mp3" || !load.Seekable || load.Metadata.Artwork == nil || load.Metadata.Artwork.URL != "http://127.0.0.1/artwork.jpg" || string(load.ArtworkData) != "art" {
		t.Fatalf("load = %#v", load)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if snapshot.SelectedMedia != "Actual Song.mp3" || snapshot.ArtworkID != "cover" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if loads != 1 {
		t.Fatalf("artwork loads = %d", loads)
	}
}

// Some TVs probe a large file before they answer Play, for longer than any
// other step may take. Giving up then tears down a cast about to start.
func TestSlowDLNAPlayReplyStillStarts(t *testing.T) {
	factory := &fakeFactory{log: &eventLog{}, playBlock: make(chan struct{})}
	const step = 100 * time.Millisecond
	c := New(Config{
		Discovery:        newFakeDiscovery(playback.Device{ID: "tv", Protocol: "DLNA"}),
		TransportFactory: factory,
		MediaServer:      &fakeServer{log: factory.log},
		OperationTimeout: step,
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "tv")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
	time.AfterFunc(3*step, func() { close(factory.playBlock) })
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatalf("play = %+v, want started", result)
	}
}

func TestArtworkTimeoutDoesNotFailPlaybackOrRetry(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	c := New(Config{Discovery: newFakeDiscovery(device), TransportFactory: factory, MediaServer: &fakeServer{log: log}, OperationTimeout: 3 * time.Second})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, device.ID)
	media := testMedia("slow.mp3", mediamodel.MediaKindAudio)
	var loads atomic.Int32
	media.LoadArtwork = func(ctx context.Context) (*metadata.ArtworkAsset, error) {
		loads.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.SelectMedia(context.Background(), Mutation{}, media)
	started := time.Now()
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("play delayed %s", elapsed)
	}
	if factory.opened[0].load.Metadata.Artwork != nil {
		t.Fatalf("timed-out artwork attached: %#v", factory.opened[0].load.Metadata.Artwork)
	}
	started = time.Now()
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if elapsed := time.Since(started); elapsed > artworkTimeout/2 {
		t.Fatalf("replay retried artwork: %s", elapsed)
	}
	if loads.Load() != 1 {
		t.Fatalf("artwork loads = %d", loads.Load())
	}
}

func TestArtworkClearsWhenNextMediaHasNone(t *testing.T) {
	c, _, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	withArtwork := testMedia("with.mp3", mediamodel.MediaKindAudio)
	withArtwork.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		return &metadata.ArtworkAsset{ID: "cover", Data: []byte("art"), MIMEType: "image/jpeg"}, nil
	}
	c.SelectMedia(context.Background(), Mutation{}, withArtwork)
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	withSnapshot, _ := c.Snapshot(context.Background())
	if withSnapshot.ArtworkID != "cover" {
		t.Fatalf("first artwork = %q", withSnapshot.ArtworkID)
	}
	withoutArtwork := testMedia("without.mp3", mediamodel.MediaKindAudio)
	withoutArtwork.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		return nil, metadata.ErrArtworkEmpty
	}
	c.SelectMedia(context.Background(), Mutation{}, withoutArtwork)
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	withoutSnapshot, _ := c.Snapshot(context.Background())
	load := factory.opened[len(factory.opened)-1].load
	if withoutSnapshot.ArtworkID != "" || load.Metadata.Artwork != nil || len(load.ArtworkData) != 0 {
		t.Fatalf("stale artwork: snapshot=%#v load=%#v", withoutSnapshot, load)
	}
}

func TestTranscodedSeekIgnoresOldMonitorStop(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	log := &eventLog{}
	factory := &fakeFactory{log: log}
	monitorConfigs := make(chan playback.MonitorConfig, 2)
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: factory,
		MediaServer:      &fakeServer{log: log},
		OperationTimeout: time.Second,
		RunMonitor: func(_ context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			monitorConfigs <- cfg
		},
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	c.SetTranscode(context.Background(), Mutation{}, true)
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	if cfg := <-monitorConfigs; cfg.SeekOffset != 0 {
		t.Fatalf("initial monitor = %#v", cfg)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 60})
	for {
		snapshot, _ := c.Snapshot(context.Background())
		if snapshot.Duration == 60 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	stopBlock := make(chan struct{})
	factory.mu.Lock()
	factory.opened[0].stopBlock = stopBlock
	factory.mu.Unlock()
	result := make(chan Result, 1)
	go func() { result <- c.Seek(context.Background(), SeekRequest{Seconds: 12}) }()
	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := c.Snapshot(context.Background())
		if snapshot.Generation > playing.Generation {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("seek generation not fenced")
		}
		time.Sleep(time.Millisecond)
	}
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	close(stopBlock)
	if got := <-result; !got.OK() {
		t.Fatal(got)
	}
	if cfg := <-monitorConfigs; cfg.SeekOffset != 12 {
		t.Fatalf("seek monitor = %#v", cfg)
	}
	after, _ := c.Snapshot(context.Background())
	if !after.HasSession || after.Position != 12 {
		t.Fatalf("snapshot = %#v", after)
	}
}

// urlTransport reports the URL it plays, as DLNA renderers do.
type urlTransport struct {
	*fakeTransport
	url atomic.Value
	// playLost loses the renderer's replies to Play: it plays all the same.
	playLost atomic.Bool
}

func (t *urlTransport) Play(ctx context.Context) error {
	if t.playLost.Load() {
		return errors.New("no reply")
	}
	return t.fakeTransport.Play(ctx)
}

func (t *urlTransport) Load(_ context.Context, request playback.LoadRequest) error {
	t.url.Store(request.MediaURL)
	return nil
}

func (t *urlTransport) Position(context.Context) (playback.Position, error) {
	return playback.Position{Current: 4, Duration: 60, TrackURI: t.url.Load().(string)}, nil
}

type transportFactoryFunc func() Transport

func (f transportFactoryFunc) Open(context.Context, playback.Device) (Transport, error) {
	return f(), nil
}

type fastTicker struct{ *time.Ticker }

func (t fastTicker) C() <-chan time.Time { return t.Ticker.C }

type fastClock struct{ playback.Clock }

func (fastClock) NewTicker(time.Duration) playback.Ticker {
	return fastTicker{time.NewTicker(time.Millisecond)}
}

func TestDLNAPositionMovesAfterTranscodedSeek(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	transport := &urlTransport{fakeTransport: &fakeTransport{id: device.ID, log: &eventLog{}}}
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: transportFactoryFunc(func() Transport { return transport }),
		// The real server: each start serves the media at a new URL.
		MediaServer:      mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"}),
		OperationTimeout: time.Second,
		Clock:            fastClock{},
		RunMonitor: func(ctx context.Context, cfg playback.MonitorConfig, _ playback.Device, transport Transport) {
			playback.RunDLNAMonitor(ctx, cfg, transport.(playback.DLNAPositionTransport), nil)
		},
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(t.Context(), Mutation{}, device.ID)
	c.SelectMedia(t.Context(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	c.SetTranscode(t.Context(), Mutation{}, true)
	if result := c.Play(t.Context(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Position == 4 && s.Duration == 60 })
	// The restarted stream counts from 0: 4s in is 34s of the media.
	if result := c.Seek(t.Context(), SeekRequest{Seconds: 30}); !result.OK() {
		t.Fatal(result)
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Position == 34 })
	// So it does when only the renderer's reply was lost.
	transport.playLost.Store(true)
	if result := c.Seek(t.Context(), SeekRequest{Seconds: 40}); result.OK() {
		t.Fatal("seek without a reply succeeded")
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Position == 44 })
}

// A transcoded seek serves the item at a new URL, which must end like any other
// once gapless playback has moved on.
func TestTranscodedSeekRouteEndsWithItsItem(t *testing.T) {
	device := playback.Device{ID: "one", Protocol: "DLNA"}
	log := &eventLog{}
	transport := &urlTransport{fakeTransport: &fakeTransport{id: device.ID, log: log}}
	c := New(Config{
		Discovery:        newFakeDiscovery(device),
		TransportFactory: transportFactoryFunc(func() Transport { return transport }),
		MediaServer:      mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"}),
		OperationTimeout: time.Second,
	})
	defer c.Close()
	awaitDevices(t, c, 1)
	ctx := t.Context()
	c.SelectDevice(ctx, Mutation{}, device.ID)
	addTestQueue(t, c, testMedia("a.mp3", mediamodel.MediaKindAudio), testMedia("b.mp3", mediamodel.MediaKindAudio))
	c.SetTranscode(ctx, Mutation{}, true)
	c.SetPolicy(ctx, PolicyRequest{Policy: Policy{AutoPlayNext: true, GaplessEnabled: true}})
	queued, _ := c.Snapshot(ctx)
	if result := c.Play(ctx, PlayRequest{QueueItemID: queued.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	setDuration := func() {
		playing, _ := c.Snapshot(ctx)
		c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 60, PositionValid: true})
		awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Duration == 60 })
	}
	served := func(url string) bool {
		response, err := http.Head(url)
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	}
	setDuration()
	if result := c.Seek(ctx, SeekRequest{Seconds: 12}); !result.OK() {
		t.Fatal(result)
	}
	finished := transport.url.Load().(string)
	// Staged for the start and again after the seek.
	awaitSnapshotState(t, c, func(Snapshot) bool { return count(log.snapshot(), "next:b.mp3") == 2 })
	if !served(finished) {
		t.Fatal("playing item is not served")
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool {
		c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: s.Generation, GaplessPromoted: true, GaplessURI: transport.next.MediaURL})
		return !served(finished)
	})
}

func TestStopCancelsPendingPlay(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	factory.loadBlock = make(chan struct{})
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	playResult := make(chan Result, 1)
	go func() { playResult <- c.Play(context.Background(), PlayRequest{RequestID: "play"}) }()
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(factory.log.snapshot(), "load:one") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if result := c.Stop(context.Background(), Mutation{RequestID: "stop"}); !result.OK() {
		t.Fatalf("stop = %#v", result)
	}
	result := <-playResult
	if result.Code != CodeCanceled {
		t.Fatalf("play = %#v", result)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if snapshot.HasSession || snapshot.TerminalReason != playback.TerminalUserStop {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	factory.loadBlock = nil
	if replay := c.Play(context.Background(), PlayRequest{RequestID: "replay"}); !replay.OK() {
		t.Fatalf("replay = %#v", replay)
	}
	for range 20 {
		after, _ := c.Snapshot(context.Background())
		if !after.HasSession || after.PlaybackState != "PLAYING" || count(log.snapshot(), "server:start:one") != 2 {
			t.Fatalf("replay disrupted: %#v %v", after, log.snapshot())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStopWithFailedClearNext(t *testing.T) {
	clearErr := errors.New("renderer refused to clear next")
	stopErr := errors.New("renderer refused to stop")
	closeErr := errors.New("transport failed to close")
	for _, tt := range []struct {
		name              string
		stopErr, closeErr error
		wantClearErr      bool
	}{
		{name: "successful stop"},
		{name: "failed stop", stopErr: stopErr, wantClearErr: true},
		{name: "failed close", closeErr: closeErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := &eventLog{}
			transport := &fakeTransport{
				id: "renderer", log: log, clearErr: clearErr, stopErr: tt.stopErr, closeErr: tt.closeErr,
			}
			session := &activeSession{transport: transport, gaplessQueueing: true}
			err := teardownSession(t.Context(), session, nil, time.Second, nil)
			if errors.Is(err, clearErr) != tt.wantClearErr ||
				(tt.stopErr != nil && !errors.Is(err, tt.stopErr)) ||
				(tt.closeErr != nil && !errors.Is(err, tt.closeErr)) ||
				(tt.stopErr == nil && tt.closeErr == nil && err != nil) {
				t.Fatalf("unexpected teardown error: %v", err)
			}
			if got, want := log.snapshot(), []string{"next:clear", "stop:renderer", "close:renderer"}; !slices.Equal(got, want) {
				t.Fatalf("teardown events = %v, want %v", got, want)
			}
		})
	}
}

func TestStopResetsPlaybackProgress(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 54, Duration: 144})
	awaitSnapshotState(t, c, func(snapshot Snapshot) bool { return snapshot.Position == 54 && snapshot.Duration == 144 })
	if result := c.Stop(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	after, _ := c.Snapshot(context.Background())
	if after.Position != 0 || after.Duration != 0 {
		t.Fatalf("progress = %d/%d, want 0/0", after.Position, after.Duration)
	}
}

func TestRemoveActiveQueueItemRejected(t *testing.T) {
	c, log, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	addTestQueue(t, c, testMedia("a.mp3", mediamodel.MediaKindAudio), testMedia("b.mp3", mediamodel.MediaKindAudio))
	snapshot, _ := c.Snapshot(context.Background())
	id := snapshot.Queue[0].ID
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: id}); !result.OK() {
		t.Fatal(result)
	}
	beforeStops := count(log.snapshot(), "stop:one")
	if result := c.RemoveQueueItem(context.Background(), Mutation{}, id); result.Code != CodeInvalid {
		t.Fatalf("remove = %#v", result)
	}
	after, _ := c.Snapshot(context.Background())
	if !after.HasSession || len(after.Queue) != 2 || !after.Queue[0].IsActive || after.SelectedMedia != "a.mp3" || count(log.snapshot(), "stop:one") != beforeStops {
		t.Fatalf("active item changed: %#v %v", after, log.snapshot())
	}
	if result := c.Pause(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.RemoveQueueItem(context.Background(), Mutation{}, id); result.Code != CodeInvalid {
		t.Fatalf("paused remove = %#v", result)
	}
	paused, _ := c.Snapshot(context.Background())
	if !paused.HasSession || paused.PlaybackState != PlaybackStatePaused || !paused.Queue[0].IsActive {
		t.Fatalf("paused item changed: %#v", paused)
	}
}

func TestClearQueueRetainsActiveItemAndArtwork(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	if result := c.SelectDevice(context.Background(), Mutation{}, "one"); !result.OK() {
		t.Fatal(result)
	}
	active := testMedia("a.mp3", mediamodel.MediaKindAudio)
	active.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		return &metadata.ArtworkAsset{ID: "cover", Data: []byte("art"), MIMEType: "image/jpeg"}, nil
	}
	addTestQueue(t, c, active, testMedia("b.mp3", mediamodel.MediaKindAudio))
	before, _ := c.Snapshot(context.Background())
	activeID := before.Queue[0].ID
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: activeID}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.ClearQueue(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	after, _ := c.Snapshot(context.Background())
	if len(after.Queue) != 1 || after.Queue[0].ID != activeID || !after.Queue[0].IsSelected || !after.Queue[0].IsActive {
		t.Fatalf("queue = %#v", after.Queue)
	}
	if !after.HasSession || after.PlaybackState != "PLAYING" || after.SelectedMedia != "a.mp3" || after.ArtworkID != "cover" {
		t.Fatalf("playback = %#v", after)
	}
	if result := c.Pause(context.Background(), Mutation{}); !result.OK() {
		t.Fatalf("pause = %#v", result)
	}
}

func TestClearQueueResetsStoppedPlaybackProgress(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	if result := c.SelectDevice(context.Background(), Mutation{}, "one"); !result.OK() {
		t.Fatal(result)
	}
	addTestQueue(t, c, testMedia("a.mp3", mediamodel.MediaKindAudio))
	before, _ := c.Snapshot(context.Background())
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: before.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 54, Duration: 144})
	awaitSnapshotState(t, c, func(snapshot Snapshot) bool { return snapshot.Position == 54 && snapshot.Duration == 144 })
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	stopped := awaitSnapshotState(t, c, func(snapshot Snapshot) bool {
		return !snapshot.HasSession && snapshot.PlaybackState == PlaybackStateStopped
	})
	if stopped.Position != 54 || stopped.Duration != 144 {
		t.Fatalf("completed progress = %d/%d, want 54/144", stopped.Position, stopped.Duration)
	}
	if result := c.ClearQueue(context.Background(), Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	after, _ := c.Snapshot(context.Background())
	if after.Position != 0 || after.Duration != 0 {
		t.Fatalf("progress = %d/%d, want 0/0", after.Position, after.Duration)
	}
}

func TestRemoveSelectedStoppedQueueItemClearsPlayerPresentation(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	selected := testMedia("a.mp3", mediamodel.MediaKindAudio)
	selected.LoadArtwork = func(context.Context) (*metadata.ArtworkAsset, error) {
		return &metadata.ArtworkAsset{ID: "cover", Data: []byte("art"), MIMEType: "image/jpeg"}, nil
	}
	addTestQueue(t, c, selected, testMedia("b.mp3", mediamodel.MediaKindAudio))
	snapshot, _ := c.Snapshot(context.Background())
	selectedID := snapshot.Queue[0].ID
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: selectedID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 54, Duration: 144})
	awaitSnapshotState(t, c, func(snapshot Snapshot) bool { return snapshot.Position == 54 && snapshot.Duration == 144 })
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	stopped := awaitSnapshotState(t, c, func(snapshot Snapshot) bool {
		return !snapshot.HasSession && snapshot.PlaybackState == PlaybackStateStopped
	})
	if stopped.ArtworkID != "cover" || stopped.SelectedMedia != "a.mp3" {
		t.Fatalf("stopped presentation = %#v", stopped)
	}
	if result := c.RemoveQueueItem(context.Background(), Mutation{}, selectedID); !result.OK() {
		t.Fatalf("selected remove = %#v", result)
	}
	after, _ := c.Snapshot(context.Background())
	if len(after.Queue) != 1 || after.Queue[0].Name != "b.mp3" || after.Queue[0].IsSelected {
		t.Fatalf("queue = %#v", after.Queue)
	}
	if after.SelectedMedia != "" || after.ArtworkID != "" || after.Position != 0 || after.Duration != 0 {
		t.Fatalf("snapshot = %#v", after)
	}
}

func TestAudioOnlyAutoplayRejectsVideoFollowup(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "audio", Protocol: "Chromecast", AudioOnly: true})
	defer c.Close()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "audio")
	addTestQueue(t, c, testMedia("a.mp3", mediamodel.MediaKindAudio), testMedia("b.mp4", mediamodel.MediaKindVideo))
	snapshot, _ := c.Snapshot(context.Background())
	if result := c.SetPolicy(context.Background(), PolicyRequest{Policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 10}}); !result.OK() {
		t.Fatal(result)
	}
	if result := c.Play(context.Background(), PlayRequest{QueueItemID: snapshot.Queue[0].ID}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := c.Snapshot(context.Background())
	c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		after, _ := c.Snapshot(context.Background())
		if !after.HasSession {
			if after.LastError != "device supports audio only" || after.TerminalReason != playback.TerminalFinished {
				t.Fatalf("snapshot = %#v", after)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("terminal event not applied")
}

func count(values []string, target string) int {
	result := 0
	for _, value := range values {
		if value == target {
			result++
		}
	}
	return result
}

func TestArtworkCacheLRUAndSingleflight(t *testing.T) {
	cache := NewArtworkCache(4)
	var mu sync.Mutex
	loads := 0
	loader := func(context.Context) ([]byte, string, error) {
		mu.Lock()
		loads++
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		return []byte("abc"), "image/jpeg", nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := cache.Get(context.Background(), "a", loader); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	mu.Lock()
	got := loads
	mu.Unlock()
	if got != 1 {
		t.Fatalf("loads = %d", got)
	}
	if _, err := cache.Get(context.Background(), "b", func(context.Context) ([]byte, string, error) { return []byte("zz"), "image/jpeg", nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(context.Background(), "a", loader); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got = loads
	mu.Unlock()
	if got != 2 {
		t.Fatalf("evicted loads = %d", got)
	}
}

const hlsMediaType = "application/vnd.apple.mpegurl"

// airplayTransport adds the AirPlay seek and status surface to fakeTransport.
type airplayTransport struct {
	*fakeTransport
	factory     *airplayFactory
	seekableEnd int
}

var _ playback.AirPlayTransport = (*airplayTransport)(nil)

func (t *airplayTransport) Load(ctx context.Context, request playback.LoadRequest) error {
	if err := t.fakeTransport.Load(ctx, request); err != nil {
		return err
	}
	return t.factory.nextLoadErr()
}

// LoadOnExisting is Load, as on the AirPlay facade.
func (t *airplayTransport) LoadOnExisting(ctx context.Context, request playback.LoadRequest) error {
	if err := t.fakeTransport.LoadOnExisting(ctx, request); err != nil {
		return err
	}
	return t.factory.nextLoadErr()
}
func (t *airplayTransport) Seek(_ context.Context, seconds int) error {
	t.log.add("airplay-seek:" + strconv.Itoa(seconds))
	return nil
}
func (t *airplayTransport) Status(context.Context) (playback.AirPlayStatus, error) {
	return playback.AirPlayStatus{PlayerState: "PLAYING", SeekableEnd: t.seekableEnd}, nil
}

// airplayFactory opens airplayTransports; loadErrs fail successive loads.
type airplayFactory struct {
	*fakeFactory
	openErr     error
	loadErrs    []error
	seekableEnd int
}

func (f *airplayFactory) Open(ctx context.Context, device playback.Device) (Transport, error) {
	if f.openErr != nil {
		f.log.add("open:" + device.ID)
		return nil, f.openErr
	}
	transport, _ := f.fakeFactory.Open(ctx, device)
	return &airplayTransport{fakeTransport: transport.(*fakeTransport), factory: f, seekableEnd: f.seekableEnd}, nil
}

func (f *airplayFactory) nextLoadErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var err error
	if len(f.loadErrs) > 0 {
		err, f.loadErrs = f.loadErrs[0], f.loadErrs[1:]
	}
	return err
}

func (f *airplayFactory) openedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.opened)
}

type airplayTest struct {
	c        *Controller
	log      *eventLog
	factory  *airplayFactory
	server   *fakeServer
	monitors chan playback.MonitorConfig
}

// newAirPlayTest selects an AirPlay device; configure adjusts the factory,
// server and config before the controller starts.
func newAirPlayTest(t *testing.T, configure func(*airplayFactory, *fakeServer, *Config)) airplayTest {
	t.Helper()
	log := &eventLog{}
	factory := &airplayFactory{fakeFactory: &fakeFactory{log: log}}
	server := &fakeServer{log: log}
	monitors := make(chan playback.MonitorConfig, 16)
	cfg := Config{
		Discovery:        newFakeDiscovery(playback.Device{ID: "ap", Name: "Living Room", Protocol: "AirPlay"}),
		TransportFactory: factory,
		MediaServer:      server,
		OperationTimeout: time.Second,
		RunMonitor: func(ctx context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			monitors <- cfg
			<-ctx.Done()
		},
	}
	if configure != nil {
		configure(factory, server, &cfg)
	}
	c := New(cfg)
	t.Cleanup(c.Close)
	awaitDevices(t, c, 1)
	if result := c.SelectDevice(context.Background(), Mutation{}, "ap"); !result.OK() {
		t.Fatal(result)
	}
	return airplayTest{c: c, log: log, factory: factory, server: server, monitors: monitors}
}

// monitor returns the config of the monitor started for the current generation.
func (a airplayTest) monitor(t *testing.T) playback.MonitorConfig {
	t.Helper()
	snapshot, _ := a.c.Snapshot(context.Background())
	deadline := time.After(time.Second)
	for {
		select {
		case cfg := <-a.monitors:
			if cfg.Generation == snapshot.Generation {
				return cfg
			}
		case <-deadline:
			t.Fatalf("monitor for generation %d not started", snapshot.Generation)
			return playback.MonitorConfig{}
		}
	}
}

func (a airplayTest) serverRequest() playback.ServerRequest {
	a.server.mu.Lock()
	defer a.server.mu.Unlock()
	return a.server.last
}

func (a airplayTest) load(t *testing.T, index int) playback.LoadRequest {
	t.Helper()
	a.factory.mu.Lock()
	defer a.factory.mu.Unlock()
	if index >= len(a.factory.opened) {
		t.Fatalf("transport %d not opened", index)
	}
	return a.factory.opened[index].load
}

func TestAirPlayPairingRequiredSurfacesCode(t *testing.T) {
	a := newAirPlayTest(t, func(f *airplayFactory, _ *fakeServer, _ *Config) {
		f.openErr = fmt.Errorf("Factory.Open: %w", playback.ErrPairingRequired)
	})
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mp4", mediamodel.MediaKindVideo))
	result := a.c.Play(context.Background(), PlayRequest{})
	if result.Code != CodePairingRequired || result.Message != "pair with this AirPlay device first" {
		t.Fatalf("result = %#v", result)
	}
	snapshot, _ := a.c.Snapshot(context.Background())
	if snapshot.HasSession || snapshot.LastError != result.Message {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if slices.Contains(a.log.snapshot(), "server:start:ap") {
		t.Fatalf("media served before pairing: %v", a.log.snapshot())
	}
}

// Volume while idle must not open a second AirPlay session, which would seize
// the receiver from whatever else is playing there.
func TestAirPlayVolumeNeedsActiveSession(t *testing.T) {
	a := newAirPlayTest(t, nil)
	if result := a.c.SetVolume(context.Background(), Mutation{}, 40); result.Code != CodeNoSession {
		t.Fatalf("result = %#v", result)
	}
	if slices.Contains(a.log.snapshot(), "open:ap") {
		t.Fatalf("idle volume dialed the receiver: %v", a.log.snapshot())
	}
}

func TestAirPlayRouteFormDrivesLoad(t *testing.T) {
	tt := []struct {
		name         string
		media        MediaRef
		form         playback.MediaRoute
		probe        float64
		wantType     string
		wantDuration int
	}{
		{"remuxed video takes server duration", testMedia("movie.mkv", mediamodel.MediaKindVideo), playback.MediaRoute{MediaType: hlsMediaType, Duration: 600, Seekable: true}, 0, hlsMediaType, 600},
		{"growing HLS without duration is probed", testMedia("movie.mkv", mediamodel.MediaKindVideo), playback.MediaRoute{MediaType: hlsMediaType, Seekable: true}, 321, hlsMediaType, 321},
		{"direct file keeps receiver duration", testMedia("movie.mp4", mediamodel.MediaKindVideo), playback.MediaRoute{MediaType: "video/mp4", Seekable: true}, 321, "video/mp4", 0},
		{"still image keeps image type", testMedia("photo.jpg", mediamodel.MediaKindImage), playback.MediaRoute{MediaType: "video/mp4", Duration: 30, Seekable: true}, 0, "image/*", 30},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(_ *airplayFactory, server *fakeServer, cfg *Config) {
				server.form = tc.form
				cfg.DurationProbe = func(context.Context, playback.SourceOpener) (float64, error) { return tc.probe, nil }
			})
			a.c.SelectMedia(context.Background(), Mutation{}, tc.media)
			if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			load := a.load(t, 0)
			if load.MediaType != tc.wantType || int(load.Duration) != tc.wantDuration || !load.Seekable {
				t.Fatalf("load = %+v", load)
			}
			if monitor := a.monitor(t); monitor.ExpectedDuration != tc.wantDuration {
				t.Fatalf("monitor duration = %d, want %d", monitor.ExpectedDuration, tc.wantDuration)
			}
		})
	}
}

// AirPlay receivers report a duration only once the stream plays, seconds
// after the start: a seek meanwhile uses the duration the load knew. Without
// one, or for a still, seeking waits for the receiver.
func TestAirPlaySeekBeforeReceiverDuration(t *testing.T) {
	tt := []struct {
		name         string
		media        MediaRef
		form         playback.MediaRoute
		wantDuration int
		wantSeek     bool
	}{
		{"known duration seeks at once", testMedia("song.mp3", mediamodel.MediaKindAudio), playback.MediaRoute{MediaType: "audio/mpeg", Duration: 60.03, Seekable: true}, 60, true},
		{"unknown duration waits for the receiver", testMedia("movie.mp4", mediamodel.MediaKindVideo), playback.MediaRoute{MediaType: "video/mp4", Seekable: true}, 0, false},
		{"still image does not seek", testMedia("photo.jpg", mediamodel.MediaKindImage), playback.MediaRoute{MediaType: "video/mp4", Duration: 30, Seekable: true}, 0, false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(_ *airplayFactory, server *fakeServer, _ *Config) {
				server.form = tc.form
			})
			a.c.SelectMedia(context.Background(), Mutation{}, tc.media)
			if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			if playing, _ := a.c.Snapshot(context.Background()); playing.Duration != tc.wantDuration {
				t.Fatalf("duration before the receiver reports = %d, want %d", playing.Duration, tc.wantDuration)
			}
			result := a.c.Seek(context.Background(), SeekRequest{Seconds: 30})
			if result.OK() != tc.wantSeek {
				t.Fatalf("seek = %#v, want ok %v", result, tc.wantSeek)
			}
			if tc.wantSeek && !slices.Contains(a.log.snapshot(), "airplay-seek:30") {
				t.Fatalf("seek not sent to the receiver: %v", a.log.snapshot())
			}
		})
	}
}

// An AirPlay speaker reports an item ended while its last seconds still
// play, polls before the end: the finished item shows its whole length.
// Other receivers report the end when it plays and keep their last poll.
func TestAirPlayFinishedShowsWholeLength(t *testing.T) {
	tt := []struct {
		name         string
		speaker      bool
		wantPosition int
	}{
		{name: "speaker", speaker: true, wantPosition: 60},
		{name: "video receiver", wantPosition: 56},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(_ *airplayFactory, server *fakeServer, cfg *Config) {
				server.form = playback.MediaRoute{MediaType: "audio/mpeg", Duration: 60, Seekable: true}
				cfg.Discovery = newFakeDiscovery(playback.Device{ID: "ap", Name: "Pi Speaker", Protocol: "AirPlay", AudioOnly: tc.speaker})
			})
			a.c.SelectMedia(context.Background(), Mutation{}, testMedia("song.mp3", mediamodel.MediaKindAudio))
			if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := a.c.Snapshot(context.Background())
			a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 56, Duration: 60})
			awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.Position == 56 })
			a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			stopped := awaitSnapshotState(t, a.c, func(s Snapshot) bool { return !s.HasSession && s.PlaybackState == PlaybackStateStopped })
			if stopped.Position != tc.wantPosition || stopped.Duration != 60 {
				t.Fatalf("finished at %d/%d, want %d/60", stopped.Position, stopped.Duration, tc.wantPosition)
			}
		})
	}
}

func TestAirPlaySeekNativeOrRestart(t *testing.T) {
	tt := []struct {
		name        string
		form        string
		seekableEnd int
		wantNative  bool
		wantOffset  int
	}{
		{"direct file seeks natively", "video/mp4", 0, true, 0},
		{"produced HLS inside range seeks natively", hlsMediaType, 100, true, 0},
		{"produced HLS past range restarts", hlsMediaType, 10, false, 30},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(f *airplayFactory, server *fakeServer, _ *Config) {
				server.form = playback.MediaRoute{MediaType: tc.form, Duration: 600, Seekable: true}
				f.seekableEnd = tc.seekableEnd
			})
			a.c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
			if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := a.c.Snapshot(context.Background())
			a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 600})
			awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.Duration == 600 })
			if result := a.c.Seek(context.Background(), SeekRequest{Seconds: 30}); !result.OK() {
				t.Fatal(result)
			}
			events := a.log.snapshot()
			native := slices.Contains(events, "airplay-seek:30")
			restarted := count(events, "server:start:ap") == 2 && slices.Contains(events, "load-existing:ap")
			if native != tc.wantNative || restarted == tc.wantNative {
				t.Fatalf("native=%v restarted=%v events=%v", native, restarted, events)
			}
			if monitor := a.monitor(t); monitor.SeekOffset != tc.wantOffset {
				t.Fatalf("monitor offset = %d, want %d", monitor.SeekOffset, tc.wantOffset)
			}
		})
	}
}

// A refused seek restart stays queued on the kept session: the cast must end
// there, not replay from the start once a monitor sees the item never start.
// A restart failing before its load leaves the playing item alone.
func TestAirPlayFailedSeekRestart(t *testing.T) {
	notStarted := fmt.Errorf("airplay load: %w", playback.ErrAirPlayNotStarted)
	tt := []struct {
		name     string
		loadErr  error
		startErr error
		wantEnd  bool
	}{
		{name: "refused reload ends the cast", loadErr: notStarted, wantEnd: true},
		{name: "restart failing before load keeps the item", startErr: fmt.Errorf("ffmpeg failed")},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(f *airplayFactory, server *fakeServer, _ *Config) {
				server.form = playback.MediaRoute{MediaType: hlsMediaType, Duration: 600, Seekable: true}
				f.seekableEnd = 10
				f.loadErrs = []error{nil, tc.loadErr}
			})
			a.c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.mkv", mediamodel.MediaKindVideo))
			if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := a.c.Snapshot(context.Background())
			a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 600})
			awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.Duration == 600 })
			a.server.mu.Lock()
			a.server.startErr = tc.startErr
			a.server.mu.Unlock()
			if result := a.c.Seek(context.Background(), SeekRequest{Seconds: 30}); result.OK() {
				t.Fatalf("seek = %#v, want failure", result)
			}
			if !tc.wantEnd {
				a.monitor(t)
				snapshot, _ := a.c.Snapshot(context.Background())
				if events := a.log.snapshot(); !snapshot.HasSession || slices.Contains(events, "stop:ap") || slices.Contains(events, "close:ap") {
					t.Fatalf("snapshot = %#v events = %v, want the item kept", snapshot, events)
				}
				return
			}
			stopped := awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.PlaybackState == PlaybackStateStopped })
			if stopped.HasSession || stopped.LastError != "seek failed" {
				t.Fatalf("snapshot = %#v", stopped)
			}
			if events := a.log.snapshot(); count(events, "stop:ap") != 1 || count(events, "close:ap") != 1 {
				t.Fatalf("receiver not stopped: %v", events)
			}
			// The verdict a monitor on the refused item would report.
			a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: stopped.Generation, Terminal: playback.TerminalError, Err: notStarted})
			after, _ := a.c.Snapshot(context.Background())
			if after.Generation != stopped.Generation || after.HasSession || a.factory.openedCount() != 1 || count(a.log.snapshot(), "load-existing:ap") != 1 {
				t.Fatalf("failed seek replayed: snapshot %#v events %v", after, a.log.snapshot())
			}
		})
	}
}

// A receiver dropping an item loaded on its kept session (the adapter's
// ErrAirPlayFailed for airplay.ErrRefused) keeps that session: a fresh one
// costs macOS's accept prompt and cannot play the item either.
func TestAirPlayRefusedReuseKeepsSession(t *testing.T) {
	refused := fmt.Errorf("AirPlay.LoadOnExisting: %w: airplay: receiver refused the media", playback.ErrAirPlayFailed)
	a := newAirPlayTest(t, func(f *airplayFactory, _ *fakeServer, _ *Config) {
		f.loadErrs = []error{nil, refused}
	})
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp4", mediamodel.MediaKindVideo))
	if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("b.mp4", mediamodel.MediaKindVideo))
	if result := a.c.Play(context.Background(), PlayRequest{}); result.OK() {
		t.Fatalf("play = %#v, want the refusal", result)
	}
	if events := a.log.snapshot(); a.factory.openedCount() != 1 || count(events, "load-existing:ap") != 1 {
		t.Fatalf("opened=%d events=%v, want no fresh connection", a.factory.openedCount(), events)
	}
}

func TestAirPlayUnplayableRetriesTranscoded(t *testing.T) {
	notStarted := fmt.Errorf("airplay load: %w", playback.ErrAirPlayNotStarted)
	tt := []struct {
		name       string
		loadErrs   []error
		monitorErr error
		// hdr: the server keeps HDR; transcode is the user's toggle.
		hdr, transcode bool
		wantCode       ErrorCode
	}{
		{name: "load verdict retries transcoded", loadErrs: []error{notStarted}},
		{name: "monitor verdict retries transcoded", monitorErr: notStarted},
		{name: "transcoded failure is final", loadErrs: []error{notStarted, notStarted}, wantCode: CodeUnplayable},
		{name: "HDR load verdict retries tone-mapped", loadErrs: []error{notStarted}, hdr: true},
		{name: "HDR monitor verdict retries tone-mapped", monitorErr: notStarted, hdr: true},
		{name: "transcoded HDR retries tone-mapped", loadErrs: []error{notStarted}, hdr: true, transcode: true},
		{name: "tone-mapped failure is final", loadErrs: []error{notStarted, notStarted}, hdr: true, wantCode: CodeUnplayable},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(f *airplayFactory, server *fakeServer, _ *Config) {
				f.loadErrs = tc.loadErrs
				server.form.HDR = tc.hdr
			})
			a.c.SetTranscode(context.Background(), Mutation{}, tc.transcode)
			a.c.SelectMedia(context.Background(), Mutation{}, testMedia("movie.avi", mediamodel.MediaKindVideo))
			result := a.c.Play(context.Background(), PlayRequest{})
			if result.Code != tc.wantCode {
				t.Fatalf("result = %#v", result)
			}
			if tc.monitorErr != nil {
				if request := a.serverRequest(); request.Transcode || request.ForceSDR {
					t.Fatalf("first attempt transcoded: %+v", request)
				}
				playing, _ := a.c.Snapshot(context.Background())
				a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalError, Err: tc.monitorErr})
				// The retry bumps the generation before it loads; wait for the load.
				awaitSnapshotState(t, a.c, func(s Snapshot) bool {
					return s.Generation > playing.Generation && s.HasSession && count(a.log.snapshot(), "load-existing:ap") == 1
				})
			}
			snapshot, _ := a.c.Snapshot(context.Background())
			if request := a.serverRequest(); !request.Transcode || request.ForceSDR != tc.hdr {
				t.Fatalf("server=%+v, want transcoded, ForceSDR %v", request, tc.hdr)
			}
			// The retry loads on the refused item's session: a new one would
			// show macOS's accept prompt again.
			if events := a.log.snapshot(); a.factory.openedCount() != 1 || count(events, "load-existing:ap") != 1 {
				t.Fatalf("opened=%d events=%v, want the retry on the first session", a.factory.openedCount(), events)
			}
			if tc.wantCode != "" {
				if snapshot.HasSession || snapshot.LastError != "device could not play this media" {
					t.Fatalf("snapshot = %#v", snapshot)
				}
				if events := a.log.snapshot(); count(events, "close:ap") != 1 {
					t.Fatalf("final failure left the session open: %v", events)
				}
				return
			}
			// The retry is per item; the user's toggle stays as set.
			if !snapshot.HasSession || snapshot.LastError != "" || snapshot.Transcode != tc.transcode {
				t.Fatalf("retry did not play: %#v", snapshot)
			}
		})
	}
}

// A file FFmpeg cannot read fails at once, without a transcoded retry, and
// the card drops the previous item's progress.
func TestAirPlayNotMediaFailsAndResetsProgress(t *testing.T) {
	a := newAirPlayTest(t, nil)
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("timer.mkv", mediamodel.MediaKindVideo))
	if result := a.c.Play(context.Background(), PlayRequest{}); !result.OK() {
		t.Fatal(result)
	}
	playing, _ := a.c.Snapshot(context.Background())
	a.c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 48, Duration: 180})
	awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.Position == 48 && s.Duration == 180 })

	a.server.mu.Lock()
	a.server.startErr = fmt.Errorf("startAirPlay: %w: %w", playback.ErrUnsupported, playback.ErrNotMedia)
	a.server.mu.Unlock()
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("garbage.mp4", mediamodel.MediaKindVideo))
	result := a.c.Play(context.Background(), PlayRequest{})
	if result.Message != "not a playable media file" {
		t.Fatalf("result = %#v", result)
	}
	snapshot, _ := a.c.Snapshot(context.Background())
	if snapshot.HasSession || snapshot.PlaybackState != PlaybackStateStopped || snapshot.LastError != "not a playable media file" ||
		snapshot.Position != 0 || snapshot.Duration != 0 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if starts := count(a.log.snapshot(), "server:start:ap"); starts != 2 {
		t.Fatalf("server starts = %d, want 2 (no transcoded retry)", starts)
	}
}

// AirPlay speakers play audio in video containers (AAC .mp4, .mka): only
// the server's probe refuses real video. Images and other audio-only
// devices are refused before any server work.
func TestAudioOnlyTargetRefusal(t *testing.T) {
	tt := []struct {
		name      string
		protocol  string
		kind      mediamodel.MediaKind
		probeErr  error
		wantCode  ErrorCode
		wantStart bool
	}{
		{name: "speaker plays audio in a video container", protocol: "AirPlay", kind: mediamodel.MediaKindVideo, wantStart: true},
		{name: "speaker refuses probed video", protocol: "AirPlay", kind: mediamodel.MediaKindVideo,
			probeErr: fmt.Errorf("startAirPlay: %w", ErrAudioOnly), wantCode: CodeAudioOnly, wantStart: true},
		{name: "speaker refuses image up front", protocol: "AirPlay", kind: mediamodel.MediaKindImage, wantCode: CodeAudioOnly},
		{name: "Chromecast Audio refuses video up front", protocol: "Chromecast", kind: mediamodel.MediaKindVideo, wantCode: CodeAudioOnly},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, func(_ *airplayFactory, server *fakeServer, cfg *Config) {
				cfg.Discovery = newFakeDiscovery(playback.Device{ID: "ap", Name: "Speaker", Protocol: tc.protocol, AudioOnly: true})
				server.startErr = tc.probeErr
			})
			a.c.SelectMedia(context.Background(), Mutation{}, testMedia("media", tc.kind))
			result := a.c.Play(context.Background(), PlayRequest{})
			if result.Code != tc.wantCode || tc.wantCode == CodeAudioOnly && result.Message != "device supports audio only" {
				t.Fatalf("result = %#v, want code %q", result, tc.wantCode)
			}
			if started := count(a.log.snapshot(), "server:start:ap") > 0; started != tc.wantStart {
				t.Fatalf("server started %v, want %v", started, tc.wantStart)
			}
		})
	}
}

func TestAirPlayLiveStationRouting(t *testing.T) {
	tt := []struct {
		name      string
		live      LiveStream
		transcode bool
		wantURL   string
	}{
		{"Icecast goes through the server", LiveStream{URL: "http://station.test/live.mp3"}, false, "http://127.0.0.1/media"},
		{"transcoded Icecast goes through the server", LiveStream{URL: "http://station.test/live.ogg"}, true, "http://127.0.0.1/media"},
		{"HLS station loads directly", LiveStream{URL: "http://station.test/live.m3u8", HLS: true}, false, "http://station.test/live.m3u8"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, nil)
			a.c.SetTranscode(context.Background(), Mutation{}, tc.transcode)
			media := liveMedia(tc.live.URL)
			media.Live = &tc.live
			if result := a.c.PlayMedia(context.Background(), Mutation{}, media); !result.OK() {
				t.Fatal(result)
			}
			load := a.load(t, 0)
			if load.MediaURL != tc.wantURL || !load.Live || load.Seekable {
				t.Fatalf("load = %+v", load)
			}
			// The AirPlay server picks the station's output form itself.
			if request := a.serverRequest(); request.Live == nil || request.MediaExt != path.Ext(tc.live.URL) || request.Transcode != tc.transcode {
				t.Fatalf("server request = %+v", request)
			}
		})
	}
}

// An AirPlay still is a video the receiver ends on its own; it must outlast
// the auto-skip timer or the item ends before the queue advances.
func TestAirPlayStillFollowsImageAutoSkip(t *testing.T) {
	tt := []struct {
		name   string
		policy Policy
		kind   mediamodel.MediaKind
		file   string
		want   time.Duration
	}{
		{name: "auto-skip on", policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 20}, kind: mediamodel.MediaKindImage, file: "photo.jpg", want: 20 * time.Second},
		{name: "auto-skip off", policy: Policy{ImageDurationSeconds: 20}, kind: mediamodel.MediaKindImage, file: "photo.jpg"},
		{name: "video ignores it", policy: Policy{AutoPlayNext: true, ImageDurationSeconds: 20}, kind: mediamodel.MediaKindVideo, file: "movie.mp4"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, nil)
			ctx := context.Background()
			for _, result := range []Result{
				a.c.SetPolicy(ctx, PolicyRequest{Policy: tc.policy}),
				a.c.SelectMedia(ctx, Mutation{}, testMedia(tc.file, tc.kind)),
				a.c.Play(ctx, PlayRequest{}),
			} {
				if !result.OK() {
					t.Fatal(result)
				}
			}
			if got := a.serverRequest().ImageDuration; got != tc.want {
				t.Fatalf("ImageDuration = %v, want %v", got, tc.want)
			}
		})
	}
}

// A receiver left on its last frame stays busy for other senders: the
// session must be released when an item ends with nothing to play next.
func TestAirPlayFinishedItemReleasesReceiver(t *testing.T) {
	tt := []struct {
		name string
		err  error
		want []string
	}{
		{name: "clean end stops then closes", want: []string{"stop:ap", "close:ap"}},
		{name: "failed session still closes", err: fmt.Errorf("connection reset"), want: []string{"close:ap"}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, nil)
			ctx := context.Background()
			for _, result := range []Result{
				a.c.SelectMedia(ctx, Mutation{}, testMedia("movie.mp4", mediamodel.MediaKindVideo)),
				a.c.Play(ctx, PlayRequest{}),
			} {
				if !result.OK() {
					t.Fatal(result)
				}
			}
			playing, _ := a.c.Snapshot(ctx)
			a.c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished, Err: tc.err})
			deadline := time.Now().Add(time.Second)
			for {
				after, _ := a.c.Snapshot(ctx)
				events := a.log.snapshot()
				released := !after.HasSession && after.PlaybackState == PlaybackStateStopped && slices.Contains(events, "close:ap")
				if released {
					var got []string
					for _, event := range events {
						if event == "stop:ap" || event == "close:ap" {
							got = append(got, event)
						}
					}
					if !slices.Equal(got, tc.want) {
						t.Fatalf("receiver cleanup = %v, want %v", got, tc.want)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("receiver not released: %+v %v", after, events)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// AirPlay has no mute flag: a receiver left at its lowest level by an earlier
// session must show as muted, a later level change as unmuted, and the end of
// the session clears it.
func TestAirPlayReceiverVolumeReachesSnapshot(t *testing.T) {
	a := newAirPlayTest(t, nil)
	ctx := context.Background()
	for _, result := range []Result{
		a.c.SelectMedia(ctx, Mutation{}, testMedia("song.mp3", mediamodel.MediaKindAudio)),
		a.c.Play(ctx, PlayRequest{}),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	playing, _ := a.c.Snapshot(ctx)
	tt := []struct {
		name   string
		volume int
		muted  bool
	}{
		{name: "left muted", volume: 50, muted: true},
		{name: "unmuted elsewhere", volume: 70},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a.c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: playing.Generation, State: PlaybackStatePlaying, Volume: tc.volume, VolumeKnown: true, Muted: tc.muted})
			awaitSnapshotState(t, a.c, func(s Snapshot) bool { return s.Muted == tc.muted && s.Volume == tc.volume })
		})
	}
	// Mute is per session, as in the GUI: it must not outlive it.
	if result := a.c.SetMute(ctx, Mutation{}, true); !result.OK() {
		t.Fatal(result)
	}
	if result := a.c.Stop(ctx, Mutation{}); !result.OK() {
		t.Fatal(result)
	}
	awaitSnapshotState(t, a.c, func(s Snapshot) bool { return !s.HasSession && !s.Muted })
}

// newAirPlayAndDLNAController sees an AirPlay receiver "ap" and a DLNA TV "tv".
func newAirPlayAndDLNAController(t *testing.T) *Controller {
	t.Helper()
	monitors := make(chan playback.MonitorConfig, 16)
	c := New(Config{
		Discovery: newFakeDiscovery(
			playback.Device{ID: "ap", Name: "Living Room", Protocol: "AirPlay"},
			playback.Device{ID: "tv", Name: "TV", Protocol: "DLNA"},
		),
		TransportFactory: &airplayFactory{fakeFactory: &fakeFactory{log: &eventLog{}}},
		MediaServer:      &fakeServer{log: &eventLog{}},
		OperationTimeout: time.Second,
		RunMonitor: func(ctx context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
			monitors <- cfg
			<-ctx.Done()
		},
	})
	t.Cleanup(c.Close)
	awaitDevices(t, c, 2)
	return c
}

// A TV muted through go2tv must not show the AirPlay receiver cast to next
// as muted while its level is unread.
func TestDLNAMuteDoesNotStickToAirPlay(t *testing.T) {
	ctx := context.Background()
	c := newAirPlayAndDLNAController(t)
	for _, result := range []Result{
		c.SelectDevice(ctx, Mutation{}, "tv"),
		c.SetMute(ctx, Mutation{}, true),
		c.SelectDevice(ctx, Mutation{}, "ap"),
		c.SelectMedia(ctx, Mutation{}, testMedia("song.mp3", mediamodel.MediaKindAudio)),
		c.Play(ctx, PlayRequest{}),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	if s, _ := c.Snapshot(ctx); !s.HasSession || s.Muted {
		t.Fatalf("snapshot session %v muted %v, want an unmuted session", s.HasSession, s.Muted)
	}
}

// An AirPlay receiver read as muted must not leave a DLNA TV shown as muted
// once its session ended: DLNA monitors never report mute to clear it.
func TestAirPlayMuteDoesNotStickToOtherRenderer(t *testing.T) {
	ctx := context.Background()
	c := newAirPlayAndDLNAController(t)
	for _, result := range []Result{
		c.SelectDevice(ctx, Mutation{}, "ap"),
		c.SelectMedia(ctx, Mutation{}, testMedia("song.mp3", mediamodel.MediaKindAudio)),
		c.Play(ctx, PlayRequest{}),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	playing, _ := c.Snapshot(ctx)
	c.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: playing.Generation, State: PlaybackStatePlaying, Volume: 50, VolumeKnown: true, Muted: true})
	awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Muted })
	for _, result := range []Result{
		c.Stop(ctx, Mutation{}),
		c.SelectDevice(ctx, Mutation{}, "tv"),
	} {
		if !result.OK() {
			t.Fatal(result)
		}
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool { return !s.HasSession })
	tt := []struct {
		name  string
		call  func() Result
		muted bool
	}{
		{name: "TV volume set: not muted", call: func() Result { return c.SetVolume(ctx, Mutation{}, 30) }},
		{name: "TV muted: muted", call: func() Result { return c.SetMute(ctx, Mutation{}, true) }, muted: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if result := tc.call(); !result.OK() {
				t.Fatal(result)
			}
			if s, _ := c.Snapshot(ctx); s.Muted != tc.muted {
				t.Fatalf("snapshot muted = %v, want %v", s.Muted, tc.muted)
			}
		})
	}
}

// Unlike Chromecast, AirPlay burns subtitles on request without transcoding.
func TestAirPlaySubtitleBurnFollowsPolicy(t *testing.T) {
	tt := []struct {
		name string
		burn bool
	}{
		{"rendition by default", false},
		{"burn on request", true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := newAirPlayTest(t, nil)
			ctx := context.Background()
			media := testMedia("movie.mp4", mediamodel.MediaKindVideo)
			for _, result := range []Result{
				a.c.SetPolicy(ctx, PolicyRequest{Policy: Policy{BurnChromecastSubtitles: tc.burn}}),
				a.c.SelectSubtitle(ctx, Mutation{}, SubtitleRef{RootID: "root", ID: "captions", Name: "captions.srt", Open: media.OpenDirect}),
				a.c.SelectMedia(ctx, Mutation{}, media),
				a.c.Play(ctx, PlayRequest{}),
			} {
				if !result.OK() {
					t.Fatal(result)
				}
			}
			if request := a.serverRequest(); request.Subtitle == nil || request.BurnSubtitle != tc.burn {
				t.Fatalf("server request = %+v", request)
			}
		})
	}
}

// Commands sent while a load runs wait for it instead of failing busy; a
// newer start replaces the load.
func TestCommandsDuringLoadWait(t *testing.T) {
	tt := []struct {
		name      string
		command   func(c *Controller) Result
		wantFirst ErrorCode
		check     func(t *testing.T, snapshot Snapshot)
	}{
		{
			name:    "pause applies to the loaded item",
			command: func(c *Controller) Result { return c.Pause(context.Background(), Mutation{}) },
			check: func(t *testing.T, snapshot Snapshot) {
				if snapshot.PlaybackState != "PAUSED" || snapshot.SelectedMedia != "a.mp3" {
					t.Fatalf("after pause = %s %s", snapshot.PlaybackState, snapshot.SelectedMedia)
				}
			},
		},
		{
			name:    "mute applies to the loaded item",
			command: func(c *Controller) Result { return c.SetMute(context.Background(), Mutation{}, true) },
			check: func(t *testing.T, snapshot Snapshot) {
				if snapshot.PlaybackState != "PLAYING" || !snapshot.Muted || snapshot.SelectedMedia != "a.mp3" {
					t.Fatalf("after mute = %s muted=%v %s", snapshot.PlaybackState, snapshot.Muted, snapshot.SelectedMedia)
				}
			},
		},
		{
			name: "newer start replaces the load",
			command: func(c *Controller) Result {
				return c.QueueAndPlay(context.Background(), Mutation{}, testMedia("b.mp3", mediamodel.MediaKindAudio))
			},
			wantFirst: CodeCanceled,
			check: func(t *testing.T, snapshot Snapshot) {
				if snapshot.PlaybackState != "PLAYING" || snapshot.SelectedMedia != "b.mp3" || snapshot.LastError != "" {
					t.Fatalf("after replacement = %s %s %q", snapshot.PlaybackState, snapshot.SelectedMedia, snapshot.LastError)
				}
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
			defer c.Close()
			block := make(chan struct{})
			factory.loadBlock = block
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, "one")
			c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
			first := make(chan Result, 1)
			go func() { first <- c.Play(context.Background(), PlayRequest{}) }()
			deadline := time.Now().Add(time.Second)
			for !slices.Contains(log.snapshot(), "load:one") && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			second := make(chan Result, 1)
			go func() { second <- tc.command(c) }()
			if tc.wantFirst == "" {
				awaitParked(t, c, 1)
				close(block) // the load finishes
			}
			if got := <-first; got.Code != tc.wantFirst {
				t.Fatalf("first play = %#v", got)
			}
			if tc.wantFirst != "" {
				close(block) // the replacing load finishes
			}
			if got := <-second; !got.OK() {
				t.Fatalf("command during load = %#v", got)
			}
			snapshot, _ := c.Snapshot(context.Background())
			tc.check(t, snapshot)
		})
	}
}

// Only the command itself reports a WithAccepted hook: a read first (as the
// Web UI logs) must not, or the caller sends its next command too early.
func TestAcceptedHookFiresForCommandsOnly(t *testing.T) {
	c, _, _ := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	awaitDevices(t, c, 1)
	fired := 0
	ctx := WithAccepted(context.Background(), func() { fired++ })
	if _, err := c.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if fired != 0 {
		t.Fatalf("snapshot fired the hook %d times", fired)
	}
	if result := c.SelectDevice(ctx, Mutation{}, "one"); !result.OK() {
		t.Fatal(result)
	}
	if fired != 1 {
		t.Fatalf("command fired the hook %d times, want 1", fired)
	}
}

// startLoading plays a.mp3 on the DLNA device "one" and returns once its
// load runs; the result comes on the returned channel.
func startLoading(t *testing.T, c *Controller, log *eventLog) <-chan Result {
	t.Helper()
	awaitDevices(t, c, 1)
	c.SelectDevice(context.Background(), Mutation{}, "one")
	c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
	first := make(chan Result, 1)
	go func() { first <- c.Play(context.Background(), PlayRequest{RequestID: "a"}) }()
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(log.snapshot(), "load:one") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return first
}

func awaitResult(t *testing.T, name string, results <-chan Result) Result {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no result", name)
		return Result{}
	}
}

// A stop cancels the commands sent before it: a start waiting for the load
// the stop cancels must not play afterwards.
func TestStopCancelsParkedStart(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	// a's teardown holds in Stop, so b waits until the stop came.
	stopBlock := make(chan struct{})
	factory.loadBlock, factory.stopBlock = make(chan struct{}), stopBlock
	first := startLoading(t, c, log)
	second, stopped := make(chan Result, 1), make(chan Result, 1)
	go func() {
		second <- c.QueueAndPlay(context.Background(), Mutation{RequestID: "b"}, testMedia("b.mp3", mediamodel.MediaKindAudio))
	}()
	awaitParked(t, c, 1)
	go func() { stopped <- c.Stop(context.Background(), Mutation{RequestID: "stop"}) }()
	awaitSnapshotState(t, c, func(s Snapshot) bool { return s.PlaybackState == "STOPPING" })
	close(stopBlock)
	for _, tc := range []struct {
		name    string
		results <-chan Result
		want    ErrorCode
	}{{"stop", stopped, ""}, {"start a", first, CodeCanceled}, {"parked start b", second, CodeCanceled}} {
		if got := awaitResult(t, tc.name, tc.results); got.Code != tc.want {
			t.Fatalf("%s = %#v, want %q", tc.name, got, tc.want)
		}
	}
	snapshot, _ := c.Snapshot(context.Background())
	if snapshot.HasSession || snapshot.PlaybackState != "STOPPED" || count(log.snapshot(), "load:one") != 1 {
		t.Fatalf("after stop: %#v %v", snapshot, log.snapshot())
	}
}

// Of starts sent while a load unwinds only the newest runs: an older one
// waiting answers canceled and never loads.
func TestNewestParkedStartWins(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	loadBlock, stopBlock := make(chan struct{}), make(chan struct{})
	factory.loadBlock, factory.stopBlock = loadBlock, stopBlock
	first := startLoading(t, c, log)
	second, third := make(chan Result, 1), make(chan Result, 1)
	go func() {
		second <- c.QueueAndPlay(context.Background(), Mutation{RequestID: "b"}, testMedia("b.mp3", mediamodel.MediaKindAudio))
	}()
	// a's load is canceled; its teardown holds in Stop.
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(log.snapshot(), "stop:one") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	go func() {
		third <- c.QueueAndPlay(context.Background(), Mutation{RequestID: "c"}, testMedia("c.mp3", mediamodel.MediaKindAudio))
	}()
	if got := awaitResult(t, "start b", second); got.Code != CodeCanceled {
		t.Fatalf("start b = %#v, want canceled", got)
	}
	close(stopBlock)
	close(loadBlock)
	if got := awaitResult(t, "start a", first); got.Code != CodeCanceled {
		t.Fatalf("start a = %#v, want canceled", got)
	}
	if got := awaitResult(t, "start c", third); !got.OK() {
		t.Fatalf("start c = %#v", got)
	}
	snapshot, _ := c.Snapshot(context.Background())
	if snapshot.PlaybackState != "PLAYING" || snapshot.ActiveMediaName != "c.mp3" || count(log.snapshot(), "load:one") != 2 {
		t.Fatalf("after c: %s %s %v", snapshot.PlaybackState, snapshot.ActiveMediaName, log.snapshot())
	}
}

// A start that cannot run fails at once and leaves the load in progress.
func TestInvalidStartKeepsLoad(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	loadBlock := make(chan struct{})
	factory.loadBlock = loadBlock
	first := startLoading(t, c, log)
	bogus := make(chan Result, 1)
	go func() {
		bogus <- c.Play(context.Background(), PlayRequest{RequestID: "bogus", QueueItemID: "gone"})
	}()
	if got := awaitResult(t, "bogus start", bogus); got.Code != CodeNotFound {
		t.Fatalf("bogus start = %#v, want not found", got)
	}
	close(loadBlock)
	if got := awaitResult(t, "start a", first); !got.OK() {
		t.Fatalf("start a = %#v", got)
	}
	if snapshot, _ := c.Snapshot(context.Background()); snapshot.PlaybackState != "PLAYING" || snapshot.ActiveMediaName != "a.mp3" {
		t.Fatalf("after a: %s %s", snapshot.PlaybackState, snapshot.ActiveMediaName)
	}
}

// When the start that replaced a load is given up while it waits, the
// canceled load's stop is committed: the Web UI only redraws on a new
// revision and would show LOADING for good.
func TestSupersededLoadPublishesStop(t *testing.T) {
	c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
	defer c.Close()
	stopBlock := make(chan struct{})
	factory.loadBlock, factory.stopBlock = make(chan struct{}), stopBlock
	first := startLoading(t, c, log)
	loading, _ := c.Snapshot(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan Result, 1)
	go func() {
		second <- c.QueueAndPlay(ctx, Mutation{RequestID: "b"}, testMedia("b.mp3", mediamodel.MediaKindAudio))
	}()
	awaitParked(t, c, 1)
	cancel()
	if got := awaitResult(t, "start b", second); got.Code != CodeCanceled {
		t.Fatalf("start b = %#v, want canceled", got)
	}
	close(stopBlock)
	if got := awaitResult(t, "start a", first); got.Code != CodeCanceled {
		t.Fatalf("start a = %#v, want canceled", got)
	}
	awaitSnapshotState(t, c, func(s Snapshot) bool {
		return s.PlaybackState == "STOPPED" && !s.HasSession && s.Revision > loading.Revision
	})
}

// An AirPlay load the receiver refused keeps its session for a transcoded
// retry; when a newer start replaced the load, that session is closed.
func TestSupersededRetryClosesSession(t *testing.T) {
	notStarted := fmt.Errorf("airplay load: %w", playback.ErrAirPlayNotStarted)
	stopBlock := make(chan struct{})
	a := newAirPlayTest(t, func(f *airplayFactory, server *fakeServer, _ *Config) {
		f.loadErrs = []error{notStarted}
		server.stopBlock = stopBlock
	})
	a.c.SelectMedia(context.Background(), Mutation{}, testMedia("a.avi", mediamodel.MediaKindVideo))
	first := make(chan Result, 1)
	go func() { first <- a.c.Play(context.Background(), PlayRequest{RequestID: "a"}) }()
	// The refused load keeps its session and stops its media server.
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(a.log.snapshot(), "server:stop") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	second := make(chan Result, 1)
	go func() {
		second <- a.c.QueueAndPlay(context.Background(), Mutation{RequestID: "b"}, testMedia("b.avi", mediamodel.MediaKindVideo))
	}()
	awaitParked(t, a.c, 1)
	close(stopBlock)
	if got := awaitResult(t, "start a", first); got.Code != CodeCanceled {
		t.Fatalf("start a = %#v, want canceled", got)
	}
	if got := awaitResult(t, "start b", second); !got.OK() {
		t.Fatalf("start b = %#v", got)
	}
	deadline = time.Now().Add(time.Second)
	for count(a.log.snapshot(), "close:ap") != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if events := a.log.snapshot(); a.factory.openedCount() != 2 || count(events, "close:ap") != 1 {
		t.Fatalf("opened=%d events=%v, want the refused session closed", a.factory.openedCount(), events)
	}
}

// A queue that ran out lets a finishing renderer (AirPlay speaker) play out
// what it buffered; a user's Stop cuts it.
func TestQueueEndPlaysOutUserStopCuts(t *testing.T) {
	tt := []struct {
		name      string
		end       func(c *Controller, generation uint64)
		want, not string
	}{
		{"queue ran out", func(c *Controller, generation uint64) {
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: generation, Terminal: playback.TerminalFinished})
		}, "finish:one", "stop:one"},
		{"user stop", func(c *Controller, _ uint64) {
			if result := c.Stop(context.Background(), Mutation{}); !result.OK() {
				t.Fatalf("stop: %#v", result)
			}
		}, "stop:one", "finish:one"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, log, factory := newTestController(playback.Device{ID: "one", Protocol: "DLNA"})
			defer c.Close()
			factory.finishing = true
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, "one")
			c.SelectMedia(context.Background(), Mutation{}, testMedia("a.mp3", mediamodel.MediaKindAudio))
			if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}
			playing, _ := c.Snapshot(context.Background())
			tc.end(c, playing.Generation)
			deadline := time.Now().Add(2 * time.Second)
			for !slices.Contains(log.snapshot(), "close:one") && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			events := log.snapshot()
			if !slices.Contains(events, tc.want) || slices.Contains(events, tc.not) {
				t.Fatalf("events = %v, want %s without %s", events, tc.want, tc.not)
			}
		})
	}
}
