package airplaycli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

const (
	// maxStatusErrors is how many failed status polls in a row end playback.
	maxStatusErrors = 3
	// lookupWait bounds Discover's wait for mDNS to announce a target.
	lookupWait = 1500 * time.Millisecond
)

// pollInterval is how often UIs read the receiver status.
var pollInterval = time.Second

var (
	// ErrLiveSeek reports a skip on a live stream.
	ErrLiveSeek = errors.New("seeking unavailable for live")
	// ErrPlaybackFailed reports a receiver that stopped the item with an error.
	ErrPlaybackFailed = errors.New("the receiver stopped playback with an error")
	// ErrConnectionLost reports a receiver that no longer answers.
	ErrConnectionLost = errors.New("lost connection to the receiver")
	// ErrRestartFailed reports a seek restart that ended the cast.
	ErrRestartFailed = errors.New("could not restart playback at the new position")
)

// Config describes one CLI cast.
type Config struct {
	// Target is the airplay://host:port receiver.
	Target string
	// Name is the receiver's display name; empty uses the host.
	Name string
	// MediaPath is a local file or torrent logical path; with Stdin it only
	// names the stream. MediaURL is a remote URL and wins over MediaPath.
	MediaPath, MediaURL string
	// MediaType is the MIME type when known.
	MediaType    string
	SubtitlePath string
	// Live marks the media as an endless stream.
	Live bool
	// Transcode forces a transcode; Burn renders subtitles into the video.
	Transcode, Burn bool
	// AudioTrack is the one-based -a override, 0 = default; AudioLabel names it.
	AudioTrack int
	AudioLabel string
	// FFmpegPath is empty for the platform default.
	FFmpegPath string
	// Stdin is piped media; it is transcoded and Run owns it.
	Stdin io.ReadCloser
	// TorrentSource burns automatic torrent captions (castsubtitles.TorrentSource).
	TorrentSource mediasource.Source
	Store         airplaycreds.Store
	// Out receives progress lines; nil is stdout.
	Out io.Writer
	// Program is the command the pairing hint names; empty is "go2tv".
	Program string
}

// UI shows playback until it ends or ctx is done. It must not touch the
// terminal after it returns; Run then stops the receiver and cleans up.
type UI interface {
	Run(ctx context.Context, s *Session) error
}

type pairFunc func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error)

// deps are the seams tests replace.
type deps struct {
	newClient func(airplaycast.Config) *airplaycast.Client
	pair      pairFunc
	prepare   func(context.Context, airplaymedia.Request) (*airplaymedia.Prepared, error)
	openTTY   func() (io.ReadCloser, error)
	listen    func(deviceURL string) (addr string, release func(), err error)
	// receiver is what discovery knows of the receiver at an http address.
	receiver func(addr string) (airplay.ReceiverInfo, bool)
	// probe reads /info of a receiver discovery missed; nil skips it.
	probe func(ctx context.Context, addr string) (airplay.ReceiverInfo, error)
	// stdin is where -pair reads a password; nil is os.Stdin.
	stdin io.ReadCloser
}

func defaultDeps() deps {
	return deps{
		newClient: airplaycast.New,
		pair:      airplaycast.Pair,
		prepare:   airplaymedia.Prepare,
		openTTY:   OpenTTY,
		listen:    utils.ReserveListenAddress,
		receiver:  devices.AirPlayReceiver,
		probe:     airplay.Probe,
	}
}

// lookup is d.receiver, falling back to discovery when unset.
func (d deps) lookup(addr string) (airplay.ReceiverInfo, bool) {
	if d.receiver == nil {
		return devices.AirPlayReceiver(addr)
	}
	return d.receiver(addr)
}

// Discover starts AirPlay mDNS so a cast or pairing learns target's pairing
// id and mode, and returns its announced name when seen within lookupWait.
// Unannounced targets still work by address.
func Discover(ctx context.Context, target string) string {
	addr, err := devices.AirPlayHTTPAddr(target)
	if err != nil {
		return ""
	}
	devices.StartAirPlayDiscoveryLoop(ctx)
	ctx, cancel := context.WithTimeout(ctx, lookupWait)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if info, ok := devices.AirPlayReceiver(addr); ok {
			return info.Name
		}
		select {
		case <-ctx.Done():
			return ""
		case <-tick.C:
		}
	}
}

// Run casts cfg to an AirPlay receiver and hands playback to ui. An
// unpaired receiver is paired inline when a terminal is available.
func Run(ctx context.Context, cfg Config, ui UI) error {
	return run(ctx, cfg, ui, defaultDeps())
}

type runner struct {
	cfg    Config
	d      deps
	name   string
	out    io.Writer
	client *airplaycast.Client
	srv    *httphandlers.HTTPserver
	base   string
	sess   *Session
	// speaker: the receiver is a speaker (Config.AudioOnly of the client).
	speaker bool

	mu  sync.Mutex
	req airplaymedia.Request // the request of the media now queued
}

func run(ctx context.Context, cfg Config, ui UI, d deps) error {
	if ui == nil {
		ui = PrintUI{}
	}
	stdin := cfg.Stdin
	defer func() {
		if stdin != nil {
			_ = stdin.Close()
		}
	}()
	addr, err := devices.AirPlayHTTPAddr(cfg.Target)
	if err != nil {
		return fmt.Errorf("Run: %w", err)
	}
	r := &runner{cfg: cfg, d: d, name: cmp.Or(cfg.Name, hostOf(addr)), out: cmp.Or[io.Writer](cfg.Out, os.Stdout)}
	r.sess = &Session{
		Title:      mediaTitle(cfg),
		AudioLabel: cfg.AudioLabel,
		Out:        r.out,
	}
	defer r.close()

	if err := r.connect(ctx, addr); err != nil {
		return fmt.Errorf("Run: %w", err)
	}
	r.sess.Client = r.client

	listen, releaseListen, err := d.listen(addr)
	if err != nil {
		return fmt.Errorf("Run: %w", err)
	}
	defer releaseListen()
	r.srv = httphandlers.NewServer(listen)
	started := make(chan error, 1)
	go r.srv.StartServing(started)
	if err := <-started; err != nil {
		r.srv = nil
		return fmt.Errorf("Run: %w", err)
	}
	r.base = utils.ListenBaseURL(listen)

	req := airplaymedia.Request{
		Media:            cmp.Or(cfg.MediaURL, cfg.MediaPath),
		MediaType:        cfg.MediaType,
		External:         cfg.MediaURL != "",
		Live:             cfg.Live,
		SubtitlePath:     cfg.SubtitlePath,
		EmbeddedSubtitle: -1,
		BurnSubtitles:    cfg.Burn,
		ForceTranscode:   cfg.Transcode,
		SubtitleSize:     utils.SubtitleSizeMedium,
		AudioTrack:       cfg.AudioTrack,
		FFmpegPath:       cfg.FFmpegPath,
		Stdin:            stdin,
		TorrentSource:    cfg.TorrentSource,
		Speaker:          r.speaker,
	}
	stdin = nil // Prepare owns it now
	p, err := r.start(ctx, req)
	if err != nil {
		return fmt.Errorf("Run: %w", err)
	}
	r.sess.setMedia(p)
	if p.Form == airplaymedia.FormHLS && !p.Live {
		r.sess.restart = r.restart
	}
	r.sess.Watch.LoadDone(r.client.ItemID())
	return ui.Run(ctx, r.sess)
}

// connect opens the session, pairing inline when the receiver asks for it.
func (r *runner) connect(ctx context.Context, addr string) error {
	cfg := airplaycast.Config{
		Addr:  addr,
		Name:  r.name,
		Store: r.cfg.Store,
		OnAcceptPrompt: func() {
			r.say("Accept the AirPlay request on " + r.name)
		},
	}
	// /info when mDNS missed the target: a speaker taken for a video
	// receiver gets a play queue SETUP it refuses.
	info, ok := r.d.receiverInfo(ctx, addr)
	if ok {
		cfg.PairingID, cfg.Mode = info.PairingID, info.PairingMode()
		cfg.DeviceID, cfg.Model, cfg.Features = info.DeviceID, info.Model, info.Features
	}
	// Speakers stream audio go2tv decodes with FFmpeg.
	cfg.AudioOnly, cfg.FFmpegPath = devices.AirPlayAudioOnly(info), r.cfg.FFmpegPath
	r.speaker = cfg.AudioOnly
	// Before Connect: a rejected stored password is forgotten there.
	storedPassword := r.storedPassword(addr, cfg.PairingID, cfg.DeviceID)
	r.client = r.d.newClient(cfg)
	r.say("Waiting for receiver (accept on the receiver if asked)…")
	err := r.client.Connect(ctx)
	switch {
	case airplaycast.NotAccepted(err):
		return r.acceptHint(err)
	case errors.Is(err, airplay.ErrSetupRefused):
		return refusedHint(err)
	case !errors.Is(err, airplaycast.ErrPairingRequired):
		return err
	}
	// The receiver wants its password, or rejected the stored one (a
	// refused transient pairing reports a wrong PIN too).
	rejected := storedPassword && errors.Is(err, airplay.ErrWrongPIN)
	password := cfg.Mode == airplay.PairingPassword || errors.Is(err, airplay.ErrPasswordRequired) || rejected
	prog := cmp.Or(r.cfg.Program, "go2tv")
	tty, terr := r.d.openTTY()
	switch {
	case terr != nil && password:
		return fmt.Errorf("%w: %s requires its AirPlay password: run %s -pair -t %s to save it",
			ErrNotPaired, r.name, prog, r.cfg.Target)
	case terr != nil:
		return fmt.Errorf("%w: run %s -pair -t %s", ErrNotPaired, prog, r.cfg.Target)
	case rejected:
		r.say("The saved AirPlay password for " + r.name + " was rejected")
	}
	_, err = pairOn(ctx, r.d.pair, airplaycast.PairConfig{
		Addr: addr, Name: r.cfg.Name, PairingID: cfg.PairingID, DeviceID: cfg.DeviceID,
		Store: r.cfg.Store, Password: password,
	}, tty, r.out)
	_ = tty.Close()
	if err != nil {
		return err
	}
	return r.client.Connect(ctx)
}

// storedPassword reports whether the first record Connect would use holds a password.
func (r *runner) storedPassword(addr, pairingID, deviceID string) bool {
	if r.cfg.Store == nil {
		return false
	}
	for _, key := range airplaycast.StoreKeys(pairingID, deviceID, hostPort(addr)) {
		if key == (airplaycreds.Key{}) {
			continue
		}
		rec, ok, err := r.cfg.Store.Lookup(key)
		if err != nil {
			return false
		}
		if ok {
			return rec.Password != ""
		}
	}
	return false
}

// start prepares, serves and queues req. Media the receiver refuses is
// retried once (Prepared.Retry): HDR tone-mapped to SDR, else transcoded.
func (r *runner) start(ctx context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	p, err := r.d.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	if p.Reason != "" {
		r.say("AirPlay: " + p.Reason)
	}
	r.say("Starting playback on " + r.name + "…")
	err = r.load(ctx, p)
	if retry, ok := p.Retry(req); ok && err != nil && errors.Is(err, airplay.ErrCouldNotPlay) && ctx.Err() == nil {
		p.Cleanup()
		switch {
		case retry.ForceSDR:
			r.say("The receiver did not start HDR, tone-mapping to SDR…")
		default:
			r.say("The receiver could not play it directly, transcoding…")
		}
		req = retry
		if p, err = r.d.prepare(ctx, req); err != nil {
			return nil, err
		}
		err = r.load(ctx, p)
	}
	if err != nil {
		p.Cleanup()
		return nil, r.loadError(err)
	}
	r.mu.Lock()
	r.req = req
	r.mu.Unlock()
	return p, nil
}

func (r *runner) load(ctx context.Context, p *airplaymedia.Prepared) error {
	mediaURL, err := p.Register(r.srv, r.base)
	if err != nil {
		return err
	}
	return r.client.Load(ctx, p.LoadRequest(mediaURL))
}

// restart queues the media again from source second sec.
func (r *runner) restart(ctx context.Context, sec int) (*airplaymedia.Prepared, error) {
	r.mu.Lock()
	req := r.req
	r.mu.Unlock()
	req.SeekSeconds = sec
	return r.start(ctx, req)
}

// close stops the receiver, then the media producer, then the server.
func (r *runner) close() {
	if r.client != nil {
		// After the last item a speaker plays out its buffered seconds;
		// a session the user stopped (Esc) is gone already.
		_ = r.client.Finish()
		_ = r.client.Close()
	}
	if p := r.sess.Media(); p != nil {
		p.Cleanup()
	}
	if r.srv != nil {
		r.srv.StopServer()
	}
}

// say shows a progress line: on Out before the UI starts, then through the
// UI's notifier when it has one.
func (r *runner) say(msg string) {
	if r.sess != nil && r.sess.notify(msg) {
		return
	}
	fmt.Fprintln(r.out, msg)
}

func (r *runner) acceptHint(err error) error {
	return fmt.Errorf("%w (accept the AirPlay request on %s, then try again)", err, r.name)
}

// refusedHint explains a session setup a non-Apple receiver refused: it has
// no accept prompt to answer.
func refusedHint(err error) error {
	return fmt.Errorf("%w (the receiver may not support this kind of stream, such as video on a speaker)", err)
}

func (r *runner) loadError(err error) error {
	switch {
	case airplaycast.NotAccepted(err):
		return r.acceptHint(err)
	case errors.Is(err, airplay.ErrSetupRefused):
		return refusedHint(err)
	case errors.Is(err, airplay.ErrCannotFetch):
		return fmt.Errorf("%w (check that the receiver can reach this computer)", err)
	case errors.Is(err, airplay.ErrAudioSource):
		return fmt.Errorf("%w (FFmpeg could not decode the audio)", err)
	case errors.Is(err, airplay.ErrCouldNotPlay):
		return fmt.Errorf("%w (format not supported by the receiver)", err)
	}
	return err
}

func mediaTitle(cfg Config) string {
	if cfg.MediaURL != "" {
		return cfg.MediaURL
	}
	return filepath.Base(cfg.MediaPath)
}

// Session is a running cast as UIs see it.
type Session struct {
	Client     *airplaycast.Client
	Title      string
	AudioLabel string
	// Out is where line UIs print; never write to it under a full-screen UI.
	Out io.Writer
	// Watch decides when playback ended; restarts fence it.
	Watch EndWatch

	mu       sync.Mutex
	media    *airplaymedia.Prepared
	restart  func(ctx context.Context, sec int) (*airplaymedia.Prepared, error)
	notifier func(string)
}

// Media is the item now queued.
func (s *Session) Media() *airplaymedia.Prepared {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.media
}

func (s *Session) setMedia(p *airplaymedia.Prepared) *airplaymedia.Prepared {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.media
	s.media = p
	return old
}

// Notify routes progress messages (accept prompts, transcode fallbacks) to
// fn while a full-screen UI owns the terminal.
func (s *Session) Notify(fn func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifier = fn
}

func (s *Session) notify(msg string) bool {
	s.mu.Lock()
	fn := s.notifier
	s.mu.Unlock()
	if fn == nil {
		return false
	}
	fn(msg)
	return true
}

// Skip moves playback by delta seconds and returns the source target. It
// seeks natively inside the receiver's seekable range and restarts the
// remux/transcode beyond it. Live streams fail with ErrLiveSeek.
func (s *Session) Skip(ctx context.Context, delta int) (int, error) {
	st, err := s.Client.GetStatus(ctx)
	if err != nil {
		return 0, fmt.Errorf("Session.Skip: %w", err)
	}
	s.mu.Lock()
	p, restart := s.media, s.restart
	s.mu.Unlock()
	m := skipMedia{restartable: restart != nil}
	if p != nil {
		m.offset, m.duration, m.live = p.Offset, p.Duration, p.Live
	}
	plan, err := planSkip(m, st, delta)
	if err != nil {
		return 0, fmt.Errorf("Session.Skip: %w", err)
	}
	if plan.restart {
		if err := s.restartAt(ctx, restart, plan.target); err != nil {
			return 0, fmt.Errorf("Session.Skip: %w", err)
		}
		return plan.target, nil
	}
	if err := s.Client.Seek(ctx, plan.seek); err != nil {
		return 0, fmt.Errorf("Session.Skip: %w", err)
	}
	return plan.target, nil
}

func (s *Session) restartAt(ctx context.Context, restart func(context.Context, int) (*airplaymedia.Prepared, error), sec int) error {
	s.Watch.BeginLoad()
	item := s.Client.ItemID()
	p, err := restart(ctx, sec)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrRestartFailed, err)
		if s.Client.ItemID() != item || !s.Client.IsConnected() {
			// A Load replaced the item and failed; a refused item keeps
			// the session (for start's retry). The cast ends: with why,
			// not with the lost connection the next polls report.
			_ = s.Client.Stop()
			s.Watch.Fail(err)
		}
		s.Watch.LoadDone(0)
		return err
	}
	old := s.setMedia(p)
	s.Watch.LoadDone(s.Client.ItemID())
	if old != nil {
		old.Cleanup()
	}
	return nil
}

type skipMedia struct {
	offset, duration  float64
	live, restartable bool
}

type skipPlan struct {
	restart bool
	target  int // source second
	seek    int // receiver second, when !restart
}

// planSkip decides how to reach current+delta. Receiver positions are
// relative to the media offset (the restart point of a remux/transcode).
func planSkip(m skipMedia, st airplaycast.Status, delta int) (skipPlan, error) {
	if m.live || st.Live {
		return skipPlan{}, ErrLiveSeek
	}
	total := m.duration
	if total <= 0 && st.Duration > 0 {
		total = m.offset + st.Duration
	}
	target := playback.SkipTarget(int(m.offset+st.Current), delta, int(total))
	rel := int(math.Round(float64(target) - m.offset))
	if m.restartable && (rel < 0 || float64(rel) > st.SeekableEnd) {
		return skipPlan{restart: true, target: target}, nil
	}
	rel = max(rel, 0)
	if st.SeekableEnd > 0 && float64(rel) > st.SeekableEnd {
		rel = int(st.SeekableEnd)
	}
	return skipPlan{target: int(math.Round(m.offset)) + rel, seek: rel}, nil
}

// StateText is the user-facing label of a player state.
func StateText(st airplaycast.Status) string {
	switch st.PlayerState {
	case airplaycast.StatePlaying:
		return "Playing"
	case airplaycast.StatePaused:
		return "Paused"
	case airplaycast.StateBuffering:
		return "Buffering..."
	case airplaycast.StateIdle:
		return "Stopped"
	}
	return "Waiting for status..."
}

// EndWatch decides from status polls when playback is over. Statuses of an
// item replaced by a restart are ignored, and so is everything while a
// restart loads.
type EndWatch struct {
	mu      sync.Mutex
	min     uint64 // statuses of older items are stale
	loading bool
	errs    int
	done    bool
	cause   error // why the session closed, reported by the next failed poll
}

// BeginLoad marks a restart in progress.
func (w *EndWatch) BeginLoad() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loading, w.cause = true, nil
}

// Fail records why the session closed: the next failed poll ends playback
// with err instead of ErrConnectionLost.
func (w *EndWatch) Fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cause = err
}

// LoadDone ends a load; item is the client's ItemID after it, 0 when the
// load failed before queuing anything.
func (w *EndWatch) LoadDone(item uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loading, w.errs = false, 0
	w.min = max(w.min, item)
}

// Step takes one GetStatus result and reports whether playback ended, with
// the reason for an abnormal end. It reports an end only once.
func (w *EndWatch) Step(st airplaycast.Status, err error) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return false, nil
	}
	switch {
	case errors.Is(err, net.ErrClosed): // the client was closed: we stopped
		w.done = true
		return true, nil
	case err != nil && w.loading:
		return false, nil
	case err != nil && w.cause != nil:
		w.done = true
		return true, w.cause
	case err != nil:
		w.errs++
		if w.errs < maxStatusErrors {
			return false, nil
		}
		w.done = true
		return true, fmt.Errorf("%w: %w", ErrConnectionLost, err)
	}
	w.errs = 0
	if w.loading || st.ItemID < w.min || st.PlayerState != airplaycast.StateIdle {
		return false, nil
	}
	w.done = true
	if st.IdleReason == airplaycast.IdleError {
		return true, ErrPlaybackFailed
	}
	return true, nil
}

// PrintUI prints state changes as lines (go2tv-lite). It returns at the end
// of the media or when ctx is done.
type PrintUI struct{}

// Run implements UI.
func (PrintUI) Run(ctx context.Context, s *Session) error {
	out := cmp.Or[io.Writer](s.Out, os.Stdout)
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		st, err := s.Client.GetStatus(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if ended, why := s.Watch.Step(st, err); ended {
			if why == nil {
				fmt.Fprintln(out, "Finished")
			}
			return why
		}
		if err != nil {
			continue
		}
		if text := StateText(st); text != last {
			fmt.Fprintln(out, text)
			last = text
		}
	}
}
