package airplay

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"howett.net/plist"
)

const (
	userAgent        = "AirPlay/550.10"
	commandUserAgent = "AirPlay/870.14.1"
	// remoteControlClientType identifies the URL playback control stream.
	remoteControlClientType = "A6B27562-B43A-4F2D-B75F-82391E250194"
	remoteControlStream     = 130
	// bundleID is the sender app id macOS puts in queued items.
	bundleID = "app.go2tv"

	feedbackInterval = 2 * time.Second
	// feedbackTimeout is how long a feedback exchange may wait before the
	// receiver counts as lost. A dropout leaves the request to TCP
	// retransmits, which back off from ~0.2-0.3 s by doubling: Windows
	// resends ~38 s and ~77 s in, Linux ~25 s and ~51 s in. The reply comes
	// only with the first resend after the network is back, so the wait must
	// reach the ~77 s one: dropouts then last up to the receiver's own limit
	// (shairport-sync waits 60 s for us). A receiver that went away shows as
	// lost after it too.
	feedbackTimeout = 85 * time.Second
	// feedbackStrikes consecutive 5xx feedback replies mean the receiver is gone.
	feedbackStrikes = 3
	// infoWait bounds how long PlaybackInfo waits for the receiver's reply.
	infoWait = 2 * time.Second

	// DefaultAcceptTimeout bounds the steps macOS holds behind its "would like
	// to AirPlay" prompt (~15s unanswered, then 400).
	DefaultAcceptTimeout = 120 * time.Second
	// DefaultStartTimeout bounds WaitStarted. Receivers answer media they
	// cannot play with no event at all, only a never ending "loading".
	DefaultStartTimeout = 20 * time.Second
	eventsDialTimeout   = 4 * time.Second
	eventsDialAttempts  = 5
	// acceptHintDelay is how long setup may take before OnAcceptPrompt fires.
	acceptHintDelay = 1500 * time.Millisecond

	// Receiver volume range in dB; muteDB is clamped to silence.
	minVolumeDB = -30.0
	muteDB      = -144.0
)

var (
	// ErrNoEventPort reports a SETUP reply without an event channel port.
	ErrNoEventPort = errors.New("airplay setup reply has no event port")
	// ErrNoStream reports a stream SETUP reply without a stream ID.
	ErrNoStream = errors.New("airplay setup reply has no stream id")
	// ErrNotPlaying reports a command that needs a queued item.
	ErrNotPlaying = errors.New("airplay: nothing queued")
	// ErrClosed reports use of a closed session.
	ErrClosed = errors.New("airplay session closed")
	// ErrNoAuth reports an Auth with neither credentials nor transient set.
	ErrNoAuth = errors.New("airplay: no credentials given")

	// ErrNotAccepted reports a session setup the receiver answered 400 after
	// holding it: its accept prompt was declined or left unanswered.
	ErrNotAccepted = errors.New("airplay: request not accepted on the receiver")
	// ErrSetupRefused reports a session setup a non-Apple receiver answered
	// 400: it has no accept prompt, so it cannot serve the session asked
	// for (a PTP-only speaker asked for NTP, a speaker asked for video).
	ErrSetupRefused = errors.New("airplay: receiver refused the session setup")
	// ErrPasswordRequired reports a receiver protected by a password (401).
	ErrPasswordRequired = errors.New("airplay: receiver requires a password")
	// ErrDenied reports a receiver refusing this sender (403).
	ErrDenied = errors.New("airplay: receiver denied access")
	// ErrCredentialsRequired reports a receiver that wants a paired sender (470).
	ErrCredentialsRequired = errors.New("airplay: receiver requires pairing")

	// ErrBadURL reports a media URL that is not http or https.
	ErrBadURL = errors.New("airplay: media URL must be http or https")
	// ErrNotRemoved reports a receiver that acknowledged a removal but still
	// plays the item, or did not say: Play would queue behind it.
	ErrNotRemoved = errors.New("airplay: receiver kept the removed item")
	// ErrItemQueued reports Play while an item is queued; the play queue
	// appends, so Clear it first.
	ErrItemQueued = errors.New("airplay: an item is already queued")
	// ErrRefused reports an item the receiver stopped or dropped before playing.
	ErrRefused = errors.New("airplay: receiver refused the media")
	// ErrCannotFetch reports an item the receiver could not fetch (unhandledURL).
	ErrCannotFetch = errors.New("airplay: receiver could not fetch the media")
	// ErrCouldNotPlay reports an item the receiver failed to play.
	ErrCouldNotPlay = errors.New("airplay: receiver could not play the media")
	// ErrStartTimeout reports an item still not playing after StartTimeout.
	// It comes wrapped with ErrCouldNotPlay: that is how receivers answer
	// media they cannot decode.
	ErrStartTimeout = errors.New("airplay: media did not start in time")
	// ErrNotSeekable reports a seek on a live item or one with no seekable range.
	ErrNotSeekable = errors.New("airplay: media is not seekable")
	// ErrVolumeUnsupported reports a receiver rejecting volume requests.
	ErrVolumeUnsupported = errors.New("airplay: receiver does not support volume control")

	// ErrReceiverGone reports a receiver that stopped answering feedback.
	ErrReceiverGone = errors.New("airplay: receiver stopped responding")
	// ErrReceiverClosed reports a receiver that closed the session.
	ErrReceiverClosed = fmt.Errorf("airplay: receiver closed the session: %w", io.EOF)
)

// Auth selects how Dial authenticates. Creds wins when both are set.
type Auth struct {
	// Creds are stored pair-setup credentials, verified with pair-verify.
	Creds *Credentials
	// Transient uses PIN-less pairing for receivers that allow it.
	Transient bool
	// Password is the receiver's AirPlay password ("Require password" on
	// macOS); it replaces the fixed PIN of transient pairing.
	Password string
}

// Options configure a Session.
type Options struct {
	// Name is the sender name receivers show, e.g. in macOS's accept prompt.
	Name string
	// OnStatus, when set, is called with the latest status after updates.
	// Calls come from one goroutine, coalesced, and stop once the session ends.
	OnStatus func(Status)
	// OnAcceptPrompt, when set, is called once if setup stalls, typically on
	// macOS's "<name> would like to AirPlay" prompt. Callers should show
	// "Accept the AirPlay request on <device>".
	OnAcceptPrompt func()
	// AcceptTimeout bounds the steps the receiver may hold behind its accept
	// prompt (SETUP, transient pairing). Default DefaultAcceptTimeout.
	AcceptTimeout time.Duration
	// RequestTimeout bounds other requests whose ctx has no deadline.
	// Default 10s.
	RequestTimeout time.Duration
	// StartTimeout bounds WaitStarted. Default DefaultStartTimeout.
	StartTimeout time.Duration
	// PTP makes DialAudio time the speaker with PTP instead of NTP, for
	// speakers that fail with ErrNeedsPTP. go2tv then serves its clock on
	// UDP 319 and 320 (see ErrPTPPorts). Dial ignores it.
	PTP bool
	// Model is the receiver's announced model (TXT model), when known: it
	// spares DialAudio an /info read to tell a speaker refusing NTP from
	// an Apple receiver whose accept prompt was declined.
	Model  string
	Logger *slog.Logger
}

// MediaType selects how Play queues a URL.
type MediaType int

const (
	// MediaTypeAuto queues HLS playlists (.m3u8, .m3u) as streaming and
	// everything else, endless HTTP radio included, as a file.
	MediaTypeAuto MediaType = iota
	// MediaTypeFile queues the URL as a file. Growing EVENT playlists play so.
	MediaTypeFile
	// MediaTypeStreaming queues the URL as an HLS stream.
	MediaTypeStreaming
)

func (m MediaType) String() string {
	switch m {
	case MediaTypeFile:
		return "file"
	case MediaTypeStreaming:
		return "streaming"
	}
	return "auto"
}

// PlayOptions configure Play.
type PlayOptions struct {
	// Start is the position to start from. Ignored for live streams.
	Start time.Duration
	// Live marks an endless stream: no seeking, no start position, and the
	// receiver's duration is ignored.
	Live bool
	// MediaType is how the item is queued.
	MediaType MediaType
	// StartTimeout bounds WaitStarted for this item; 0 keeps
	// Options.StartTimeout. Media produced while it plays (a transcode)
	// needs longer before the receiver has enough to start.
	StartTimeout time.Duration
}

// resolve returns the queue media type for u.
func (po PlayOptions) resolve(u *url.URL) MediaType {
	if po.MediaType != MediaTypeAuto {
		return po.MediaType
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".m3u8", ".m3u":
		return MediaTypeStreaming
	}
	return MediaTypeFile
}

// startPoll is how often WaitStarted asks for status, for receivers that
// skip the playing event. A variable for tests.
var startPoll = 2 * time.Second

// verdict is decided once per item by the receiver's first answer.
type verdict struct {
	once    sync.Once
	done    chan struct{}
	err     error
	timeout time.Duration // bounds WaitStarted; 0 = Options.StartTimeout
}

func newVerdict() *verdict { return &verdict{done: make(chan struct{})} }

func (v *verdict) decide(err error) {
	v.once.Do(func() {
		v.err = err
		close(v.done)
	})
}

// Session is an authenticated AirPlay 2 connection that plays media URLs
// through the receiver's play queue. Closing it stops playback.
type Session struct {
	ctl    *rtspConn
	events net.Conn
	timing *timingServer
	// ptp is the clock of a PTP session; nil times with NTP (timing).
	ptp  *ptpClock
	log  *slog.Logger
	opts Options

	sessionUUID   string
	timingPeerID  string
	deviceID      string
	dacpID        string
	activeRemote  string
	rtspSessionID string
	msgID         atomic.Uint64
	streamID      int64
	feedbackEvery time.Duration
	// feedbackWait is feedbackTimeout; tests shorten it.
	feedbackWait time.Duration
	acceptHint   time.Duration
	hintOnce     sync.Once
	notify       chan struct{}
	// snapshot is what OnStatus reports; nil is Status. An AudioSession
	// reports its own.
	snapshot func() Status

	mu      sync.Mutex
	info    ReceiverInfo
	item    string // queued item
	pending string // item being queued
	url     string // URL of item or pending
	// confirmed: an event named the item, so unnamed ones concern it too.
	// Until then those of a replaced item may still arrive. queued: the
	// session queued an item before.
	confirmed, queued bool
	// removing is the item Clear removes; removed closes on its receipt.
	removing string
	removed  chan struct{}
	status   Status
	verdict  *verdict
	waiting  map[uint64]infoWaiter

	done      chan struct{}
	closeOnce sync.Once
	errMu     sync.Mutex
	err       error
}

// Dial connects to the receiver at addr ("host" or "host:port"), authenticates
// and sets up the playback control stream. macOS receivers may hold the setup
// until the user accepts the sender (see Options.OnAcceptPrompt).
func Dial(ctx context.Context, addr string, auth Auth, opts Options) (*Session, error) {
	if auth.Creds == nil && !auth.Transient {
		return nil, fmt.Errorf("Dial: %w", ErrNoAuth)
	}
	nc, err := dialReceiver(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("Dial: %w", err)
	}
	s := newSession(nc, opts)
	if err := s.setup(ctx, auth); err != nil {
		s.Close()
		return nil, fmt.Errorf("Dial: %w", err)
	}
	return s, nil
}

// newSession wraps an open control connection; it does no I/O.
func newSession(nc net.Conn, opts Options) *Session {
	if opts.Name == "" {
		opts.Name = DefaultPairingName
	}
	if opts.AcceptTimeout <= 0 {
		opts.AcceptTimeout = DefaultAcceptTimeout
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = DefaultStartTimeout
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Session{
		ctl:           newRTSPConn(nc),
		log:           log,
		opts:          opts,
		sessionUUID:   strings.ToUpper(uuid.NewString()),
		deviceID:      randomDeviceID(),
		dacpID:        strings.ToUpper(strconv.FormatUint(randUint(1<<63), 16)),
		activeRemote:  strconv.FormatUint(randUint(1<<32), 10),
		rtspSessionID: strconv.FormatUint(randUint(1<<32), 10),
		feedbackEvery: feedbackInterval, feedbackWait: feedbackTimeout,
		acceptHint: acceptHintDelay,
		waiting:    make(map[uint64]infoWaiter),
		done:       make(chan struct{}),
	}
	s.ctl.defaultTimeout = opts.RequestTimeout
	if opts.OnStatus != nil {
		s.notify = make(chan struct{}, 1)
		go s.dispatch()
	}
	return s
}

func (s *Session) setup(ctx context.Context, auth Auth) error {
	if _, err := s.establish(ctx, auth); err != nil {
		return err
	}
	reply, err := s.setupRequest(ctx, map[string]any{
		"streams": []any{map[string]any{
			"clientUUID":     strings.ToUpper(uuid.NewString()),
			"clientTypeUUID": remoteControlClientType,
			"channelID":      s.deviceID + "-RCS-1",
			"controlType":    1,
			"type":           remoteControlStream,
		}},
	})
	if err != nil {
		return err
	}
	streams, _ := reply["streams"].([]any)
	if len(streams) == 0 {
		return ErrNoStream
	}
	first, _ := streams[0].(map[string]any)
	id, ok := number(first["streamID"])
	if !ok {
		return ErrNoStream
	}
	s.streamID = int64(id)
	s.log.Debug("airplay control stream ready", "stream", s.streamID)
	return nil
}

// establish authenticates, encrypts the control channel and sets up the
// session (timing, event channel, feedback, RECORD, PTP peers) that streams
// are added to. It returns the pairing secret.
func (s *Session) establish(ctx context.Context, auth Auth) ([]byte, error) {
	shared, err := s.authenticate(ctx, auth)
	if err != nil {
		return nil, err
	}
	s.log.Debug("airplay session setup (receiver may ask the user to accept)")
	out, err := deriveKey(shared, "Control-Salt", "Control-Write-Encryption-Key")
	if err != nil {
		return nil, err
	}
	in, err := deriveKey(shared, "Control-Salt", "Control-Read-Encryption-Key")
	if err != nil {
		return nil, err
	}
	if err := s.ctl.encrypt(out, in); err != nil {
		return nil, err
	}

	if s.ptp == nil {
		if s.timing, err = listenTiming(s.ctl.localAddr()); err != nil {
			return nil, err
		}
	}

	var reply map[string]any
	err = s.awaitAccept(func() error {
		var err error
		reply, err = s.setupRequest(ctx, s.sessionSetup())
		return err
	})
	if err != nil {
		return nil, err
	}
	port, ok := number(reply["eventPort"])
	if !ok || port <= 0 || port > math.MaxUint16 {
		return nil, ErrNoEventPort
	}
	s.log.Debug("airplay event channel", "port", int(port))
	if err := s.connectEvents(ctx, shared, int(port)); err != nil {
		return nil, err
	}
	go s.feedbackLoop()

	// Informational: some receivers lack /info.
	if resp, err := s.exchange(ctx, "GET", "/info", protoRTSP, nil, nil); err == nil && resp.code/100 == 2 {
		if info, err := decodeInfo(resp.body); err == nil {
			s.mu.Lock()
			s.info = info
			s.mu.Unlock()
		}
	} else if err != nil {
		s.log.Debug("airplay info", "err", err)
	}
	if _, err := s.checked(ctx, "RECORD", s.rtspURI(), protoRTSP, nil, nil); err != nil {
		return nil, err
	}
	if s.ptp != nil {
		s.setPeers(ctx)
	}
	return shared, nil
}

// sessionSetup is the session SETUP body: NTP timing on our timing port,
// or PTP with us as the only timing peer.
func (s *Session) sessionSetup() map[string]any {
	body := map[string]any{
		"deviceID":                 s.deviceID,
		"sessionUUID":              s.sessionUUID,
		"sessionCorrelationUUID":   strings.ToUpper(uuid.NewString()),
		"isMultiSelectAirPlay":     true,
		"groupContainsGroupLeader": false,
		"macAddress":               s.deviceID,
		"model":                    "iPhone14,3",
		"name":                     s.opts.Name,
		"osBuildVersion":           "20F66",
		"osName":                   "iPhone OS",
		"osVersion":                "16.5",
		"senderSupportsRelay":      false,
		"sourceVersion":            "690.7.1",
		"statsCollectionEnabled":   false,
	}
	if s.ptp == nil {
		body["timingPort"] = s.timing.port()
		body["timingProtocol"] = "NTP"
		return body
	}
	peer := func() map[string]any {
		return map[string]any{
			"ID":         s.timingPeerID,
			"DeviceType": 0,
			// Receivers read it as a signed integer.
			"ClockID":                           int64(s.ptp.id()),
			"SupportsClockPortMatchingOverride": false,
			"Addresses":                         []any{s.ctl.localIP().String()},
		}
	}
	body["timingProtocol"] = "PTP"
	body["groupUUID"] = strings.ToUpper(uuid.NewString())
	body["timingPeerInfo"] = peer()
	body["timingPeerList"] = []any{peer()}
	return body
}

// usePTP makes the session a PTP one, timed by the process PTP clock.
func (s *Session) usePTP() error {
	local, remote := s.ctl.localAddr(), s.ctl.remoteAddr()
	if local == nil || remote == nil || local.IP.To4() == nil || remote.IP.To4() == nil {
		return fmt.Errorf("usePTP: %w", errPTPIPv6)
	}
	peer, _ := netip.AddrFromSlice(remote.IP.To4())
	c, err := ptpClocks.acquire(peer)
	if err != nil {
		return fmt.Errorf("usePTP: %w", err)
	}
	s.ptp = c
	s.timingPeerID = strings.ToUpper(uuid.NewString())
	return nil
}

// setPeers names the timing group, the receiver and us, as Apple senders do
// for non-Apple PTP receivers. Receivers that ignore it are fine.
func (s *Session) setPeers(ctx context.Context) {
	body, err := plist.Marshal([]any{s.ctl.remoteAddr().IP.String(), s.ctl.localIP().String()}, plist.BinaryFormat)
	if err == nil {
		_, err = s.checked(ctx, "SETPEERS", s.rtspURI(), protoRTSP, []header{{"Content-Type", contentBplist}}, body)
	}
	if err != nil {
		s.log.Debug("airplay setpeers", "err", err)
	}
}

// authenticate returns the secret the channel keys derive from.
func (s *Session) authenticate(ctx context.Context, auth Auth) ([]byte, error) {
	if auth.Creds != nil {
		s.log.Debug("airplay pair-verify")
		return pairVerify(ctx, s.ctl, *auth.Creds)
	}
	s.log.Debug("airplay transient pairing (receiver may ask the user to accept)")
	ctx, cancel := context.WithTimeout(ctx, s.opts.AcceptTimeout)
	defer cancel()
	var shared []byte
	err := s.awaitAccept(func() error {
		var err error
		shared, err = pairTransient(ctx, s.ctl, auth.Password)
		return err
	})
	return shared, err
}

// awaitAccept runs a step the receiver may hold behind its accept prompt and
// fires OnAcceptPrompt once if it stalls.
func (s *Session) awaitAccept(step func() error) error {
	if s.opts.OnAcceptPrompt == nil {
		return step()
	}
	t := time.AfterFunc(s.acceptHint, func() { s.hintOnce.Do(s.opts.OnAcceptPrompt) })
	defer t.Stop()
	return step()
}

func (s *Session) connectEvents(ctx context.Context, shared []byte, port int) error {
	// The receiver writes with its write key, so our output uses the read key.
	out, err := deriveKey(shared, "Events-Salt", "Events-Read-Encryption-Key")
	if err != nil {
		return err
	}
	in, err := deriveKey(shared, "Events-Salt", "Events-Write-Encryption-Key")
	if err != nil {
		return err
	}
	ra := s.ctl.remoteAddr()
	if ra == nil {
		return fmt.Errorf("connectEvents: no receiver address: %w", ErrNoEventPort)
	}
	addr := (&net.TCPAddr{IP: ra.IP, Zone: ra.Zone, Port: port}).String()
	var nc net.Conn
	for attempt := range eventsDialAttempts {
		actx, cancel := context.WithTimeout(ctx, eventsDialTimeout)
		nc, err = (&net.Dialer{Control: linkControl}).DialContext(actx, "tcp", addr)
		cancel()
		if err == nil {
			break
		}
		s.log.Debug("airplay event channel connect", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("connectEvents: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	if err != nil {
		return fmt.Errorf("connectEvents: %w", err)
	}
	hc, err := newHAPConn(nc, out, in)
	if err != nil {
		nc.Close()
		return fmt.Errorf("connectEvents: %w", err)
	}
	s.events = hc
	go s.watchEvents(hc, hc)
	return nil
}

// watchEvents serves the event channel until it fails. The receiver closing
// it ends the session: it left, or another sender took over. A reset or
// timeout is the network: shairport-sync drops the channel after a dropout
// yet keeps the session, whose control connection feedback watches.
func (s *Session) watchEvents(r io.Reader, w io.Writer) {
	err := serveEvents(r, w, s.handleEvent)
	if !errors.Is(err, io.EOF) {
		select {
		case <-s.done:
		default:
			s.log.Warn("airplay event channel lost; session continues", "err", err)
		}
		return
	}
	s.fail(lostErr(fmt.Errorf("event channel: %w", err)))
}

// lostErr marks a connection the receiver closed with ErrReceiverClosed.
func lostErr(err error) error {
	if errors.Is(err, io.EOF) && !errors.Is(err, ErrReceiverClosed) {
		return fmt.Errorf("%w: %w", ErrReceiverClosed, err)
	}
	return err
}

// current is the item events are matched against. The caller holds s.mu.
func (s *Session) current() string {
	if s.pending != "" {
		return s.pending
	}
	return s.item
}

func (s *Session) handleEvent(ev map[string]any) {
	s.log.Debug("airplay event", "event", ev)
	kind, _ := ev["kind"].(string)
	var info map[string]any
	target := ev
	if kind == "response" {
		info, _ = ev["info"].(map[string]any)
		target = info
	}

	s.mu.Lock()
	s.noteRemoval(ev)
	cur := s.current()
	id, named := eventItem(target)
	if kind == "response" && !named && info != nil {
		id, named = s.answerItem(ev, info)
	}
	mine := s.concerns(ev, cur, id, named)
	before := s.status
	switch {
	case !mine:
	case kind == "response":
		if info != nil {
			s.status.applyInfo(info)
		}
	default:
		s.status.applyEvent(ev)
	}
	after := s.status
	v := s.verdict
	if kind == "response" {
		// Route after applying, so the waiter reads the fresh status.
		msg, _ := number(ev["messageID"])
		if w, ok := s.waiting[uint64(msg)]; ok {
			w.reply <- info
			delete(s.waiting, uint64(msg))
		}
	}
	s.mu.Unlock()

	if !mine {
		return
	}
	if v != nil {
		if decided, err := after.startVerdict(); decided {
			v.decide(err)
		}
	}
	if after != before {
		s.changed()
	}
}

// infoWaiter is a PlaybackInfo call awaiting its reply; item was queued
// when it asked.
type infoWaiter struct {
	reply chan map[string]any
	item  string
}

// answerItem names the item a playbackInfo reply without one is about: the
// item queued when it was asked, if the reply shows it live. Receivers that
// never name items so still let a replacing item start. The caller holds
// s.mu.
func (s *Session) answerItem(ev, info map[string]any) (string, bool) {
	msg, _ := number(ev["messageID"])
	w, ok := s.waiting[uint64(msg)]
	if st, _ := info["playbackState"].(string); ok && w.item != "" && itemLive(st) {
		return w.item, true
	}
	return "", false
}

// itemLive reports a playbackState that shows an item on the receiver.
func itemLive(state string) bool {
	return state == "playing" || state == "paused" || state == "loading"
}

// concerns reports whether an event (naming item id when named) concerns
// the item cur. An item replacing another takes unnamed events only once
// one named it: a late unnamed stop of the removed item (LG sends stops
// without uuid) must not end it. Only a fetch failure of its own URL
// counts before. Trade-off: a receiver refusing the new item with nothing
// but an unnamed stop fails by start timeout, not at once; no capture shows
// whether a removed item can still stop later. LG and macOS name the item
// in their refusals (error, itemRemoved). The caller holds s.mu.
func (s *Session) concerns(ev map[string]any, cur, id string, named bool) bool {
	switch {
	case cur == "":
		return false
	case named:
		if id == cur {
			s.confirmed = true
		}
		return id == cur
	case s.confirmed:
		return true
	}
	u, _ := nested(ev, "request", "FCUP_Response_URL").(string)
	return ev["type"] == "unhandledURL" && u == s.url
}

// noteRemoval closes s.removed once the receiver reports the removal Clear
// asked for: the item named as left (itemBefore) or removed, or a stop.
// The caller holds s.mu.
func (s *Session) noteRemoval(ev map[string]any) {
	if s.removing == "" {
		return
	}
	before, _ := nested(ev, "itemBefore", "uuid").(string)
	removed, _ := nested(ev, "item", "uuid").(string)
	_, named := eventItem(ev)
	switch {
	case before == s.removing,
		ev["name"] == "itemRemoved" && removed == s.removing,
		!named && ev["type"] == "playbackState" && ev["name"] == "stopped":
		close(s.removed)
		s.removing, s.removed = "", nil
	}
}

// changed wakes the OnStatus dispatcher; pending wake-ups coalesce.
func (s *Session) changed() {
	if s.notify == nil {
		return
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Session) dispatch() {
	for {
		select {
		case <-s.done:
			return
		case <-s.notify:
		}
		select {
		case <-s.done:
			return
		default:
		}
		if s.snapshot != nil {
			s.opts.OnStatus(s.snapshot())
			continue
		}
		s.opts.OnStatus(s.Status())
	}
}

func (s *Session) feedbackLoop() {
	t := time.NewTicker(s.feedbackEvery)
	defer t.Stop()
	strikes := 0
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.feedbackWait)
		req := s.request("POST", "/feedback", protoRTSP, nil, nil)
		req.lateOK = true
		resp, ok, err := s.ctl.tryDo(ctx, req)
		cancel()
		switch {
		case !ok:
			// An exchange is in flight; it proves the link as well.
		case err != nil:
			s.fail(lostErr(fmt.Errorf("feedback: %w", err)))
			return
		case resp.code >= 500:
			// 4xx is an answer (e.g. no /feedback); 5xx is a dying receiver.
			if strikes++; strikes >= feedbackStrikes {
				s.fail(fmt.Errorf("feedback: status %d: %w", resp.code, ErrReceiverGone))
				return
			}
		default:
			strikes = 0
		}
	}
}

func (s *Session) rtspURI() string {
	host := s.ctl.localIP().String()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "rtsp://" + host + "/" + s.rtspSessionID
}

// request builds a request with the RTSP session headers. extra may override
// User-Agent. rtspConn adds CSeq.
func (s *Session) request(method, uri, proto string, extra []header, body []byte) request {
	hdrs := []header{
		{"DACP-ID", s.dacpID},
		{"Active-Remote", s.activeRemote},
		{"Client-Instance", s.dacpID},
	}
	hasUA := false
	for _, h := range extra {
		hasUA = hasUA || h.key == "User-Agent"
	}
	if !hasUA {
		hdrs = append(hdrs, header{"User-Agent", userAgent})
	}
	hdrs = append(hdrs, extra...)
	return request{method: method, uri: uri, proto: proto, headers: hdrs, body: body}
}

// exchange sends one request. A lost connection ends the session.
func (s *Session) exchange(ctx context.Context, method, uri, proto string, extra []header, body []byte) (*message, error) {
	return s.send(ctx, s.request(method, uri, proto, extra, body))
}

// send is exchange for a built request.
func (s *Session) send(ctx context.Context, req request) (*message, error) {
	select {
	case <-s.done:
		return nil, ErrClosed
	default:
	}
	resp, err := s.ctl.do(ctx, req)
	if err != nil && errors.Is(err, ErrConnectionLost) {
		s.fail(lostErr(err))
	}
	return resp, err
}

func (s *Session) checked(ctx context.Context, method, uri, proto string, extra []header, body []byte) (*message, error) {
	return s.checkedReq(ctx, s.request(method, uri, proto, extra, body))
}

// checkedReq is send failing on a non 2xx reply.
func (s *Session) checkedReq(ctx context.Context, req request) (*message, error) {
	resp, err := s.send(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// setupRequest sends SETUP, which macOS may hold behind its accept prompt, so
// it is bounded by AcceptTimeout.
func (s *Session) setupRequest(ctx context.Context, body map[string]any) (map[string]any, error) {
	raw, err := plist.Marshal(body, plist.BinaryFormat)
	if err != nil {
		return nil, fmt.Errorf("setupRequest: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.AcceptTimeout)
	defer cancel()
	resp, err := s.checked(ctx, "SETUP", s.rtspURI(), protoRTSP, []header{{"Content-Type", contentBplist}}, raw)
	if err != nil {
		if se, ok := errors.AsType[*StatusError](err); ok {
			switch se.Code {
			case 400:
				err = fmt.Errorf("%w: %w", s.refusal(), err)
			case 401:
				err = fmt.Errorf("%w: %w", ErrPasswordRequired, err)
			case 403:
				err = fmt.Errorf("%w: %w", ErrDenied, err)
			case 470:
				err = fmt.Errorf("%w: %w", ErrCredentialsRequired, err)
			}
		}
		return nil, fmt.Errorf("setupRequest: %w", err)
	}
	var reply map[string]any
	if len(resp.body) > 0 {
		if _, err := plist.Unmarshal(resp.body, &reply); err != nil {
			return nil, fmt.Errorf("setupRequest: %w", err)
		}
	}
	return reply, nil
}

// refusal is what a 400 SETUP reply means: only Apple receivers hold SETUP
// behind an accept prompt, so a known other model refused the session.
func (s *Session) refusal() error {
	if m := cmp.Or(s.Info().Model, s.opts.Model); m != "" && !appleModel(m) {
		return ErrSetupRefused
	}
	return ErrNotAccepted
}

// command sends one play queue command on the control stream. Unless lateOK
// (see request.lateOK), a command left unanswered ends the session: a
// receiver carrying it out later (a queued item playing) would contradict
// the session.
func (s *Session) command(ctx context.Context, cmd map[string]any, lateOK bool) error {
	inner, err := plist.Marshal(cmd, plist.BinaryFormat)
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}
	body, err := plist.Marshal(map[string]any{"params": map[string]any{"data": inner}}, plist.BinaryFormat)
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}
	req := s.request("POST", "/command", protoHTTP, []header{
		{"User-Agent", commandUserAgent},
		{"X-Apple-ProtocolVersion", "1"},
		{"X-Apple-Session-ID", s.sessionUUID},
		{"X-Apple-StreamID", strconv.FormatInt(s.streamID, 10)},
		{"Content-Type", contentBplist},
	}, body)
	req.lateOK = lateOK
	if _, err := s.checkedReq(ctx, req); err != nil {
		return fmt.Errorf("command %v: %w", cmd["type"], err)
	}
	return nil
}

// playItem is the insertPlayQueueItem item, shaped as macOS sends it.
func playItem(id, rawURL string, mt MediaType, po PlayOptions) map[string]any {
	item := map[string]any{
		"uuid":                             id,
		"Content-Location":                 rawURL,
		"mediaType":                        mt.String(),
		"playbackRestrictions":             0,
		"referenceRestrictions":            3,
		"supportsIntegratedTimeline":       false,
		"allowedCommonMediaClientDataKeys": 0,
		"snapTimeToPausePlayback":          false,
		"clientBundleID":                   bundleID,
	}
	start := max(po.Start, 0)
	if po.Live {
		start = 0
	}
	switch mt {
	case MediaTypeStreaming:
		item["timeToPausePlayback"] = invalidCMTime()
		item["timeToPauseBuffering"] = invalidCMTime()
		if start > 0 {
			item["Start-Position"] = cmTime(start)
		}
	default:
		item["Start-Position"] = cmTime(start)
	}
	return item
}

// Play queues rawURL and starts playback. A session plays one item: Play
// returns ErrItemQueued until that item ended or was cleared (Clear). Use
// WaitStarted for the receiver's verdict.
func (s *Session) Play(ctx context.Context, rawURL string, po PlayOptions) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("Play %q: %w", rawURL, ErrBadURL)
	}
	id := strings.ToUpper(uuid.NewString())
	item := playItem(id, rawURL, po.resolve(u), po)

	s.mu.Lock()
	select {
	case <-s.done:
		s.mu.Unlock()
		return fmt.Errorf("Play: %w", ErrClosed)
	default:
	}
	if s.pending != "" || (s.item != "" && !s.status.Ended()) {
		s.mu.Unlock()
		return fmt.Errorf("Play: %w", ErrItemQueued)
	}
	prevStatus, prevVerdict := s.status, s.verdict
	prevURL, prevConfirmed := s.url, s.confirmed
	s.pending, s.url = id, rawURL
	// The first item of a session has no predecessor to hear from.
	s.confirmed = !s.queued
	s.status = Status{ItemID: id, State: "loading", Live: po.Live}
	s.verdict = newVerdict()
	s.verdict.timeout = po.StartTimeout
	s.mu.Unlock()
	s.changed()

	if err := s.command(ctx, map[string]any{"type": "insertPlayQueueItem", "item": item}, false); err != nil {
		s.mu.Lock()
		if s.pending == id {
			s.pending, s.status, s.verdict = "", prevStatus, prevVerdict
			s.url, s.confirmed = prevURL, prevConfirmed
		}
		s.mu.Unlock()
		return fmt.Errorf("Play: %w", err)
	}
	s.mu.Lock()
	s.item, s.pending, s.queued = id, "", true
	s.mu.Unlock()

	for _, cmd := range []map[string]any{
		{"type": "setProperty", "property": "isInterestedInDateRange", "value": true, "item": map[string]any{"uuid": id}},
		{"type": "setProperty", "property": "actionAtItemEnd", "value": 1},
		{"type": "setRate", "rate": 1.0},
	} {
		if err := s.command(ctx, cmd, false); err != nil {
			return fmt.Errorf("Play: %w", err)
		}
	}
	return nil
}

// removeAckWait bounds how long Clear waits for the receiver to report the
// removal (macOS: ~50ms), so the removed item's events land before the next
// one is queued. A variable for tests.
var removeAckWait = time.Second

// Clear removes the queued item from the receiver's play queue, which stops
// it, so Play can queue the next one on this session. Replacing the session
// instead costs a new pairing, which macOS holds behind its accept prompt
// again unless the user accepted moments before (verified live). It does
// nothing when no item is queued.
func (s *Session) Clear(ctx context.Context) error {
	s.mu.Lock()
	id, ack := s.item, make(chan struct{})
	// Receivers drop a failed item themselves: no removal to report.
	wait := id != "" && !(s.status.ItemID == id && s.status.Failed)
	if wait {
		s.removing, s.removed = id, ack
	}
	s.mu.Unlock()
	if id == "" {
		return nil
	}
	err := s.command(ctx, map[string]any{"type": "removePlayQueueItem", "item": map[string]any{"uuid": id}}, false)
	if err == nil && wait {
		t := time.NewTimer(removeAckWait)
		select {
		case <-ack:
		case <-t.C:
			// Unreported: a receiver answering 200 may keep the item.
			err = s.removedGone(ctx, id)
			if errors.Is(err, ErrNotRemoved) {
				// The report may land while the check is in flight.
				select {
				case <-ack:
					err = nil
				default:
				}
			}
		case <-ctx.Done():
			err = ctx.Err()
		case <-s.done:
			err = ErrClosed
		}
		t.Stop()
	}
	s.mu.Lock()
	if s.removing == id {
		s.removing, s.removed = "", nil
	}
	if err == nil && s.item == id {
		s.item = ""
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("Clear: %w", err)
	}
	return nil
}

// WaitStarted waits for the receiver's verdict on the item queued by Play:
// nil once it plays. A pause before that is no start; it is resumed once.
// It fails with ErrCannotFetch (receiver could not reach the URL), ErrCouldNotPlay
// (receiver error, or ErrStartTimeout after PlayOptions.StartTimeout or
// Options.StartTimeout) or ErrRefused (stopped or dropped before start).
func (s *Session) WaitStarted(ctx context.Context) error {
	s.mu.Lock()
	v := s.verdict
	s.mu.Unlock()
	if v == nil {
		return fmt.Errorf("WaitStarted: %w", ErrNotPlaying)
	}
	limit := s.opts.StartTimeout
	if v.timeout > 0 {
		limit = v.timeout
	}
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	poll := time.NewTicker(startPoll)
	defer poll.Stop()
	nudged := false
	for {
		select {
		case <-v.done:
			if v.err != nil {
				return fmt.Errorf("WaitStarted: %w", v.err)
			}
			return nil
		case <-timeout.C:
			return fmt.Errorf("WaitStarted: %w: %w after %s", ErrCouldNotPlay, ErrStartTimeout, limit)
		case <-ctx.Done():
			return fmt.Errorf("WaitStarted: %w", ctx.Err())
		case <-s.done:
			return fmt.Errorf("WaitStarted: %w", s.endErr())
		case <-poll.C:
			pctx, cancel := context.WithTimeout(ctx, s.opts.RequestTimeout)
			if st := s.Status(); !nudged && st.State == "paused" && !st.Started {
				// Paused before playing: a receiver that dropped Play's
				// setRate starts now; one that cannot play stays paused.
				nudged = true
				if err := s.command(pctx, map[string]any{"type": "setRate", "rate": 1.0}, true); err != nil {
					s.log.Debug("airplay: resume paused item", "error", err)
				}
			}
			_, _ = s.PlaybackInfo(pctx)
			cancel()
		}
	}
}

// Pause pauses playback.
func (s *Session) Pause(ctx context.Context) error {
	return s.command(ctx, map[string]any{"type": "setRate", "rate": 0.0}, true)
}

// Resume resumes paused playback.
func (s *Session) Resume(ctx context.Context) error {
	return s.command(ctx, map[string]any{"type": "setRate", "rate": 1.0}, true)
}

// Seek moves the current item to d, clamped to the seekable range. Live items
// and items with no known range fail with ErrNotSeekable.
func (s *Session) Seek(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	id, st := s.item, s.status
	s.mu.Unlock()
	if id == "" {
		return fmt.Errorf("Seek: %w", ErrNotPlaying)
	}
	r := st.Seekable
	if r.Empty() && st.Duration > 0 {
		// Not every receiver reports seekable ranges.
		r = TimeRange{End: st.Duration}
	}
	if st.Live || r.Empty() {
		return fmt.Errorf("Seek: %w", ErrNotSeekable)
	}
	d = min(max(d, r.Start), r.End)
	return s.command(ctx, map[string]any{
		"type": "seek", "kind": "request", "messageID": s.msgID.Add(1),
		"item": map[string]any{"uuid": id}, "time": cmTime(d),
	}, true)
}

// VolumeDB maps a 0..100 volume to receiver dB: 0 mutes (-144), 1..100 is
// linear over -30..0 dB.
func VolumeDB(pct float64) float64 {
	switch {
	case math.IsNaN(pct) || pct <= 0:
		return muteDB
	case pct >= 100:
		return 0
	}
	return minVolumeDB + pct*(-minVolumeDB)/100
}

// VolumePercent is the inverse of VolumeDB.
func VolumePercent(db float64) float64 {
	switch {
	case math.IsNaN(db) || db <= minVolumeDB:
		return 0
	case db >= 0:
		return 100
	}
	return (db - minVolumeDB) * 100 / -minVolumeDB
}

// SetVolume sets the receiver volume, 0..100 (0 mutes). Receivers have no
// mute flag; remember the level to unmute.
func (s *Session) SetVolume(ctx context.Context, pct float64) error {
	body := fmt.Appendf(nil, "volume: %.6f\r\n", VolumeDB(pct))
	if _, err := s.volumeRequest(ctx, "SET_PARAMETER", body); err != nil {
		return fmt.Errorf("SetVolume: %w", err)
	}
	return nil
}

// MutedDB reports a muted level read from a receiver of the given model
// (TXT or /info). Most report a mute (VolumeDB(0)) below their range, so the
// floor is merely the lowest audible level. Receivers announcing an Apple
// model report a mute as the floor itself (macOS answers -30 after -144), so
// there it is muted.
func MutedDB(db float64, model string) bool {
	if appleModel(model) {
		return db <= minVolumeDB
	}
	return db < minVolumeDB
}

// Volume reads the receiver volume, 0..100.
func (s *Session) Volume(ctx context.Context) (float64, error) {
	db, err := s.ReadVolumeDB(ctx)
	if err != nil {
		return 0, fmt.Errorf("Volume: %w", err)
	}
	return VolumePercent(db), nil
}

// ReadVolumeDB reads the receiver volume in dB (see MutedDB).
func (s *Session) ReadVolumeDB(ctx context.Context) (float64, error) {
	resp, err := s.volumeRequest(ctx, "GET_PARAMETER", []byte("volume\r\n"))
	if err != nil {
		return 0, fmt.Errorf("ReadVolumeDB: %w", err)
	}
	for line := range strings.SplitSeq(string(resp.body), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "volume") {
			continue
		}
		db, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			break
		}
		return db, nil
	}
	return 0, fmt.Errorf("ReadVolumeDB: reply %q: %w", resp.body, ErrBadMessage)
}

func (s *Session) volumeRequest(ctx context.Context, method string, body []byte) (*message, error) {
	req := s.request(method, s.rtspURI(), protoRTSP, []header{{"Content-Type", "text/parameters"}}, body)
	req.lateOK = true
	resp, err := s.checkedReq(ctx, req)
	if se, ok := errors.AsType[*StatusError](err); ok && se.Code/100 == 4 {
		return nil, fmt.Errorf("%w: %w", ErrVolumeUnsupported, err)
	}
	return resp, err
}

// SelectSubtitle shows the legible track with the given persistent ID (the
// HLS subtitle rendition index), or hides subtitles when id < 0. Call it after
// WaitStarted: macOS ignores a selection sent before the item started.
func (s *Session) SelectSubtitle(ctx context.Context, id int) error {
	s.mu.Lock()
	item := s.item
	s.mu.Unlock()
	if item == "" {
		return fmt.Errorf("SelectSubtitle: %w", ErrNotPlaying)
	}
	sel := map[string]any{"MediaSelectionGroupMediaType": "sbtl"}
	if id >= 0 {
		sel["MediaSelectionOptionsPersistentID"] = id
		sel["MediaSelectionOptionsDisplaysNonForcedSubtitles"] = true
	}
	return s.command(ctx, map[string]any{
		"type": "setProperty", "property": "selectedMediaArray",
		"value": []any{sel}, "item": map[string]any{"uuid": item},
	}, true)
}

// PlaybackInfo asks the receiver for a fresh status. When it does not answer
// within a short wait, the last known status is returned.
func (s *Session) PlaybackInfo(ctx context.Context) (Status, error) {
	s.mu.Lock()
	item := s.item
	s.mu.Unlock()
	if _, _, err := s.askInfo(ctx, item); err != nil {
		return s.Status(), fmt.Errorf("PlaybackInfo: %w", err)
	}
	return s.Status(), nil
}

// askInfo sends a playbackInfo request and returns the reply's info; ok is
// false when none came within infoWait. A reply without an item counts for
// item (see answerItem); "" credits none.
func (s *Session) askInfo(ctx context.Context, item string) (info map[string]any, ok bool, err error) {
	id := s.msgID.Add(1)
	reply := make(chan map[string]any, 1)
	s.mu.Lock()
	s.waiting[id] = infoWaiter{reply: reply, item: item}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, id)
		s.mu.Unlock()
	}()
	if err := s.command(ctx, map[string]any{"type": "playbackInfo", "kind": "request", "messageID": id}, true); err != nil {
		return nil, false, err
	}
	select {
	case info = <-reply:
		return info, true, nil
	case <-time.After(infoWait):
		return nil, false, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-s.done:
		return nil, false, ErrClosed
	}
}

// removedGone checks, with a playbackInfo request, whether a removal the
// receiver did not report took effect: the reply must not name the removed
// item, nor show an unnamed item playing (receivers naming none).
func (s *Session) removedGone(ctx context.Context, removed string) error {
	info, ok, err := s.askInfo(ctx, "")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no reply to check it", ErrNotRemoved)
	}
	id, named := eventItem(info)
	state, _ := info["playbackState"].(string)
	switch {
	case named && id == removed:
		return ErrNotRemoved
	case !named && itemLive(state):
		return fmt.Errorf("%w: an unnamed item is %s", ErrNotRemoved, state)
	}
	return nil
}

// Status returns the last status reported by the receiver.
func (s *Session) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Info is the receiver's /info as read after setup; zero when unavailable.
func (s *Session) Info() ReceiverInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Done is closed when the session ends, by Close or by losing the receiver.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns why the session ended: nil after Close, ErrReceiverClosed when
// the receiver closed it, ErrReceiverGone or ErrConnectionLost when it was lost.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

// endErr is why the session ended: Err, else ErrClosed.
func (s *Session) endErr() error {
	if err := s.Err(); err != nil {
		return err
	}
	return ErrClosed
}

func (s *Session) fail(err error) {
	s.errMu.Lock()
	select {
	case <-s.done:
	default:
		if s.err == nil {
			s.err = err
			s.log.Warn("airplay session lost", "err", err)
		}
	}
	s.errMu.Unlock()
	s.Close()
}

// Close ends the session; the receiver stops playback. It does not wait for
// the session's goroutines; no new OnStatus call starts after it (one already
// running may finish).
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		if s.events != nil {
			s.events.Close()
		}
		s.ctl.Close()
		if s.timing != nil {
			s.timing.Close()
		}
		if s.ptp != nil {
			s.ptp.Close()
		}
	})
	return nil
}

func randUint(limit uint64) uint64 {
	n, err := rand.Int(rand.Reader, new(big.Int).SetUint64(limit))
	if err != nil {
		return 0
	}
	return n.Uint64()
}

// randomDeviceID returns a random locally administered MAC style ID.
func randomDeviceID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	b[0] = b[0]&0xFC | 0x02
	parts := make([]string, len(b))
	for i, v := range b {
		parts[i] = fmt.Sprintf("%02X", v)
	}
	return strings.Join(parts, ":")
}
