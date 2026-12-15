// Package airplaycast is the AirPlay facade go2tv consumers (GUI, CLI, server
// mode) use, the way castprotocol serves Chromecast. It resolves credentials,
// replaces items on the open session and maps receiver state onto the
// Chromecast vocabulary.
package airplaycast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// TranscodeStartTimeout bounds the start of a LoadRequest.Transcoded item:
// the receiver waits for several segments, which a slow transcode needs
// longer than airplay.DefaultStartTimeout to produce.
const TranscodeStartTimeout = 60 * time.Second

const (
	// defaultPort is the AirPlay control port when an address has none.
	defaultPort = "7000"
	// statusWait bounds how long GetStatus waits for a fresh PlaybackInfo
	// before answering with the last known status.
	statusWait = 2500 * time.Millisecond
	// statusRequestTimeout bounds the PlaybackInfo exchange itself. It is
	// long on purpose: a deadline hit mid exchange ends the session.
	statusRequestTimeout = 10 * time.Second
	// probeTimeout bounds the unauthenticated /info read.
	probeTimeout = 5 * time.Second
	// defaultUnmuteLevel is restored by unmute when no level is known.
	defaultUnmuteLevel = 50
)

// volumeReadWait bounds how long a mute or unmute without a known level
// waits for the background level read. Tests shorten it.
var volumeReadWait = 3 * time.Second

// Session is the part of *airplay.Session the client uses.
type Session interface {
	Play(ctx context.Context, rawURL string, po airplay.PlayOptions) error
	Clear(ctx context.Context) error
	WaitStarted(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Seek(ctx context.Context, d time.Duration) error
	SetVolume(ctx context.Context, pct float64) error
	ReadVolumeDB(ctx context.Context) (float64, error)
	SelectSubtitle(ctx context.Context, id int) error
	PlaybackInfo(ctx context.Context) (airplay.Status, error)
	Status() airplay.Status
	Info() airplay.ReceiverInfo
	Done() <-chan struct{}
	Err() error
	Close() error
}

var _ Session = (*airplay.Session)(nil)

// Dialer opens an authenticated session; airplay.Dial by default.
type Dialer func(ctx context.Context, addr string, auth airplay.Auth, opts airplay.Options) (Session, error)

// ProbeFunc reads a receiver's /info; airplay.Probe by default.
type ProbeFunc func(ctx context.Context, addr string) (airplay.ReceiverInfo, error)

func dialAirPlay(ctx context.Context, addr string, auth airplay.Auth, opts airplay.Options) (Session, error) {
	s, err := airplay.Dial(ctx, addr, auth, opts)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Config describes one receiver.
type Config struct {
	// Addr is "http://host:port", "airplay://host:port", "host:port" or "host".
	Addr string
	// PairingID is the receiver's TXT psi (devices.Device.ID), the store key.
	PairingID string
	// DeviceID and Model are the receiver's TXT deviceid and model, when
	// discovery saw it. DeviceID finds pairings of receivers that pair as
	// their deviceid (shairport-sync); Model tells a non-Apple speaker's
	// refused NTP SETUP from a declined accept prompt.
	DeviceID, Model string
	// Features is what the receiver announced, when known: a speaker that
	// prefers PTP (airplay.ReceiverInfo.PrefersPTP) is timed with it from
	// the start.
	Features airplay.Features
	// Name is the receiver's display name, for logs.
	Name string
	// SenderName is how receivers show go2tv; default airplay.DefaultPairingName.
	SenderName string
	// Mode is how to authenticate without stored credentials; PairingUnknown
	// resolves it with Probe.
	Mode airplay.PairingMode
	// Store holds pairing credentials; nil means none are stored.
	Store  airplaycreds.Store
	Logger *slog.Logger
	// Dial and Probe are test seams.
	Dial  Dialer
	Probe ProbeFunc
	// AcceptTimeout bounds macOS's "would like to AirPlay" prompt wait.
	AcceptTimeout time.Duration
	// StartTimeout bounds the wait for an item to start playing.
	StartTimeout time.Duration
	// OnAcceptPrompt is called (from the dialing goroutine) when the receiver
	// holds the connection, typically behind macOS's accept prompt.
	OnAcceptPrompt func()
	// AudioOnly marks a speaker (devices.AirPlayAudioOnly): Load streams
	// the item's audio, decoded by FFmpeg at FFmpegPath (empty: platform
	// default), over an airplay.AudioSession instead of queueing its URL.
	AudioOnly  bool
	FFmpegPath string
	// DialAudio is the speaker test seam.
	DialAudio AudioDialer
}

// infoFetch is one PlaybackInfo shared by concurrent GetStatus calls.
type infoFetch struct {
	sess Session
	done chan struct{}
	st   airplay.Status
	err  error
}

// Client plays media on one AirPlay receiver. Connect, Load and the controls
// are serialised; GetStatus, ForceClose, IsConnected and ItemID never wait
// for them.
type Client struct {
	cfg   Config
	addr  string
	host  string
	log   *slog.Logger
	dial  Dialer
	probe ProbeFunc

	// mu serialises Connect, Load and the controls.
	mu       sync.Mutex
	auth     *airplay.Auth // resolved by the last Connect
	recordID string        // store record of auth.Creds, when matched by id
	mode     airplay.PairingMode
	played   bool // the current session has queued an item

	// stateMu guards what status readers need; never held across I/O.
	stateMu     sync.Mutex
	sess        Session
	inflight    *infoFetch
	itemID      uint64
	loading     bool
	pausedByUs  bool
	rateSeen    bool
	volume      int
	volumeKnown bool
	volumeSet   bool // re-apply volume on new items
	// volumeGuess: a mute picked defaultUnmuteLevel as volume, no level
	// being known; a late receiver reading still replaces it.
	volumeGuess bool
	// guessMuted: a reading during the guess found the receiver muted.
	guessMuted bool
	muted      bool
	volumeNo   bool // receiver rejected SET volume
	readNo     bool // receiver failed a background volume read
	readLost   bool // a background volume read went with its session

	// bg tracks background volume reads; Close waits for them.
	bg sync.WaitGroup
	// volumeRead is closed once the background level read of readSess ends.
	volumeRead chan struct{}
	readSess   Session

	closeCtx    context.Context
	closeCancel context.CancelFunc
	forced      atomic.Bool
}

// New returns a client for cfg; it does no I/O.
func New(cfg Config) *Client {
	addr := normalizeAddr(cfg.Addr)
	host, _, _ := net.SplitHostPort(addr)
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dial := cfg.Dial
	if dial == nil {
		dial = dialAirPlay
	}
	probe := cfg.Probe
	if probe == nil {
		probe = airplay.Probe
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		cfg: cfg, addr: addr, host: host, log: log, dial: dial, probe: probe,
		mode: cfg.Mode, closeCtx: ctx, closeCancel: cancel,
	}
}

// normalizeAddr turns the accepted address forms into host:port.
func normalizeAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.ReplaceAll(s, "%25", "%") // URL-escaped IPv6 zone
	if _, _, err := net.SplitHostPort(s); err == nil {
		return s
	}
	host := strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, defaultPort)
}

// opContext is ctx, also cancelled by ForceClose.
func (c *Client) opContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.closeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (c *Client) options() airplay.Options {
	return airplay.Options{
		Name:           c.cfg.SenderName,
		OnAcceptPrompt: c.cfg.OnAcceptPrompt,
		AcceptTimeout:  c.cfg.AcceptTimeout,
		StartTimeout:   c.cfg.StartTimeout,
		Model:          c.cfg.Model,
		Logger:         c.log,
	}
}

// Connect authenticates and opens a session. Stored credentials win; without
// them a transient-capable receiver is tried PIN-less, else it fails with
// ErrPairingRequired (run Pair, then Connect again). macOS may hold Connect
// until its user accepts go2tv (Config.OnAcceptPrompt).
func (c *Client) Connect(ctx context.Context) error {
	if c.forced.Load() {
		return fmt.Errorf("Connect: %w", net.ErrClosed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := c.opContext(ctx)
	defer cancel()
	if err := c.connectLocked(ctx); err != nil {
		return fmt.Errorf("Connect: %w", c.closedErr(err))
	}
	return nil
}

// closedErr marks err as caused by ForceClose when it was.
func (c *Client) closedErr(err error) error {
	if c.forced.Load() && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("%w: %w", net.ErrClosed, err)
	}
	return err
}

func (c *Client) connectLocked(ctx context.Context) error {
	if c.addr == "" {
		return ErrNoAddr
	}
	if c.liveSession() != nil {
		return nil
	}
	auth, recordID, err := c.resolveAuth(ctx)
	if err != nil {
		return err
	}
	c.auth, c.recordID = &auth, recordID
	return c.dialLocked(ctx)
}

// resolveAuth picks stored credentials, else transient, else fails.
func (c *Client) resolveAuth(ctx context.Context) (airplay.Auth, string, error) {
	rec, key, ok, err := c.lookup(StoreKeys(c.cfg.PairingID, c.cfg.DeviceID, c.addr)...)
	if err != nil {
		return airplay.Auth{}, "", err
	}
	if !ok && (c.cfg.PairingID == "" || c.mode == airplay.PairingUnknown) {
		pctx, cancel := context.WithTimeout(ctx, probeTimeout)
		info, perr := c.probe(pctx, c.addr)
		cancel()
		switch {
		case perr == nil:
			if c.mode == airplay.PairingUnknown {
				c.mode = info.PairingMode()
			}
			rec, key, ok, err = c.lookup(airplaycreds.Key{ReceiverID: info.PairingID, DeviceID: info.DeviceID, Addr: c.addr})
			if err != nil {
				return airplay.Auth{}, "", err
			}
		case errors.Is(perr, airplay.ErrInfoRestricted):
			// macOS hides /info from unpaired senders; PIN pairing still works.
			c.log.Debug("airplay receiver hides /info", "addr", c.addr)
		default:
			return airplay.Auth{}, "", perr
		}
	}
	if ok {
		// Forget only records found by id: an addr match may be another
		// receiver that took over the address.
		recordID := ""
		if sameID(rec.ReceiverID, key.ReceiverID) || sameID(rec.DeviceID, key.DeviceID) {
			recordID = rec.ReceiverID
		}
		if rec.Password != "" {
			return airplay.Auth{Transient: true, Password: rec.Password}, recordID, nil
		}
		creds, err := airplay.ParseCredentials(rec.Credentials)
		if err != nil {
			c.forget(recordID)
			return airplay.Auth{}, "", fmt.Errorf("%w: %w", ErrPairingRequired, err)
		}
		return airplay.Auth{Creds: &creds}, recordID, nil
	}
	switch c.mode {
	case airplay.PairingTransient:
		return airplay.Auth{Transient: true}, "", nil
	case airplay.PairingPassword:
		// Pair with PairConfig.Password stores it.
		return airplay.Auth{}, "", fmt.Errorf("%w: %w", ErrPairingRequired, airplay.ErrPasswordRequired)
	case airplay.PairingUnsupported:
		return airplay.Auth{}, "", ErrUnsupportedReceiver
	}
	return airplay.Auth{}, "", ErrPairingRequired
}

// StoreKeys are the store keys of a receiver's pairing, in lookup order:
// pairingID (else addr, a host:port), pairingID as deviceid, then deviceID.
func StoreKeys(pairingID, deviceID, addr string) []airplaycreds.Key {
	keys := []airplaycreds.Key{{ReceiverID: pairingID, Addr: addr}}
	if pairingID != "" {
		// Receivers without psi announce their deviceid as pairing id. No
		// Addr here: an address match must not override the id.
		keys = append(keys, airplaycreds.Key{DeviceID: pairingID})
	}
	if deviceID != "" {
		// With the pairing id, so a reset identity's record is not used, and
		// the addr, so another receiver sharing the host's MAC is not.
		keys = append(keys, airplaycreds.Key{ReceiverID: pairingID, DeviceID: deviceID, Addr: addr})
	}
	return keys
}

func sameID(a, b string) bool {
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// lookup returns the first stored record matching keys, and the key it matched.
func (c *Client) lookup(keys ...airplaycreds.Key) (airplaycreds.Record, airplaycreds.Key, bool, error) {
	if c.cfg.Store == nil {
		return airplaycreds.Record{}, airplaycreds.Key{}, false, nil
	}
	for _, k := range keys {
		if k == (airplaycreds.Key{}) {
			continue
		}
		rec, ok, err := c.cfg.Store.Lookup(k)
		if err != nil {
			return airplaycreds.Record{}, k, false, fmt.Errorf("lookup: %w", err)
		}
		if ok {
			return rec, k, true, nil
		}
	}
	return airplaycreds.Record{}, airplaycreds.Key{}, false, nil
}

func (c *Client) forget(receiverID string) {
	if receiverID == "" || c.cfg.Store == nil {
		return
	}
	if err := c.cfg.Store.Forget(receiverID); err != nil {
		c.log.Warn("airplay: forget stale pairing", "receiver_id", receiverID, "error", err)
		return
	}
	c.log.Info("airplay: receiver no longer accepts the stored pairing", "receiver_id", receiverID)
}

// dialLocked opens a session with the resolved auth.
func (c *Client) dialLocked(ctx context.Context) error {
	if c.auth == nil {
		return ErrPairingRequired
	}
	auth := *c.auth
	c.log.Debug("airplay: dialing", "addr", c.addr, "receiver", c.cfg.Name,
		"stored_credentials", auth.Creds != nil, "stored_password", auth.Password != "",
		"transient", auth.Transient, "speaker", c.cfg.AudioOnly)
	sess, err := c.dialSession(ctx, auth)
	if err != nil {
		err = c.dialError(auth, err)
		if auth.Creds != nil && c.mode == airplay.PairingTransient && ctx.Err() == nil && credsRejected(err) {
			// The stale pairing is forgotten; a PIN-less receiver needs none.
			c.log.Info("airplay: stored pairing rejected, connecting PIN-less", "addr", c.addr, "error", err)
			c.auth, c.recordID = &airplay.Auth{Transient: true}, ""
			return c.dialLocked(ctx)
		}
		return err
	}
	c.stateMu.Lock()
	if c.forced.Load() {
		c.stateMu.Unlock()
		_ = sess.Close()
		return net.ErrClosed
	}
	c.sess, c.inflight = sess, nil
	c.stateMu.Unlock()
	c.played = false
	return nil
}

// dialSession opens a play queue session, or an audio one for a speaker.
func (c *Client) dialSession(ctx context.Context, auth airplay.Auth) (Session, error) {
	if !c.cfg.AudioOnly {
		return c.dial(ctx, c.addr, auth, c.options())
	}
	return c.dialSpeaker(ctx, auth)
}

// dialError maps auth failures that a (re)pairing fixes to ErrPairingRequired.
func (c *Client) dialError(auth airplay.Auth, err error) error {
	switch {
	case auth.Creds != nil && credsRejected(err):
		c.forget(c.recordID)
		c.auth = nil
		return fmt.Errorf("%w: %w", ErrPairingRequired, err)
	case auth.Creds != nil && errors.Is(err, airplay.ErrCredentialsRequired):
		c.auth = nil
		return fmt.Errorf("%w: %w", ErrPairingRequired, err)
	case auth.Password != "" && errors.Is(err, airplay.ErrWrongPIN):
		// The receiver's password changed: ask for it again.
		c.forget(c.recordID)
		c.auth = nil
		return fmt.Errorf("%w: %w", ErrPairingRequired, err)
	case auth.Transient && transientRefused(err):
		c.auth = nil
		return fmt.Errorf("%w: %w", ErrPairingRequired, err)
	}
	return err
}

// credsRejected reports a receiver that no longer accepts the stored pairing.
func credsRejected(err error) bool {
	return errors.Is(err, airplay.ErrCredentialsRevoked) || errors.Is(err, airplay.ErrReceiverIdentity)
}

// transientRefused reports a receiver that wants a PIN pairing instead.
// Busy and backoff refusals are temporary and passed through.
func transientRefused(err error) bool {
	switch {
	case errors.Is(err, airplay.ErrPairingBackoff), errors.Is(err, airplay.ErrPairingBusy),
		errors.Is(err, airplay.ErrMaxPeers):
		return false
	}
	return errors.Is(err, airplay.ErrPairingRejected) || errors.Is(err, airplay.ErrDenied) ||
		errors.Is(err, airplay.ErrCredentialsRequired)
}

// liveSession is the current session unless it ended.
func (c *Client) liveSession() Session {
	c.stateMu.Lock()
	sess := c.sess
	c.stateMu.Unlock()
	if sess == nil {
		return nil
	}
	select {
	case <-sess.Done():
		return nil
	default:
		return sess
	}
}

// closeSessionLocked ends the current session; the receiver stops playback.
func (c *Client) closeSessionLocked() { c.endSessionLocked(false) }

// endSessionLocked ends the session; finish lets a speaker play out what it
// buffered first (see Finish).
func (c *Client) endSessionLocked(finish bool) {
	c.stateMu.Lock()
	sess := c.sess
	c.sess, c.inflight = nil, nil
	c.volumeRead, c.readSess = nil, nil
	c.stateMu.Unlock()
	c.played = false
	if sess == nil {
		return
	}
	if f, ok := sess.(interface{ Finish() error }); ok && finish {
		_ = f.Finish()
		return
	}
	_ = sess.Close()
}

// Load plays req, connecting first when needed. An item already queued is
// removed from the receiver's play queue first, keeping the session. It
// returns once the receiver plays the item, or with its verdict: errors.Is
// airplay.ErrCouldNotPlay (offer transcode), airplay.ErrCannotFetch (receiver
// cannot reach the URL) or airplay.ErrRefused. A refused item keeps the
// session for the next Load. HLS queued as a stream and refused is retried
// once as a file. Cancelling ctx force-closes the client.
func (c *Client) Load(ctx context.Context, req LoadRequest) error {
	if c.forced.Load() {
		return fmt.Errorf("Load: %w", net.ErrClosed)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.ForceClose() })
	defer stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	opCtx, cancel := c.opContext(ctx)
	defer cancel()

	c.stateMu.Lock()
	c.itemID++
	c.loading, c.pausedByUs, c.rateSeen = true, false, false
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		c.loading = false
		c.stateMu.Unlock()
	}()

	err := c.loadLocked(opCtx, req)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("Load: %w (%v)", ctx.Err(), err)
	}
	return fmt.Errorf("Load: %w", c.closedErr(err))
}

func (c *Client) loadLocked(ctx context.Context, req LoadRequest) error {
	if c.cfg.AudioOnly {
		return c.loadSpeakerLocked(ctx, req)
	}
	kept := false
	switch {
	case c.liveSession() == nil:
		if err := c.connectLocked(ctx); err != nil {
			return err
		}
	case c.played:
		var err error
		if kept, err = c.clearLocked(ctx); err != nil {
			return err
		}
	}
	mt := req.MediaType
	if req.Image && mt == airplay.MediaTypeAuto {
		mt = airplay.MediaTypeFile
	}
	err := c.playLocked(ctx, req, mt)
	if err != nil && kept && ctx.Err() == nil && c.liveSession() == nil {
		// The receiver took the removal, then dropped the session.
		c.log.Info("airplay: session lost replacing the item, reconnecting", "error", err)
		if err = c.redialLocked(ctx); err == nil {
			err = c.playLocked(ctx, req, mt)
		}
	}
	if err != nil && errors.Is(err, airplay.ErrCouldNotPlay) && streamingHLS(req.URL, mt) && ctx.Err() == nil {
		c.log.Info("airplay: receiver refused HLS as a stream, retrying as file", "error", err)
		if _, err = c.clearLocked(ctx); err == nil {
			err = c.playLocked(ctx, req, airplay.MediaTypeFile)
		}
	}
	if err != nil && (ctx.Err() != nil || c.liveSession() == nil) {
		c.closeSessionLocked()
	}
	// A live session outlives the refused item: the next Load (a retry
	// transcoded or tone-mapped) clears it and queues on the same session,
	// without the accept prompt a new one costs. Stop or Close ends it.
	return err
}

// clearLocked readies the session for the next item (skip, seek restart,
// retry); kept reports the session was kept. A new one costs a new pairing,
// which macOS holds behind its accept prompt again unless the user accepted
// moments before (verified live). A failed item need not go: the receiver
// dropped it. A receiver refusing the removal gets a new session.
func (c *Client) clearLocked(ctx context.Context) (kept bool, err error) {
	sess := c.liveSession()
	if sess == nil {
		return false, c.redialLocked(ctx)
	}
	err = sess.Clear(ctx)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return false, err
	case c.liveSession() == sess && sess.Status().Failed:
		// The receiver dropped it; one played to its end stays queued.
		c.log.Debug("airplay: failed item not removed", "error", err)
	default:
		c.log.Info("airplay: could not remove the queued item, reconnecting", "error", err)
		return false, c.redialLocked(ctx)
	}
	c.played = false
	return true, nil
}

func (c *Client) redialLocked(ctx context.Context) error {
	c.closeSessionLocked()
	return c.dialLocked(ctx)
}

func (c *Client) playLocked(ctx context.Context, req LoadRequest, mt airplay.MediaType) error {
	sess := c.liveSession()
	if sess == nil {
		return ErrNotConnected
	}
	c.played = true
	po := airplay.PlayOptions{Start: req.Start, Live: req.Live, MediaType: mt}
	if req.Transcoded {
		po.StartTimeout = max(TranscodeStartTimeout, c.cfg.StartTimeout)
	}
	if err := sess.Play(ctx, req.URL, po); err != nil {
		return err
	}
	c.applyVolume(ctx, sess)
	if err := sess.WaitStarted(ctx); err != nil {
		return err
	}
	if req.SubtitleTrack >= 0 {
		// macOS drops a selection sent before the item started (verified live).
		if err := sess.SelectSubtitle(ctx, req.SubtitleTrack); err != nil {
			c.log.Warn("airplay: select subtitle", "track", req.SubtitleTrack, "error", err)
		}
	}
	c.readReceiverVolume(sess)
	return nil
}

// applyVolume re-applies the level set through this client to a new item.
func (c *Client) applyVolume(ctx context.Context, sess Session) {
	c.stateMu.Lock()
	set, no, level := c.volumeSet, c.volumeNo, c.volume
	if c.muted {
		level = 0
	}
	c.stateMu.Unlock()
	if !set || no {
		return
	}
	if err := c.sendVolume(ctx, sess, level); err != nil {
		c.log.Debug("airplay: re-apply volume", "error", err)
	}
}

// readReceiverVolume reads the receiver level in the background once an
// item plays, unless a level was set through this client. Receivers keep it
// across sessions, so one left muted (by go2tv or another sender) starts
// muted. Load never waits for it, and a receiver that rejects it or leaves
// it unanswered is not asked again: an unanswered read ends the session. A
// read lost with its session may have ended it (a receiver dropping the
// connection on it) or not, so it is retried once.
func (c *Client) readReceiverVolume(sess Session) {
	c.stateMu.Lock()
	skip := c.volumeSet || c.volumeNo || c.readNo
	var done chan struct{}
	if !skip {
		done = make(chan struct{})
		c.volumeRead, c.readSess = done, sess
	}
	c.stateMu.Unlock()
	if skip {
		return
	}
	c.bg.Go(func() {
		defer close(done) // after the reading is noted
		db, err := sess.ReadVolumeDB(c.closeCtx)
		model := c.model(sess)
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		switch {
		case c.sess != sess:
			// Stopped or replaced meanwhile.
		case err != nil:
			c.log.Debug("airplay: read volume", "error", err)
			lost := !errors.Is(err, ErrVolumeUnsupported) && !timedOut(err) && ended(sess) != nil
			switch {
			case lost && !c.readLost:
				c.readLost = true
			default:
				c.readNo = true
			}
		default:
			c.noteReceiverVolume(db, model)
		}
	})
}

// timedOut reports a request the receiver left unanswered.
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}

// model is the receiver model: /info's, else discovery's.
func (c *Client) model(sess Session) string {
	return cmp.Or(sess.Info().Model, c.cfg.Model)
}

// noteReceiverVolume records a level read from a receiver of the given
// model; a level set through this client meanwhile wins. Receivers have no
// mute flag: airplay.MutedDB tells a mute, which keeps the remembered level
// (else defaultUnmuteLevel) for unmute. The caller holds stateMu.
func (c *Client) noteReceiverVolume(db float64, model string) {
	audible := !airplay.MutedDB(db, model)
	switch {
	case c.volumeGuess:
		// The reading predates the mute that guessed the level: it is the
		// level unmute restores.
		if audible {
			c.volume, c.volumeKnown, c.volumeGuess = int(airplay.VolumePercent(db)+0.5), true, false
			return
		}
		c.guessMuted = true
		return
	case c.volumeSet:
		return
	case audible:
		c.volume, c.volumeKnown, c.muted = int(airplay.VolumePercent(db)+0.5), true, false
		return
	}
	c.noteMuted()
}

// noteMuted records a receiver read as muted; unmute restores the
// remembered level, else defaultUnmuteLevel. The caller holds stateMu.
func (c *Client) noteMuted() {
	if !c.volumeKnown || c.volume <= 0 {
		c.volume = defaultUnmuteLevel
	}
	c.volumeKnown, c.muted = true, true
}

// control runs fn on the live session under mu.
func (c *Client) control(ctx context.Context, name string, fn func(context.Context, Session) error) error {
	if c.forced.Load() {
		return fmt.Errorf("%s: %w", name, net.ErrClosed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sess := c.liveSession()
	if sess == nil {
		return fmt.Errorf("%s: %w", name, ErrNotConnected)
	}
	ctx, cancel := c.opContext(ctx)
	defer cancel()
	if err := fn(ctx, sess); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// Play resumes a paused item; it does nothing while the item plays.
func (c *Client) Play(ctx context.Context) error {
	return c.control(ctx, "Play", func(ctx context.Context, sess Session) error {
		st := sess.Status()
		if st.Ended() {
			return airplay.ErrNotPlaying
		}
		c.stateMu.Lock()
		paused := c.pausedByUs || st.State == "paused" || (st.State == "playing" && st.Rate == 0 && c.rateSeen)
		c.stateMu.Unlock()
		if !paused {
			return nil
		}
		if err := sess.Resume(ctx); err != nil {
			return err
		}
		c.stateMu.Lock()
		c.pausedByUs = false
		c.stateMu.Unlock()
		return nil
	})
}

// Pause pauses playback.
func (c *Client) Pause(ctx context.Context) error {
	return c.control(ctx, "Pause", func(ctx context.Context, sess Session) error {
		if err := sess.Pause(ctx); err != nil {
			return err
		}
		c.stateMu.Lock()
		c.pausedByUs = true
		c.stateMu.Unlock()
		return nil
	})
}

// Stop ends the session, which stops playback. The client stays usable: the
// next Load reconnects.
func (c *Client) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeSessionLocked()
	return nil
}

// Finish ends the session as Stop does once the queue ran out: a speaker
// first plays the last seconds of the item that ended (they were still
// buffered when it reported its end). Stop cuts them.
func (c *Client) Finish() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endSessionLocked(true)
	return nil
}

// Seek moves the item to sec seconds, clamped to the seekable range. Live
// items fail with ErrNotSeekable.
func (c *Client) Seek(ctx context.Context, sec int) error {
	return c.control(ctx, "Seek", func(ctx context.Context, sess Session) error {
		return sess.Seek(ctx, time.Duration(sec)*time.Second)
	})
}

func (c *Client) volumeUnsupported() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.volumeNo
}

// sendVolume sets the receiver level and caches an ErrVolumeUnsupported.
func (c *Client) sendVolume(ctx context.Context, sess Session, pct int) error {
	err := sess.SetVolume(ctx, float64(pct))
	if errors.Is(err, airplay.ErrVolumeUnsupported) {
		c.stateMu.Lock()
		c.volumeNo = true
		c.stateMu.Unlock()
	}
	return err
}

// SetVolume sets the level, 0..100, and unmutes. The level is remembered and
// re-applied to later items. After the receiver rejected volume once it
// returns ErrVolumeUnsupported without asking again.
func (c *Client) SetVolume(ctx context.Context, pct int) error {
	pct = min(max(pct, 0), 100)
	if c.volumeUnsupported() {
		return fmt.Errorf("SetVolume: %w", ErrVolumeUnsupported)
	}
	return c.control(ctx, "SetVolume", func(ctx context.Context, sess Session) error {
		// Before the send: a reading landing meanwhile loses to it.
		c.stateMu.Lock()
		c.volume, c.volumeKnown, c.volumeSet, c.muted = pct, true, true, false
		c.volumeGuess = false
		c.stateMu.Unlock()
		return c.sendVolume(ctx, sess, pct)
	})
}

// awaitVolumeRead waits, bounded, for sess's background level read while no
// level is known. A mute sent first would make the receiver report silence
// (macOS answers -30), losing the level unmute restores. It fails only when
// ctx ends.
func (c *Client) awaitVolumeRead(ctx context.Context, sess Session) error {
	c.stateMu.Lock()
	done := c.volumeRead
	wait := (!c.volumeKnown || c.volumeGuess) && done != nil && c.readSess == sess
	c.stateMu.Unlock()
	if !wait {
		return nil
	}
	t := time.NewTimer(volumeReadWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// SetMuted mutes or restores the remembered level; unmute picks
// defaultUnmuteLevel when that level is unknown or silent. Without a known
// level it first waits (bounded) for the receiver level read; a mute made
// when that wait ends unanswered lets a late reading still set the level
// unmute restores. Receivers have no mute flag: mute is the lowest level
// (silence), which the receiver keeps after the session ends, like a muted
// TV. The next session reads it back (applyVolume) and reports Muted.
// The wait holds the client's control lock, up to volumeReadWait.
func (c *Client) SetMuted(ctx context.Context, muted bool) error {
	if c.volumeUnsupported() {
		return fmt.Errorf("SetMuted: %w", ErrVolumeUnsupported)
	}
	return c.control(ctx, "SetMuted", func(ctx context.Context, sess Session) error {
		if err := c.awaitVolumeRead(ctx, sess); err != nil {
			return err
		}
		c.stateMu.Lock()
		wasGuess := c.volumeGuess
		level, guess := c.volume, !c.volumeKnown || wasGuess
		if guess || level <= 0 {
			level = defaultUnmuteLevel
		}
		if muted && !wasGuess && guess {
			// From now on a receiver reading sets the level.
			c.volumeGuess, c.guessMuted = true, false
		}
		c.stateMu.Unlock()
		send := level
		if muted {
			send = 0
		}
		if err := c.sendVolume(ctx, sess, send); err != nil {
			c.stateMu.Lock()
			if c.volumeGuess && !wasGuess {
				c.volumeGuess = false
				if c.guessMuted {
					// A reading during the send found the receiver muted.
					c.noteMuted()
				}
			}
			c.stateMu.Unlock()
			return err
		}
		c.stateMu.Lock()
		if muted && guess && !c.volumeGuess {
			// A receiver reading landed during the send.
			level = c.volume
		}
		c.volume, c.volumeKnown, c.volumeSet, c.muted = level, true, true, muted
		if !muted {
			c.volumeGuess = false
		}
		c.stateMu.Unlock()
		return nil
	})
}

// Volume returns the level, 0..100: the one set through this client, else
// the receiver's (not every receiver answers). While muted it is the level
// unmute restores.
func (c *Client) Volume(ctx context.Context) (int, error) {
	c.stateMu.Lock()
	level, known := c.volume, c.volumeKnown
	c.stateMu.Unlock()
	if known {
		return level, nil
	}
	err := c.control(ctx, "Volume", func(ctx context.Context, sess Session) error {
		db, err := sess.ReadVolumeDB(ctx)
		if err != nil {
			return err
		}
		model := c.model(sess)
		c.stateMu.Lock()
		c.noteReceiverVolume(db, model)
		level = c.volume
		c.stateMu.Unlock()
		return nil
	})
	return level, err
}

// GetStatus reports the receiver state. It never waits for Load or the
// controls: while Load runs it reports BUFFERING with the new ItemID. A
// cancelled ctx does not end the session. It fails once the session ended
// or was stopped.
func (c *Client) GetStatus(ctx context.Context) (Status, error) {
	if c.forced.Load() {
		return Status{}, fmt.Errorf("GetStatus: %w", net.ErrClosed)
	}
	c.stateMu.Lock()
	sess, loading := c.sess, c.loading
	out := Status{ItemID: c.itemID, Volume: c.volume, VolumeKnown: c.volumeKnown, Muted: c.muted}
	c.stateMu.Unlock()
	if loading {
		out.PlayerState = StateBuffering
		return out, nil
	}
	if sess == nil {
		return Status{}, fmt.Errorf("GetStatus: %w", ErrNotConnected)
	}
	if err := ended(sess); err != nil {
		return Status{}, fmt.Errorf("GetStatus: %w", err)
	}
	st, err := c.refresh(ctx, sess)
	if err != nil {
		if e := ended(sess); e != nil {
			err = e
		}
		return Status{}, fmt.Errorf("GetStatus: %w", err)
	}
	c.stateMu.Lock()
	if st.Rate > 0 {
		c.rateSeen = true
	}
	pausedByUs, rateSeen := c.pausedByUs, c.rateSeen
	c.stateMu.Unlock()
	out.PlayerState, out.IdleReason = playerState(st, pausedByUs, rateSeen)
	out.Current = st.Position.Seconds()
	out.Duration = st.Duration.Seconds()
	out.Live = st.Live
	out.SeekableEnd = seekableEnd(st)
	return out, nil
}

// ended returns why sess ended, nil while it runs.
func ended(sess Session) error {
	select {
	case <-sess.Done():
	default:
		return nil
	}
	if err := sess.Err(); err != nil {
		return err
	}
	return ErrNotConnected
}

// refresh returns a fresh status, or the last known one when the receiver
// is slow. One PlaybackInfo is shared by concurrent callers, and it runs
// with its own deadline: cancelling a poll must not break the connection.
func (c *Client) refresh(ctx context.Context, sess Session) (airplay.Status, error) {
	c.stateMu.Lock()
	f := c.inflight
	if f == nil || f.sess != sess {
		f = &infoFetch{sess: sess, done: make(chan struct{})}
		c.inflight = f
		go c.fetch(f)
	}
	c.stateMu.Unlock()
	t := time.NewTimer(statusWait)
	defer t.Stop()
	select {
	case <-f.done:
		return f.st, f.err
	case <-t.C:
		return sess.Status(), nil
	case <-ctx.Done():
		return airplay.Status{}, ctx.Err()
	}
}

func (c *Client) fetch(f *infoFetch) {
	ctx, cancel := context.WithTimeout(c.closeCtx, statusRequestTimeout)
	f.st, f.err = f.sess.PlaybackInfo(ctx)
	cancel()
	c.stateMu.Lock()
	if c.inflight == f {
		c.inflight = nil
	}
	c.stateMu.Unlock()
	close(f.done)
}

// ForceClose ends the client for good without waiting for running calls: it
// cancels them and closes the session.
func (c *Client) ForceClose() error {
	c.forced.Store(true)
	c.closeCancel()
	c.stateMu.Lock()
	sess := c.sess
	c.sess, c.inflight = nil, nil
	c.stateMu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
	return nil
}

// Close ends the client for good, stopping playback, and waits for running
// calls to return. Do not call it from Config callbacks; use ForceClose.
func (c *Client) Close() error {
	_ = c.ForceClose()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Load starts reads under mu: none begins after this.
	c.bg.Wait()
	return nil
}

// IsConnected reports a live session.
func (c *Client) IsConnected() bool {
	return !c.forced.Load() && c.liveSession() != nil
}

// Host is the receiver host, without port.
func (c *Client) Host() string { return c.host }

// Addr is the receiver host:port.
func (c *Client) Addr() string { return c.addr }

// ItemID is the generation of the last Load; 0 before any.
func (c *Client) ItemID() uint64 {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.itemID
}

// Receiver is the receiver's /info from the live session; zero when unknown.
func (c *Client) Receiver() airplay.ReceiverInfo {
	if sess := c.liveSession(); sess != nil {
		return sess.Info()
	}
	return airplay.ReceiverInfo{}
}
