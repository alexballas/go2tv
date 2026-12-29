package playbackadapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/logging"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

const callbackQueueSize = 128

// Scanner adapts fresh legacy protocol discovery to playback discovery.
type Scanner struct {
	DLNADelay int
	ScanFunc  func(context.Context, int) ([]devices.Device, error)
}

func (s Scanner) Scan(ctx context.Context) ([]playback.Device, error) {
	scan := s.ScanFunc
	if scan == nil {
		scan = devices.ScanAllDevices
	}
	found, err := scan(ctx, s.DLNADelay)
	if err != nil {
		return nil, err
	}
	result := make([]playback.Device, 0, len(found))
	for _, device := range found {
		mapped := playback.Device{
			Name: device.Name, Protocol: device.Type, AudioOnly: device.IsAudioOnly,
			Endpoint: device.Addr,
		}
		if device.Type == devices.DeviceTypeAirPlay {
			// The AirPlay ID is the receiver's pairing ID, the credential key.
			mapped.PairingID = device.ID
		}
		result = append(result, mapped)
	}
	return result, nil
}

type callbackStream struct {
	events        chan playback.DLNACallbackEvent
	done          chan struct{}
	stopOnce      sync.Once
	suppressStops atomic.Bool
}

func newCallbackStream() *callbackStream {
	return &callbackStream{
		events: make(chan playback.DLNACallbackEvent, callbackQueueSize),
		done:   make(chan struct{}),
	}
}

func (s *callbackStream) close() { s.stopOnce.Do(func() { close(s.done) }) }

func (s *callbackStream) deliver(event playback.DLNACallbackEvent) {
	if strings.EqualFold(strings.TrimSpace(event.TransportState), "STOPPED") {
		if s.suppressStops.Load() {
			return
		}
		select {
		case s.events <- event:
		case <-s.done:
		}
		return
	}
	select {
	case s.events <- event:
	case <-s.done:
	default:
	}
}

// CallbackBridge is a stable HTTP callback target with generation-isolated streams.
type CallbackBridge struct {
	mu                sync.RWMutex
	session           *httphandlers.CallbackSession
	sessionGeneration uint64
	hasSession        bool
	activeGeneration  uint64
	hasActive         bool
	streams           map[uint64]*callbackStream
}

func NewCallbackBridge() *CallbackBridge {
	return &CallbackBridge{streams: make(map[uint64]*callbackStream)}
}

func (b *CallbackBridge) register(generation uint64) *callbackStream {
	b.mu.Lock()
	if b.hasActive && b.activeGeneration == generation {
		stream := b.streams[generation]
		if stream == nil {
			stream = newCallbackStream()
			b.streams[generation] = stream
		}
		b.mu.Unlock()
		return stream
	}

	oldSession := b.session
	b.session = nil
	b.hasSession = false
	for oldGeneration, stream := range b.streams {
		if oldGeneration == generation {
			continue
		}
		stream.close()
		delete(b.streams, oldGeneration)
	}
	stream := b.streams[generation]
	if stream == nil {
		stream = newCallbackStream()
		b.streams[generation] = stream
	}
	b.activeGeneration = generation
	b.hasActive = true
	b.mu.Unlock()

	if oldSession != nil {
		oldSession.Close()
	}
	return stream
}

func (b *CallbackBridge) replaceStream(generation uint64) (*callbackStream, error) {
	b.mu.Lock()
	if b.hasActive && b.activeGeneration != generation {
		b.mu.Unlock()
		return nil, errors.New("callback generation superseded")
	}
	oldStream := b.streams[generation]
	stream := newCallbackStream()
	if oldStream != nil {
		stream.suppressStops.Store(oldStream.suppressStops.Load())
	}
	b.streams[generation] = stream
	b.activeGeneration = generation
	b.hasActive = true
	var oldSession *httphandlers.CallbackSession
	if b.hasSession && b.sessionGeneration == generation {
		oldSession = b.session
		b.session = nil
		b.hasSession = false
	}
	b.mu.Unlock()
	if oldStream != nil {
		oldStream.close()
	}
	if oldSession != nil {
		oldSession.Close()
	}
	return stream, nil
}

func (b *CallbackBridge) currentStream(generation uint64) *callbackStream {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.hasActive || b.activeGeneration != generation {
		return nil
	}
	return b.streams[generation]
}

// SuppressCallbackStops controls STOPPED delivery for one callback generation.
func (b *CallbackBridge) SuppressCallbackStops(generation uint64, suppress bool) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.hasActive || b.activeGeneration != generation || b.streams[generation] == nil {
		return errors.New("callback generation unavailable")
	}
	b.streams[generation].suppressStops.Store(suppress)
	return nil
}

func (b *CallbackBridge) Events(generation uint64) <-chan playback.DLNACallbackEvent {
	b.mu.RLock()
	stream := b.streams[generation]
	b.mu.RUnlock()
	if stream == nil {
		return nil
	}
	return stream.events
}

func (b *CallbackBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.RLock()
	session := b.session
	b.mu.RUnlock()
	if session == nil {
		http.Error(w, "callback unavailable", http.StatusServiceUnavailable)
		return
	}
	session.Handler().ServeHTTP(w, r)
}

func (b *CallbackBridge) Configure(generation uint64, sid string, source net.IP, mediaType string, gap httphandlers.CallbackGapHandler) error {
	return b.configure(generation, sid, source, mediaType, func(*callbackStream) httphandlers.CallbackGapHandler { return gap })
}

func (b *CallbackBridge) configure(generation uint64, sid string, source net.IP, mediaType string, gap func(*callbackStream) httphandlers.CallbackGapHandler) error {
	stream := b.register(generation)
	session, err := httphandlers.NewCallbackSession(httphandlers.CallbackSessionConfig{
		Generation: generation, SID: sid, SourceIP: source, MediaType: mediaType,
		QueueSize: callbackQueueSize,
		Sink: httphandlers.CallbackEventSinkFunc(func(_ context.Context, event httphandlers.CallbackEvent) {
			stream.deliver(playback.DLNACallbackEvent{Generation: event.Generation, TransportState: event.TransportState})
		}),
		GapHandler: gap(stream),
	})
	if err != nil {
		return err
	}
	b.mu.Lock()
	if !b.hasActive || b.activeGeneration != generation || b.streams[generation] != stream {
		b.mu.Unlock()
		session.Close()
		return errors.New("callback generation superseded")
	}
	old := b.session
	b.session = session
	b.sessionGeneration = generation
	b.hasSession = true
	b.mu.Unlock()
	if old != nil {
		old.Close()
	}
	return nil
}

func (b *CallbackBridge) CloseGeneration(generation uint64) {
	b.mu.Lock()
	stream := b.streams[generation]
	delete(b.streams, generation)
	var session *httphandlers.CallbackSession
	if b.hasSession && b.sessionGeneration == generation {
		session = b.session
		b.session = nil
		b.hasSession = false
	}
	if b.hasActive && b.activeGeneration == generation {
		b.hasActive = false
	}
	b.mu.Unlock()
	if stream != nil {
		stream.close()
	}
	if session != nil {
		session.Close()
	}
}

func (b *CallbackBridge) Close() {
	b.mu.Lock()
	session := b.session
	b.session = nil
	b.hasSession = false
	b.hasActive = false
	streams := b.streams
	b.streams = make(map[uint64]*callbackStream)
	b.mu.Unlock()
	for _, stream := range streams {
		stream.close()
	}
	if session != nil {
		session.Close()
	}
}

type CallbackURLProvider interface {
	CallbackURL() string
}

type DLNAConfig struct {
	Endpoint    string
	LogOutput   io.Writer
	CallbackURL CallbackURLProvider
	Callbacks   *CallbackBridge
}

// DLNA preserves TVPayload SOAP fallback/logging while serializing contextual calls.
type DLNA struct {
	mu                 sync.Mutex
	payload            *soapcalls.TVPayload
	callbackURL        CallbackURLProvider
	callbacks          *CallbackBridge
	sid                string
	mediaType          string
	callbackGeneration uint64
	callbacksRequested bool
	callbacksActive    bool
	callbackEpoch      uint64
	stopGate           playback.DLNAStopGate
	lifetimeCancel     context.CancelFunc
	// SetNext rewrites payload media fields, so RetryStart reloads from these.
	loaded, staged *playback.LoadRequest
}

func applyLoadRequest(p *soapcalls.TVPayload, req playback.LoadRequest) {
	p.MediaURL, p.MediaType, p.SubtitlesURL = req.MediaURL, req.MediaType, req.SubtitleURL
	p.Seekable = req.Seekable
	p.Transcode = req.Transcode
	p.MediaDuration = req.Duration
	p.Metadata = req.Metadata
}

func NewDLNA(ctx context.Context, cfg DLNAConfig) (*DLNA, error) {
	if ctx == nil {
		return nil, errors.New("DLNA context required")
	}
	payload, err := soapcalls.NewTVPayload(&soapcalls.Options{Ctx: ctx, DMR: cfg.Endpoint, LogOutput: cfg.LogOutput})
	if err != nil {
		return nil, fmt.Errorf("open DLNA transport: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	payload.SetContext(lifetime)
	return &DLNA{payload: payload, callbackURL: cfg.CallbackURL, callbacks: cfg.Callbacks, lifetimeCancel: cancel}, nil
}

func (d *DLNA) call(ctx context.Context, fn func(*soapcalls.TVPayload) error) error {
	if ctx == nil {
		return errors.New("DLNA context required")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return fn(d.payload)
}

func (d *DLNA) Load(ctx context.Context, req playback.LoadRequest) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		if d.callbacks != nil && d.callbacksRequested {
			if _, err := d.callbacks.replaceStream(d.callbackGeneration); err != nil {
				return err
			}
			d.callbackEpoch++
		}
		previousSID := d.sid
		knownSubscriptions := make(map[string]struct{})
		for _, sid := range p.SubscriptionIDs() {
			knownSubscriptions[sid] = struct{}{}
		}
		applyLoadRequest(p, req)
		d.loaded, d.staged = &req, nil
		d.mediaType = req.MediaType
		d.sid = ""
		d.callbacksActive = false
		d.stopGate.Reset()
		if d.callbackURL != nil && d.callbackURL.CallbackURL() != "" {
			p.CallbackURL = d.callbackURL.CallbackURL()
			if err := p.GetProtocolInfoContext(ctx); err != nil {
				return err
			}
			if err := p.SubscribeSoapCallContext(ctx, ""); err != nil {
				return err
			}
			ids := p.SubscriptionIDs()
			for _, sid := range ids {
				if _, existed := knownSubscriptions[sid]; !existed {
					d.sid = sid
					break
				}
			}
			if d.sid == "" {
				for _, sid := range ids {
					if sid == previousSID {
						d.sid = sid
						break
					}
				}
			}
			if d.sid == "" && len(ids) > 0 {
				d.sid = ids[len(ids)-1]
			}
			if err := d.configureCallbacksLocked(); err != nil {
				return err
			}
		}
		return p.SetAVTransportURIContext(ctx)
	})
}

func (d *DLNA) ActivateCallbacks(generation uint64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.callbacks == nil {
		return nil
	}
	if !d.callbacksRequested || d.callbackGeneration != generation {
		d.callbackGeneration = generation
		d.callbacksRequested = true
		d.callbacksActive = false
		d.callbackEpoch++
		d.callbacks.register(generation)
	}
	if d.callbacksActive {
		return nil
	}
	return d.configureCallbacksLocked()
}

func (d *DLNA) configureCallbacksLocked() error {
	if d.callbacks == nil || !d.callbacksRequested || d.sid == "" {
		return nil
	}
	generation, sid, epoch := d.callbackGeneration, d.sid, d.callbackEpoch
	source, _ := netip.ParseAddr(d.payload.PinnedIP) // an IPv6 zone is dropped below
	if err := d.callbacks.configure(generation, sid, net.IP(source.AsSlice()), d.mediaType, func(stream *callbackStream) httphandlers.CallbackGapHandler {
		return callbackGapRecovery{dlna: d, generation: generation, sid: sid, epoch: epoch, stream: stream}
	}); err != nil {
		return err
	}
	d.callbacksActive = true
	return nil
}

// SuppressCallbackStops controls intentional STOPPED callbacks during a reload.
func (d *DLNA) SuppressCallbackStops(generation uint64, suppress bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.callbacks == nil {
		return nil
	}
	if !d.callbacksRequested || d.callbackGeneration != generation {
		return errors.New("callback generation superseded")
	}
	return d.callbacks.SuppressCallbackStops(generation, suppress)
}

type callbackGapRecovery struct {
	dlna       *DLNA
	generation uint64
	sid        string
	epoch      uint64
	stream     *callbackStream
}

func (r callbackGapRecovery) CallbackGap(ctx context.Context, _ string, previous, next uint32) {
	r.dlna.recoverCallbackGap(ctx, r, previous, next)
}

func (d *DLNA) CallbackGap(ctx context.Context, sid string, _, _ uint32) {
	d.mu.Lock()
	if d.callbacks == nil || !d.callbacksActive || sid != d.sid {
		d.mu.Unlock()
		return
	}
	recovery := callbackGapRecovery{
		dlna: d, generation: d.callbackGeneration, sid: sid,
		epoch: d.callbackEpoch, stream: d.callbacks.currentStream(d.callbackGeneration),
	}
	d.mu.Unlock()
	d.recoverCallbackGap(ctx, recovery, 0, 0)
}

func (d *DLNA) recoverCallbackGap(ctx context.Context, recovery callbackGapRecovery, _, _ uint32) {
	if ctx == nil || recovery.stream == nil {
		return
	}
	d.mu.Lock()
	if d.callbacks == nil || !d.callbacksActive ||
		d.callbackGeneration != recovery.generation || d.callbackEpoch != recovery.epoch || d.sid != recovery.sid {
		d.mu.Unlock()
		return
	}
	_ = d.payload.SubscribeSoapCallContext(ctx, recovery.sid)
	values, err := d.payload.GetTransportInfoContext(ctx)
	if err != nil || len(values) == 0 {
		d.mu.Unlock()
		return
	}
	state := strings.ToUpper(strings.TrimSpace(values[0]))
	d.mu.Unlock()
	if state != "" {
		recovery.stream.deliver(playback.DLNACallbackEvent{Generation: recovery.generation, TransportState: state})
	}
}

func (d *DLNA) Play(ctx context.Context) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error { return p.PlayPauseStopSoapCallContext(ctx, "Play") })
}

// RetryStart re-sends a start the renderer acknowledged but never began.
// SetAVTransportURI drops the renderer's staged item, so it is staged again.
func (d *DLNA) RetryStart(ctx context.Context, uri string, reload bool) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		if reload && d.loaded != nil && d.loaded.MediaURL == uri {
			applyLoadRequest(p, *d.loaded)
			if err := p.SetAVTransportURIContext(ctx); err != nil {
				return err
			}
			if d.staged != nil {
				applyLoadRequest(p, *d.staged)
				if err := p.SetNextAVTransportURIContext(ctx, false); err != nil {
					return err
				}
			}
		}
		return p.PlayPauseStopSoapCallContext(ctx, "Play")
	})
}
func (d *DLNA) Pause(ctx context.Context) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error { return p.PlayPauseStopSoapCallContext(ctx, "Pause") })
}
func (d *DLNA) Stop(ctx context.Context) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error { return p.SendtoTVContext(ctx, "Stop") })
}
func (d *DLNA) Seek(ctx context.Context, value string) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error { return p.SeekSoapCallContext(ctx, value) })
}

func (d *DLNA) SetNext(ctx context.Context, req playback.LoadRequest) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		applyLoadRequest(p, req)
		d.staged = &req
		return p.SetNextAVTransportURIContext(ctx, false)
	})
}

func (d *DLNA) NextURI(ctx context.Context) (string, error) {
	var nextURI string
	err := d.call(ctx, func(p *soapcalls.TVPayload) error {
		var err error
		info, err := p.GetMediaInfoContext(ctx)
		nextURI = info.NextURI
		return err
	})
	return nextURI, err
}

func (d *DLNA) MediaInfo(ctx context.Context) (string, string, error) {
	var info soapcalls.MediaInfo
	err := d.call(ctx, func(p *soapcalls.TVPayload) error {
		var err error
		info, err = p.GetMediaInfoContext(ctx)
		return err
	})
	return info.CurrentURI, info.NextURI, err
}

func (d *DLNA) TransportState(ctx context.Context) (string, error) {
	var state string
	err := d.call(ctx, func(p *soapcalls.TVPayload) error {
		values, err := p.GetTransportInfoContext(ctx)
		if err == nil {
			state = values[0]
		}
		return err
	})
	return state, err
}

func (d *DLNA) ClearNext(ctx context.Context) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		d.staged = nil
		return p.SetNextAVTransportURIContext(ctx, true)
	})
}

func (d *DLNA) Position(ctx context.Context) (playback.Position, error) {
	var result playback.Position
	err := d.call(ctx, func(p *soapcalls.TVPayload) error {
		values, err := p.GetPositionInfoContext(ctx)
		if err != nil {
			return err
		}
		result.TrackURI = values.TrackURI
		if duration, durationErr := parseClock(values.TrackDuration); durationErr == nil {
			result.Duration = duration
		}
		result.Current, err = parseClock(values.RelTime)
		return err
	})
	return result, err
}

func (d *DLNA) Volume(ctx context.Context) (int, error) {
	var volume int
	err := d.call(ctx, func(p *soapcalls.TVPayload) error {
		var err error
		volume, err = p.GetVolumeSoapCallContext(ctx)
		return err
	})
	return volume, err
}
func (d *DLNA) SetVolume(ctx context.Context, volume int) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error { return p.SetVolumeSoapCallContext(ctx, strconv.Itoa(volume)) })
}
func (d *DLNA) SetMute(ctx context.Context, muted bool) error {
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		if muted {
			return p.SetMuteSoapCallContext(ctx, "1")
		}
		return p.SetMuteSoapCallContext(ctx, "0")
	})
}

func (d *DLNA) Close(ctx context.Context) error {
	if d.lifetimeCancel != nil {
		defer d.lifetimeCancel()
	}
	return d.call(ctx, func(p *soapcalls.TVPayload) error {
		first := p.CleanupSubscriptionsContext(ctx)
		if d.callbacks != nil && d.callbacksRequested {
			d.callbacks.CloseGeneration(d.callbackGeneration)
			d.callbacksActive = false
			d.callbackEpoch++
		}
		return first
	})
}

func parseClock(value string) (int, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("invalid renderer time %q", value)
	}
	hours, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, err
	}
	minutes, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, err
	}
	seconds, err := strconv.ParseFloat(parts[2], 64)
	if err != nil {
		return 0, err
	}
	return hours*3600 + minutes*60 + int(seconds), nil
}

// Chromecast preserves CastClient retry/reconnect/logging behavior.
type Chromecast struct {
	mu        sync.Mutex
	client    *castprotocol.CastClient
	interrupt func() error
}

type chromecastStatusResult struct {
	status playback.CastStatus
	err    error
}

func NewChromecast(endpoint string, logOutput io.Writer) (*Chromecast, error) {
	client, err := castprotocol.NewCastClient(endpoint)
	if err != nil {
		return nil, err
	}
	client.LogOutput = logOutput
	return &Chromecast{client: client, interrupt: func() error { return client.Close(false) }}, nil
}

func (c *Chromecast) call(ctx context.Context, fn func() error) error {
	if ctx == nil {
		return errors.New("Chromecast context required")
	}
	return interruptibleCall(ctx, &c.mu, c.interrupt, fn)
}

// interruptibleCall runs fn under mu. Cancelling ctx while fn runs calls
// interrupt (which must make fn return) and waits for fn; a call cancelled
// while still queued returns without interrupting the running one.
func interruptibleCall(ctx context.Context, mu *sync.Mutex, interrupt func() error, fn func() error) error {
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		result <- func() error {
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			close(started)
			return fn()
		}()
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
	}

	// A canceled queued call must not interrupt the operation currently holding
	// the mutex. Wait until this call either starts or rejects cancellation.
	select {
	case err := <-result:
		return err
	case <-started:
	}
	select {
	case err := <-result:
		return err
	default:
	}

	interruptDone := make(chan struct{})
	go func() {
		if interrupt != nil {
			_ = interrupt()
		}
		close(interruptDone)
	}()
	<-result
	<-interruptDone
	return ctx.Err()
}

// statusCall lets a canceled monitor return without closing the shared Cast
// connection. The in-flight status request finishes under the adapter mutex,
// then a replacement load can reuse the same receiver session.
func (c *Chromecast) statusCall(ctx context.Context, fn func() (playback.CastStatus, error)) (playback.CastStatus, error) {
	if ctx == nil {
		return playback.CastStatus{}, errors.New("Chromecast context required")
	}
	result := make(chan chromecastStatusResult, 1)
	go func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			result <- chromecastStatusResult{err: err}
			return
		}
		status, err := fn()
		result <- chromecastStatusResult{status: status, err: err}
	}()
	select {
	case got := <-result:
		return got.status, got.err
	case <-ctx.Done():
		return playback.CastStatus{}, ctx.Err()
	}
}

func (c *Chromecast) Connect(ctx context.Context) error { return c.call(ctx, c.client.Connect) }
func (c *Chromecast) Load(ctx context.Context, req playback.LoadRequest) error {
	return c.call(ctx, func() error {
		return c.client.LoadMedia(castLoadRequest(req))
	})
}
func (c *Chromecast) LoadOnExisting(ctx context.Context, req playback.LoadRequest) error {
	return c.call(ctx, func() error {
		return c.client.LoadMediaOnExisting(castLoadRequest(req))
	})
}
func castLoadRequest(req playback.LoadRequest) castprotocol.LoadRequest {
	load := castprotocol.LoadRequest{MediaURL: req.MediaURL, ContentType: req.MediaType, Metadata: req.Metadata, StartTime: req.Start, Duration: float64(req.Duration), SubtitleURL: req.SubtitleURL, TorrentSubtitleURL: req.TorrentSubtitleURL, Live: req.Live}
	if req.VODHLS {
		load = load.WithHLS(req.MediaURL)
	}
	return load
}

// SetTrackTitle shows a live stream's current track without reloading it.
func (c *Chromecast) SetTrackTitle(ctx context.Context, title string) error {
	return c.call(ctx, func() error { return c.client.SetTrackTitle(title) })
}

func (c *Chromecast) Play(ctx context.Context) error  { return c.call(ctx, c.client.Play) }
func (c *Chromecast) Pause(ctx context.Context) error { return c.call(ctx, c.client.Pause) }
func (c *Chromecast) Stop(ctx context.Context) error  { return c.call(ctx, c.client.Stop) }
func (c *Chromecast) Seek(ctx context.Context, seconds int) error {
	return c.call(ctx, func() error { return c.client.Seek(seconds) })
}
func (c *Chromecast) Close(ctx context.Context) error {
	return c.call(ctx, func() error { return c.client.Close(false) })
}
func (c *Chromecast) Volume(ctx context.Context) (int, error) {
	var volume int
	err := c.call(ctx, func() error {
		status, err := c.client.GetStatus()
		if err != nil {
			return err
		}
		volume = max(0, min(100, int(math.Round(float64(status.Volume)*100))))
		return nil
	})
	return volume, err
}
func (c *Chromecast) SetVolume(ctx context.Context, volume int) error {
	return c.call(ctx, func() error { return c.client.SetVolume(float32(volume) / 100) })
}
func (c *Chromecast) SetMute(ctx context.Context, muted bool) error {
	return c.call(ctx, func() error { return c.client.SetMuted(muted) })
}
func (c *Chromecast) Status(ctx context.Context) (playback.CastStatus, error) {
	return c.statusCall(ctx, func() (playback.CastStatus, error) {
		status, err := c.client.GetStatus()
		if err != nil {
			return playback.CastStatus{}, err
		}
		return playback.CastStatus{
			PlayerState: status.PlayerState,
			Current:     int(status.CurrentTime),
			Duration:    int(status.Duration),
			ContentType: status.ContentType,
			MediaTitle:  status.MediaTitle,
		}, nil
	})
}

// AirPlay drives one receiver through the airplaycast facade. Calls are
// serialised like Chromecast; Status never waits for them, so a monitor sees
// BUFFERING with the new ItemID while a load runs.
type AirPlay struct {
	mu     sync.Mutex
	client *airplaycast.Client

	formMu      sync.Mutex
	image, live bool // last loaded item, for the monitor
}

func newAirPlay(client *airplaycast.Client) *AirPlay {
	return &AirPlay{client: client}
}

// call runs fn serialised; cancelling ctx mid call force-closes the client,
// which ends the receiver session. fn gets a deadline a little earlier than
// ctx's: a request the receiver left unanswered, as in a network dropout,
// then fails on its own and keeps the session.
func (a *AirPlay) call(ctx context.Context, fn func(context.Context) error) error {
	if ctx == nil {
		return errors.New("AirPlay context required")
	}
	inner, cancel := earlierDeadline(ctx)
	defer cancel()
	return interruptibleCall(ctx, &a.mu, a.client.ForceClose, func() error { return fn(inner) })
}

// airplayCallMargin is how much earlier than its operation an AirPlay call
// times out (at most a quarter of the time left).
const airplayCallMargin = time.Second

func earlierDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	margin := min(airplayCallMargin, time.Until(dl)/4)
	return context.WithDeadline(ctx, dl.Add(-margin))
}

func (a *AirPlay) connect(ctx context.Context) error {
	return airplayErr("AirPlay.Connect", a.call(ctx, a.client.Connect))
}

// Load plays req and returns once the receiver plays it. A receiver that
// never starts it fails with playback.ErrAirPlayNotStarted, one that drops it
// with playback.ErrAirPlayFailed.
func (a *AirPlay) Load(ctx context.Context, req playback.LoadRequest) error {
	return a.load(ctx, "AirPlay.Load", req)
}

// LoadOnExisting is Load: the facade replaces the queued item on the open session.
func (a *AirPlay) LoadOnExisting(ctx context.Context, req playback.LoadRequest) error {
	return a.load(ctx, "AirPlay.LoadOnExisting", req)
}

func (a *AirPlay) load(ctx context.Context, op string, req playback.LoadRequest) error {
	load := airplayLoadRequest(req)
	err := a.call(ctx, func(ctx context.Context) error { return a.client.Load(ctx, load) })
	if err == nil {
		a.formMu.Lock()
		a.image, a.live = load.Image, load.Live
		a.formMu.Unlock()
		return nil
	}
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, airplay.ErrCannotFetch):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlayCannotFetch, err)
	case errors.Is(err, airplay.ErrCouldNotPlay):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlayNotStarted, err)
	case errors.Is(err, airplay.ErrRefused):
		// Stopped or dropped before playing: a verdict on the item, not
		// the session, which stays for the next load.
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlayFailed, err)
	}
	return airplayErr(op, err)
}

func (a *AirPlay) loadedForm() (image, live bool) {
	a.formMu.Lock()
	defer a.formMu.Unlock()
	return a.image, a.live
}

// airplayLoadRequest picks how the receiver queues req. Non-live HLS (the
// server's growing EVENT playlists, VOD) plays as a file, verified on macOS;
// live HLS is queued as a stream, which the facade retries as a file when
// refused. Subtitles reach AirPlay only as the HLS master's WebVTT rendition.
func airplayLoadRequest(req playback.LoadRequest) airplaycast.LoadRequest {
	out := airplaycast.LoadRequest{
		URL: req.MediaURL, Start: time.Duration(max(req.Start, 0)) * time.Second,
		Live: req.Live, SubtitleTrack: -1, Transcoded: req.Transcode,
		Duration: time.Duration(max(req.Duration, 0) * float64(time.Second)),
	}
	hls := utils.IsHLSStream(req.MediaURL, req.MediaType)
	switch {
	case strings.HasPrefix(strings.ToLower(req.MediaType), "image/"):
		out.Image, out.MediaType = true, airplay.MediaTypeFile
	case hls && req.Live:
		out.MediaType = airplay.MediaTypeStreaming
	case hls, strings.TrimSpace(req.MediaType) != "":
		out.MediaType = airplay.MediaTypeFile
	}
	if hls && (req.SubtitleURL != "" || req.TorrentSubtitleURL != "") {
		out.SubtitleTrack = 0
	}
	return out
}

// Play resumes a paused item; it does nothing while the item plays.
func (a *AirPlay) Play(ctx context.Context) error {
	return airplayErr("AirPlay.Play", a.call(ctx, a.client.Play))
}

func (a *AirPlay) Pause(ctx context.Context) error {
	return airplayErr("AirPlay.Pause", a.call(ctx, a.client.Pause))
}

// Stop ends the receiver session; the next Load reconnects.
func (a *AirPlay) Stop(ctx context.Context) error {
	return airplayErr("AirPlay.Stop", a.call(ctx, func(context.Context) error { return a.client.Stop() }))
}

// Finish ends the session after the queue ran out: a speaker plays out the
// last seconds it buffered first (Stop cuts them).
func (a *AirPlay) Finish(ctx context.Context) error {
	return airplayErr("AirPlay.Finish", a.call(ctx, func(context.Context) error { return a.client.Finish() }))
}

func (a *AirPlay) Seek(ctx context.Context, seconds int) error {
	return airplayErr("AirPlay.Seek", a.call(ctx, func(ctx context.Context) error { return a.client.Seek(ctx, seconds) }))
}

// Close ends the client for good; running calls are cut short first.
func (a *AirPlay) Close(ctx context.Context) error {
	_ = a.client.ForceClose()
	return airplayErr("AirPlay.Close", a.call(ctx, func(context.Context) error { return a.client.Close() }))
}

func (a *AirPlay) Volume(ctx context.Context) (int, error) {
	var volume int
	err := a.call(ctx, func(ctx context.Context) error {
		var err error
		volume, err = a.client.Volume(ctx)
		return err
	})
	return volume, airplayErr("AirPlay.Volume", err)
}

func (a *AirPlay) SetVolume(ctx context.Context, volume int) error {
	return airplayErr("AirPlay.SetVolume", a.call(ctx, func(ctx context.Context) error { return a.client.SetVolume(ctx, volume) }))
}

// SetMute silences the receiver (it has no mute flag) or restores the level.
func (a *AirPlay) SetMute(ctx context.Context, muted bool) error {
	return airplayErr("AirPlay.SetMute", a.call(ctx, func(ctx context.Context) error { return a.client.SetMuted(ctx, muted) }))
}

// Status never closes the session: a cancelled poll only returns.
func (a *AirPlay) Status(ctx context.Context) (playback.AirPlayStatus, error) {
	if ctx == nil {
		return playback.AirPlayStatus{}, errors.New("AirPlay context required")
	}
	st, err := a.client.GetStatus(ctx)
	if err != nil {
		return playback.AirPlayStatus{}, fmt.Errorf("AirPlay.Status: %w", err)
	}
	return playback.AirPlayStatus{
		PlayerState: st.PlayerState, IdleReason: st.IdleReason,
		Current: int(st.Current), Duration: int(st.Duration), SeekableEnd: int(st.SeekableEnd),
		ItemID: st.ItemID, Live: st.Live,
		Volume: st.Volume, VolumeKnown: st.VolumeKnown, Muted: st.Muted,
	}, nil
}

// airplayErr maps facade failures onto the playback sentinels the controller
// reports as codes.
func airplayErr(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, airplaycast.ErrPairingRequired):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrPairingRequired, err)
	case airplaycast.NotAccepted(err):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrNotAccepted, err)
	// Fixable on this computer: not "unsupported" like other ErrNeedsPTP.
	case errors.Is(err, airplay.ErrPTPPorts):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlayPTPPorts, err)
	case errors.Is(err, airplay.ErrNoPTPReply):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlayNoPTPReply, err)
	case errors.Is(err, airplay.ErrSetupRefused):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrAirPlaySetupRefused, err)
	case errors.Is(err, airplaycast.ErrUnsupportedReceiver), errors.Is(err, airplaycast.ErrVolumeUnsupported),
		errors.Is(err, airplay.ErrNeedsPTP):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrUnsupported, err)
	case errors.Is(err, airplaycast.ErrNotSeekable):
		return fmt.Errorf("%s: %w: %w", op, playback.ErrSeekUnsupported, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

type Factory struct {
	LogOutput   io.Writer
	CallbackURL CallbackURLProvider
	Callbacks   *CallbackBridge
	// AirPlayStore holds AirPlay pairings; nil means none are stored.
	AirPlayStore airplaycreds.Store
	// AirPlayAcceptPrompt runs, from the dialing goroutine, while a receiver
	// holds the connection behind its "would like to AirPlay" prompt.
	AirPlayAcceptPrompt func(playback.Device)
	// FFmpegPath decodes AirPlay speaker audio; empty is the platform default.
	FFmpegPath string

	// Test seams; nil uses the network.
	airplayDial      airplaycast.Dialer
	airplayDialAudio airplaycast.AudioDialer
	airplayProbe     airplaycast.ProbeFunc
}

func (f *Factory) Open(ctx context.Context, device playback.Device) (playback.Transport, error) {
	switch device.Protocol {
	case devices.DeviceTypeDLNA:
		return NewDLNA(ctx, DLNAConfig{Endpoint: device.Endpoint, LogOutput: f.LogOutput, CallbackURL: f.CallbackURL, Callbacks: f.Callbacks})
	case devices.DeviceTypeChromecast:
		cast, err := NewChromecast(device.Endpoint, f.LogOutput)
		if err != nil {
			return nil, err
		}
		if err := cast.Connect(ctx); err != nil {
			_ = cast.Close(context.Background())
			return nil, err
		}
		return cast, nil
	case devices.DeviceTypeAirPlay:
		ap, err := f.openAirPlay(ctx, device)
		if err != nil {
			return nil, err // no typed-nil transport
		}
		return ap, nil
	default:
		return nil, fmt.Errorf("unsupported renderer protocol %q", device.Protocol)
	}
}

// openAirPlay connects with stored or transient credentials; a receiver that
// needs a PIN pairing fails with playback.ErrPairingRequired.
func (f *Factory) openAirPlay(ctx context.Context, device playback.Device) (*AirPlay, error) {
	info, mode := airplayReceiver(device)
	cfg := airplaycast.Config{
		Addr: device.Endpoint, PairingID: device.PairingID, Name: device.Name,
		DeviceID: info.DeviceID, Model: info.Model, Features: info.Features,
		Mode: mode, Store: f.AirPlayStore,
		Dial: f.airplayDial, Probe: f.airplayProbe,
		// Speakers stream the served media's audio, decoded here.
		AudioOnly: device.AudioOnly, FFmpegPath: f.FFmpegPath, DialAudio: f.airplayDialAudio,
	}
	if f.LogOutput != nil {
		cfg.Logger = logging.NewJSON(f.LogOutput)
	}
	if prompt := f.AirPlayAcceptPrompt; prompt != nil {
		cfg.OnAcceptPrompt = func() { prompt(device) }
	}
	ap := newAirPlay(airplaycast.New(cfg))
	if err := ap.connect(ctx); err != nil {
		_ = ap.client.ForceClose()
		return nil, fmt.Errorf("Factory.Open: %w", err)
	}
	return ap, nil
}

// airplayReceiver is what discovery announced and its mode; unknown makes the
// facade probe the receiver.
func airplayReceiver(device playback.Device) (airplay.ReceiverInfo, airplay.PairingMode) {
	if info, ok := devices.AirPlayReceiverFor(device.PairingID, device.Endpoint); ok {
		return info, info.PairingMode()
	}
	// A GUI-managed child runs no discovery; the parent sends what it saw.
	return airplay.ReceiverInfo{DeviceID: device.DeviceID, Model: device.Model}, airplay.ParsePairingMode(device.PairingMode)
}

func RunMonitor(ctx context.Context, cfg playback.MonitorConfig, device playback.Device, transport playback.Transport) {
	generation, sink := cfg.Generation, cfg.Sink
	if sink == nil {
		return
	}
	switch typed := transport.(type) {
	case *DLNA:
		if err := typed.ActivateCallbacks(generation); err != nil {
			sink.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: generation, Terminal: playback.TerminalError, Err: err})
			return
		}
		var callbacks <-chan playback.DLNACallbackEvent
		if typed.callbacks != nil {
			callbacks = typed.callbacks.Events(generation)
		}
		cfg.DLNAStopGate = &typed.stopGate
		playback.RunDLNAMonitor(ctx, cfg, typed, callbacks)
	case *Chromecast:
		playback.RunChromecastMonitor(ctx, playback.ChromecastMonitorConfig{MonitorConfig: cfg}, typed)
	case *AirPlay:
		image, live := typed.loadedForm()
		playback.RunAirPlayMonitor(ctx, playback.AirPlayMonitorConfig{
			MonitorConfig: cfg, Image: image, Live: live, Transcoding: cfg.AirPlayTranscoding,
		}, typed)
	default:
		sink.HandleMonitorEvent(ctx, playback.MonitorEvent{Generation: generation, Terminal: playback.TerminalError, Err: fmt.Errorf("monitor unavailable for %s", device.Protocol)})
	}
}

var (
	_ playback.DiscoveryScanner          = Scanner{}
	_ playback.DLNATransport             = (*DLNA)(nil)
	_ playback.DLNAGaplessTransport      = (*DLNA)(nil)
	_ playback.DLNAStartupRetryTransport = (*DLNA)(nil)
	_ playback.Transport                 = (*DLNA)(nil)
	_ playback.ChromecastTransport       = (*Chromecast)(nil)
	_ playback.Transport                 = (*Chromecast)(nil)
	_ playback.AirPlayTransport          = (*AirPlay)(nil)
	_ playback.Transport                 = (*AirPlay)(nil)
)
