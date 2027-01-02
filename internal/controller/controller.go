package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/internal/radiometadata"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

const (
	actorQueueSize    = 64
	callbackQueueSize = 128
	artworkTimeout    = 1500 * time.Millisecond
	// airplayOperationTimeout floors AirPlay load and seek I/O. A Mac holds
	// SETUP until its accept prompt is answered (up to 120s), then the
	// receiver needs time to start the item, often behind a starting FFmpeg
	// job; a transcode gets airplaycast.TranscodeStartTimeout to start.
	airplayOperationTimeout = 3 * time.Minute
)

const protocolAirPlay = "AirPlay"

type message struct {
	fn   func(*actorState)
	done chan struct{}
	call *actorCall
	// accepted is the caller's WithAccepted hook.
	accepted func()
	// cancel answers a parked command canceled; nil for one that cannot be.
	cancel func(revision uint64)
	// start marks a parked play.
	start bool
}

type acceptedKey struct{}

// WithAccepted returns ctx carrying fn, which a command made with it calls
// once the controller takes it in turn: it then runs, or waits for the
// operation in progress. Callers that must keep their commands in order can
// send the next one then, without waiting for the result.
func WithAccepted(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, acceptedKey{}, fn)
}

// AcceptedFunc returns the WithAccepted hook ctx carries, or nil.
func AcceptedFunc(ctx context.Context) func() {
	fn, _ := ctx.Value(acceptedKey{}).(func())
	return fn
}

type actorCall struct{ state atomic.Uint32 }

const (
	actorCallPending uint32 = iota
	actorCallRunning
	actorCallCanceled
)

// mediaChoice is the captions and audio track for media that plays or loads,
// kept for when it is selected again or replayed. The actor updates it when the
// selection moves on (setSelectedMedia).
type mediaChoice struct {
	media      MediaRef
	subtitle   SubtitleRef
	audioTrack int
}

type activeSession struct {
	generation uint64
	target     playback.Device
	itemID     string
	media      MediaRef
	choice     *mediaChoice
	kind       mediamodel.MediaKind
	transport  Transport
	server     playback.ServerRequest
	load       playback.LoadRequest
	// hdr: the AirPlay server kept HDR (playback.MediaRoute.HDR).
	hdr              bool
	routeIDs         []string
	ctx              context.Context
	cancel           context.CancelCauseFunc
	reusable         bool
	rendererStopped  bool
	imageReady       bool
	imageTimer       context.CancelFunc
	imageEpoch       uint64
	seekOffset       int
	expectedDuration int
	queued           *gaplessSession
	gaplessActive    atomic.Bool
	gaplessQueueing  bool
	monitorNext      atomic.Pointer[string]
	monitorTimeline  atomic.Pointer[playback.Position]
	// Native seek target for the restarted monitor's end-of-track guard.
	seekHint *playback.Position
}

type gaplessCandidate struct {
	item       mediamodel.QueueItem
	media      MediaRef
	subtitle   SubtitleRef
	audioTrack int
	transcode  bool
	// torrentSource has the torrent captions a transcode burns.
	torrentSource mediasource.Source
}

type gaplessSession struct {
	itemID    string
	media     MediaRef
	subtitle  SubtitleRef
	kind      mediamodel.MediaKind
	server    playback.ServerRequest
	load      playback.LoadRequest
	routeIDs  []string
	transcode bool
}

const (
	playOperationPending uint32 = iota
	playOperationAccepted
	playOperationCleanup
)

type playOperation struct {
	generation uint64
	choice     *mediaChoice
	cancel     context.CancelCauseFunc
	// superseded: a newer start cancelled this load; it ends quietly.
	superseded atomic.Bool
	done       chan struct{}
	state      atomic.Uint32
	finishOnce sync.Once
}

func (o *playOperation) claim(state uint32) bool {
	return o != nil && o.state.CompareAndSwap(playOperationPending, state)
}

func (o *playOperation) finish() {
	if o != nil {
		o.finishOnce.Do(func() { close(o.done) })
	}
}

var errAdapterContract = errors.New("adapter contract violation")

func playbackTime(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	hours := seconds / 3600
	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

type actorState struct {
	controller   *Controller
	revision     uint64
	devices      []playback.Device
	selectedID   string
	media        MediaRef
	subtitle     SubtitleRef
	mediaQueueID string
	queue        *mediamodel.Queue
	queueRefs    map[string]MediaRef
	transcode    bool
	policy       Policy
	active       *activeSession
	pending      *playOperation
	generation   uint64
	mutation     bool
	refreshing   bool
	state        string
	position     int
	duration     int
	volume       int
	muted        bool
	// levelSession is the AirPlay device whose session volume and muted
	// describe; "" for other renderers. Its mute shows only while that
	// session runs, as in the GUI.
	levelSession string
	artworkID    string
	// streamTitle is the current track of the live stream started by generation.
	streamTitle string
	// audioTracks belong to media, nil until probed; audioTrack is the chosen
	// Number (0 = default).
	audioTracks []utils.AudioTrack
	audioTrack  int
	audioProbe  uint64
	// audioTranscode records that choosing a track turned Transcode on, so
	// returning to the default track or other media turns it back off.
	audioTranscode bool
	lastError      string
	terminal       playback.TerminalReason
	deferred       *playback.MonitorEvent
	cleanup        bool
	// parked holds commands that came while a load, seek, control or stop
	// ran (mutation): they run in order once it ends, instead of failing busy.
	// parkCurrent asks run to park the message being handled; replaying marks
	// a parked command's run (its revision was checked when it came);
	// parkStart marks the parked command a play.
	parked      []message
	parkCurrent bool
	parkStart   bool
	replaying   bool
	// gaplessUnsupported remembers renderers that reported they cannot stage a
	// next URI, so later tracks fall back to ordinary autoplay instead of
	// re-attempting gapless queueing on every session.
	gaplessUnsupported map[string]bool
	gaplessStrikes     map[string]int
}

type Controller struct {
	cfg       Config
	ctx       context.Context
	cancel    context.CancelCauseFunc
	queue     chan message
	callbacks chan playback.MonitorEvent
	done      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
	lifecycle sync.WaitGroup
}

// New creates and starts a Controller. Config is copied and safe defaults are
// applied. Use Config.Validate before New when strict startup validation is
// required. The returned Controller owns all goroutines and opened transports.
func New(cfg Config) *Controller {
	if cfg.OperationTimeout <= 0 {
		cfg.OperationTimeout = defaultOperationTimeout
	}
	if cfg.Artwork == nil {
		cfg.Artwork = NewArtworkCache(ArtworkCacheBytes)
	}
	parent := cfg.ParentContext
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	c := &Controller{cfg: cfg, ctx: ctx, cancel: cancel, queue: make(chan message, actorQueueSize), callbacks: make(chan playback.MonitorEvent, callbackQueueSize), done: make(chan struct{}), stopped: make(chan struct{})}
	go c.run()
	c.goOwned(c.forwardCallbacks)
	if cfg.Discovery != nil {
		updates, unsubscribe := cfg.Discovery.Subscribe(1)
		if unsubscribe == nil {
			unsubscribe = func() {}
		}
		cfg.Discovery.Start(ctx)
		c.goOwned(func() {
			defer unsubscribe()
			for {
				select {
				case <-ctx.Done():
					return
				case devices, ok := <-updates:
					if !ok {
						return
					}
					_ = c.enqueueInternal(message{fn: func(s *actorState) { s.setDevices(devices) }})
				}
			}
		})
	}
	go func() {
		<-c.done
		c.lifecycle.Wait()
		close(c.stopped)
	}()
	return c
}

func (c *Controller) goOwned(fn func()) {
	c.lifecycle.Go(fn)
}

func (c *Controller) run() {
	defer close(c.done)
	s := &actorState{controller: c, policy: DefaultPolicy(), state: PlaybackStateStopped, volume: 100}
	for {
		select {
		case <-c.ctx.Done():
			if s.pending != nil {
				s.pending.cancel(playback.TerminalShutdown)
			} else if s.active != nil {
				s.active.cancel(playback.TerminalShutdown)
				ctx, cancel := context.WithTimeout(context.Background(), c.cfg.OperationTimeout)
				_ = teardownSession(ctx, s.active, c.cfg.MediaServer, c.cfg.OperationTimeout, c.cfg.Logger)
				cancel()
			}
			return
		case msg := <-c.queue:
			if msg.call == nil || msg.call.state.CompareAndSwap(actorCallPending, actorCallRunning) {
				if msg.accepted != nil {
					msg.accepted()
					msg.accepted = nil
				}
				msg.fn(s)
				if s.takePark(msg) {
					s.runParked()
					continue
				}
			}
			if msg.done != nil {
				close(msg.done)
			}
			s.runParked()
		}
	}
}

// maxParked bounds the commands waiting for a mutation; more fail busy.
const maxParked = 16

// park defers the command being handled until the running mutation ends;
// start marks it a play. It reports false when too many wait already; the
// caller then fails busy.
func (s *actorState) park(start bool) bool {
	if len(s.parked) >= maxParked {
		return false
	}
	s.parkCurrent, s.parkStart = true, start
	return true
}

// dropParked answers the parked commands match picks canceled: a stop or a
// newer start replaced them. Commands whose caller gave up are just dropped.
func (s *actorState) dropParked(match func(message) bool) {
	kept := s.parked[:0]
	for _, msg := range s.parked {
		if msg.cancel == nil || !match(msg) {
			kept = append(kept, msg)
			continue
		}
		if msg.call == nil || msg.call.state.CompareAndSwap(actorCallPending, actorCallRunning) {
			msg.cancel(s.revision)
		}
		if msg.done != nil {
			close(msg.done)
		}
	}
	clear(s.parked[len(kept):])
	s.parked = kept
}

// takePark parks msg when its handler asked to. Its caller may cancel it
// meanwhile, as before it first ran.
func (s *actorState) takePark(msg message) bool {
	if !s.parkCurrent {
		return false
	}
	msg.start = s.parkStart
	s.parkCurrent, s.parkStart = false, false
	if msg.call != nil {
		msg.call.state.Store(actorCallPending)
	}
	s.parked = append(s.parked, msg)
	return true
}

// runParked replays parked commands in order while no mutation runs. A
// command that starts one holds the rest back until it ends.
func (s *actorState) runParked() {
	for !s.mutation && !s.cleanup && len(s.parked) > 0 {
		msg := s.parked[0]
		s.parked = s.parked[1:]
		if msg.call != nil && !msg.call.state.CompareAndSwap(actorCallPending, actorCallRunning) {
			continue // its caller gave up
		}
		s.replaying = true
		msg.fn(s)
		s.replaying = false
		if s.parkCurrent {
			// Still busy: keep its place at the front.
			s.parkCurrent, s.parkStart = false, false
			if msg.call != nil {
				msg.call.state.Store(actorCallPending)
			}
			s.parked = append([]message{msg}, s.parked...)
			return
		}
		if msg.done != nil {
			close(msg.done)
		}
	}
}

// busy parks the command being handled while a mutation runs; it reports
// whether the command must stop here (parked, or failed when too many wait).
func (s *actorState) busy(requestID string, response chan<- Result) bool {
	if !s.mutation && !s.cleanup {
		return false
	}
	if !s.park(false) {
		response <- fail(requestID, s.revision, ErrBusy)
	}
	return true
}

func (c *Controller) forwardCallbacks() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case event := <-c.callbacks:
			select {
			case <-c.ctx.Done():
				return
			case c.queue <- message{fn: func(s *actorState) { s.monitor(event) }}:
			}
		}
	}
}

// Done is closed after shutdown completes and every controller-owned goroutine
// exits. It is safe to call before or after Close.
func (c *Controller) Done() <-chan struct{} { return c.stopped }

// Shutdown requests idempotent shutdown and waits for owned transports and
// goroutines. The wait honors ctx; shutdown continues if ctx expires.
func (c *Controller) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidOperation
	}
	c.closeOnce.Do(func() { c.cancel(playback.TerminalShutdown) })
	select {
	case <-c.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close shuts down the Controller and waits without a deadline. It is safe to
// call concurrently and more than once. Prefer Shutdown when blocking must be
// bounded.
func (c *Controller) Close() {
	_ = c.Shutdown(context.Background())
}

func (c *Controller) enqueue(msg message) error {
	select {
	case <-c.ctx.Done():
		return ErrClosed
	default:
	}
	select {
	case c.queue <- msg:
		return nil
	default:
		return ErrBusy
	}
}

func (c *Controller) enqueueInternal(msg message) error {
	select {
	case <-c.ctx.Done():
		return ErrClosed
	case c.queue <- msg:
		return nil
	}
}

// Snapshot returns a detached state projection. It returns context errors,
// ErrBusy when the actor queue is saturated, or ErrClosed after shutdown.
func (c *Controller) Snapshot(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		return Snapshot{}, ErrInvalidOperation
	}
	var snapshot Snapshot
	// A read is no command: it must not fire a WithAccepted hook.
	_, err := c.callActor(ctx, nil, func(s *actorState) { snapshot = s.snapshot() })
	if err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

// callActor lets either cancellation or actor execution claim the call. Once
// execution starts, the caller waits for its single outcome instead of racing.
func (c *Controller) callActor(ctx context.Context, accepted func(), fn func(*actorState)) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var revision uint64
	done := make(chan struct{})
	call := &actorCall{}
	err := c.enqueue(message{done: done, call: call, accepted: accepted, fn: func(s *actorState) {
		revision = s.revision
		fn(s)
	}})
	if err != nil {
		return 0, err
	}
	select {
	case <-done:
		return revision, nil
	case <-ctx.Done():
		if call.state.CompareAndSwap(actorCallPending, actorCallCanceled) {
			return 0, ctx.Err()
		}
		select {
		case <-done:
			return revision, nil
		case <-c.done:
			select {
			case <-done:
				return revision, nil
			default:
				return 0, ErrClosed
			}
		}
	case <-c.done:
		select {
		case <-done:
			return revision, nil
		default:
			return 0, ErrClosed
		}
	}
}

// callResult prevents a canceled queued command from starting. Once the actor
// accepts the command, its single committed outcome wins the cancellation race.
func (c *Controller) callResult(ctx context.Context, requestID string, fn func(*actorState, chan<- Result)) Result {
	if err := ctx.Err(); err != nil {
		return fail(requestID, 0, err)
	}
	response := make(chan Result, 1)
	call := &actorCall{}
	cancel := func(revision uint64) { response <- fail(requestID, revision, context.Canceled) }
	if err := c.enqueue(message{call: call, accepted: AcceptedFunc(ctx), cancel: cancel, fn: func(s *actorState) { fn(s, response) }}); err != nil {
		return fail(requestID, 0, err)
	}
	select {
	case result := <-response:
		return result
	case <-ctx.Done():
		if call.state.CompareAndSwap(actorCallPending, actorCallCanceled) {
			return fail(requestID, 0, ctx.Err())
		}
		select {
		case result := <-response:
			return result
		case <-c.stopped:
			select {
			case result := <-response:
				return result
			default:
				return fail(requestID, 0, ErrClosed)
			}
		}
	case <-c.stopped:
		select {
		case result := <-response:
			return result
		default:
			return fail(requestID, 0, ErrClosed)
		}
	}
}

func (s *actorState) snapshot() Snapshot {
	result := Snapshot{
		Revision: s.revision, Devices: slices.Clone(s.devices), SelectedDeviceID: s.selectedID,
		SelectedMedia: s.media.Name, SelectedSubtitle: s.subtitle.Name, Transcode: s.transcode,
		Generation: s.generation, PlaybackState: s.state, Position: s.position, Duration: s.duration,
		Volume: s.volume, Muted: s.muted, ArtworkID: s.artworkID, Policy: s.policy,
		LastError: s.lastError, TerminalReason: s.terminal,
	}
	if s.levelSession != "" && (s.active == nil || s.active.target.ID != s.levelSession) {
		result.Muted = false
	}
	result.SelectedMediaID, result.SelectedLive = MediaID{RootID: s.media.RootID, ID: s.media.ID}, s.media.Live != nil
	result.SelectedAudioTrack = s.audioTrack
	for _, track := range s.audioTracks {
		result.AudioTracks = append(result.AudioTracks, AudioTrack{Number: track.Number, Label: track.Label(), Default: track.Default})
	}
	if s.active != nil {
		result.HasSession, result.ActiveDeviceID, result.ActiveMediaName, result.MediaType = true, s.active.target.ID, s.active.media.Name, s.active.kind
		result.ActiveMediaID, result.ActiveLive = MediaID{RootID: s.active.media.RootID, ID: s.active.media.ID}, s.active.media.Live != nil
		if result.ActiveLive {
			result.StreamTitle = s.streamTitle
		}
	}
	if s.queue != nil {
		current, _ := s.queue.Current()
		for _, item := range s.queue.Items() {
			active := s.active != nil && item.ID() == s.active.itemID
			result.Queue = append(result.Queue, QueueItem{ID: item.ID(), Name: item.BaseName(), Parent: item.ParentFolder(), MediaKind: item.MediaKind(), IsSelected: item.ID() == current.ID(), IsActive: active})
		}
	}
	return result
}

func (s *actorState) setDevices(devices []playback.Device) {
	if slices.Equal(s.devices, devices) {
		return
	}
	s.devices = slices.Clone(devices)
	if s.selectedID != "" && !slices.ContainsFunc(devices, func(device playback.Device) bool { return device.ID == s.selectedID }) {
		s.selectedID = ""
		s.commit()
		return
	}
	s.commit()
}

func (s *actorState) commit() { s.revision++ }

func (s *actorState) check(m Mutation) Result {
	// A parked command was checked when it came; the wait moved the revision.
	if !s.replaying && m.ExpectedRevision != nil && *m.ExpectedRevision != s.revision {
		return fail(m.RequestID, s.revision, ErrConflict)
	}
	return Result{RequestID: m.RequestID, Revision: s.revision}
}

func fail(requestID string, revision uint64, err error) Result {
	code, message := ErrorCodeOf(err), "operation failed"
	switch {
	case code == CodeBusy:
		message = "operation busy"
	case code == CodeConflict:
		message = "state changed"
	case code == CodeNotFound:
		message = "not found"
	case code == CodeNoDevice:
		message = "select a device"
	case code == CodeNoMedia:
		message = "select media"
	case code == CodeNoSession:
		message = "nothing playing"
	case code == CodeAudioOnly:
		message = "device supports audio only"
	case code == CodeQueueLimit:
		message = "queue too large"
	case code == CodePairingRequired:
		message = "pair with this AirPlay device first"
	case errors.Is(err, playback.ErrNotAccepted):
		message = "accept the AirPlay request on the device, then try again"
	case errors.Is(err, playback.ErrAirPlayCannotFetch):
		message = "device could not load the media; check that a firewall is not blocking go2tv"
	case errors.Is(err, playback.ErrAirPlayPTPPorts):
		message = "speaker needs UDP ports 319 and 320, which go2tv could not open; quit apps that use them (shairport-sync, OwnTone) or see the README"
	case errors.Is(err, playback.ErrAirPlayNoPTPReply):
		message = "speaker did not answer PTP timing; check that a firewall allows UDP ports 319 and 320"
	case errors.Is(err, playback.ErrAirPlaySetupRefused):
		message = "device refused the AirPlay session; it may not support this kind of stream, such as video on a speaker"
	case errors.Is(err, playback.ErrNotMedia):
		message = "not a playable media file"
	case code == CodeUnsupported && errors.Is(err, playback.ErrFFmpegRequired):
		message = "FFmpeg is needed to play this media on this device"
	case code == CodeUnsupported:
		message = "not supported by this device"
	case code == CodeUnplayable:
		message = "device could not play this media"
	case errors.Is(err, ErrSeekUnsupported), errors.Is(err, playback.ErrSeekUnsupported):
		message = "seek unsupported"
	case errors.Is(err, playback.ErrSeekNegative), errors.Is(err, playback.ErrSeekPastDuration):
		message = "invalid seek position"
	case code == CodeInvalid:
		message = "invalid request"
	case code == CodeClosed:
		message = "controller closed"
	case code == CodeCanceled:
		message = "operation canceled"
	case code == CodeDeadline:
		message = "operation deadline exceeded"
	}
	return Result{RequestID: requestID, Revision: revision, Code: code, Message: message}
}

func (c *Controller) mutate(ctx context.Context, mutation Mutation, fn func(*actorState) Result) Result {
	if ctx == nil {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	result := Result{RequestID: mutation.RequestID}
	revision, err := c.callActor(ctx, AcceptedFunc(ctx), func(s *actorState) { result = fn(s) })
	if err != nil {
		return fail(mutation.RequestID, revision, err)
	}
	return result
}

// SelectDevice selects a currently discovered device by opaque ID.
func (c *Controller) SelectDevice(ctx context.Context, mutation Mutation, id string) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		if !slices.ContainsFunc(s.devices, func(device playback.Device) bool { return device.ID == id }) {
			return fail(mutation.RequestID, s.revision, ErrNotFound)
		}
		s.selectedID = id
		transcode := s.transcode
		s.syncAudioTranscode()
		s.commit()
		if s.transcode != transcode {
			s.reconcileGapless()
		}
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// SelectMedia validates, copies, and selects an in-process media reference.
func (c *Controller) SelectMedia(ctx context.Context, mutation Mutation, media MediaRef) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		if !media.valid() {
			return fail(mutation.RequestID, s.revision, ErrInvalidOperation)
		}
		staged := s.nextGapless()
		s.selectMedia(cloneMediaRef(media))
		s.mediaQueueID = ""
		s.artworkID = ""
		s.commit()
		if !sameGaplessCandidate(staged, s.nextGapless()) {
			s.reconcileGapless()
		}
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// setSelectedMedia keeps explicit captions scoped to their selected media.
// A subtitle picked before the first media selection attaches to that media.
func (s *actorState) setSelectedMedia(media MediaRef) {
	changed := !sameMediaPath(s.media, media)
	if s.media.valid() && changed {
		if choice := s.runningChoice(s.media); choice != nil {
			choice.subtitle, choice.audioTrack = s.subtitle, s.audioOverride()
		}
		s.subtitle = SubtitleRef{}
	}
	s.media = media
	if changed {
		s.probeAudioTracks()
	}
}

// runningChoice is the choice for media while it loads or plays, else nil.
func (s *actorState) runningChoice(media MediaRef) *mediaChoice {
	if s.pending != nil && s.pending.choice != nil && sameMediaPath(s.pending.choice.media, media) {
		return s.pending.choice
	}
	if s.active != nil && s.active.choice != nil && sameMediaPath(s.active.choice.media, media) {
		return s.active.choice
	}
	return nil
}

// selectMedia is setSelectedMedia, but going back to what loads or plays brings
// back the captions and audio track chosen for it.
func (s *actorState) selectMedia(media MediaRef) {
	s.restoreSelection(media, s.runningChoice(media))
}

// restoreSelection selects media with choice, nil for none. While that media is
// still selected, its current captions and audio track stay.
func (s *actorState) restoreSelection(media MediaRef, choice *mediaChoice) {
	changed := !sameMediaPath(s.media, media)
	s.setSelectedMedia(media)
	if changed && choice != nil {
		s.subtitle, s.audioTrack = choice.subtitle, choice.audioTrack
		s.syncAudioTranscode()
	}
}

// probeAudioTracks replaces the audio choices with the selected video's
// streams. A later selection supersedes an unfinished probe.
func (s *actorState) probeAudioTracks() {
	s.audioTracks, s.audioTrack = nil, 0
	if s.audioTranscode {
		s.transcode, s.audioTranscode = false, false
	}
	s.audioProbe++
	c, media, probe := s.controller, s.media, s.audioProbe
	if c == nil || c.cfg.AudioTracksProbe == nil || media.Live != nil || media.OpenDirect == nil || media.Kind != mediamodel.MediaKindVideo {
		return
	}
	c.goOwned(func() {
		ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
		defer cancel()
		tracks, err := c.cfg.AudioTracksProbe(ctx, media.OpenDirect)
		// A single stream offers no choice.
		if err != nil || len(tracks) < 2 {
			return
		}
		_ = c.enqueueInternal(message{fn: func(s *actorState) {
			if s.audioProbe != probe {
				return
			}
			s.audioTracks = tracks
			s.commit()
		}})
	})
}

// audioOverride is the track to re-stream, or zero for the source default.
func (s *actorState) audioOverride() int {
	if s.audioTracks == nil {
		// Only restoreSelection sets a track before the probe ends: an override.
		return s.audioTrack
	}
	return utils.AudioTrackOverride(s.audioTracks, s.audioTrack)
}

// syncAudioTranscode turns Transcode on while another audio track is chosen,
// which needs FFmpeg, and undoes that otherwise. The AirPlay server plays any
// track without it, and would re-encode the video too.
func (s *actorState) syncAudioTranscode() {
	switch needed := s.audioOverride() > 0 && !s.airplaySelected(); {
	case needed && !s.transcode:
		s.transcode, s.audioTranscode = true, true
	case !needed && s.audioTranscode:
		s.transcode, s.audioTranscode = false, false
	}
}

func (s *actorState) airplaySelected() bool {
	return slices.ContainsFunc(s.devices, func(device playback.Device) bool {
		return device.ID == s.selectedID && device.Protocol == protocolAirPlay
	})
}

// SelectAudioTrack chooses a one-based audio Number of the selected media for
// its next load. Zero restores the source default.
func (c *Controller) SelectAudioTrack(ctx context.Context, mutation Mutation, track int) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		if track < 0 || track > len(s.audioTracks) {
			return fail(mutation.RequestID, s.revision, ErrInvalidAudioTrack)
		}
		s.audioTrack = track
		s.syncAudioTranscode()
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

func cloneMediaRef(media MediaRef) MediaRef {
	if media.artwork == nil {
		return media
	}
	artwork := *media.artwork
	artwork.Data = bytes.Clone(media.artwork.Data)
	media.artwork = &artwork
	return media
}

// SelectSubtitle selects a subtitle reference. The zero reference clears it.
func (c *Controller) SelectSubtitle(ctx context.Context, mutation Mutation, subtitle SubtitleRef) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		if subtitle.Validate() != nil {
			return fail(mutation.RequestID, s.revision, ErrInvalidOperation)
		}
		s.subtitle = subtitle
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// SetTranscode controls transcoding for subsequent loads. Turning it off
// returns to the source's default audio track, except for AirPlay, which plays
// any track without it.
func (c *Controller) SetTranscode(ctx context.Context, mutation Mutation, enabled bool) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		s.transcode, s.audioTranscode = enabled, false
		if !enabled && !s.airplaySelected() {
			s.audioTrack = 0
		}
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// AddQueueItem validates Media, then returns the existing absolute-path match
// or appends a copied item.
func (c *Controller) AddQueueItem(ctx context.Context, request QueueAddRequest) QueueAddResult {
	var itemID string
	result := c.mutate(ctx, request.Mutation, func(s *actorState) Result {
		if result := s.check(request.Mutation); !result.OK() {
			return result
		}
		if !request.Media.valid() {
			return fail(request.RequestID, s.revision, ErrInvalidOperation)
		}
		if item, ok := s.queueItemByMedia(request.Media); ok {
			itemID = item.ID()
			if request.Select {
				staged := s.nextGapless()
				s.selectQueueMedia(item, request.Media)
				s.commit()
				if !sameGaplessCandidate(staged, s.nextGapless()) {
					s.reconcileGapless()
				}
			}
			return Result{RequestID: request.RequestID, Revision: s.revision}
		}
		if s.queue != nil && s.queue.Len() >= MaxQueueItems {
			return fail(request.RequestID, s.revision, ErrQueueLimit)
		}
		item, ok := mediamodel.NewQueueReference(request.Media.Name, request.Media.Parent, request.Media.Kind)
		if !ok {
			return fail(request.RequestID, s.revision, ErrInvalidOperation)
		}
		s.appendQueueItem(item, request.Media, request.Select)
		itemID = item.ID()
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: request.RequestID, Revision: s.revision}
	})
	return QueueAddResult{Result: result, ItemID: itemID}
}

// AddQueueItems validates every item, then appends the batch in request order
// with one commit, skipping already-queued paths and dropping the remainder
// once the queue reaches MaxQueueItems. A batch with no room for any item
// fails with ErrQueueLimit.
func (c *Controller) AddQueueItems(ctx context.Context, request QueueAddManyRequest) QueueAddManyResult {
	var added, duplicates, dropped int
	result := c.mutate(ctx, request.Mutation, func(s *actorState) Result {
		if result := s.check(request.Mutation); !result.OK() {
			return result
		}
		if len(request.Items) == 0 {
			return fail(request.RequestID, s.revision, ErrInvalidOperation)
		}
		items := make([]mediamodel.QueueItem, 0, len(request.Items))
		for _, media := range request.Items {
			if !media.valid() {
				return fail(request.RequestID, s.revision, ErrInvalidOperation)
			}
			item, ok := mediamodel.NewQueueReference(media.Name, media.Parent, media.Kind)
			if !ok {
				return fail(request.RequestID, s.revision, ErrInvalidOperation)
			}
			items = append(items, item)
		}
		for index, media := range request.Items {
			if _, ok := s.queueItemByMedia(media); ok {
				duplicates++
				continue
			}
			if s.queue != nil && s.queue.Len() >= MaxQueueItems {
				dropped++
				continue
			}
			s.appendQueueItem(items[index], media, false)
			added++
		}
		if added == 0 && dropped > 0 {
			return fail(request.RequestID, s.revision, ErrQueueLimit)
		}
		if added > 0 {
			s.commit()
			s.reconcileGapless()
		}
		return Result{RequestID: request.RequestID, Revision: s.revision}
	})
	return QueueAddManyResult{Result: result, Added: added, Duplicates: duplicates, Dropped: dropped}
}

func (s *actorState) queueItemByMedia(media MediaRef) (mediamodel.QueueItem, bool) {
	if s.queue == nil {
		return mediamodel.QueueItem{}, false
	}
	for _, item := range s.queue.Items() {
		if queued, ok := s.queueRefs[item.ID()]; ok && sameMediaPath(queued, media) {
			return item, true
		}
	}
	return mediamodel.QueueItem{}, false
}

func sameMediaPath(a, b MediaRef) bool {
	if filepath.IsAbs(a.AbsolutePath) && filepath.IsAbs(b.AbsolutePath) {
		left, right := filepath.Clean(a.AbsolutePath), filepath.Clean(b.AbsolutePath)
		if runtime.GOOS == "windows" {
			return strings.EqualFold(left, right)
		}
		return left == right
	}
	return a.RootID == b.RootID && a.ID == b.ID
}

func (s *actorState) selectQueueMedia(item mediamodel.QueueItem, media MediaRef) {
	s.queue.SetCurrentIndex(queueIndex(s.queue, item.ID()))
	if queued, ok := s.queueRefs[item.ID()]; ok && queued.artworkAttempted {
		media.LoadArtwork = nil
		media.artwork = queued.artwork
		media.artworkAttempted = true
	}
	media = cloneMediaRef(media)
	s.queueRefs[item.ID()] = media
	s.selectMedia(media)
	s.mediaQueueID = item.ID()
	s.artworkID = ""
}

func (s *actorState) appendQueueItem(item mediamodel.QueueItem, media MediaRef, selectItem bool) {
	media = cloneMediaRef(media)
	items, current := []mediamodel.QueueItem{item}, -1
	if s.queue != nil {
		items = append(s.queue.Items(), item)
		current = s.queue.CurrentIndex()
	}
	if selectItem {
		current = len(items) - 1
	}
	s.queue = mediamodel.NewQueue(items, current)
	if s.queueRefs == nil {
		s.queueRefs = make(map[string]MediaRef)
	}
	s.queueRefs[item.ID()] = media
	if selectItem {
		s.selectMedia(media)
		s.mediaQueueID = item.ID()
		s.artworkID = ""
	}
}

// ClearQueue removes queued items. An active queued item is retained until its
// session ends so snapshots and autoplay retain a valid identity.
func (c *Controller) ClearQueue(ctx context.Context, mutation Mutation) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		if s.active != nil {
			if index := queueIndex(s.queue, s.active.itemID); index >= 0 {
				item, _ := s.queue.Item(index)
				s.queue = mediamodel.NewQueue([]mediamodel.QueueItem{item}, 0)
				s.queueRefs = map[string]MediaRef{item.ID(): s.active.media}
				s.restoreSelection(s.active.media, s.active.choice)
				s.mediaQueueID = item.ID()
				s.artworkID = mediaArtworkID(s.active.media)
				s.commit()
				s.reconcileGapless()
				return Result{RequestID: mutation.RequestID, Revision: s.revision}
			}
		}
		s.queue = nil
		s.queueRefs = nil
		if s.mediaQueueID != "" {
			s.setSelectedMedia(MediaRef{})
			s.mediaQueueID = ""
			s.artworkID = ""
		}
		s.position, s.duration = 0, 0
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// SelectQueueItem selects an existing item by its opaque queue ID.
func (c *Controller) SelectQueueItem(ctx context.Context, mutation Mutation, id string) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		index := queueIndex(s.queue, id)
		media, ok := s.queueRefs[id]
		if index < 0 || !ok {
			return fail(mutation.RequestID, s.revision, ErrNotFound)
		}
		s.queue.SetCurrentIndex(index)
		s.selectMedia(media)
		s.mediaQueueID = id
		s.artworkID = ""
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// RemoveQueueItem removes an inactive item. The selected item may only be
// removed while playback is stopped; doing so clears the player selection.
func (c *Controller) RemoveQueueItem(ctx context.Context, mutation Mutation, id string) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		index := queueIndex(s.queue, id)
		if index < 0 {
			return fail(mutation.RequestID, s.revision, ErrNotFound)
		}
		selected, _ := s.queue.Current()
		selectedItem := selected.ID() == id
		activeItem := s.active != nil && s.active.itemID == id
		if activeItem || selectedItem && s.state != PlaybackStateStopped {
			return fail(mutation.RequestID, s.revision, ErrInvalidOperation)
		}
		s.queue.Remove(index)
		delete(s.queueRefs, id)
		if selectedItem || s.mediaQueueID == id {
			s.setSelectedMedia(MediaRef{})
			s.mediaQueueID = ""
			s.artworkID = ""
			s.position, s.duration = 0, 0
		}
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// MoveQueueItem moves an item by delta.
func (c *Controller) MoveQueueItem(ctx context.Context, mutation Mutation, id string, delta int) Result {
	return c.mutate(ctx, mutation, func(s *actorState) Result {
		if result := s.check(mutation); !result.OK() {
			return result
		}
		index := queueIndex(s.queue, id)
		if index < 0 {
			return fail(mutation.RequestID, s.revision, ErrNotFound)
		}
		if delta == 0 || s.queue.Move(index, delta) == index {
			return fail(mutation.RequestID, s.revision, ErrInvalidOperation)
		}
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: mutation.RequestID, Revision: s.revision}
	})
}

// SetPolicy validates and atomically replaces the playback policy.
func (c *Controller) SetPolicy(ctx context.Context, request PolicyRequest) Result {
	return c.mutate(ctx, request.Mutation, func(s *actorState) Result {
		if result := s.check(request.Mutation); !result.OK() {
			return result
		}
		p := request.Policy
		if p.Validate() != nil {
			return fail(request.RequestID, s.revision, ErrInvalidPolicy)
		}
		restartImageTimer := s.policy.AutoPlayNext != p.AutoPlayNext || s.policy.ImageDurationSeconds != p.ImageDurationSeconds
		if p.GaplessEnabled && !s.policy.GaplessEnabled {
			// Re-enabling is an explicit retry of renderers disabled after failures.
			s.gaplessUnsupported, s.gaplessStrikes = nil, nil
		}
		s.policy = p
		if restartImageTimer {
			s.syncImageTimer()
		}
		s.commit()
		s.reconcileGapless()
		return Result{RequestID: request.RequestID, Revision: s.revision}
	})
}

func queueIndex(queue *mediamodel.Queue, id string) int {
	if queue == nil {
		return -1
	}
	return slices.IndexFunc(queue.Items(), func(item mediamodel.QueueItem) bool { return item.ID() == id })
}

// gaplessUnsupportedURI is the AVTransport GetMediaInfo NextURI value a renderer
// reports when it does not track a staged next URI (no SetNextAVTransportURI
// support). Observing it disqualifies the renderer from gapless queueing.
const gaplessUnsupportedURI = "NOT_IMPLEMENTED"

// nextGapless is what the running session should stage, nil for nothing.
func (s *actorState) nextGapless() *gaplessCandidate {
	if s.active == nil {
		return nil
	}
	return s.desiredGapless(s.active.itemID, s.active.target)
}

func (s *actorState) desiredGapless(itemID string, target playback.Device) *gaplessCandidate {
	if !s.policy.GaplessEnabled || s.gaplessUnsupported[target.ID] {
		return nil
	}
	return s.autoplayCandidate(itemID, target)
}

// autoplayCandidate is the item autoplay wants after itemID on a DLNA
// renderer, staged or not.
func (s *actorState) autoplayCandidate(itemID string, target playback.Device) *gaplessCandidate {
	if !s.policy.AutoPlayNext || target.Protocol != "DLNA" || s.queue == nil {
		return nil
	}
	index := queueIndex(s.queue, itemID)
	if index < 0 {
		return nil
	}
	queue := s.queue.Clone()
	queue.SetCurrentIndex(index)
	next := queue.AdjacentIndex(1, s.policy.AutoPlaySameType, true)
	if next < 0 {
		return nil
	}
	item, ok := queue.Item(next)
	if !ok || audioOnlyRefuses(target, item.MediaKind()) {
		return nil
	}
	media, ok := s.queueRefs[item.ID()]
	if !ok {
		return nil
	}
	subtitle, audioTrack := s.subtitle, s.audioOverride()
	transcode := s.transcode || audioTrack > 0
	if !sameMediaPath(s.media, media) {
		// Transcode turned on for the selected media's track is not meant for
		// this item either.
		subtitle, audioTrack, transcode = SubtitleRef{}, 0, s.transcode && !s.audioTranscode
	}
	candidate := &gaplessCandidate{item: item, media: media, subtitle: subtitle, audioTrack: audioTrack, transcode: transcode}
	if transcode {
		candidate.torrentSource = automaticTorrentSource(media, subtitle, !s.policy.DisableTorrentSubtitles)
	}
	return candidate
}

// automaticTorrentSource is the source of media's automatic torrent captions,
// nil for none. A chosen subtitle replaces them.
func automaticTorrentSource(media MediaRef, subtitle SubtitleRef, enabled bool) mediasource.Source {
	if !enabled || subtitle.valid() {
		return nil
	}
	switch strings.ToLower(media.extension()) {
	case ".mkv", ".webm":
		return media.TorrentSource
	}
	return nil
}

func gaplessMatches(candidate *gaplessCandidate, queued *gaplessSession) bool {
	if candidate == nil || queued == nil {
		return candidate == nil && queued == nil
	}
	return candidate.item.ID() == queued.itemID && candidate.transcode == queued.transcode && candidate.audioTrack == queued.server.AudioTrack && candidate.subtitle.ID == queued.subtitle.ID &&
		(candidate.torrentSource != nil) == (queued.server.TorrentSource != nil)
}

func sameGaplessCandidate(a, b *gaplessCandidate) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.item.ID() == b.item.ID() && a.transcode == b.transcode && a.audioTrack == b.audioTrack && a.subtitle.ID == b.subtitle.ID &&
		(a.torrentSource != nil) == (b.torrentSource != nil)
}

func (s *actorState) selectedDevice() (playback.Device, bool) {
	for _, device := range s.devices {
		if device.ID == s.selectedID {
			return device, true
		}
	}
	return playback.Device{}, false
}

func mediaMIME(media MediaRef, kind mediamodel.MediaKind) string {
	if strings.TrimSpace(media.MIMEType) != "" {
		return media.MIMEType
	}
	switch kind {
	case mediamodel.MediaKindAudio:
		return "audio/*"
	case mediamodel.MediaKindVideo:
		return "video/*"
	case mediamodel.MediaKindImage:
		return "image/*"
	default:
		return "application/octet-stream"
	}
}

func mediaArtworkID(media MediaRef) string {
	if media.artwork == nil {
		return ""
	}
	return media.artwork.ID
}

type mediaArtworkResult struct {
	asset *metadata.ArtworkAsset
	err   error
}

func resolveMediaArtwork(ctx context.Context, media MediaRef) MediaRef {
	if media.artworkAttempted || media.LoadArtwork == nil {
		return media
	}
	loader := media.LoadArtwork
	media.LoadArtwork = nil
	media.artworkAttempted = true
	resolveCtx, cancel := context.WithTimeout(ctx, artworkTimeout)
	defer cancel()
	result := make(chan mediaArtworkResult, 1)
	go func() {
		asset, err := loader(resolveCtx)
		result <- mediaArtworkResult{asset: asset, err: err}
	}()
	select {
	case <-resolveCtx.Done():
		return media
	case resolved := <-result:
		if resolved.err != nil || resolved.asset == nil {
			return media
		}
		artwork := *resolved.asset
		artwork.Data = bytes.Clone(resolved.asset.Data)
		media.artwork = &artwork
		return media
	}
}

func (c *Controller) rememberPreparedMedia(itemID string, media MediaRef) {
	media = cloneMediaRef(media)
	_ = c.enqueueInternal(message{fn: func(s *actorState) {
		if queued, ok := s.queueRefs[itemID]; ok && sameMediaPath(queued, media) {
			s.queueRefs[itemID] = cloneMediaRef(media)
		}
		if s.mediaQueueID == itemID || s.mediaQueueID == "" && s.media.valid() && sameMediaPath(s.media, media) {
			s.setSelectedMedia(cloneMediaRef(media))
		}
	}})
}

func (c *Controller) attachArtwork(ctx context.Context, itemID string, media *MediaRef, load *playback.LoadRequest, routeIDs *[]string) {
	if media == nil || load == nil {
		return
	}
	artworkCtx, cancel := context.WithTimeout(ctx, artworkTimeout)
	defer cancel()
	if !media.artworkAttempted && media.LoadArtwork != nil {
		*media = resolveMediaArtwork(artworkCtx, *media)
		c.rememberPreparedMedia(itemID, *media)
	}
	if media.artwork == nil {
		return
	}
	load.ArtworkData = bytes.Clone(media.artwork.Data)
	route, err := c.cfg.MediaServer.Add(artworkCtx, playback.RouteRequest{MediaType: media.artwork.MIMEType, Contents: load.ArtworkData})
	if err != nil || strings.TrimSpace(route.URL) == "" {
		return
	}
	load.Metadata.Artwork = &metadata.Artwork{URL: route.URL, MIMEType: media.artwork.MIMEType, Width: media.artwork.Width, Height: media.artwork.Height}
	if route.ID != "" {
		*routeIDs = append(*routeIDs, route.ID)
	}
}

func (s *actorState) choosePlay(request PlayRequest) (playback.Device, mediamodel.QueueItem, MediaRef, error) {
	target, ok := s.selectedDevice()
	if request.target != nil {
		target, ok = *request.target, true
	}
	if !ok {
		return target, mediamodel.QueueItem{}, MediaRef{}, ErrNoDevice
	}
	var item mediamodel.QueueItem
	var resolved MediaRef
	if request.media != nil {
		if !request.media.valid() {
			return target, item, MediaRef{}, ErrNoMedia
		}
		resolved = *request.media
		item, ok = mediamodel.NewQueueReference(resolved.Name, resolved.Parent, resolved.Kind)
		if !ok {
			return target, item, MediaRef{}, ErrNoMedia
		}
	} else if request.QueueItemID != "" {
		index := queueIndex(s.queue, request.QueueItemID)
		if index < 0 {
			return target, item, MediaRef{}, ErrNotFound
		}
		item, _ = s.queue.Item(index)
	} else if s.mediaQueueID != "" {
		index := queueIndex(s.queue, s.mediaQueueID)
		if index < 0 {
			return target, item, MediaRef{}, ErrNotFound
		}
		item, _ = s.queue.Item(index)
	} else if s.media.valid() {
		item, _ = mediamodel.NewQueueReference(s.media.Name, s.media.Parent, s.media.Kind)
	} else if s.queue != nil {
		item, ok = s.queue.Current()
		if !ok {
			return target, item, MediaRef{}, ErrNoMedia
		}
	} else {
		return target, item, MediaRef{}, ErrNoMedia
	}
	if audioOnlyRefuses(target, item.MediaKind()) {
		return target, item, MediaRef{}, ErrAudioOnly
	}
	if request.media != nil {
		return target, item, resolved, nil
	}
	media, ok := s.queueRefs[item.ID()]
	if request.QueueItemID == "" && s.mediaQueueID == "" && s.media.valid() {
		media, ok = s.media, true
	}
	if !ok {
		return target, item, MediaRef{}, ErrNoMedia
	}
	return target, item, media, nil
}

// Play loads and starts the requested or selected media. Controller owns the
// opened transport until replacement, stop, failure, or shutdown.
func (c *Controller) Play(ctx context.Context, request PlayRequest) Result {
	return c.play(ctx, request)
}

// PlayMedia selects and starts media without adding it to the queue. Live
// streams use it: they never end, so queue traversal never needs them.
func (c *Controller) PlayMedia(ctx context.Context, mutation Mutation, media MediaRef) Result {
	media = cloneMediaRef(media)
	return c.play(ctx, PlayRequest{Mutation: mutation, media: &media})
}

// QueueAndPlay atomically adds or reuses, selects, and starts media.
func (c *Controller) QueueAndPlay(ctx context.Context, mutation Mutation, media MediaRef) Result {
	media = cloneMediaRef(media)
	return c.play(ctx, PlayRequest{Mutation: mutation, media: &media, queueMedia: true})
}

func (c *Controller) play(ctx context.Context, request PlayRequest) Result {
	if ctx == nil {
		return fail(request.RequestID, 0, ErrInvalidOperation)
	}
	request.ctx = ctx
	return c.callResult(ctx, request.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(request.Mutation); !result.OK() {
			response <- result
			return
		}
		if !s.mutation && !s.cleanup {
			s.beginPlay(request, response)
			return
		}
		// It waits for the running operation. A start that cannot run fails
		// now, before it replaces anything.
		if err := s.validatePlay(request); err != nil {
			response <- fail(request.RequestID, s.revision, err)
			return
		}
		if !s.replaying {
			// Only the newest start runs: older ones waiting are replaced.
			s.dropParked(func(msg message) bool { return msg.start })
		}
		if !s.park(true) {
			response <- fail(request.RequestID, s.revision, ErrBusy)
			return
		}
		// A newer start replaces a load still in progress.
		if s.pending != nil && !s.cleanup {
			s.pending.superseded.Store(true)
			s.pending.cancel(playback.TerminalReplacement)
		}
	})
}

// validatePlay reports why request could not start now, as beginPlay would.
func (s *actorState) validatePlay(request PlayRequest) error {
	_, _, media, err := s.choosePlay(request)
	if err != nil {
		return err
	}
	if s.controller.cfg.TransportFactory == nil || s.controller.cfg.MediaServer == nil {
		return ErrInvalidOperation
	}
	if request.queueMedia {
		if _, ok := s.queueItemByMedia(media); !ok && s.queue != nil && s.queue.Len() >= MaxQueueItems {
			return ErrQueueLimit
		}
	}
	return nil
}

func (s *actorState) beginPlay(request PlayRequest, response chan<- Result) {
	if result := s.check(request.Mutation); !result.OK() {
		response <- result
		return
	}
	if s.mutation {
		response <- fail(request.RequestID, s.revision, ErrBusy)
		return
	}
	target, item, media, err := s.choosePlay(request)
	if err != nil {
		response <- fail(request.RequestID, s.revision, err)
		return
	}
	if s.controller.cfg.TransportFactory == nil || s.controller.cfg.MediaServer == nil {
		response <- fail(request.RequestID, s.revision, ErrInvalidOperation)
		return
	}
	if request.queueMedia {
		if existing, ok := s.queueItemByMedia(media); ok {
			item = existing
			s.selectQueueMedia(item, media)
		} else {
			if s.queue != nil && s.queue.Len() >= MaxQueueItems {
				response <- fail(request.RequestID, s.revision, ErrQueueLimit)
				return
			}
			s.appendQueueItem(item, media, true)
		}
	}
	s.mutation = true
	s.deferred = nil
	s.state = PlaybackStateLoading
	s.generation++
	generation := s.generation
	old := s.active
	if old != nil {
		old.cancel(playback.TerminalReplacement)
		s.terminal = playback.TerminalReplacement
	}
	if index := queueIndex(s.queue, item.ID()); index >= 0 {
		s.queue.SetCurrentIndex(index)
		s.mediaQueueID = item.ID()
	} else {
		s.mediaQueueID = ""
	}
	s.selectMedia(media)
	s.artworkID = ""
	s.streamTitle = ""
	// The old item's progress must not show while this one loads or fails.
	s.position, s.duration = 0, 0
	s.commit()
	opCtx, cancel := context.WithCancelCause(s.controller.ctx)
	operation := &playOperation{generation: generation, cancel: cancel, done: make(chan struct{})}
	s.pending = operation
	gapless := s.desiredGapless(item.ID(), target)
	automaticTorrentSubtitles := !s.policy.DisableTorrentSubtitles
	burnSubtitles := s.policy.BurnChromecastSubtitles
	// The auto-skip timer advances images only with AutoPlayNext; an AirPlay
	// still must outlast it or the receiver ends the item first.
	var imageDuration time.Duration
	if s.policy.AutoPlayNext && s.policy.ImageDurationSeconds > 0 {
		imageDuration = time.Duration(s.policy.ImageDurationSeconds) * time.Second
	}
	airplay := target.Protocol == protocolAirPlay
	// Transcode turned on for an audio track is not meant for AirPlay.
	transcode := s.transcode && !(airplay && s.audioTranscode) || request.forceTranscode
	subtitle := s.subtitle
	// A non-default audio track is transcoded through FFmpeg. The AirPlay
	// server remuxes it with only the audio re-encoded.
	audioTrack := s.audioOverride()
	if audioTrack > 0 && !airplay {
		transcode = true
	}
	operation.choice = &mediaChoice{media: media, subtitle: subtitle, audioTrack: audioTrack}
	s.controller.goOwned(func() {
		s.controller.playIO(opCtx, operation, target, item, media, old, request, response, transcode, subtitle, audioTrack, gapless, automaticTorrentSubtitles, burnSubtitles, imageDuration)
	})
}

type playCompletion struct {
	generation uint64
	operation  *playOperation
	session    *activeSession
	err        error
	request    PlayRequest
	response   chan<- Result
	// gapless is the next item playIO staged, or tried to.
	gapless *gaplessCandidate
	// retry replays a failed load transcoded; see airplayRetry.
	retry *playRetry
}

type playRetry struct {
	target playback.Device
	itemID string
	media  MediaRef
	// sdr tone-maps the replay to SDR.
	sdr bool
	// transport is the failed attempt's, for the replay to load on.
	transport Transport
}

type existingLoader interface {
	LoadOnExisting(context.Context, playback.LoadRequest) error
}

type mediaRouteAdder interface {
	AddMedia(context.Context, playback.ServerRequest) (playback.MediaRoute, error)
}

type callbackActivator interface {
	ActivateCallbacks(uint64) error
}

type callbackStopSuppressor interface {
	SuppressCallbackStops(uint64, bool) error
}

func (c *Controller) playIO(ctx context.Context, operation *playOperation, target playback.Device, item mediamodel.QueueItem, media MediaRef, old *activeSession, request PlayRequest, response chan<- Result, transcode bool, subtitle SubtitleRef, audioTrack int, gapless *gaplessCandidate, automaticTorrentSubtitles, burnSubtitles bool, imageDuration time.Duration) {
	generation := operation.generation
	ioCtx, timeoutCancel := operationContext(ctx, request.ctx, c.ioTimeout(target.Protocol))
	defer timeoutCancel()
	live := media.Live
	airplay := target.Protocol == protocolAirPlay
	switch {
	case live != nil:
		subtitle, automaticTorrentSubtitles = SubtitleRef{}, false
	case target.Protocol == "Chromecast":
		transcode = playback.ChromecastTranscodeEnabled(transcode, media.Name, mediaMIME(media, item.MediaKind()))
	case airplay:
		// HLS plays as is; images always become a still video.
		transcode = transcode && item.MediaKind() != mediamodel.MediaKindImage &&
			!strings.EqualFold(media.extension(), ".m3u8") && !isHLSMediaType(mediaMIME(media, item.MediaKind()))
	}
	var reused existingLoader
	var reusedTransport Transport
	var routeAdder mediaRouteAdder
	if kept := request.transport; kept != nil {
		// The session of a failed attempt this replay retries.
		if old == nil {
			reused, _ = kept.(existingLoader)
		}
		if reused != nil {
			reusedTransport = kept
		} else {
			_ = cleanupTransport(kept, nil, c.cfg.OperationTimeout)
		}
	}
	if old != nil {
		if hasReceiverSession(target) && old.target.ID == target.ID && old.reusable {
			reused, _ = old.transport.(existingLoader)
			reusedTransport = old.transport
		}
		// AirPlay media is prepared per item (remux, still video), so its
		// server always restarts.
		if reused != nil && !airplay && !old.server.Transcode && old.server.Subtitle == nil && !transcode && !subtitle.valid() {
			routeAdder, _ = c.cfg.MediaServer.(mediaRouteAdder)
		}
		var err error
		switch {
		case routeAdder != nil:
		case reused != nil:
			err = c.cfg.MediaServer.Stop(ioCtx)
		default:
			err = transitionSession(ioCtx, old, c.cfg.MediaServer, c.cfg.OperationTimeout)
		}
		if err != nil {
			if reused != nil {
				_ = cleanupTransport(old.transport, c.cfg.MediaServer, c.cfg.OperationTimeout)
			} else {
				_ = cleanupMediaServer(c.cfg.MediaServer, c.cfg.OperationTimeout)
			}
			c.completePlay(playCompletion{generation: generation, operation: operation, err: err, request: request, response: response})
			return
		}
	}
	if err := ioCtx.Err(); err != nil {
		if reused != nil {
			_ = cleanupTransport(reusedTransport, c.cfg.MediaServer, c.cfg.OperationTimeout)
		}
		c.completePlay(playCompletion{generation: generation, operation: operation, err: err, request: request, response: response})
		return
	}
	var transport Transport
	var err error
	if reused != nil {
		transport = reusedTransport
	} else {
		if airplay && c.cfg.Logger != nil {
			c.cfg.Logger.Info("Connecting to " + target.Name + "; accept the AirPlay request on the device if asked")
		}
		transport, err = c.cfg.TransportFactory.Open(ioCtx, target)
		if err != nil {
			c.completePlay(playCompletion{generation: generation, operation: operation, err: err, request: request, response: response})
			return
		}
	}
	if transport == nil {
		c.completePlay(playCompletion{generation: generation, operation: operation, err: fmt.Errorf("transport factory returned nil: %w", errAdapterContract), request: request, response: response})
		return
	}
	opener := media.OpenDirect
	if transcode && live == nil {
		opener = media.OpenTranscode
		if opener == nil {
			_ = cleanupTransport(transport, c.cfg.MediaServer, c.cfg.OperationTimeout)
			c.completePlay(playCompletion{generation: generation, operation: operation, err: ErrInvalidOperation, request: request, response: response})
			return
		}
	}
	serverRequest := playback.ServerRequest{Media: opener, MediaExt: media.extension(), MediaType: mediaMIME(media, item.MediaKind()), Transcode: transcode, ForceSDR: airplay && request.forceSDR, Target: target, AudioTrack: audioTrack}
	if live == nil {
		serverRequest.SourcePath, serverRequest.SourceType = media.AbsolutePath, serverRequest.MediaType
	}
	if item.MediaKind() == mediamodel.MediaKindImage {
		serverRequest.ImageDuration = imageDuration
	}
	if transcode && target.Protocol == "Chromecast" {
		serverRequest.MediaExt = ".mp4"
		serverRequest.MediaType = "video/mp4"
	}
	if live != nil {
		serverRequest.MediaExt = liveExtension(live.URL)
		serverRequest.Live = &playback.LiveSource{URL: live.URL, OnTitle: c.liveTitles(generation), Country: live.Country}
		// Transcoding re-encodes the station to AAC for receivers that
		// cannot play its codec. The AirPlay server picks its own output.
		if transcode && !airplay {
			serverRequest.MediaExt, serverRequest.MediaType = ".aac", utils.AudioTranscodeMediaType
		}
	}
	// AirPlay shows text subtitles as a WebVTT rendition and burns them only
	// on request; Chromecast burns only transcoded video.
	burn := burnSubtitles && (airplay || transcode && target.Protocol == "Chromecast")
	if subtitle.valid() {
		serverRequest.Subtitle, serverRequest.SubtitleExt = subtitle.Open, subtitle.extension()
		serverRequest.BurnSubtitle = burn
	}
	if source := automaticTorrentSource(media, subtitle, automaticTorrentSubtitles); source != nil {
		serverRequest.TorrentSource, serverRequest.BurnSubtitle = source, burn
	}
	duration := 0.0
	if transcode && live == nil && c.cfg.DurationProbe != nil {
		if probed, probeErr := c.cfg.DurationProbe(ioCtx, media.OpenDirect); probeErr == nil && probed > 0 {
			duration = probed
		}
	}
	serverRequest.Duration = duration
	var route playback.MediaRoute
	if routeAdder != nil {
		route, err = routeAdder.AddMedia(ioCtx, serverRequest)
	} else {
		route, err = c.cfg.MediaServer.Start(ioCtx, serverRequest)
	}
	if err == nil && strings.TrimSpace(route.URL) == "" {
		err = fmt.Errorf("media server returned empty URL: %w", errAdapterContract)
	}
	routeIDs := make([]string, 0, 2)
	if route.ID != "" {
		routeIDs = append(routeIDs, route.ID)
	}
	if route.SubtitleID != "" {
		routeIDs = append(routeIDs, route.SubtitleID)
	}
	if route.TorrentSubtitleID != "" {
		routeIDs = append(routeIDs, route.TorrentSubtitleID)
	}
	loadRequest := playback.LoadRequest{
		MediaURL:           route.URL,
		MediaType:          serverRequest.MediaType,
		SubtitleURL:        route.SubtitleURL,
		TorrentSubtitleURL: route.TorrentSubtitleURL,
		Duration:           duration,
		Seekable:           !transcode,
		Transcode:          transcode,
		Metadata:           metadata.Media{Title: item.BaseName()},
	}
	if err == nil {
		c.applyRouteForm(ioCtx, route, item.MediaKind(), media, live != nil, &loadRequest)
	}
	if route.VODHLS {
		// The receiver knows the duration and seeks natively: none of the
		// restart-on-seek state of a progressive transcode applies.
		serverRequest.Transcode = false
		loadRequest.VODHLS, loadRequest.Transcode, loadRequest.Duration = true, false, 0
	} else {
		// A seek restarts a progressive transcode from this request: it
		// must not come back as HLS under the same LOAD.
		serverRequest.SourcePath = ""
	}
	if live != nil {
		loadRequest.Live, loadRequest.Seekable = true, false
		loadRequest.Metadata = metadata.Media{Title: media.Name, AudioOnly: item.MediaKind() == mediamodel.MediaKindAudio}
		// Receivers that fetch the station themselves keep its origin for
		// relative HLS segments and avoid a relay hop. The AirPlay server
		// decides for other stations, since codec support needs a probe.
		if !transcode && (live.HLS || target.Protocol == "Chromecast") {
			loadRequest.MediaURL = live.URL
		}
	}
	c.attachArtwork(ioCtx, item.ID(), &media, &loadRequest, &routeIDs)
	if err == nil && target.Protocol == "DLNA" {
		if activator, ok := transport.(callbackActivator); ok {
			err = activator.ActivateCallbacks(generation)
		}
	}
	if err == nil && reused != nil {
		err = reused.LoadOnExisting(ioCtx, loadRequest)
		// The AirPlay facade reconnects a lost session itself; a new one
		// cannot play an item the receiver refused, and costs the accept
		// prompt macOS shows for each new session.
		if err != nil && ioCtx.Err() == nil && !(airplay && airplayRefused(err)) {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Debug(target.Protocol + " receiver reuse failed; retrying fresh connection: " + err.Error())
			}
			_ = rendererCleanup(transport, c.cfg.OperationTimeout, func(ctx context.Context, transport Transport) error {
				return transport.Close(ctx)
			})
			transport, err = c.cfg.TransportFactory.Open(ioCtx, target)
			if err == nil && transport == nil {
				err = fmt.Errorf("transport factory returned nil: %w", errAdapterContract)
			}
			if err == nil {
				err = transport.Load(ioCtx, loadRequest)
			}
		}
	} else if err == nil {
		err = transport.Load(ioCtx, loadRequest)
	}
	if err == nil && routeAdder != nil {
		for _, id := range old.routeIDs {
			if id == "" || slices.Contains(routeIDs, id) {
				continue
			}
			if removeErr := c.cfg.MediaServer.Remove(ioCtx, id); removeErr != nil && c.cfg.Logger != nil {
				c.cfg.Logger.Debug("Chromecast old media route cleanup failed: " + removeErr.Error())
			}
		}
	}
	// Chromecast LOAD autoplays. Calling Play before its media session status
	// arrives fails with "media not yet initialised" and tears down a good load.
	// An AirPlay load starts the item itself.
	if err == nil && target.Protocol != "Chromecast" && !airplay {
		err = transport.Play(ioCtx)
	}
	if err != nil {
		completion := playCompletion{generation: generation, operation: operation, err: err, request: request, response: response}
		if retry, sdr := airplayRetry(target, media, item.MediaKind(), serverRequest, route.HDR, err); retry {
			// The replay loads on this session: a new one costs macOS's
			// accept prompt again.
			_ = cleanupMediaServer(c.cfg.MediaServer, c.cfg.OperationTimeout)
			completion.retry = &playRetry{target: target, itemID: item.ID(), media: media, sdr: sdr, transport: transport}
		} else {
			_ = cleanupTransport(transport, c.cfg.MediaServer, c.cfg.OperationTimeout)
		}
		c.completePlay(completion)
		return
	}
	session := &activeSession{generation: generation, target: target, itemID: item.ID(), media: media, choice: operation.choice, kind: item.MediaKind(), transport: transport, server: serverRequest, load: loadRequest, hdr: route.HDR, routeIDs: routeIDs, ctx: ctx, cancel: operation.cancel, reusable: true, imageReady: !rendererReportsImage(target), expectedDuration: int(loadRequest.Duration)}
	if gapless != nil {
		queued, queueErr := c.queueGapless(ioCtx, session, gapless)
		if queueErr != nil {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Warning("DLNA gapless playback unavailable; using ordinary autoplay")
				c.cfg.Logger.Debug("DLNA gapless playback failure detail: " + queueErr.Error())
			}
		} else {
			session.queued = queued
			session.gaplessActive.Store(true)
		}
	}
	c.completePlay(playCompletion{generation: generation, operation: operation, session: session, request: request, response: response, gapless: gapless})
}

// applyRouteForm adopts the media form a server produced, e.g. AirPlay HLS.
// Images keep their own MIME type so the transport holds the still frame.
// A growing HLS playlist reports no duration, so the source is probed when
// the server did not supply one.
func (c *Controller) applyRouteForm(ctx context.Context, route playback.MediaRoute, kind mediamodel.MediaKind, media MediaRef, live bool, load *playback.LoadRequest) {
	if route.MediaType == "" {
		return
	}
	if kind != mediamodel.MediaKindImage {
		load.MediaType = route.MediaType
	}
	load.Seekable = route.Seekable
	load.Transcode = load.Transcode || route.Transcoded
	duration := route.Duration
	if duration <= 0 && load.Duration <= 0 && !live && kind != mediamodel.MediaKindImage && isHLSMediaType(route.MediaType) && c.cfg.DurationProbe != nil && media.OpenDirect != nil {
		if probed, err := c.cfg.DurationProbe(ctx, media.OpenDirect); err == nil && probed > 0 {
			duration = probed
		}
	}
	if duration > 0 {
		load.Duration = duration
	}
}

// isAirPlaySpeaker reports an audio-only AirPlay target, streamed by go2tv.
func isAirPlaySpeaker(d playback.Device) bool {
	return d.Protocol == protocolAirPlay && d.AudioOnly
}

// startDuration is the duration a just-started session shows before its
// receiver reports one. AirPlay receivers report it only once the stream
// plays, seconds later; the load already knows it, and seeks need it.
func startDuration(a *activeSession) int {
	if a.target.Protocol != protocolAirPlay || a.media.Live != nil || a.kind == mediamodel.MediaKindImage {
		return 0
	}
	return a.expectedDuration
}

func isHLSMediaType(mediaType string) bool {
	return utils.IsHLSStream("", mediaType)
}

// hasReceiverSession reports protocols whose receiver session outlives one
// item: Chromecast and AirPlay load the next item on it. A dead session is
// closed without a Stop.
func hasReceiverSession(target playback.Device) bool {
	return target.Protocol == "Chromecast" || target.Protocol == protocolAirPlay
}

// rendererReportsImage reports receivers whose status says when an image is
// shown; the image timer waits for it.
func rendererReportsImage(target playback.Device) bool {
	return target.Protocol == "Chromecast" || target.Protocol == protocolAirPlay
}

// audioOnlyRefuses reports media of kind an audio-only target refuses before
// any probe. An AirPlay speaker refuses only images up front: a "video" file
// may hold only audio (AAC .mp4, .m4a, .mka), and its Prepare probe refuses
// real video with ErrAudioOnly.
func audioOnlyRefuses(target playback.Device, kind mediamodel.MediaKind) bool {
	switch {
	case !target.AudioOnly, kind == mediamodel.MediaKindAudio:
		return false
	case target.Protocol == protocolAirPlay:
		return kind == mediamodel.MediaKindImage
	default:
		return true
	}
}

// airplayRetry reports an AirPlay video the receiver never started that a
// replay may play: tone-mapped to SDR (sdr) when the server kept HDR, else
// transcoded when it was not. Receivers send no error for unplayable media,
// so a replay is the only recovery short of failing.
func airplayRetry(target playback.Device, media MediaRef, kind mediamodel.MediaKind, server playback.ServerRequest, hdr bool, err error) (retry, sdr bool) {
	if target.Protocol != protocolAirPlay || media.Live != nil || media.OpenTranscode == nil ||
		kind != mediamodel.MediaKindVideo || !errors.Is(err, ErrUnplayable) {
		return false, false
	}
	sdr = hdr && !server.ForceSDR
	return sdr || !server.Transcode, sdr
}

// airplayRefused reports the receiver's verdict on an AirPlay item: its
// session lives on.
func airplayRefused(err error) bool {
	return errors.Is(err, playback.ErrAirPlayNotStarted) || errors.Is(err, playback.ErrAirPlayCannotFetch) ||
		errors.Is(err, playback.ErrAirPlayFailed)
}

// retryMessage is the warning of an AirPlay replay.
func retryMessage(name string, sdr bool) string {
	if sdr {
		return "Device did not start " + name + " as HDR; retrying tone-mapped to SDR"
	}
	return "Device could not play " + name + "; retrying with transcoding"
}

// ioTimeout bounds one load or seek on a protocol's device.
func (c *Controller) ioTimeout(protocol string) time.Duration {
	switch protocol {
	case protocolAirPlay:
		return max(c.cfg.OperationTimeout, airplayOperationTimeout)
	case "DLNA":
		// A slow Play reply must not eat the time of the other steps.
		return c.cfg.OperationTimeout + soapcalls.PlayResponseTimeout
	}
	return c.cfg.OperationTimeout
}

// StartTimeout is the longest a play or seek on a protocol's device runs. A
// caller giving up earlier cancels a start that may still succeed.
func (c *Controller) StartTimeout(protocol string) time.Duration {
	limit := c.ioTimeout(protocol)
	if protocol == protocolAirPlay {
		// An item the receiver never started is replayed once (airplayRetry).
		limit *= 2
	}
	return limit
}

// errTranscodeFailed reports a server-side encoder failure behind a
// receiver that went idle.
var errTranscodeFailed = errors.New("video transcode failed")

// playbackFailure is the snapshot LastError for a failed session.
func playbackFailure(err error) string {
	switch {
	case errors.Is(err, ErrPairingRequired), errors.Is(err, ErrUnplayable), errors.Is(err, playback.ErrNotAccepted),
		errors.Is(err, playback.ErrAirPlayCannotFetch), errors.Is(err, playback.ErrAirPlayPTPPorts),
		errors.Is(err, playback.ErrAirPlayNoPTPReply), errors.Is(err, playback.ErrAirPlaySetupRefused),
		errors.Is(err, playback.ErrNotMedia), errors.Is(err, ErrAudioOnly):
		return fail("", 0, err).Message
	case errors.Is(err, playback.ErrAirPlayFailed):
		return "device reported a playback error"
	case errors.Is(err, errTranscodeFailed):
		return errTranscodeFailed.Error()
	default:
		return "playback failed"
	}
}

func liveExtension(streamURL string) string {
	if parsed, err := url.Parse(streamURL); err == nil {
		return path.Ext(parsed.Path)
	}
	return ""
}

type trackTitler interface {
	SetTrackTitle(context.Context, string) error
}

// liveTitles records station track titles for one playback generation.
func (c *Controller) liveTitles(generation uint64) func(string) {
	return func(title string) {
		_ = c.enqueueInternal(message{fn: func(s *actorState) { s.setStreamTitle(generation, title) }})
	}
}

// startLiveTitles reads ICY titles for live streams the renderer fetches
// directly. Relayed streams report titles from the relay connection instead.
func (c *Controller) startLiveTitles(session *activeSession) {
	live := session.media.Live
	if live == nil || live.HLS || session.load.MediaURL != live.URL {
		return
	}
	ctx, onTitle := session.ctx, c.liveTitles(session.generation)
	c.goOwned(func() {
		if err := radiometadata.StreamTitles(ctx, radiometadata.Station{URL: live.URL, Country: live.Country}, onTitle); err != nil && ctx.Err() == nil && c.cfg.Logger != nil {
			c.cfg.Logger.Debug("Live track titles unavailable: " + err.Error())
		}
	})
}

func (s *actorState) setStreamTitle(generation uint64, title string) {
	if generation != s.generation || title == s.streamTitle {
		return
	}
	s.streamTitle = title
	s.commit()
	active := s.active
	if active == nil || active.generation != generation {
		return
	}
	// DLNA renderers read titles in-band from the relayed stream.
	if titler, ok := active.transport.(trackTitler); ok {
		c, ctx := s.controller, active.ctx
		c.goOwned(func() {
			ctx, cancel := context.WithTimeout(ctx, c.cfg.OperationTimeout)
			defer cancel()
			if err := titler.SetTrackTitle(ctx, title); err != nil && ctx.Err() == nil && c.cfg.Logger != nil {
				c.cfg.Logger.Debug("Live track title update failed: " + err.Error())
			}
		})
	}
}

func operationContext(base, request context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if base == nil {
		base = context.Background()
	}
	if request == nil {
		request = base
	}
	ctx, cancel := context.WithTimeout(request, timeout)
	stopBase := context.AfterFunc(base, cancel)
	return ctx, func() {
		stopBase()
		cancel()
	}
}

func (session *activeSession) syncDLNAMonitor() {
	session.monitorTimeline.Store(&playback.Position{Current: session.seekOffset, Duration: session.expectedDuration})
	if session.queued != nil {
		uri := session.queued.load.MediaURL
		session.monitorNext.Store(&uri)
	} else {
		session.monitorNext.Store(nil)
	}
}

func (c *Controller) startMonitor(session *activeSession) {
	if c.cfg.RunMonitor == nil || session == nil {
		return
	}
	session.syncDLNAMonitor()
	cfg := playback.MonitorConfig{
		CurrentURI: session.load.MediaURL,
		QueuedURI: func() string {
			if uri := session.monitorNext.Load(); uri != nil {
				return *uri
			}
			return ""
		},
		DLNATimeline: func() (int, int) {
			timeline := session.monitorTimeline.Load()
			return timeline.Current, timeline.Duration
		},
		Generation:       session.generation,
		SeekOffset:       session.seekOffset,
		ExpectedDuration: session.expectedDuration,
		Clock:            c.cfg.Clock,
		Sink:             c,
		GaplessActive:    session.gaplessActive.Load,
	}
	if session.target.Protocol == protocolAirPlay {
		if server, ok := c.cfg.MediaServer.(interface{ AirPlayStartupProbe() func() bool }); ok {
			cfg.AirPlayTranscoding = server.AirPlayStartupProbe()
		}
	}
	if hint := session.seekHint; hint != nil {
		cfg.InitialPosition, cfg.InitialDuration = hint.Current, hint.Duration
		session.seekHint = nil
	}
	// A seek swaps session.ctx; capture this monitor's own.
	ctx, target, transport := session.ctx, session.target, session.transport
	c.goOwned(func() { c.cfg.RunMonitor(ctx, cfg, target, transport) })
}

func (c *Controller) queueGapless(ctx context.Context, active *activeSession, candidate *gaplessCandidate) (*gaplessSession, error) {
	if active == nil || candidate == nil {
		return nil, ErrInvalidOperation
	}
	gapless, ok := active.transport.(playback.DLNAGaplessTransport)
	if !ok {
		return nil, ErrInvalidOperation
	}
	adder, ok := c.cfg.MediaServer.(mediaRouteAdder)
	if !ok {
		return nil, ErrInvalidOperation
	}
	opener := candidate.media.OpenDirect
	if candidate.transcode {
		opener = candidate.media.OpenTranscode
		if opener == nil {
			return nil, ErrInvalidOperation
		}
	}
	serverRequest := playback.ServerRequest{
		Media:         opener,
		MediaExt:      candidate.media.extension(),
		MediaType:     mediaMIME(candidate.media, candidate.item.MediaKind()),
		Transcode:     candidate.transcode,
		Target:        active.target,
		AudioTrack:    candidate.audioTrack,
		TorrentSource: candidate.torrentSource,
	}
	if candidate.transcode && c.cfg.DurationProbe != nil {
		if duration, probeErr := c.cfg.DurationProbe(ctx, candidate.media.OpenDirect); probeErr == nil && duration > 0 {
			serverRequest.Duration = duration
		}
	}
	if candidate.subtitle.valid() {
		serverRequest.Subtitle = candidate.subtitle.Open
		serverRequest.SubtitleExt = candidate.subtitle.extension()
	}
	route, err := adder.AddMedia(ctx, serverRequest)
	if err != nil {
		return nil, err
	}
	routeIDs := make([]string, 0, 3)
	if route.ID != "" {
		routeIDs = append(routeIDs, route.ID)
	}
	if route.SubtitleID != "" {
		routeIDs = append(routeIDs, route.SubtitleID)
	}
	cleanup := func() { c.removeRoutes(ctx, routeIDs) }
	if strings.TrimSpace(route.URL) == "" {
		cleanup()
		return nil, fmt.Errorf("media server returned empty URL: %w", errAdapterContract)
	}
	loadRequest := playback.LoadRequest{
		MediaURL:    route.URL,
		MediaType:   serverRequest.MediaType,
		SubtitleURL: route.SubtitleURL,
		Duration:    serverRequest.Duration,
		Seekable:    !candidate.transcode,
		Transcode:   candidate.transcode,
		Metadata:    metadata.Media{Title: candidate.item.BaseName()},
	}
	media := candidate.media
	c.attachArtwork(ctx, candidate.item.ID(), &media, &loadRequest, &routeIDs)
	if err := gapless.SetNext(ctx, loadRequest); err != nil {
		cleanup()
		return nil, err
	}
	return &gaplessSession{
		itemID: candidate.item.ID(), media: media, subtitle: candidate.subtitle,
		kind: candidate.item.MediaKind(), server: serverRequest, load: loadRequest,
		routeIDs: routeIDs, transcode: candidate.transcode,
	}, nil
}

func (c *Controller) removeRoutes(ctx context.Context, ids []string) {
	if c.cfg.MediaServer == nil {
		return
	}
	for _, id := range ids {
		if id != "" {
			_ = c.cfg.MediaServer.Remove(ctx, id)
		}
	}
}

func (s *actorState) reconcileGapless() {
	active := s.active
	// A pending load replaces the session; completePlay catches up.
	if active == nil || active.gaplessQueueing || s.pending != nil {
		return
	}
	desired := s.desiredGapless(active.itemID, active.target)
	if gaplessMatches(desired, active.queued) {
		return
	}
	gapless, ok := active.transport.(playback.DLNAGaplessTransport)
	if !ok {
		active.queued = nil
		active.gaplessActive.Store(false)
		return
	}
	old := active.queued
	if old == nil && desired == nil {
		return
	}
	// Keep gaplessActive set across the requeue so a track-boundary STOPPED is
	// still deferred by the monitor. Promotion is gated on active.queued, which
	// is cleared here, so the in-flight poll cannot promote a stale next.
	active.queued = nil
	active.monitorNext.Store(nil)
	active.gaplessQueueing = true
	s.controller.goOwned(func() {
		ioCtx, cancel := context.WithTimeout(active.ctx, s.controller.cfg.OperationTimeout)
		defer cancel()
		var queued *gaplessSession
		var err error
		oldCleared := old == nil
		if desired != nil {
			queued, err = s.controller.queueGapless(ioCtx, active, desired)
			if err == nil {
				oldCleared = true
				s.controller.removeRoutes(ioCtx, oldRouteIDs(old))
			} else if old != nil && gapless.ClearNext(ioCtx) == nil {
				oldCleared = true
				s.controller.removeRoutes(ioCtx, old.routeIDs)
			}
		} else if old != nil {
			err = gapless.ClearNext(ioCtx)
			if err == nil {
				oldCleared = true
				s.controller.removeRoutes(ioCtx, old.routeIDs)
			}
		}
		_ = s.controller.enqueueInternal(message{fn: func(current *actorState) {
			// A pending load tears active down off the actor: hands off.
			if current.active != active || current.pending != nil {
				if queued != nil {
					current.controller.goOwned(func() {
						cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), current.controller.cfg.OperationTimeout)
						defer cleanupCancel()
						current.controller.removeRoutes(cleanupCtx, queued.routeIDs)
					})
				}
				return
			}
			active.gaplessQueueing = false
			if queued != nil {
				active.queued = queued
			} else if !oldCleared && old != nil {
				active.queued = old
			} else {
				active.queued = nil
			}
			active.syncDLNAMonitor()
			active.gaplessActive.Store(active.queued != nil)
			if err != nil && current.controller.cfg.Logger != nil {
				message := "DLNA gapless playback update failed; using ordinary autoplay"
				if !oldCleared {
					message = "DLNA renderer did not clear the old next item; it is skipped if no longer wanted"
				}
				current.controller.cfg.Logger.Warning(message)
				current.controller.cfg.Logger.Debug("DLNA gapless playback update detail: " + err.Error())
			}
			now := current.desiredGapless(active.itemID, active.target)
			if err == nil && !gaplessMatches(now, active.queued) || err != nil && !sameGaplessCandidate(now, desired) {
				current.reconcileGapless()
			}
		}})
	})
}

func oldRouteIDs(session *gaplessSession) []string {
	if session == nil {
		return nil
	}
	return session.routeIDs
}

func rendererCleanupTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return time.Second
	}
	step := timeout / 4
	if step <= 0 {
		step = timeout
	}
	return min(step, time.Second)
}

func rendererCleanup(transport Transport, timeout time.Duration, call func(context.Context, Transport) error) error {
	if transport == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), rendererCleanupTimeout(timeout))
	defer cancel()
	return call(ctx, transport)
}

func cleanupTransport(transport Transport, server playback.MediaServer, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return teardownSession(ctx, &activeSession{transport: transport}, server, timeout, nil)
}

func cleanupMediaServer(server playback.MediaServer, timeout time.Duration) error {
	if server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return server.Stop(ctx)
}

func teardownSession(ctx context.Context, session *activeSession, server playback.MediaServer, closeTimeout time.Duration, logger EventLogger) error {
	if session == nil {
		return nil
	}
	var result error
	if session.queued != nil || session.gaplessQueueing {
		session.gaplessActive.Store(false)
		result = errors.Join(result, rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
			gapless, ok := transport.(playback.DLNAGaplessTransport)
			if !ok {
				return nil
			}
			return gapless.ClearNext(ctx)
		}))
	}
	if !session.rendererStopped && (!hasReceiverSession(session.target) || session.reusable) {
		stopErr := rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
			return transport.Stop(ctx)
		})
		if stopErr == nil && result != nil {
			if logger != nil {
				logger.Debug("DLNA clear next failed during stop: " + result.Error())
			}
			result = nil
		}
		result = errors.Join(result, stopErr)
	}
	if server != nil {
		result = errors.Join(result, server.Stop(ctx))
	}
	result = errors.Join(result, rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
		return transport.Close(ctx)
	}))
	return result
}

// Natural completion can leave a renderer already stopped. Desktop playback
// treats renderer Stop/Close errors as cleanup noise and still loads the next
// queue item; only failure to release the media server blocks the transition.
// finisher is a transport that ends a session the queue ran out on after
// the renderer plays what it buffered (an AirPlay speaker).
type finisher interface {
	Finish(context.Context) error
}

// rendererFinishTimeout bounds finisher.Finish: a speaker's buffer (~2.25 s)
// plus its teardown.
const rendererFinishTimeout = 5 * time.Second

func transitionSession(ctx context.Context, session *activeSession, server playback.MediaServer, closeTimeout time.Duration) error {
	if session == nil {
		return nil
	}
	if session.queued != nil || session.gaplessQueueing {
		session.gaplessActive.Store(false)
		_ = rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
			gapless, ok := transport.(playback.DLNAGaplessTransport)
			if !ok {
				return nil
			}
			return gapless.ClearNext(ctx)
		})
	}
	if !session.rendererStopped && (!hasReceiverSession(session.target) || session.reusable) {
		if f, ok := session.transport.(finisher); ok {
			// The renderer still plays the item's last seconds.
			fctx, cancel := context.WithTimeout(ctx, min(closeTimeout, rendererFinishTimeout))
			_ = f.Finish(fctx)
			cancel()
		} else {
			_ = rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
				return transport.Stop(ctx)
			})
		}
	}
	err := server.Stop(ctx)
	_ = rendererCleanup(session.transport, closeTimeout, func(ctx context.Context, transport Transport) error {
		return transport.Close(ctx)
	})
	return err
}

func (c *Controller) completePlay(completion playCompletion) {
	ack := make(chan struct{})
	var actorResponded, cleanupOwned, stale bool
	var revision uint64
	err := c.enqueueInternal(message{done: ack, fn: func(s *actorState) {
		revision = s.revision
		if completion.operation != s.pending || completion.generation != s.generation {
			stale = true
			cleanupOwned = completion.operation.claim(playOperationCleanup)
			return
		}
		if completion.err != nil {
			if !completion.operation.claim(playOperationCleanup) {
				stale = true
				return
			}
			s.pending = nil
			s.mutation = false
			if completion.operation.superseded.Load() {
				// The newer start, parked meanwhile, runs next. Committed:
				// its caller may have given up, and LOADING must not stay.
				s.active, s.state = nil, PlaybackStateStopped
				s.commit()
				completion.operation.finish()
				actorResponded = true
				completion.response <- fail(completion.request.RequestID, s.revision, context.Canceled)
				if retry := completion.retry; retry != nil && retry.transport != nil {
					// No retry: close the session it kept.
					c.goOwned(func() { _ = cleanupTransport(retry.transport, nil, c.cfg.OperationTimeout) })
				}
				return
			}
			if retry := completion.retry; retry != nil {
				s.active = nil
				if c.cfg.Logger != nil {
					c.cfg.Logger.Warning(retryMessage(retry.media.Name, retry.sdr))
					c.cfg.Logger.Debug("Playback failure detail: " + completion.err.Error())
				}
				completion.operation.finish()
				actorResponded = true
				request := s.replayRequest(retry.target, retry.itemID, retry.media, completion.operation.choice)
				request.RequestID, request.ctx, request.forceTranscode, request.forceSDR = completion.request.RequestID, completion.request.ctx, true, retry.sdr
				request.transport = retry.transport
				generation := s.generation
				s.beginPlay(request, completion.response)
				if transport := retry.transport; transport != nil && (!s.mutation || s.generation == generation) {
					// Not begun: close the session it would have taken.
					c.goOwned(func() { _ = cleanupTransport(transport, nil, c.cfg.OperationTimeout) })
				}
				return
			}
			s.active, s.state, s.lastError, s.terminal = nil, PlaybackStateStopped, playbackFailure(completion.err), playback.TerminalError
			s.commit()
			if c.cfg.Logger != nil {
				c.cfg.Logger.Error("Playback failed")
				c.cfg.Logger.Debug("Playback failure detail: " + completion.err.Error())
			}
			completion.operation.finish()
			actorResponded = true
			completion.response <- fail(completion.request.RequestID, s.revision, completion.err)
			return
		}
		if !completion.operation.claim(playOperationAccepted) {
			stale = true
			return
		}
		s.pending = nil
		s.mutation = false
		s.active, s.state, s.position, s.duration, s.lastError, s.terminal = completion.session, PlaybackStatePlaying, 0, startDuration(completion.session), "", ""
		s.noteLevelSession(completion.session.target, false)
		if s.mediaQueueID == completion.session.itemID || s.mediaQueueID == "" && sameMediaPath(s.media, completion.session.media) {
			s.setSelectedMedia(cloneMediaRef(completion.session.media))
		}
		s.artworkID = mediaArtworkID(completion.session.media)
		s.syncImageTimer()
		s.commit()
		if c.cfg.Logger != nil {
			c.cfg.Logger.Info("Playback started: " + completion.session.media.Name)
		}
		completion.operation.finish()
		if !sameGaplessCandidate(s.desiredGapless(completion.session.itemID, completion.session.target), completion.gapless) {
			// Settings or the queue changed during the load.
			s.reconcileGapless()
		}
		c.startMonitor(completion.session)
		c.startLiveTitles(completion.session)
		actorResponded = true
		completion.response <- Result{RequestID: completion.request.RequestID, Revision: s.revision}
	}})
	if err == nil {
		select {
		case <-ack:
		case <-c.done:
			select {
			case <-ack:
			default:
				err = ErrClosed
			}
		}
	}
	if actorResponded {
		return
	}
	if retry := completion.retry; retry != nil && retry.transport != nil {
		// The replay never began.
		_ = cleanupTransport(retry.transport, nil, c.cfg.OperationTimeout)
	}
	if cleanupOwned || (err != nil && completion.operation.claim(playOperationCleanup)) {
		if completion.session != nil {
			completion.session.cancel(playback.TerminalReplacement)
			_ = cleanupTransport(completion.session.transport, c.cfg.MediaServer, c.cfg.OperationTimeout)
		}
		completion.operation.finish()
	}
	if err != nil {
		completion.response <- fail(completion.request.RequestID, 0, err)
		return
	}
	if stale {
		// A stop or newer start replaced this load.
		completion.response <- fail(completion.request.RequestID, revision, context.Canceled)
	}
}

func (s *actorState) syncImageTimer() {
	if s.active == nil {
		return
	}
	if s.active.imageTimer != nil {
		s.active.imageTimer()
		s.active.imageTimer = nil
	}
	s.active.imageEpoch++
	if s.active.kind != mediamodel.MediaKindImage || !s.active.imageReady || !s.policy.AutoPlayNext || s.policy.ImageDurationSeconds <= 0 {
		return
	}
	timerCtx, cancel := context.WithCancel(s.active.ctx)
	s.active.imageTimer = cancel
	generation := s.active.generation
	timerEpoch := s.active.imageEpoch
	delay := time.Duration(s.policy.ImageDurationSeconds) * time.Second
	s.controller.goOwned(func() {
		playback.RunImageTimer(timerCtx, playback.MonitorConfig{Generation: generation, TimerEpoch: timerEpoch, Clock: s.controller.cfg.Clock, Sink: s.controller}, delay)
	})
}

// Stop ends pending or active playback and completes owned cleanup before
// returning. Cleanup continues if the caller's context is canceled.
func (c *Controller) Stop(ctx context.Context, mutation Mutation) Result {
	if ctx == nil {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	return c.callResult(ctx, mutation.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(mutation); !result.OK() {
			response <- result
			return
		}
		if !s.replaying {
			// Nothing sent before a stop runs after it.
			s.dropParked(func(message) bool { return true })
		}
		if s.cleanup {
			// A stop is running: this one follows it.
			if !s.park(false) {
				response <- fail(mutation.RequestID, s.revision, ErrBusy)
			}
			return
		}
		s.generation++
		s.deferred = nil
		s.terminal, s.state = playback.TerminalUserStop, PlaybackStateStopping
		active := s.active
		pending := s.pending
		if pending != nil {
			pending.cancel(playback.TerminalUserStop)
		} else if active != nil {
			active.cancel(playback.TerminalUserStop)
		}
		s.active, s.pending, s.mutation, s.cleanup = nil, nil, true, true
		s.position, s.duration = 0, 0
		if pending == nil && active == nil {
			s.mutation, s.cleanup, s.state = false, false, PlaybackStateStopped
			s.commit()
			response <- Result{RequestID: mutation.RequestID, Revision: s.revision}
			return
		}
		s.commit()
		generation := s.generation
		c.goOwned(func() {
			var err error
			if pending != nil {
				<-pending.done
			} else {
				ioCtx, cancel := context.WithTimeout(context.Background(), c.cfg.OperationTimeout)
				err = teardownSession(ioCtx, active, c.cfg.MediaServer, c.cfg.OperationTimeout, c.cfg.Logger)
				cancel()
			}
			if enqueueErr := c.enqueueInternal(message{fn: func(s *actorState) {
				if generation != s.generation || !s.cleanup {
					response <- fail(mutation.RequestID, s.revision, ErrBusy)
					return
				}
				s.mutation, s.cleanup, s.state = false, false, PlaybackStateStopped
				if err != nil {
					s.lastError = "stop failed"
				}
				s.commit()
				if err != nil {
					if c.cfg.Logger != nil {
						c.cfg.Logger.Error("Playback stop failed")
						c.cfg.Logger.Debug("Playback stop failure detail: " + err.Error())
					}
					response <- fail(mutation.RequestID, s.revision, err)
				} else {
					if c.cfg.Logger != nil {
						c.cfg.Logger.Info("Playback stopped")
					}
					response <- Result{RequestID: mutation.RequestID, Revision: s.revision}
				}
			}}); enqueueErr != nil {
				response <- fail(mutation.RequestID, 0, enqueueErr)
			}
		})
	})
}

// Pause pauses the active session.
func (c *Controller) Pause(ctx context.Context, mutation Mutation) Result {
	return c.transportControl(ctx, mutation, PlaybackStatePaused, func(ctx context.Context, t Transport) error { return t.Pause(ctx) })
}

// Resume resumes the active session and publishes PlaybackStatePlaying.
func (c *Controller) Resume(ctx context.Context, mutation Mutation) Result {
	return c.transportControl(ctx, mutation, PlaybackStatePlaying, func(ctx context.Context, t Transport) error { return t.Play(ctx) })
}

// Seek moves the active session to an absolute position in seconds.
func (c *Controller) Seek(ctx context.Context, request SeekRequest) Result {
	if ctx == nil {
		return fail(request.RequestID, 0, ErrInvalidOperation)
	}
	return c.callResult(ctx, request.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(request.Mutation); !result.OK() {
			response <- result
			return
		}
		if s.busy(request.RequestID, response) {
			return
		}
		if s.active == nil {
			response <- fail(request.RequestID, s.revision, ErrNoSession)
			return
		}
		if s.duration <= 0 {
			response <- fail(request.RequestID, s.revision, ErrSeekUnsupported)
			return
		}
		if err := playback.ValidateSeek(request.Seconds, s.duration); err != nil {
			response <- fail(request.RequestID, s.revision, err)
			return
		}
		active := s.active
		var dlna playback.DLNATransport
		var cast playback.ChromecastTransport
		var airplay playback.AirPlayTransport
		switch active.target.Protocol {
		case "DLNA":
			dlna, _ = active.transport.(playback.DLNATransport)
		case "Chromecast":
			cast, _ = active.transport.(playback.ChromecastTransport)
		case protocolAirPlay:
			airplay, _ = active.transport.(playback.AirPlayTransport)
		}
		if dlna == nil && cast == nil && airplay == nil {
			response <- fail(request.RequestID, s.revision, ErrSeekUnsupported)
			return
		}
		// Fence the running monitor before an intentional STOP/reload. Otherwise
		// a transcoded seek can be mistaken for end-of-media and tear down the
		// session while the replacement stream is loading.
		s.mutation = true
		active.cancel(playback.TerminalReplacement)
		s.generation++
		s.deferred = nil
		generation := s.generation
		sessionCtx, sessionCancel := context.WithCancelCause(c.ctx)
		active.ctx, active.cancel, active.generation = sessionCtx, sessionCancel, generation
		duration := s.duration
		// Server-produced AirPlay HLS only seeks natively inside its
		// produced range; past it the stream restarts at the target.
		transcoded := active.server.Transcode || airplay != nil && isHLSMediaType(active.load.MediaType)
		c.goOwned(func() {
			ioCtx, cancel := operationContext(c.ctx, ctx, c.ioTimeout(active.target.Protocol))
			defer cancel()
			var err error
			var result playback.SeekResult
			if activator, ok := active.transport.(callbackActivator); ok {
				err = activator.ActivateCallbacks(generation)
			}
			var suppressor callbackStopSuppressor
			if err == nil && active.target.Protocol == "DLNA" && active.server.Transcode {
				suppressor, _ = active.transport.(callbackStopSuppressor)
				if suppressor != nil {
					err = suppressor.SuppressCallbackStops(generation, true)
				}
			}
			if err == nil {
				engine := playback.NewSeekEngine(dlna, cast, c.cfg.MediaServer).WithAirPlay(airplay)
				result, err = engine.SeekWithResult(ioCtx, playback.SeekRequest{Protocol: active.target.Protocol, Transcoded: transcoded, Seconds: request.Seconds, Duration: duration, Server: active.server, Load: active.load})
			}
			if suppressor != nil {
				clearErr := suppressor.SuppressCallbackStops(generation, false)
				if err == nil {
					err = clearErr
				}
			}
			if enqueueErr := c.enqueueInternal(message{fn: func(s *actorState) {
				if s.active != active {
					response <- fail(request.RequestID, s.revision, ErrBusy)
					return
				}
				s.mutation = false
				if result.RoutesDropped {
					// The staged next item's route is gone too.
					active.routeIDs, active.queued = result.RouteIDs, nil
					active.gaplessActive.Store(false)
				}
				if airplay == nil && result.MediaURL != "" {
					// Also after a failed seek: a renderer whose reply was lost
					// plays this. The monitor ignores positions of any other URL.
					active.load.MediaURL = result.MediaURL
					active.server.SeekOffset, active.seekOffset = request.Seconds, request.Seconds
				}
				if err != nil {
					s.lastError = "seek failed"
					if airplay != nil && result.Reloaded {
						// The refused restart stays queued on the kept
						// session: a monitor would replay it transcoded from
						// the start, or track it at a stale offset. End the cast.
						if c.cfg.Logger != nil {
							c.cfg.Logger.Error("Seek failed; playback stopped")
							c.cfg.Logger.Debug("Seek failure detail: " + err.Error())
						}
						active.cancel(playback.TerminalError)
						s.active, s.deferred, s.terminal = nil, nil, playback.TerminalError
						s.mutation, s.cleanup, s.state = true, true, PlaybackStateStopping
						c.cleanupTerminal(s.generation, active, playback.TerminalError)
						s.commit()
						response <- fail(request.RequestID, s.revision, err)
						return
					}
					c.startMonitor(active)
					s.resumeDeferredMonitor()
					response <- fail(request.RequestID, s.revision, err)
					return
				}
				switch {
				case airplay != nil:
					// A native seek inside produced HLS keeps its offset.
					if result.Restarted {
						active.server.SeekOffset = result.SeekOffset
						active.seekOffset = result.SeekOffset
					}
				case active.server.Transcode:
					s.reconcileGapless()
				case active.target.Protocol == "DLNA" && duration > 0:
					// Renderers resume on the next keyframe, past the target.
					active.seekHint = &playback.Position{Current: request.Seconds + 1, Duration: duration}
				}
				s.position, s.state = request.Seconds, PlaybackStatePlaying
				s.commit()
				if c.cfg.Logger != nil {
					c.cfg.Logger.Info("Seeked to " + playbackTime(request.Seconds) + " in " + active.media.Name)
				}
				c.startMonitor(active)
				s.resumeDeferredMonitor()
				response <- Result{RequestID: request.RequestID, Revision: s.revision}
			}}); enqueueErr != nil {
				response <- fail(request.RequestID, 0, enqueueErr)
			}
		})
	})
}

func (c *Controller) transportControl(ctx context.Context, mutation Mutation, state string, call func(context.Context, Transport) error) Result {
	if ctx == nil {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	return c.callResult(ctx, mutation.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(mutation); !result.OK() {
			response <- result
			return
		}
		if s.busy(mutation.RequestID, response) {
			return
		}
		if s.active == nil {
			response <- fail(mutation.RequestID, s.revision, ErrNoSession)
			return
		}
		s.mutation = true
		generation, transport := s.generation, s.active.transport
		c.goOwned(func() {
			ioCtx, cancel := operationContext(c.ctx, ctx, c.cfg.OperationTimeout)
			defer cancel()
			err := call(ioCtx, transport)
			if enqueueErr := c.enqueueInternal(message{fn: func(s *actorState) {
				if generation != s.generation {
					response <- fail(mutation.RequestID, s.revision, ErrBusy)
					return
				}
				s.mutation = false
				if err != nil {
					s.lastError = "control failed"
					s.resumeDeferredMonitor()
					response <- fail(mutation.RequestID, s.revision, err)
					return
				}
				previousState := s.state
				s.state = state
				s.commit()
				if c.cfg.Logger != nil && previousState != s.state {
					switch s.state {
					case PlaybackStatePaused:
						c.cfg.Logger.Info("Playback paused at " + playbackTime(s.position))
					case PlaybackStatePlaying:
						c.cfg.Logger.Info("Playback resumed at " + playbackTime(s.position))
					}
				}
				s.resumeDeferredMonitor()
				response <- Result{RequestID: mutation.RequestID, Revision: s.revision}
			}}); enqueueErr != nil {
				response <- fail(mutation.RequestID, 0, enqueueErr)
			}
		})
	})
}

// SetVolume sets renderer volume in the inclusive range 0..100.
func (c *Controller) SetVolume(ctx context.Context, mutation Mutation, volume int) Result {
	if volume < 0 || volume > 100 {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	return c.deviceControl(ctx, mutation, func(ctx context.Context, t Transport) error { return t.SetVolume(ctx, volume) }, func(s *actorState) { s.volume = volume })
}

// AdjustVolume changes renderer volume by exactly -1 or 1 and clamps 0..100.
func (c *Controller) AdjustVolume(ctx context.Context, mutation Mutation, delta int) Result {
	if delta != -1 && delta != 1 {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	volume := 0
	return c.deviceControl(ctx, mutation, func(ctx context.Context, t Transport) error {
		current, err := t.Volume(ctx)
		if err != nil {
			return err
		}
		volume = max(0, min(100, current+delta))
		return t.SetVolume(ctx, volume)
	}, func(s *actorState) { s.volume = volume })
}

// SetMute changes renderer mute state.
func (c *Controller) SetMute(ctx context.Context, mutation Mutation, muted bool) Result {
	return c.deviceControl(ctx, mutation, func(ctx context.Context, t Transport) error { return t.SetMute(ctx, muted) }, func(s *actorState) { s.muted = muted })
}

func (c *Controller) deviceControl(ctx context.Context, mutation Mutation, call func(context.Context, Transport) error, commit func(*actorState)) Result {
	if ctx == nil {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	return c.callResult(ctx, mutation.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(mutation); !result.OK() {
			response <- result
			return
		}
		if s.busy(mutation.RequestID, response) {
			return
		}
		var transport Transport
		var target playback.Device
		var transient bool
		if s.active != nil {
			transport, target = s.active.transport, s.active.target
			if transport == nil {
				response <- fail(mutation.RequestID, s.revision, errAdapterContract)
				return
			}
		} else {
			device, ok := s.selectedDevice()
			if !ok {
				response <- fail(mutation.RequestID, s.revision, ErrNoDevice)
				return
			}
			// A second AirPlay session would seize the receiver, and its
			// close would stop whatever is playing there.
			if device.Protocol == protocolAirPlay {
				response <- fail(mutation.RequestID, s.revision, ErrNoSession)
				return
			}
			target, transient = device, true
			if c.cfg.TransportFactory == nil {
				response <- fail(mutation.RequestID, s.revision, ErrInvalidOperation)
				return
			}
		}
		s.mutation = true
		generation := s.generation
		c.goOwned(func() {
			ioCtx, cancel := operationContext(c.ctx, ctx, c.cfg.OperationTimeout)
			defer cancel()
			var err error
			if transient {
				transport, err = c.cfg.TransportFactory.Open(ioCtx, target)
				if err == nil && transport == nil {
					err = fmt.Errorf("transport factory returned nil: %w", errAdapterContract)
				}
			}
			if err == nil {
				err = call(ioCtx, transport)
			}
			if transient && transport != nil {
				err = errors.Join(err, rendererCleanup(transport, c.cfg.OperationTimeout, func(ctx context.Context, transport Transport) error {
					return transport.Close(ctx)
				}))
			}
			if enqueueErr := c.enqueueInternal(message{fn: func(s *actorState) {
				if generation != s.generation {
					response <- fail(mutation.RequestID, s.revision, ErrBusy)
					return
				}
				s.mutation = false
				if err != nil {
					s.resumeDeferredMonitor()
					response <- fail(mutation.RequestID, s.revision, err)
					return
				}
				s.noteLevelSession(target, transient)
				commit(s)
				s.commit()
				s.resumeDeferredMonitor()
				response <- Result{RequestID: mutation.RequestID, Revision: s.revision}
			}}); enqueueErr != nil {
				response <- fail(mutation.RequestID, 0, enqueueErr)
			}
		})
	})
}

// noteLevelSession records whose level volume and muted are about to hold: an
// AirPlay session's mute is per session (receivers have no mute flag). A
// change of owner drops the mute: it belongs to the previous renderer, and
// only AirPlay monitors report mute, so it would stick to the new one.
func (s *actorState) noteLevelSession(target playback.Device, transient bool) {
	next := ""
	if !transient && target.Protocol == protocolAirPlay {
		next = target.ID
	}
	if s.levelSession != next {
		s.muted = false
	}
	s.levelSession = next
}

// HandleMonitorEvent accepts adapter monitor updates. Progress events may be
// dropped under pressure; terminal events are retained unless shutting down.
func (c *Controller) HandleMonitorEvent(_ context.Context, event playback.MonitorEvent) {
	if event.Terminal == "" && !event.GaplessPromoted {
		select {
		case <-c.ctx.Done():
		case c.callbacks <- event:
		default:
		}
		return
	}
	select {
	case <-c.ctx.Done():
		return
	case c.callbacks <- event:
	}
}

// HandleCallbackEvent adapts DLNA callback states into monitor events.
func (c *Controller) HandleCallbackEvent(_ context.Context, event httphandlers.CallbackEvent) {
	monitor := playback.MonitorEvent{Generation: event.Generation}
	switch event.TransportState {
	case PlaybackStatePlaying:
		monitor.State = PlaybackStatePlaying
	case "PAUSED_PLAYBACK":
		monitor.State = PlaybackStatePaused
	case PlaybackStateStopped:
		monitor.Terminal = playback.TerminalFinished
	default:
		return
	}
	c.HandleMonitorEvent(context.Background(), monitor)
}

func (s *actorState) monitor(event playback.MonitorEvent) {
	if s.active == nil || event.Generation != s.generation || event.Generation != s.active.generation {
		return
	}
	if event.TimerEpoch != 0 && event.TimerEpoch != s.active.imageEpoch {
		return
	}
	// A failed receiver session is dialed afresh for the next item. An
	// AirPlay item the receiver refused leaves its session usable.
	if hasReceiverSession(s.active.target) && event.Err != nil &&
		!(s.active.target.Protocol == protocolAirPlay && airplayRefused(event.Err)) {
		s.active.reusable = false
	}
	if event.GaplessPromoted && s.unwantedHandoff(event.GaplessURI) {
		// The active item did end: stop, loop or load the right one from here.
		event = playback.MonitorEvent{Generation: event.Generation, Terminal: playback.TerminalFinished}
	}
	if event.Terminal != "" && s.mutation {
		s.deferMonitor(event)
		return
	}
	changed := false
	if event.NextURIObserved && event.NextURI == gaplessUnsupportedURI {
		s.disableGapless()
	}
	promoted := event.GaplessPromoted && s.active.queued != nil && event.GaplessURI == s.active.queued.load.MediaURL && s.promoteGapless()
	if promoted {
		delete(s.gaplessStrikes, s.active.target.ID)
		changed = true
	}
	if s.active.media.Live != nil {
		// Renderers report arbitrary durations for endless streams.
		event.Duration = 0
	}
	if !promoted && (event.Position != 0 || event.Duration != 0) {
		if s.position != event.Position || s.duration != event.Duration {
			s.position, s.duration, changed = event.Position, event.Duration, true
		}
	}
	if event.VolumeKnown && (s.volume != event.Volume || s.muted != event.Muted) {
		// Renderer-side changes, e.g. an AirPlay receiver left muted.
		s.noteLevelSession(s.active.target, false)
		s.volume, s.muted, changed = event.Volume, event.Muted, true
	}
	if event.State != "" {
		previousState := s.state
		s.state = event.State
		if previousState != s.state {
			changed = true
			if s.controller.cfg.Logger != nil {
				switch s.state {
				case PlaybackStatePaused:
					s.controller.cfg.Logger.Info("Playback paused at " + playbackTime(s.position))
				case PlaybackStatePlaying:
					if previousState == PlaybackStatePaused {
						s.controller.cfg.Logger.Info("Playback resumed at " + playbackTime(s.position))
					}
				}
			}
		}
	}
	if event.ImageReady && s.active.kind == mediamodel.MediaKindImage && rendererReportsImage(s.active.target) && !s.active.imageReady {
		s.active.imageReady, changed = true, true
		s.syncImageTimer()
	}
	if event.Terminal == playback.TerminalFinished && s.active.load.VODHLS {
		// The receiver goes idle when its HLS encoder fails too: that is
		// an error to report, not media to follow.
		if server, ok := s.controller.cfg.MediaServer.(interface{ TranscodeError() error }); ok {
			if err := server.TranscodeError(); err != nil {
				event.Terminal, event.Err = playback.TerminalError, fmt.Errorf("%w: %w", errTranscodeFailed, err)
			}
		}
	}
	if event.Terminal != "" {
		if event.Terminal == playback.TerminalError && s.retryTranscoded(s.active, event.Err) {
			return
		}
		s.active.rendererStopped = s.active.target.Protocol == "DLNA" && event.DLNAStopped
		if event.Recovery == playback.RecoveryGaplessHandoffFailed {
			if s.gaplessStrikes == nil {
				s.gaplessStrikes = map[string]int{}
			}
			s.gaplessStrikes[s.active.target.ID]++
			if s.gaplessStrikes[s.active.target.ID] >= playback.GaplessHandoffStrikes {
				if s.gaplessUnsupported == nil {
					s.gaplessUnsupported = map[string]bool{}
				}
				s.gaplessUnsupported[s.active.target.ID] = true
			}
		}
		if s.controller.cfg.Logger != nil {
			if event.Recovery != "" {
				s.controller.cfg.Logger.Info("DLNA playback recovery: " + event.Recovery)
			}
			switch event.Terminal {
			case playback.TerminalFinished:
				s.controller.cfg.Logger.Info("Playback completed")
			case playback.TerminalError:
				if errors.Is(event.Err, errTranscodeFailed) {
					s.controller.cfg.Logger.Error("Video transcode failed; playback stopped")
				} else {
					s.controller.cfg.Logger.Error("Playback failed")
				}
				if event.Err != nil {
					s.controller.cfg.Logger.Debug("Playback failure detail: " + event.Err.Error())
				}
			}
		}
		s.terminal, s.state, changed = event.Terminal, PlaybackStateStopped, true
		if event.Terminal == playback.TerminalFinished && s.duration > 0 && isAirPlaySpeaker(s.active.target) {
			// A speaker reports the end while its last seconds still play,
			// past the last poll: it plays to the end.
			s.position = s.duration
		}
		if event.Terminal == playback.TerminalError {
			s.lastError = playbackFailure(event.Err)
		}
		active := s.active
		active.cancel(event.Terminal)
		advanced := playback.ShouldAdvance(event.Terminal, s.policy.LoopSelected, s.policy.AutoPlayNext) && s.followup(active)
		if !advanced {
			s.active = nil
			s.mutation, s.cleanup, s.state = true, true, PlaybackStateStopping
			s.controller.cleanupTerminal(s.generation, active, event.Terminal)
		}
	}
	if changed {
		s.commit()
	}
}

// disableGapless tears down staged gapless queueing for the active session when
// the renderer reports it cannot stage a next URI. The device is remembered so
// later tracks fall back to ordinary autoplay (driven by the terminal STOPPED)
// instead of re-attempting gapless on every session.
func (s *actorState) disableGapless() {
	active := s.active
	if active == nil || active.gaplessQueueing {
		return
	}
	if s.gaplessUnsupported == nil {
		s.gaplessUnsupported = map[string]bool{}
	}
	newlyMarked := !s.gaplessUnsupported[active.target.ID]
	s.gaplessUnsupported[active.target.ID] = true
	queued := active.queued
	active.queued = nil
	active.syncDLNAMonitor()
	active.gaplessActive.Store(false)
	if newlyMarked && s.controller.cfg.Logger != nil {
		s.controller.cfg.Logger.Info("Renderer does not support DLNA gapless playback; using ordinary autoplay")
	}
	if queued == nil {
		return
	}
	transport := active.transport
	routeIDs := queued.routeIDs
	s.controller.goOwned(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), s.controller.cfg.OperationTimeout)
		defer cleanupCancel()
		if gapless, ok := transport.(playback.DLNAGaplessTransport); ok {
			_ = gapless.ClearNext(cleanupCtx)
		}
		s.controller.removeRoutes(cleanupCtx, routeIDs)
	})
}

// unwantedHandoff reports whether the renderer started a staged item that it
// refused to clear and that the queue or policy no longer wants next.
func (s *actorState) unwantedHandoff(uri string) bool {
	queued := s.active.queued
	if queued == nil || !s.active.gaplessActive.Load() || uri != queued.load.MediaURL {
		return false
	}
	next := s.autoplayCandidate(s.active.itemID, s.active.target)
	return next == nil || next.item.ID() != queued.itemID
}

func (s *actorState) promoteGapless() bool {
	active := s.active
	if active == nil || active.queued == nil || !active.gaplessActive.Load() {
		return false
	}
	queued := active.queued
	oldRoutes := slices.Clone(active.routeIDs)
	active.itemID = queued.itemID
	active.media = queued.media
	active.choice = &mediaChoice{media: queued.media, subtitle: queued.subtitle, audioTrack: queued.server.AudioTrack}
	active.kind = queued.kind
	active.server = queued.server
	active.load = queued.load
	active.routeIDs = queued.routeIDs
	active.seekOffset = 0
	active.expectedDuration = int(queued.load.Duration)
	active.imageReady = true
	active.queued = nil
	active.syncDLNAMonitor()
	active.gaplessActive.Store(false)
	if index := queueIndex(s.queue, queued.itemID); index >= 0 {
		s.queue.SetCurrentIndex(index)
		s.mediaQueueID = queued.itemID
	}
	s.setSelectedMedia(queued.media)
	s.artworkID = mediaArtworkID(queued.media)
	s.position, s.duration = 0, 0
	s.state, s.terminal = PlaybackStatePlaying, ""
	s.syncImageTimer()
	if s.controller.cfg.Logger != nil {
		s.controller.cfg.Logger.Info("DLNA gapless playback started: " + queued.media.Name)
	}
	s.controller.goOwned(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), s.controller.cfg.OperationTimeout)
		defer cleanupCancel()
		s.controller.removeRoutes(cleanupCtx, oldRoutes)
	})
	s.reconcileGapless()
	return true
}

func (s *actorState) deferMonitor(event playback.MonitorEvent) {
	if s.deferred == nil {
		deferred := event
		s.deferred = &deferred
		return
	}
	if s.deferred.Terminal == playback.TerminalFinished {
		if s.deferred.Err == nil {
			s.deferred.Err = event.Err
		}
		return
	}
	if event.Terminal == playback.TerminalFinished {
		if event.Err == nil {
			event.Err = s.deferred.Err
		}
		s.deferred = &event
		return
	}
	if s.deferred.Err == nil {
		s.deferred.Err = event.Err
	}
}

func (c *Controller) cleanupTerminal(generation uint64, active *activeSession, reason playback.TerminalReason) {
	c.goOwned(func() {
		ioCtx, cancel := context.WithTimeout(context.Background(), c.cfg.OperationTimeout)
		var err error
		if reason == playback.TerminalFinished {
			err = transitionSession(ioCtx, active, c.cfg.MediaServer, c.cfg.OperationTimeout)
		} else {
			err = teardownSession(ioCtx, active, c.cfg.MediaServer, c.cfg.OperationTimeout, c.cfg.Logger)
		}
		cancel()
		_ = c.enqueueInternal(message{fn: func(s *actorState) {
			if generation != s.generation || !s.cleanup {
				return
			}
			s.mutation, s.cleanup, s.state = false, false, PlaybackStateStopped
			if err != nil {
				s.lastError = "playback cleanup failed"
			}
			s.commit()
		}})
	})
}

func (s *actorState) resumeDeferredMonitor() {
	if s.deferred == nil {
		return
	}
	event := *s.deferred
	s.deferred = nil
	s.monitor(event)
}

func (s *actorState) followup(previous *activeSession) bool {
	if s.mutation {
		return false
	}
	targetCopy := previous.target
	if s.policy.LoopSelected {
		request := s.replayRequest(previous.target, previous.itemID, previous.media, previous.choice)
		response := make(chan Result, 1)
		generation := s.generation
		s.beginPlay(request, response)
		return s.mutation && s.generation > generation
	}
	if s.queue == nil {
		return false
	}
	index := queueIndex(s.queue, previous.itemID)
	if index < 0 {
		return false
	}
	s.queue.SetCurrentIndex(index)
	// Desktop autoplay wraps, while manual next remains bounded. AdjacentIndex
	// excludes the current item, so singleton and only-current-type queues stop.
	target := s.queue.AdjacentIndex(1, s.policy.AutoPlaySameType, true)
	if target < 0 {
		return false
	}
	item, _ := s.queue.Item(target)
	if audioOnlyRefuses(previous.target, item.MediaKind()) {
		s.lastError = "device supports audio only"
		return false
	}
	response := make(chan Result, 1)
	generation := s.generation
	s.beginPlay(PlayRequest{QueueItemID: item.ID(), target: &targetCopy}, response)
	return s.mutation && s.generation > generation
}

// replayRequest plays itemID again, or media when it left the queue. It first
// restores the selection, which beginPlay takes captions and audio track from.
func (s *actorState) replayRequest(target playback.Device, itemID string, media MediaRef, choice *mediaChoice) PlayRequest {
	s.restoreSelection(media, choice)
	request := PlayRequest{target: &target}
	if queueIndex(s.queue, itemID) >= 0 {
		request.QueueItemID = itemID
	} else {
		request.media = &media
	}
	return request
}

// retryTranscoded replays an AirPlay video the receiver never started, now
// transcoded or tone-mapped (airplayRetry). It reports whether the replay
// began.
func (s *actorState) retryTranscoded(previous *activeSession, err error) bool {
	if s.mutation {
		return false
	}
	retry, sdr := airplayRetry(previous.target, previous.media, previous.kind, previous.server, previous.hdr, err)
	if !retry {
		return false
	}
	if s.controller.cfg.Logger != nil {
		s.controller.cfg.Logger.Warning(retryMessage(previous.media.Name, sdr))
	}
	request := s.replayRequest(previous.target, previous.itemID, previous.media, previous.choice)
	request.forceTranscode, request.forceSDR = true, sdr
	response := make(chan Result, 1)
	generation := s.generation
	s.beginPlay(request, response)
	return s.mutation && s.generation > generation
}

// Refresh performs one discovery refresh and commits its snapshot.
func (c *Controller) Refresh(ctx context.Context, mutation Mutation) Result {
	if ctx == nil {
		return fail(mutation.RequestID, 0, ErrInvalidOperation)
	}
	return c.callResult(ctx, mutation.RequestID, func(s *actorState, response chan<- Result) {
		if result := s.check(mutation); !result.OK() {
			response <- result
			return
		}
		if s.refreshing {
			response <- fail(mutation.RequestID, s.revision, ErrBusy)
			return
		}
		if c.cfg.Discovery == nil {
			response <- fail(mutation.RequestID, s.revision, ErrInvalidOperation)
			return
		}
		s.refreshing = true
		c.goOwned(func() {
			ioCtx, cancel := operationContext(c.ctx, ctx, c.cfg.OperationTimeout)
			defer cancel()
			err := c.cfg.Discovery.Refresh(ioCtx)
			if enqueueErr := c.enqueueInternal(message{fn: func(s *actorState) {
				s.refreshing = false
				if err != nil {
					response <- fail(mutation.RequestID, s.revision, err)
				} else {
					s.setDevices(c.cfg.Discovery.Snapshot())
					response <- Result{RequestID: mutation.RequestID, Revision: s.revision}
				}
			}}); enqueueErr != nil {
				response <- fail(mutation.RequestID, 0, enqueueErr)
			}
		})
	})
}

var _ playback.MonitorSink = (*Controller)(nil)
var _ httphandlers.CallbackEventSink = (*Controller)(nil)
