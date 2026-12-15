package airplay

import (
	"cmp"
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/chacha20poly1305"
	"howett.net/plist"
)

const (
	// ntpRefusalProbeTimeout bounds one /info lookup after a refused SETUP;
	// ntpRefusalProbes lookups are tried, ntpRefusalProbeRetry apart.
	ntpRefusalProbeTimeout = 3 * time.Second
	ntpRefusalProbes       = 3
	// audioStreamType is a realtime audio stream; audioFormatALAC is ALAC
	// 44100 Hz, 16 bit, stereo.
	audioStreamType = 96
	audioFormatALAC = 0x40000
	audioCompALAC   = 2
	audioLatencyMin = 11025
	audioLatencyMax = 88200
	// audioAhead is how far sending runs ahead of playback, in frames: the
	// receiver's buffer against jitter and retransmits.
	audioAhead = 88200
	// audioHistory is how many sent packets retransmits can reach (~8 s).
	audioHistory = 1024
	// audioSyncEvery is the packets between sync packets (~1 s).
	audioSyncEvery = AudioSampleRate / audioSPF
	// audioReadAhead is the decoded packets buffered ahead of sending.
	audioReadAhead = 64
	// audioTeardownTimeout bounds the TEARDOWN Close sends.
	audioTeardownTimeout = time.Second
	// audioTailMargin is how much audio an ended item's tail keeps on the
	// speaker before it adds silence: an appended next item that comes
	// sooner plays right after the last sample (see AudioOptions.Append).
	audioTailMargin = 400 * time.Millisecond
	// audioDryPrime is the silence a restart sends first when the speaker
	// ran dry (the sender stalled): a dry shairport-sync ignores the FLUSH,
	// plays the first packets as they arrive, then drops out to resync.
	// Those early packets are silence; the audio follows on time.
	audioDryPrime = 750 * time.Millisecond
	// audioTailGrace is how long after the last sample played a tail waits
	// for an appended item, the speaker playing silence, before it flushes.
	audioTailGrace = 1500 * time.Millisecond
	// audioTimingWait bounds the wait for the speaker's first timing
	// message: an NTP request, which NTP receivers send right after session
	// SETUP, or any PTP message (nqptp wakes our clock up, Sonos and Samsung
	// measure delay).
	audioTimingWait = 4 * time.Second
)

var (
	// ErrAudioSource reports audio input that failed: FFmpeg could not
	// open or decode the media. It comes wrapped with ErrCouldNotPlay
	// when it fails before playback starts.
	ErrAudioSource = errors.New("airplay: audio source failed")
	// ErrNeedsPTP reports a speaker that only syncs with PTP: it refuses an
	// NTP session, or never asks for NTP timing. Dial it again with
	// Options.PTP. A PTP dial fails with it where PTP cannot run: on mobile,
	// over IPv6, or without the PTP ports (ErrPTPPorts).
	ErrNeedsPTP = errors.New("airplay: this speaker needs PTP timing")
	// ErrNoPTPReply reports a PTP speaker that never sent a PTP message:
	// a firewall drops UDP 319 and 320, or it does not follow our clock and
	// stays silent.
	ErrNoPTPReply = errors.New("airplay: the speaker never answered PTP timing (check that a firewall allows UDP 319 and 320)")
	// ErrNoNTPRequest reports a speaker that accepted an NTP session but
	// never asked for timing: it needs PTP, or a firewall drops its requests.
	// It comes with ErrNeedsPTP.
	ErrNoNTPRequest = errors.New("airplay: the speaker never asked for NTP timing (check that a firewall allows UDP from it)")
	// ErrNoAudioPorts reports a stream SETUP reply without data or control port.
	ErrNoAudioPorts = errors.New("airplay setup reply has no audio ports")
)

// AudioOptions describe the PCM handed to AudioSession.Play.
type AudioOptions struct {
	// Start is the media position of the first sample.
	Start time.Duration
	// Duration is the media length, 0 when unknown.
	Duration time.Duration
	// Live marks an endless stream: Status reports it unseekable.
	Live bool
	// Append plays the item gaplessly after an item that played to its end:
	// right after its last sample, which the speaker may still be playing,
	// on the same stream. Without it, or when nothing ended, Play replaces
	// what plays at once (a seek).
	Append bool
}

// AudioSession streams PCM to an AirPlay 2 speaker as realtime audio:
// uncompressed ALAC packets (stream type 96, NTP or PTP timing) sealed with
// the pairing secret. Speakers have no URL play queue. Closing it stops playback.
type AudioSession struct {
	s       *Session
	aead    cipher.AEAD
	ctrl    *net.UDPConn // our control port: sync out, retransmit requests in
	data    *net.UDPConn
	ctrlDst *net.UDPAddr
	ssrc    uint32
	// ahead is audioAhead and delay when a sent frame plays (ahead plus the
	// receiver latency), in frames; tests shorten them.
	ahead, delay int64
	// underrun is how late a packet may be before the stream restarts: the
	// receiver has almost drained its buffer by then.
	underrun time.Duration
	// timingWait bounds the wait for the receiver's first timing message
	// (see audioTimingWait).
	timingWait time.Duration
	// tailMargin and tailGrace time an ended item's tail (audioTailMargin,
	// audioTailGrace).
	tailMargin, tailGrace time.Duration

	// Owned by the running streamer; one runs at a time.
	seq   uint16
	rtp   uint32
	nonce uint64

	// opMu serialises Play, Pause and Resume.
	opMu sync.Mutex
	item *audioItem

	mu   sync.Mutex
	hist [audioHistory]sentPacket
	st   audioState
	// tailUntil is when the last sample of an ended item plays while its
	// tail runs; Close lets it play out.
	tailUntil time.Time

	closeOnce sync.Once
}

type sentPacket struct {
	seq uint16
	pkt []byte
	// plays is when the speaker plays it: a resend after that comes too
	// late to help, and plays as a stale blip.
	plays time.Time
}

// audioState is what Status reports, in frames.
type audioState struct {
	id      string
	opts    AudioOptions
	state   string
	reason  string
	failed  bool
	started bool
	// running: a run began sending at began; base is the media frame of its
	// first sample and sent what it sent. Otherwise pos is the position.
	running bool
	began   time.Time
	base    int64
	sent    int64
	pos     int64
}

// DialAudio connects to the speaker at addr ("host" or "host:port"),
// authenticates and sets up an audio stream. macOS receivers may hold the
// setup until the user accepts the sender (see Options.OnAcceptPrompt).
// It times the speaker with NTP and waits for its first timing request; a
// speaker that refuses NTP or never asks fails with ErrNeedsPTP, then
// Options.PTP times it with PTP.
func DialAudio(ctx context.Context, addr string, auth Auth, opts Options) (*AudioSession, error) {
	if auth.Creds == nil && !auth.Transient {
		return nil, fmt.Errorf("DialAudio: %w", ErrNoAuth)
	}
	if opts.PTP && !ptpSupported {
		return nil, fmt.Errorf("DialAudio: %w, which go2tv does not support on this platform", ErrNeedsPTP)
	}
	nc, err := dialReceiver(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("DialAudio: %w", err)
	}
	a := newAudioSession(newSession(nc, opts))
	var shared []byte
	if opts.PTP {
		err = a.s.usePTP()
	}
	if err == nil {
		shared, err = a.s.establish(ctx, auth)
	}
	if err == nil {
		err = a.setupStream(ctx, shared)
	}
	if err == nil && !opts.PTP {
		if err = a.awaitNTP(ctx); err != nil {
			// Tear the stream down: a PTP redial follows at once.
			a.Close()
		}
	}
	if err != nil {
		a.s.Close()
		if a.ctrl != nil && a.data == nil {
			// The socket watcher only starts with the stream.
			a.ctrl.Close()
		}
		refused := errors.Is(err, ErrNotAccepted) || errors.Is(err, ErrSetupRefused)
		switch {
		case refused && !opts.PTP:
			err = ntpRefusal(ctx, addr, cmp.Or(a.s.Info().Model, opts.Model), err)
		case errors.Is(err, ErrNotAccepted):
			// PTP goes only to speakers that refused NTP: no accept prompt.
			err = fmt.Errorf("%w: %v", ErrSetupRefused, err)
		}
		return nil, fmt.Errorf("DialAudio: %w", err)
	}
	return a, nil
}

// awaitNTP waits for the speaker's first NTP timing request, before any
// audio is opened: a non-Apple speaker that sends none only syncs with PTP
// (ErrNeedsPTP). Apple speakers always use NTP; WaitStarted reports one
// that stays silent.
func (a *AudioSession) awaitNTP(ctx context.Context) error {
	if appleModel(cmp.Or(a.s.Info().Model, a.s.opts.Model)) {
		return nil
	}
	t := time.NewTimer(a.timingWait)
	defer t.Stop()
	select {
	case <-a.s.timing.heard:
		return nil
	case <-t.C:
		return fmt.Errorf("awaitNTP: %w: %w", ErrNeedsPTP, ErrNoNTPRequest)
	case <-ctx.Done():
		return fmt.Errorf("awaitNTP: %w", ctx.Err())
	case <-a.s.done:
		return fmt.Errorf("awaitNTP: %w", ErrClosed)
	}
}

// probeModel is the receiver lookup seam for ntpRefusal.
var probeModel = func(ctx context.Context, addr string) (string, error) {
	info, err := Probe(ctx, addr)
	return info.Model, err
}

// ntpRefusalProbeRetry is the pause between ntpRefusal's /info lookups.
var ntpRefusalProbeRetry = 500 * time.Millisecond

// ntpRefusal turns a refused SETUP from a non-Apple speaker into ErrNeedsPTP:
// PTP-only speakers (shairport-sync, Sonos) refuse NTP with 400, which Apple
// receivers only send when the user declines the accept prompt. model is
// what the session read from /info or discovery announced, else /info is
// looked up.
func ntpRefusal(ctx context.Context, addr, model string, err error) error {
	if model == "" {
		model = refusalModel(ctx, addr)
	}
	if model == "" || appleModel(model) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrNeedsPTP, err)
}

// refusalModel reads the model from /info, retrying a failed lookup: a
// speaker that just refused a stream may miss one, and the refusal would
// then pass for a declined accept prompt. Empty when /info stays unread.
func refusalModel(ctx context.Context, addr string) string {
	for attempt := range ntpRefusalProbes {
		if attempt > 0 {
			select {
			case <-time.After(ntpRefusalProbeRetry):
			case <-ctx.Done():
				return ""
			}
		}
		pctx, cancel := context.WithTimeout(ctx, ntpRefusalProbeTimeout)
		model, err := probeModel(pctx, addr)
		cancel()
		switch {
		case err == nil:
			return model
		case errors.Is(err, ErrInfoRestricted):
			return "" // macOS: asking again does not help
		}
	}
	return ""
}

func newAudioSession(s *Session) *AudioSession {
	a := &AudioSession{
		s: s, ahead: audioAhead, delay: audioAhead + audioLatencyMin,
		underrun: framesDuration(audioAhead), timingWait: audioTimingWait,
		tailMargin: audioTailMargin, tailGrace: audioTailGrace,
		ssrc: uint32(randUint(1 << 32)),
		seq:  uint16(randUint(1 << 16)),
		rtp:  uint32(randUint(1 << 32)),
		st:   audioState{state: "stopped"},
	}
	s.snapshot = a.Status
	return a
}

// setupStream adds the realtime audio stream to an established session.
func (a *AudioSession) setupStream(ctx context.Context, shared []byte) error {
	if len(shared) < chacha20poly1305.KeySize {
		return fmt.Errorf("setupStream: short pairing secret: %w", ErrBadMessage)
	}
	shk := shared[:chacha20poly1305.KeySize]
	aead, err := chacha20poly1305.New(shk)
	if err != nil {
		return fmt.Errorf("setupStream: %w", err)
	}
	a.aead = aead
	local, remote := a.s.ctl.localAddr(), a.s.ctl.remoteAddr()
	if local == nil || remote == nil {
		return fmt.Errorf("setupStream: no receiver address: %w", ErrNoAudioPorts)
	}
	if a.ctrl, err = net.ListenUDP("udp", &net.UDPAddr{IP: local.IP, Zone: local.Zone}); err != nil {
		return fmt.Errorf("setupStream: %w", err)
	}
	reply, err := a.s.setupRequest(ctx, map[string]any{"streams": []any{map[string]any{
		"type":                    uint64(audioStreamType),
		"ct":                      uint64(audioCompALAC),
		"audioFormat":             uint64(audioFormatALAC),
		"spf":                     uint64(audioSPF),
		"sr":                      uint64(AudioSampleRate),
		"shk":                     shk,
		"controlPort":             uint64(a.ctrl.LocalAddr().(*net.UDPAddr).Port),
		"latencyMin":              uint64(audioLatencyMin),
		"latencyMax":              uint64(audioLatencyMax),
		"audioMode":               "default",
		"isMedia":                 true,
		"supportsDynamicStreamID": false,
		"streamConnectionID":      randUint(1 << 62),
	}}})
	if err != nil {
		return fmt.Errorf("setupStream: %w", err)
	}
	streams, _ := reply["streams"].([]any)
	var stream map[string]any
	if len(streams) > 0 {
		stream, _ = streams[0].(map[string]any)
	}
	dataPort, okD := number(stream["dataPort"])
	ctrlPort, okC := number(stream["controlPort"])
	if !okD || !okC || dataPort <= 0 || ctrlPort <= 0 || dataPort > math.MaxUint16 || ctrlPort > math.MaxUint16 {
		return fmt.Errorf("setupStream: %v: %w", reply, ErrNoAudioPorts)
	}
	a.ctrlDst = &net.UDPAddr{IP: remote.IP, Zone: remote.Zone, Port: int(ctrlPort)}
	dst := &net.UDPAddr{IP: remote.IP, Zone: remote.Zone, Port: int(dataPort)}
	if a.data, err = net.DialUDP("udp", &net.UDPAddr{IP: local.IP, Zone: local.Zone}, dst); err != nil {
		return fmt.Errorf("setupStream: %w", err)
	}
	a.s.log.Debug("airplay audio stream ready", "data_port", int(dataPort), "control_port", int(ctrlPort), "ptp", a.s.ptp != nil)
	if a.s.ptp != nil {
		// shairport-sync starts watching our clock only now.
		a.s.ptp.kick()
	}
	go a.serveControl(a.ctrl)
	go func() {
		<-a.s.done
		a.ctrl.Close()
		a.data.Close()
	}()
	return nil
}

// serveControl answers retransmit requests from the packet history.
func (a *AudioSession) serveControl(pc *net.UDPConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFromUDP(buf)
		if err != nil {
			return
		}
		seq, count, ok := parseResend(buf[:n])
		if !ok {
			continue
		}
		a.s.log.Debug("airplay audio resend request", "seq", seq, "count", count)
		now := time.Now()
		for i := range min(int(count), audioHistory) {
			if pkt := a.resendable(seq+uint16(i), now); pkt != nil {
				_, _ = pc.WriteToUDP(resendPacket(pkt), from)
			}
		}
	}
}

// resendable is the stored packet seq when it has not played by now. A
// speaker that ran dry, as when the sender stalled, asks for everything it
// missed; packets past their time would play as stale audio.
func (a *AudioSession) resendable(seq uint16, now time.Time) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.hist[seq%audioHistory]; p.pkt != nil && p.seq == seq && now.Before(p.plays) {
		return p.pkt
	}
	return nil
}

func (a *AudioSession) stored(seq uint16) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.hist[seq%audioHistory]; p.pkt != nil && p.seq == seq {
		return p.pkt
	}
	return nil
}

// Play streams src from opts.Start, replacing what plays (a seek is a Play
// of the source reopened there). src is interleaved s16le PCM at
// AudioSampleRate with AudioChannels channels; Play owns it and paces it in
// real time. Use WaitStarted for the first packet.
func (a *AudioSession) Play(ctx context.Context, src io.ReadCloser, opts AudioOptions) error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	select {
	case <-a.s.done:
		_ = src.Close()
		return fmt.Errorf("Play: %w", ErrClosed)
	default:
	}
	it := &audioItem{
		src:     src,
		base:    durationFrames(opts.Start),
		frames:  make(chan []byte, audioReadAhead),
		cmds:    make(chan audioCmd),
		handoff: make(chan *audioItem),
		started: make(chan struct{}),
		done:    make(chan struct{}),
	}
	loading := func() {
		a.mu.Lock()
		a.st = audioState{
			id: strings.ToUpper(uuid.NewString()), opts: opts, state: "loading",
			pos: it.base,
		}
		a.mu.Unlock()
		a.s.changed()
	}
	old := a.item
	a.item = it
	go it.read()
	if opts.Append && old != nil && old.tailing.Load() {
		// The ended item's streamer carries on with it, gaplessly. Its
		// state goes first: the streamer reports it playing.
		loading()
		select {
		case old.handoff <- it:
			return nil
		case <-old.done:
		}
	} else {
		if old != nil {
			old.command(audioCmd{op: audioStop})
		}
		loading()
	}
	go a.stream(it, it.base)
	return nil
}

// WaitStarted waits for the item of Play to send its first packet and for
// the speaker's timing. It fails with ErrCouldNotPlay and ErrAudioSource
// when the source fails first, with ErrStartTimeout after
// Options.StartTimeout or when an NTP speaker never asked for timing, and
// with ErrNoPTPReply when a PTP speaker never sent a PTP message (it would
// stay silent).
func (a *AudioSession) WaitStarted(ctx context.Context) error {
	a.opMu.Lock()
	it := a.item
	a.opMu.Unlock()
	if it == nil {
		return fmt.Errorf("WaitStarted: %w", ErrNotPlaying)
	}
	timeout := time.NewTimer(a.s.opts.StartTimeout)
	defer timeout.Stop()
	var timing <-chan time.Time
	select {
	case <-it.started:
		if it.startErr != nil {
			return fmt.Errorf("WaitStarted: %w", it.startErr)
		}
		t := time.NewTimer(a.timingWait)
		defer t.Stop()
		timing = t.C
	case <-timeout.C:
		return fmt.Errorf("WaitStarted: %w: %w after %s", ErrCouldNotPlay, ErrStartTimeout, a.s.opts.StartTimeout)
	case <-ctx.Done():
		return fmt.Errorf("WaitStarted: %w", ctx.Err())
	case <-a.s.done:
		return fmt.Errorf("WaitStarted: %w", a.s.endErr())
	}
	var heard <-chan struct{}
	if a.s.ptp != nil {
		heard = a.s.ptp.heard
	} else {
		heard = a.s.timing.heard
	}
	select {
	case <-heard:
		return nil
	case <-timing:
		if a.s.ptp != nil {
			return fmt.Errorf("WaitStarted: %w", ErrNoPTPReply)
		}
		return fmt.Errorf("WaitStarted: %w: %w: no NTP timing request", ErrCouldNotPlay, ErrStartTimeout)
	case <-ctx.Done():
		return fmt.Errorf("WaitStarted: %w", ctx.Err())
	case <-a.s.done:
		return fmt.Errorf("WaitStarted: %w", a.s.endErr())
	}
}

// Pause stops playback at once; Resume continues where it stopped.
func (a *AudioSession) Pause(ctx context.Context) error {
	return a.control("Pause", audioPause)
}

// Resume continues paused playback.
func (a *AudioSession) Resume(ctx context.Context) error {
	return a.control("Resume", audioResume)
}

func (a *AudioSession) control(name string, op audioOp) error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if a.item == nil || !a.item.command(audioCmd{op: op}) {
		return fmt.Errorf("%s: %w", name, ErrNotPlaying)
	}
	return nil
}

// SetVolume sets the speaker volume, 0..100 (0 mutes).
func (a *AudioSession) SetVolume(ctx context.Context, pct float64) error {
	return a.s.SetVolume(ctx, pct)
}

// Volume reads the speaker volume, 0..100.
func (a *AudioSession) Volume(ctx context.Context) (float64, error) {
	return a.s.Volume(ctx)
}

// ReadVolumeDB reads the speaker volume in dB (see MutedDB).
func (a *AudioSession) ReadVolumeDB(ctx context.Context) (float64, error) {
	return a.s.ReadVolumeDB(ctx)
}

// Status reports the current item. Position is what the speaker plays now:
// it holds at the start until the first packets have crossed the buffer.
func (a *AudioSession) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := &a.st
	pos := st.pos
	if st.running {
		played := playedFrames(time.Since(st.began), st.sent, a.delay)
		pos = st.base + played
		st.started = st.started || played > 0
	}
	out := Status{
		ItemID: st.id, State: st.state, Reason: st.reason, Failed: st.failed,
		Position: framesDuration(pos), Duration: st.opts.Duration, Live: st.opts.Live,
		Started: st.started,
	}
	switch {
	case out.State == "playing" && !st.started:
		out.State = "loading"
	case out.State == "playing":
		out.Rate = 1
	}
	if out.Duration > 0 {
		out.Position = min(out.Position, out.Duration)
		if !out.Live {
			out.Seekable = TimeRange{End: out.Duration}
		}
	}
	return out
}

// Info is the receiver's /info as read after setup; zero when unavailable.
func (a *AudioSession) Info() ReceiverInfo { return a.s.Info() }

// Done is closed when the session ends, by Close or by losing the receiver.
func (a *AudioSession) Done() <-chan struct{} { return a.s.Done() }

// Err returns why the session ended, as Session.Err.
func (a *AudioSession) Err() error { return a.s.Err() }

// Close tears the stream down and ends the session; the speaker stops at
// once, dropping what it buffered. It does not wait for a running Play,
// Pause or Resume. Finish lets an ended item's last seconds play first.
func (a *AudioSession) Close() error {
	a.closeOnce.Do(a.teardown)
	return nil
}

// Finish is Close once the last samples of an item that ended played, as
// when a queue ends: the item reported its end while the speaker still held
// them. It waits at most the speaker latency.
func (a *AudioSession) Finish() error {
	a.closeOnce.Do(func() {
		a.awaitTail()
		a.teardown()
	})
	return nil
}

func (a *AudioSession) teardown() {
	{
		select {
		case <-a.s.done:
		default:
			// Best effort: a stuck exchange must not hold Close.
			ctx, cancel := context.WithTimeout(context.Background(), audioTeardownTimeout)
			body, _ := plist.Marshal(map[string]any{}, plist.BinaryFormat)
			_, _, _ = a.s.ctl.tryDo(ctx, a.s.request("TEARDOWN", a.s.rtspURI(), protoRTSP,
				[]header{{"Content-Type", contentBplist}}, body))
			cancel()
		}
		a.s.Close()
	}
}

// awaitTail lets the last sample of an ended item play: the item reported
// its end when its source ended, while the speaker still held its last
// seconds.
func (a *AudioSession) awaitTail() {
	a.mu.Lock()
	wait := time.Until(a.tailUntil)
	a.mu.Unlock()
	if wait <= 0 {
		return
	}
	t := time.NewTimer(min(wait, framesDuration(a.delay)))
	defer t.Stop()
	select {
	case <-t.C:
	case <-a.s.done:
	}
}

// flush makes the speaker drop what it buffered; the next packet carries
// the sequence number and rtptime announced here.
func (a *AudioSession) flush() {
	ctx, cancel := context.WithTimeout(context.Background(), a.s.opts.RequestTimeout)
	defer cancel()
	info := fmt.Sprintf("seq=%d;rtptime=%d", a.seq, a.rtp)
	// What the speaker drops must not come back as a resend.
	a.mu.Lock()
	clear(a.hist[:])
	a.mu.Unlock()
	req := a.s.request("FLUSH", a.s.rtspURI(), protoRTSP, []header{{"RTP-Info", info}}, nil)
	// Late is harmless: it names the first packet to keep.
	req.lateOK = true
	if _, err := a.s.checkedReq(ctx, req); err != nil {
		a.s.log.Debug("airplay audio flush", "err", err)
	}
}

// sendAudio seals and sends one packet of PCM, which plays at plays, and
// keeps it for retransmits.
func (a *AudioSession) sendAudio(pcm []byte, marker bool, plays time.Time) {
	pkt := sealAudio(a.aead, a.seq, a.rtp, a.ssrc, marker, a.nonce, alacFrame(pcm))
	a.mu.Lock()
	a.hist[a.seq%audioHistory] = sentPacket{seq: a.seq, pkt: pkt, plays: plays}
	a.mu.Unlock()
	if _, err := a.data.Write(pkt); err != nil {
		a.s.log.Debug("airplay audio send", "err", err)
	}
	a.seq++
	a.rtp += audioSPF
	a.nonce++
}

// sendSync announces that rtp-ahead plays at at.
func (a *AudioSession) sendSync(first bool, rtp uint32, at time.Time) {
	var p []byte
	if c := a.s.ptp; c != nil {
		p = syncPacketPTP(first, rtp, uint32(a.ahead), c.nanos(at), c.id())
	} else {
		p = syncPacket(first, rtp, uint32(a.ahead), at)
	}
	if _, err := a.ctrl.WriteToUDP(p, a.ctrlDst); err != nil {
		a.s.log.Debug("airplay audio sync", "err", err)
	}
}

// update changes the reported state under mu and wakes OnStatus.
func (a *AudioSession) update(fn func(st *audioState)) {
	a.mu.Lock()
	fn(&a.st)
	a.mu.Unlock()
	a.s.changed()
}

type audioOp int

const (
	audioPause audioOp = iota
	audioResume
	audioStop
)

type audioCmd struct {
	op   audioOp
	done chan struct{}
}

// audioItem is one source being played.
type audioItem struct {
	src io.ReadCloser
	// base is the media frame of the first sample.
	base   int64
	frames chan []byte
	err    error // why frames closed; set before
	cmds   chan audioCmd
	// tailing: the item ended and its streamer takes an appended item on
	// handoff (AudioOptions.Append).
	tailing atomic.Bool
	handoff chan *audioItem
	// started is closed once the first packet went out, or the item ended
	// before; startErr then says why.
	started   chan struct{}
	startErr  error
	startOnce sync.Once
	done      chan struct{}
}

// command hands cmd to the streamer and waits until it was carried out (a
// pause or stop includes its FLUSH). It reports false when the streamer had
// already ended.
func (it *audioItem) command(cmd audioCmd) bool {
	cmd.done = make(chan struct{})
	select {
	case it.cmds <- cmd:
	case <-it.done:
		return false
	}
	<-cmd.done
	return true
}

func (it *audioItem) start(err error) {
	it.startOnce.Do(func() {
		it.startErr = err
		close(it.started)
	})
}

// read cuts src into packets, the last one padded with silence.
func (it *audioItem) read() {
	defer close(it.frames)
	for {
		buf := make([]byte, audioPacketBytes)
		n, err := io.ReadFull(it.src, buf)
		if n > 0 && (err == nil || errors.Is(err, io.ErrUnexpectedEOF)) {
			select {
			case it.frames <- buf:
			case <-it.done:
				return
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			it.err = io.EOF
			return
		default:
			it.err = err
			return
		}
	}
}

type runEnd int

const (
	runPaused runEnd = iota
	runUnderrun
	runDone
)

// streamer plays one item in runs: a run starts (marker bit, first sync)
// and lasts until a pause, an underrun or the end.
type streamer struct {
	a  *AudioSession
	it *audioItem
	// replay holds packets to send before reading on: those a pause
	// flushed unplayed.
	replay [][]byte
	// base is the media frame the next run starts at.
	base int64
	// dry: the speaker ran dry before this restart (audioDryPrime).
	dry bool
	// cmd came for an appended item while its source started (tail).
	cmd *audioCmd
}

func (a *AudioSession) stream(it *audioItem, base int64) {
	sr := &streamer{a: a, it: it, base: base}
	// An appended item replaces it (streamer.tail).
	defer func() {
		close(sr.it.done)
		_ = sr.it.src.Close()
	}()
	for {
		switch sr.run() {
		case runPaused:
			if !sr.paused() {
				return
			}
		case runUnderrun:
		case runDone:
			return
		}
	}
}

// run streams until a pause, an underrun or the end of the item.
func (sr *streamer) run() runEnd {
	a := sr.a
	r := &audioRun{}
	for {
		pcm, more, cmd := sr.next()
		if cmd != nil {
			if end, stop := sr.handle(*cmd, r, nil); stop {
				return end
			}
			continue
		}
		if !more {
			if !errors.Is(sr.it.err, io.EOF) || r.sent == 0 && !r.appended {
				return sr.drain(r)
			}
			if end, stop := sr.tail(r); stop {
				return end
			}
			continue
		}
		now := time.Now()
		if r.sent == 0 {
			if !r.appended {
				r.began = now
				a.sendSync(true, a.rtp, now)
				if sr.dry {
					sr.dry = false
					sr.prime(r)
				}
			}
			began, base := r.began, sr.base
			a.update(func(st *audioState) {
				st.state, st.running, st.began, st.base, st.sent = "playing", true, began, base, 0
			})
		}
		if r.sent > 0 || r.appended {
			due := r.began.Add(framesDuration(r.sent * audioSPF))
			late := now.Sub(due)
			switch {
			case r.catchingUp && late <= 0:
				r.catchingUp = false
			case !r.catchingUp && late > 100*time.Millisecond:
				a.s.log.Debug("airplay audio packet late", "late", late)
			}
			if late > a.underrun {
				// The speaker is about to run dry: restart from what it played.
				a.s.log.Debug("airplay audio underrun", "late", late)
				sr.dry = !now.Before(r.plays(a.delay))
				sr.rewind(r, pcm)
				return runUnderrun
			}
			if cmd := sr.sleep(due); cmd != nil {
				if end, stop := sr.handle(*cmd, r, pcm); stop {
					return end
				}
				continue
			}
		}
		rtp := a.rtp
		a.sendAudio(pcm, r.sent == 0 && !r.appended, r.plays(a.delay))
		sr.it.start(nil)
		r.keep(pcm)
		a.mu.Lock()
		a.st.sent = r.sent * audioSPF
		a.mu.Unlock()
		if r.sent%audioSyncEvery == 0 {
			// Stamped with when the packet was due, not sent: a late send
			// must not move the speaker's timeline.
			a.sendSync(false, rtp, r.began.Add(framesDuration((r.sent-1)*audioSPF)))
		}
	}
}

// audioRun is the send state of one run.
type audioRun struct {
	began time.Time
	sent  int64 // packets
	// appended: the run carries on an ended item's stream (streamer.tail);
	// began is when its first packet was due there. catchingUp: it sends
	// what the tail held back, late on purpose.
	appended, catchingUp bool
	// recent holds the last packets sent; recent[0] is packet first.
	recent [][]byte
	first  int64
}

// plays is when the next packet of the run plays: delay frames after it
// is due to be sent.
func (r *audioRun) plays(delay int64) time.Time {
	return r.began.Add(framesDuration(r.sent*audioSPF + delay))
}

// keep records a sent packet. It holds enough for a pause to replay what
// the speaker had buffered.
func (r *audioRun) keep(pcm []byte) {
	r.recent = append(r.recent, pcm)
	r.sent++
	if len(r.recent) > 2*audioHistory {
		drop := len(r.recent) - audioHistory
		r.recent = append(r.recent[:0:0], r.recent[drop:]...)
		r.first += int64(drop)
	}
}

// next returns the next packet: replayed, else read. more is false once the
// source ended.
func (sr *streamer) next() (pcm []byte, more bool, cmd *audioCmd) {
	if c := sr.cmd; c != nil {
		sr.cmd = nil
		return nil, true, c
	}
	if len(sr.replay) > 0 {
		pcm, sr.replay = sr.replay[0], sr.replay[1:]
		return pcm, true, nil
	}
	select {
	case pcm, more = <-sr.it.frames:
		return pcm, more, nil
	case c := <-sr.it.cmds:
		return nil, true, &c
	case <-sr.a.s.done:
		return nil, true, &audioCmd{op: audioStop}
	}
}

// sleep waits until t; a command that comes first is returned.
func (sr *streamer) sleep(t time.Time) *audioCmd {
	d := time.Until(t)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case c := <-sr.it.cmds:
		return &c
	case <-sr.a.s.done:
		return &audioCmd{op: audioStop}
	}
}

// prime sends audioDryPrime of silence ahead of run r's audio, which
// carries on after it as appended (see audioDryPrime).
func (sr *streamer) prime(r *audioRun) {
	a := sr.a
	silence := make([]byte, audioPacketBytes)
	n := durationFrames(audioDryPrime) / audioSPF
	for i := range n {
		a.sendAudio(silence, i == 0, r.plays(a.delay))
		r.sent++
	}
	r.began = r.began.Add(framesDuration(r.sent * audioSPF))
	r.sent, r.appended = 0, true
}

// rewind ends run r where the speaker is: it flushes what the speaker has
// not played yet and queues those packets, then pending, for the next run.
func (sr *streamer) rewind(r *audioRun, pending []byte) {
	var played int64
	if r.sent > 0 {
		played = playedFrames(time.Since(r.began), r.sent*audioSPF, sr.a.delay) / audioSPF
	}
	played = max(played, r.first)
	replay := slices.Clone(r.recent[played-r.first:])
	if pending != nil {
		replay = append(replay, pending)
	}
	sr.replay = append(replay, sr.replay...)
	sr.base += played * audioSPF
	if r.sent > 0 {
		sr.a.flush()
	}
}

// handle carries out cmd during run r; pending is a packet read but not
// sent. stop reports that the run ends with end. A Resume while running
// changes nothing: pending goes back in front of the replay queue.
func (sr *streamer) handle(cmd audioCmd, r *audioRun, pending []byte) (end runEnd, stop bool) {
	a := sr.a
	if cmd.done != nil {
		defer close(cmd.done)
	}
	switch cmd.op {
	case audioPause:
		sr.rewind(r, pending)
		pos := sr.base
		a.update(func(st *audioState) {
			st.state, st.running, st.pos, st.started = "paused", false, pos, true
		})
		return runPaused, true
	case audioStop:
		select {
		case <-a.s.done:
		default:
			if r.sent > 0 {
				a.flush()
			}
		}
		sr.it.start(fmt.Errorf("%w: %w", ErrCouldNotPlay, ErrClosed))
		return runDone, true
	}
	if pending != nil {
		sr.replay = append([][]byte{pending}, sr.replay...)
	}
	return 0, false
}

// paused waits for Resume; false when the item is stopped instead.
func (sr *streamer) paused() bool {
	for {
		select {
		case cmd := <-sr.it.cmds:
			close(cmd.done)
			switch cmd.op {
			case audioResume:
				return true
			case audioStop:
				sr.it.start(fmt.Errorf("%w: %w", ErrCouldNotPlay, ErrClosed))
				return false
			}
		case <-sr.a.s.done:
			return false
		}
	}
}

// tail ends an item whose source ended after run r sent audio. It reports
// the item ended at once, while the speaker still plays its last seconds,
// so the next item can be appended (AudioOptions.Append) right after its
// last sample. Until then it holds silence back, adding it only to keep
// tailMargin on the speaker; it does so too while an appended item's source
// starts. An item appended in time plays gaplessly; one later follows the
// silence. Without one, it flushes tailGrace after the last sample played,
// the speaker still holding silence: a speaker left to run dry ignores FLUSH
// (shairport-sync does), plays the next item early, then drops out to
// resync. On an append, run r carries on with the new item, sr.it; stop
// reports the tail ended with end instead.
func (sr *streamer) tail(r *audioRun) (end runEnd, stop bool) {
	a, it := sr.a, sr.it
	it.start(nil)
	lastPlays := r.plays(a.delay)
	pos := sr.base + r.sent*audioSPF
	a.mu.Lock()
	a.tailUntil = lastPlays
	a.mu.Unlock()
	a.update(func(st *audioState) {
		st.state, st.reason, st.running, st.pos, st.started = "stopped", "ended", false, pos, true
	})
	it.tailing.Store(true)
	defer func() {
		it.tailing.Store(false)
		a.mu.Lock()
		a.tailUntil = time.Time{}
		a.mu.Unlock()
	}()
	margin := min(a.tailMargin, framesDuration(a.delay))
	giveUp := lastPlays.Add(a.tailGrace)
	silence := make([]byte, audioPacketBytes)
	// frames is the appended item's source while it starts.
	var frames <-chan []byte
	for {
		// The next packet plays delay after it was due to be sent.
		plays := r.plays(a.delay)
		wake := plays.Add(-margin)
		if frames == nil && wake.After(giveUp) {
			wake = giveUp
		}
		timer := time.NewTimer(time.Until(wake))
		select {
		case next := <-it.handoff:
			timer.Stop()
			it.tailing.Store(false)
			sr.switchItem(next)
			it, frames = next, next.frames
			continue
		case pcm, more := <-frames:
			timer.Stop()
			sr.carryOn(r)
			if more {
				sr.replay = [][]byte{pcm}
			}
			return 0, false
		case cmd := <-it.cmds:
			timer.Stop()
			if frames != nil {
				// For the appended item: its run handles it.
				sr.carryOn(r)
				sr.cmd = &cmd
				return 0, false
			}
			if cmd.op == audioStop {
				a.flush()
				close(cmd.done)
				return runDone, true
			}
			// Pause and Resume change nothing on an ended item.
			close(cmd.done)
			continue
		case <-a.s.done:
			timer.Stop()
			return runDone, true
		case <-timer.C:
		}
		if frames == nil && !time.Now().Before(giveUp) {
			a.flush()
			return runDone, true
		}
		rtp := a.rtp
		a.sendAudio(silence, false, plays)
		r.sent++
		if r.sent%audioSyncEvery == 0 {
			a.sendSync(false, rtp, r.began.Add(framesDuration((r.sent-1)*audioSPF)))
		}
	}
}

// switchItem makes next, appended to the ended item, the streamer's item.
func (sr *streamer) switchItem(next *audioItem) {
	old := sr.it
	close(old.done)
	_ = old.src.Close()
	sr.it, sr.base, sr.replay = next, next.base, nil
}

// carryOn restarts the count of run r where the tail stopped: the next
// packet is due there, so it plays right after what the speaker holds.
func (sr *streamer) carryOn(r *audioRun) {
	r.began = r.began.Add(framesDuration(r.sent * audioSPF))
	r.sent, r.recent, r.first = 0, nil, 0
	r.appended, r.catchingUp = true, true
}

// drain reports an item ended that sent nothing, or failed when its source
// broke.
func (sr *streamer) drain(r *audioRun) runEnd {
	a, it := sr.a, sr.it
	if !errors.Is(it.err, io.EOF) {
		err := fmt.Errorf("%w: %w", ErrAudioSource, it.err)
		a.s.log.Debug("airplay audio source failed", "err", err)
		it.start(fmt.Errorf("%w: %w", ErrCouldNotPlay, err))
		if r.sent > 0 || r.appended {
			a.flush()
		}
		pos := sr.base + playedFrames(time.Since(r.began), r.sent*audioSPF, a.delay)
		a.update(func(st *audioState) {
			st.state, st.reason, st.failed, st.running, st.pos = "stopped", "error", true, false, pos
		})
		return runDone
	}
	// A source with nothing left (a seek to the end) ends at once; one that
	// sent audio ends in streamer.tail.
	it.start(nil)
	pos := sr.base + r.sent*audioSPF
	a.update(func(st *audioState) {
		st.state, st.reason, st.running, st.pos, st.started = "stopped", "ended", false, pos, true
	})
	return runDone
}
