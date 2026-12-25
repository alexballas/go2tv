package airplay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"howett.net/plist"
)

// testShk is the pairing secret the fake speaker opens packets with.
var testShk = bytes.Repeat([]byte{0x5a}, 32)

// rxPacket is an audio packet as the fake speaker decrypted it.
type rxPacket struct {
	marker bool
	seq    uint16
	rtp    uint32
	pcm    []int16
	at     time.Time
}

// fakeSpeaker answers RTSP over loopback TCP and receives audio and control
// packets over loopback UDP.
type fakeSpeaker struct {
	t          *testing.T
	data, ctrl *net.UDPConn

	mu      sync.Mutex
	reqs    []*message
	setup   map[string]any
	pkts    []rxPacket
	control [][]byte
	got     chan struct{}
}

func (f *fakeSpeaker) requests(method string) []*message {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*message
	for _, m := range f.reqs {
		if m.first[0] == method {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeSpeaker) packets() []rxPacket {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rxPacket(nil), f.pkts...)
}

func (f *fakeSpeaker) controlPackets() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.control...)
}

// waitPackets waits until n audio packets arrived in total.
func (f *fakeSpeaker) waitPackets(n int) []rxPacket {
	f.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if p := f.packets(); len(p) >= n {
			return p
		}
		select {
		case <-f.got:
		case <-deadline:
			f.t.Fatalf("speaker got %d packets, want %d", len(f.packets()), n)
		}
	}
}

func (f *fakeSpeaker) serveRTSP(c net.Conn) {
	br := bufio.NewReader(c)
	for {
		req, err := readMessage(br)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		f.mu.Unlock()
		if req.first[0] != "SETUP" {
			reply(c, req, 200, "")
			continue
		}
		var body map[string]any
		if _, err := plist.Unmarshal(req.body, &body); err != nil {
			f.t.Errorf("SETUP body: %v", err)
		}
		f.mu.Lock()
		f.setup = body
		f.mu.Unlock()
		out, _ := plist.Marshal(map[string]any{"streams": []any{map[string]any{
			"type":        uint64(96),
			"dataPort":    uint64(f.data.LocalAddr().(*net.UDPAddr).Port),
			"controlPort": uint64(f.ctrl.LocalAddr().(*net.UDPAddr).Port),
		}}}, plist.BinaryFormat)
		reply(c, req, 200, string(out))
	}
}

func (f *fakeSpeaker) serveData(aead interface {
	Open(dst, nonce, ciphertext, ad []byte) ([]byte, error)
}) {
	buf := make([]byte, 4096)
	for {
		n, err := f.data.Read(buf)
		if err != nil {
			return
		}
		p := buf[:n]
		nonce := make([]byte, chacha20poly1305.NonceSize)
		copy(nonce[4:], p[n-audioNonceLen:])
		plain, err := aead.Open(nil, nonce, p[rtpHeaderLen:n-audioNonceLen], p[4:rtpHeaderLen])
		if err != nil {
			f.t.Errorf("open audio packet: %v", err)
			continue
		}
		pcm, err := decodeALAC(plain)
		if err != nil {
			f.t.Errorf("decode ALAC: %v", err)
			continue
		}
		f.mu.Lock()
		f.pkts = append(f.pkts, rxPacket{
			marker: p[1]&0x80 != 0, seq: binary.BigEndian.Uint16(p[2:]),
			rtp: binary.BigEndian.Uint32(p[4:]), pcm: pcm, at: time.Now(),
		})
		f.mu.Unlock()
		select {
		case f.got <- struct{}{}:
		default:
		}
	}
}

func (f *fakeSpeaker) serveControl() {
	buf := make([]byte, 4096)
	for {
		n, err := f.ctrl.Read(buf)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.control = append(f.control, bytes.Clone(buf[:n]))
		f.mu.Unlock()
	}
}

// testAudioSession streams to a fake speaker with a 50 ms buffer. An NTP
// speaker asks for timing at once, as real ones do after session SETUP.
func testAudioSession(t *testing.T, ntp bool) (*AudioSession, *fakeSpeaker) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSpeaker{t: t, got: make(chan struct{}, 1)}
	for _, pc := range []**net.UDPConn{&f.data, &f.ctrl} {
		if *pc, err = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}); err != nil {
			t.Fatal(err)
		}
	}
	// Linux's default buffer holds 92 packets; a restart after the speaker ran
	// dry sends 93 at once.
	if err := f.data.SetReadBuffer(1 << 20); err != nil {
		t.Fatal(err)
	}
	aead, _ := chacha20poly1305.New(testShk)
	go f.serveData(aead)
	go f.serveControl()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
			f.serveRTSP(c)
		}
	}()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a := newAudioSession(newSession(nc, Options{StartTimeout: 2 * time.Second}))
	a.ahead, a.delay = 2205, 2205
	a.tailGrace = 50 * time.Millisecond
	if a.s.timing, err = listenTiming(a.s.ctl.localAddr()); err != nil {
		t.Fatal(err)
	}
	if err := a.setupStream(context.Background(), testShk); err != nil {
		t.Fatalf("setupStream: %v", err)
	}
	if ntp {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.s.timing.port()}
		if _, err := pc.WriteToUDP(make([]byte, timingPacketLen), dst); err != nil {
			t.Fatal(err)
		}
	}
	server := <-accepted
	t.Cleanup(func() {
		a.Close()
		server.Close()
		ln.Close()
		f.data.Close()
		f.ctrl.Close()
	})
	return a, f
}

// pcmSource returns n packets of PCM whose sample i is int16(i) and the
// samples themselves.
func pcmSource(packets int) ([]byte, []int16) {
	samples := make([]int16, packets*audioSPF*AudioChannels)
	raw := make([]byte, 2*len(samples))
	for i := range samples {
		samples[i] = int16(i)
		binary.LittleEndian.PutUint16(raw[2*i:], uint16(samples[i]))
	}
	return raw, samples
}

// waitRequests waits for n RTSP requests of method.
func (f *fakeSpeaker) waitRequests(method string, n int) []*message {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if reqs := f.requests(method); len(reqs) >= n || time.Now().After(deadline) {
			return reqs
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitAudioState(t *testing.T, a *AudioSession, state string) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := a.Status()
		if st.State == state {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %q, want %q", st.State, state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAudioStreamReachesSpeakerIntact(t *testing.T) {
	a, f := testAudioSession(t, true)
	raw, samples := pcmSource(40)
	// A short last packet is padded with silence.
	raw = raw[:len(raw)-100]
	ctx := context.Background()
	began := time.Now()
	if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if err := a.WaitStarted(ctx); err != nil {
		t.Fatalf("WaitStarted: %v", err)
	}
	st := waitAudioState(t, a, "stopped")
	if st.Reason != "ended" || st.Failed {
		t.Fatalf("end status %+v, want ended", st)
	}

	f.mu.Lock()
	setup := f.setup
	f.mu.Unlock()
	stream := setup["streams"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{
		"type": uint64(96), "ct": uint64(2), "audioFormat": uint64(0x40000), "spf": uint64(352),
		"sr": uint64(44100), "shk": testShk, "latencyMin": uint64(11025), "latencyMax": uint64(88200),
		"controlPort": uint64(a.ctrl.LocalAddr().(*net.UDPAddr).Port),
	} {
		if !reflect.DeepEqual(stream[k], want) {
			t.Fatalf("stream SETUP %s = %v, want %v", k, stream[k], want)
		}
	}

	// Silence pads the end (TestAudioEndPadsThenFlushes).
	pkts := f.waitPackets(40)[:40]
	var got []int16
	for i, p := range pkts {
		if p.marker != (i == 0) {
			t.Fatalf("packet %d marker = %t", i, p.marker)
		}
		if p.seq != pkts[0].seq+uint16(i) || p.rtp != pkts[0].rtp+uint32(i*audioSPF) {
			t.Fatalf("packet %d seq/rtp %d/%d, first %d/%d", i, p.seq, p.rtp, pkts[0].seq, pkts[0].rtp)
		}
		got = append(got, p.pcm...)
	}
	want := append(samples[:len(raw)/2:len(raw)/2], make([]int16, 50)...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("speaker samples differ from the source")
	}
	// Real time: 40 packets span 39 packet times (~311 ms). Timed from before
	// Play: a first packet read late must not shorten the span.
	if span, min := pkts[39].at.Sub(began), framesDuration(39*audioSPF)*8/10; span < min {
		t.Fatalf("40 packets arrived within %s, faster than real time", span)
	}
	if pos := st.Position; pos != framesDuration(40*audioSPF) {
		t.Fatalf("end position %s, want %s", pos, framesDuration(40*audioSPF))
	}

	ctrl := f.controlPackets()
	if len(ctrl) == 0 {
		t.Fatal("no sync packet")
	}
	first := ctrl[0]
	if len(first) != syncPacketLen || first[0] != 0x90 || first[1] != 0xd4 ||
		binary.BigEndian.Uint32(first[16:]) != pkts[0].rtp ||
		binary.BigEndian.Uint32(first[4:]) != pkts[0].rtp-uint32(a.ahead) {
		t.Fatalf("first sync % x, want 0x90 sync for rtp %d", first, pkts[0].rtp)
	}
}

func TestAudioPauseResumeLosesNothing(t *testing.T) {
	a, f := testAudioSession(t, true)
	raw, samples := pcmSource(400)
	ctx := context.Background()
	if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{Duration: framesDuration(400 * audioSPF)}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	f.waitPackets(30)
	if err := a.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	paused := a.Status()
	if paused.State != "paused" || paused.Rate != 0 {
		t.Fatalf("status after Pause %+v", paused)
	}
	flushes := f.requests("FLUSH")
	if len(flushes) != 1 {
		t.Fatalf("%d FLUSH requests, want 1", len(flushes))
	}
	// FLUSH names the packet after the last one sent, which may still be on
	// its way to the fake when Pause returns.
	var before []rxPacket
	var last rxPacket
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		before = f.packets()
		last = before[len(before)-1]
		got, want := flushes[0].headers.Get("RTP-Info"), fmt.Sprintf("seq=%d;rtptime=%d", last.seq+1, last.rtp+audioSPF)
		if got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("FLUSH RTP-Info %q, want %q", got, want)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.packets()); n != len(before) {
		t.Fatalf("%d packets sent while paused", n-len(before))
	}
	if st := a.Status(); st.Position != paused.Position {
		t.Fatalf("position moved while paused: %s -> %s", paused.Position, st.Position)
	}

	if err := a.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	resumed := f.waitPackets(len(before) + 1)[len(before)]
	if !resumed.marker || resumed.seq != last.seq+1 || resumed.rtp != last.rtp+audioSPF {
		t.Fatalf("first packet after resume marker=%t seq=%d rtp=%d", resumed.marker, resumed.seq, resumed.rtp)
	}
	// It starts with the first sample the speaker had not played.
	frame := durationFrames(paused.Position)
	if resumed.pcm[0] != samples[frame*AudioChannels] {
		t.Fatalf("resumed at sample %d, want %d (position %s)", resumed.pcm[0], samples[frame*AudioChannels], paused.Position)
	}
	if ctrl := f.controlPackets(); ctrl[len(ctrl)-1][0] != 0x90 {
		t.Fatal("resume sent no restart sync")
	}
}

func TestAudioSeekRestartsAtNewSource(t *testing.T) {
	a, f := testAudioSession(t, true)
	ctx := context.Background()
	raw, _ := pcmSource(400)
	first := &closeRecorder{Reader: bytes.NewReader(raw), closed: make(chan struct{})}
	if err := a.Play(ctx, first, AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	before := len(f.waitPackets(10))
	src := &closeRecorder{Reader: bytes.NewReader(raw), closed: make(chan struct{})}
	if err := a.Play(ctx, src, AudioOptions{Start: 90 * time.Second}); err != nil {
		t.Fatalf("Play (seek): %v", err)
	}
	if n := len(f.requests("FLUSH")); n != 1 {
		t.Fatalf("%d FLUSH requests for a seek, want 1", n)
	}
	waitClosed(t, first)
	pkts := f.waitPackets(before + 2)
	restart := -1
	for i := before; i < len(pkts); i++ {
		if pkts[i].marker {
			restart = i
			break
		}
	}
	if restart < 0 || pkts[restart].pcm[0] != 0 {
		t.Fatal("seek did not restart with a marked packet of the new source")
	}
	if st := a.Status(); st.Position < 90*time.Second {
		t.Fatalf("position after seek %s, want from 90s", st.Position)
	}
	a.Close()
	waitClosed(t, src)
}

// An item that plays to its end reports it at once, the speaker still
// playing its last samples. With nothing appended, silence keeps the speaker
// fed until tailGrace past the last sample, and is flushed while the speaker
// still holds some: a speaker left to run dry ignores the FLUSH and plays
// the next item early, then drops out to resync.
func TestAudioEndPadsThenFlushes(t *testing.T) {
	a, f := testAudioSession(t, true)
	ctx := context.Background()
	raw, _ := pcmSource(10)
	if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	st := waitAudioState(t, a, "stopped")
	if st.Reason != "ended" || st.Position != framesDuration(10*audioSPF) {
		t.Fatalf("end status %+v, want ended at the last sample", st)
	}
	flushes := f.waitRequests("FLUSH", 1)
	pkts := f.packets()
	if len(flushes) != 1 {
		t.Fatalf("%d FLUSH requests at the end, want 1", len(flushes))
	}
	pad := pkts[10:]
	// Silence spans the playout delay and the grace, so the speaker still
	// holds some.
	if min := int((a.delay+durationFrames(a.tailGrace))/audioSPF) - 1; len(pad) < min {
		t.Fatalf("%d silence packets after the item, want at least %d", len(pad), min)
	}
	for _, p := range pad {
		if p.marker || slices.ContainsFunc(p.pcm, func(v int16) bool { return v != 0 }) {
			t.Fatalf("packet %d after the item is not plain silence", p.seq)
		}
	}
	last := pkts[len(pkts)-1]
	if want := fmt.Sprintf("seq=%d;rtptime=%d", last.seq+1, last.rtp+audioSPF); flushes[0].headers.Get("RTP-Info") != want {
		t.Fatalf("FLUSH RTP-Info %q, want %q", flushes[0].headers.Get("RTP-Info"), want)
	}

	// Appending after the flush is too late: the item starts a new stream.
	if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{Append: true}); err != nil {
		t.Fatalf("Play (next): %v", err)
	}
	next := f.waitPackets(len(pkts) + 1)[len(pkts)]
	if !next.marker || next.seq != last.seq+1 {
		t.Fatalf("next item starts with marker=%t seq=%d, want a marked seq %d", next.marker, next.seq, last.seq+1)
	}
}

// An item appended while the one before still plays its last samples
// continues that stream: no FLUSH, no restart, no silence between, so the
// speaker plays one after the other without a gap. Without Append the next
// item replaces the ended one's last samples.
func TestAudioAppendPlaysGaplessly(t *testing.T) {
	tt := []struct {
		name       string
		append     bool
		wantFlush  int
		wantMarker bool
	}{
		{name: "appended", append: true},
		{name: "not appended", wantFlush: 1, wantMarker: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, f := testAudioSession(t, true)
			// 0.5 s buffered: the tail holds silence back until 50 ms remain.
			a.delay, a.tailMargin = 22050, 50*time.Millisecond
			ctx := context.Background()
			rawA, _ := pcmSource(10)
			if err := a.Play(ctx, io.NopCloser(bytes.NewReader(rawA)), AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			ended := waitAudioState(t, a, "stopped")
			rawB, samplesB := pcmSource(20)
			if err := a.Play(ctx, io.NopCloser(bytes.NewReader(rawB)), AudioOptions{Append: tc.append}); err != nil {
				t.Fatalf("Play (next): %v", err)
			}
			if err := a.WaitStarted(ctx); err != nil {
				t.Fatalf("WaitStarted: %v", err)
			}
			pkts := f.waitPackets(30)
			b := pkts[10]
			switch {
			case b.marker != tc.wantMarker:
				t.Fatalf("next item marker = %t, want %t", b.marker, tc.wantMarker)
			case b.seq != pkts[9].seq+1 || b.rtp != pkts[9].rtp+audioSPF:
				t.Fatalf("next item at seq/rtp %d/%d, want right after %d/%d", b.seq, b.rtp, pkts[9].seq, pkts[9].rtp)
			}
			var got []int16
			for _, p := range pkts[10:30] {
				got = append(got, p.pcm...)
			}
			if !reflect.DeepEqual(got, samplesB) {
				t.Fatal("next item's samples differ from its source: silence or loss in between")
			}
			if n := len(f.requests("FLUSH")); n != tc.wantFlush {
				t.Fatalf("%d FLUSH requests, want %d", n, tc.wantFlush)
			}
			if st := a.Status(); st.ItemID == ended.ItemID {
				t.Fatalf("status still reports the ended item %s", st.ItemID)
			}
		})
	}
}

// An appended item whose source is slow to start (FFmpeg probing) keeps
// the speaker fed with silence until its first audio: it follows on the
// same stream. Starving the speaker meanwhile would trip the underrun
// restart, whose first packets a dry speaker plays early before resyncing.
func TestAudioAppendWaitsForSlowSource(t *testing.T) {
	a, f := testAudioSession(t, true)
	// The tail lags delay-margin (450 ms) behind; the stall alone would lag
	// 900 ms past the underrun limit.
	a.delay, a.tailMargin, a.underrun = 22050, 50*time.Millisecond, 600*time.Millisecond
	ctx := context.Background()
	rawA, _ := pcmSource(10)
	if err := a.Play(ctx, io.NopCloser(bytes.NewReader(rawA)), AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitAudioState(t, a, "stopped")
	rawB, samplesB := pcmSource(20)
	slow := &stallingReader{raw: rawB, stall: 900 * time.Millisecond}
	if err := a.Play(ctx, slow, AudioOptions{Append: true}); err != nil {
		t.Fatalf("Play (next): %v", err)
	}
	if err := a.WaitStarted(ctx); err != nil {
		t.Fatalf("WaitStarted: %v", err)
	}
	silent := func(p rxPacket) bool { return !slices.ContainsFunc(p.pcm, func(v int16) bool { return v != 0 }) }
	pkts := f.waitPackets(11)
	for !slices.ContainsFunc(pkts[10:], func(p rxPacket) bool { return !silent(p) }) && len(pkts) < 400 {
		pkts = f.waitPackets(len(pkts) + 1)
	}
	first := 10 + slices.IndexFunc(pkts[10:], func(p rxPacket) bool { return !silent(p) })
	pkts = f.waitPackets(first + 20)
	if n := len(f.requests("FLUSH")); n != 0 {
		t.Fatalf("%d FLUSH requests, want none: the stream restarted", n)
	}
	for i := 10; i <= first; i++ {
		if pkts[i].marker || pkts[i].seq != pkts[i-1].seq+1 || pkts[i].rtp != pkts[i-1].rtp+audioSPF {
			t.Fatalf("packet %d breaks the stream (marker %t, seq %d after %d)", i, pkts[i].marker, pkts[i].seq, pkts[i-1].seq)
		}
	}
	if first == 10 {
		t.Fatal("no silence held the speaker while the source started")
	}
	var got []int16
	for _, p := range pkts[first : first+20] {
		got = append(got, p.pcm...)
	}
	if !reflect.DeepEqual(got, samplesB) {
		t.Fatal("appended item's samples differ from its source")
	}
}

// After an item ended the speaker still holds its last samples: Finish (the
// queue ran out) lets them play; Close (the user stopped) cuts them.
func TestAudioEndAfterItemEnded(t *testing.T) {
	tt := []struct {
		name     string
		end      func(*AudioSession) error
		playsOut bool
	}{
		{"finish", (*AudioSession).Finish, true},
		{"close", (*AudioSession).Close, false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, f := testAudioSession(t, true)
			a.delay = 22050 // 0.5 s
			ctx := context.Background()
			raw, _ := pcmSource(10)
			if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			waitAudioState(t, a, "stopped")
			pkts := f.packets()
			lastPlays := pkts[0].at.Add(framesDuration(10*audioSPF + a.delay))
			_ = tc.end(a)
			early := time.Until(lastPlays)
			// The fake may read the first packet late; not waiting at all
			// would leave ~500 ms.
			if tc.playsOut && early > 250*time.Millisecond {
				t.Fatalf("returned %s before the last sample played", early)
			}
			if !tc.playsOut && early < 200*time.Millisecond {
				t.Fatalf("waited for the last sample (%s left), want an immediate stop", early)
			}
			if teardowns := f.requests("TEARDOWN"); len(teardowns) != 1 {
				t.Fatalf("%d TEARDOWN requests, want 1", len(teardowns))
			}
		})
	}
}

// closeRecorder is a source that reports its Close.
type closeRecorder struct {
	io.Reader
	once   sync.Once
	closed chan struct{}
}

func (c *closeRecorder) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func waitClosed(t *testing.T, c *closeRecorder) {
	t.Helper()
	select {
	case <-c.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("source not closed")
	}
}

// The speaker asks for packets it missed. Only those it has yet to play are
// resent: after a stall it asks for everything it missed, and packets past
// their time, or flushed, would play as stale audio.
func TestAudioRetransmitResendsStoredPackets(t *testing.T) {
	tt := []struct {
		name string
		// delay is the playout delay in frames; prepare runs before the
		// request.
		delay   int64
		prepare func(t *testing.T, a *AudioSession)
		want    int
	}{
		{name: "not played yet", delay: 22050, want: 2},
		{name: "already played", delay: 2205, prepare: func(*testing.T, *AudioSession) { time.Sleep(150 * time.Millisecond) }},
		{name: "flushed", delay: 22050, prepare: func(t *testing.T, a *AudioSession) {
			if err := a.Pause(context.Background()); err != nil {
				t.Fatalf("Pause: %v", err)
			}
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, f := testAudioSession(t, true)
			a.delay = tc.delay
			ctx := context.Background()
			raw, _ := pcmSource(200)
			if err := a.Play(ctx, io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			pkts := f.waitPackets(5)
			want := [][]byte{a.stored(pkts[2].seq), a.stored(pkts[3].seq)}
			if tc.prepare != nil {
				tc.prepare(t, a)
			}
			req := make([]byte, 8)
			req[0], req[1] = 0x80, 0xd5
			binary.BigEndian.PutUint16(req[4:], pkts[2].seq)
			binary.BigEndian.PutUint16(req[6:], 2)
			if _, err := f.ctrl.WriteToUDP(req, a.ctrl.LocalAddr().(*net.UDPAddr)); err != nil {
				t.Fatal(err)
			}
			resent := func() [][]byte {
				var out [][]byte
				for _, p := range f.controlPackets() {
					if len(p) > 4 && p[0] == 0x80 && p[1] == 0xd6 {
						out = append(out, p)
					}
				}
				return out
			}
			deadline := time.Now().Add(300 * time.Millisecond)
			for len(resent()) < tc.want && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			// Give an unwanted resend time to arrive.
			time.Sleep(50 * time.Millisecond)
			got := resent()
			if len(got) != tc.want {
				t.Fatalf("%d packets resent, want %d", len(got), tc.want)
			}
			for i, p := range got {
				if !bytes.Equal(p[4:], want[i]) {
					t.Fatalf("resent packet %d is not the stored packet seq %d", i, pkts[2].seq+uint16(i))
				}
			}
		})
	}
}

// failingReader returns data, then err.
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *failingReader) Close() error { return nil }

func TestAudioSourceEnd(t *testing.T) {
	decodeErr := errors.New("ffmpeg: Invalid data found when processing input")
	raw, _ := pcmSource(10)
	tt := []struct {
		name      string
		src       io.ReadCloser
		startErr  bool
		wantState Status
	}{
		{
			name: "fails before any audio", src: &failingReader{err: decodeErr}, startErr: true,
			wantState: Status{State: "stopped", Reason: "error", Failed: true},
		},
		{
			// A seek to the very end: the item ends, it does not fail.
			name: "nothing left to play", src: &failingReader{err: io.EOF},
			wantState: Status{State: "stopped", Reason: "ended"},
		},
		{
			name: "fails while playing", src: &failingReader{data: raw, err: decodeErr},
			wantState: Status{State: "stopped", Reason: "error", Failed: true},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testAudioSession(t, true)
			ctx := context.Background()
			if err := a.Play(ctx, tc.src, AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			err := a.WaitStarted(ctx)
			switch {
			case tc.startErr && (!errors.Is(err, ErrCouldNotPlay) || !errors.Is(err, ErrAudioSource)):
				t.Fatalf("WaitStarted = %v, want ErrCouldNotPlay and ErrAudioSource", err)
			case !tc.startErr && err != nil:
				t.Fatalf("WaitStarted: %v", err)
			}
			st := waitAudioState(t, a, "stopped")
			if st.Reason != tc.wantState.Reason || st.Failed != tc.wantState.Failed {
				t.Fatalf("status %+v, want %+v", st, tc.wantState)
			}
		})
	}
}

// decodeALAC reads an uncompressed stereo ALAC frame.
func decodeALAC(b []byte) ([]int16, error) {
	r := bitReader{buf: b}
	if r.read(3) != 1 || r.read(16) != 0 || r.read(1) != 0 || r.read(2) != 0 || r.read(1) != 1 {
		return nil, errors.New("bad ALAC header")
	}
	n := (len(b)*8 - 23 - 3) / 16
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(r.read(16))
	}
	if r.read(3) != 7 {
		return nil, errors.New("no ALAC end tag")
	}
	return out, nil
}

type bitReader struct {
	buf []byte
	pos int
}

func (r *bitReader) read(n int) uint32 {
	var v uint32
	for range n {
		bit := uint32(0)
		if r.pos/8 < len(r.buf) {
			bit = uint32(r.buf[r.pos/8]>>(7-uint(r.pos%8))) & 1
		}
		v = v<<1 | bit
		r.pos++
	}
	return v
}

func TestALACFrameRoundTrip(t *testing.T) {
	tt := []struct {
		name    string
		samples []int16
	}{
		{"one stereo frame", []int16{1, -1}},
		{"extremes", []int16{32767, -32768, 0, -1}},
		{"full packet", func() []int16 {
			s := make([]int16, audioSPF*AudioChannels)
			for i := range s {
				s[i] = int16(i*37 - 9000)
			}
			return s
		}()},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			pcm := make([]byte, 2*len(tc.samples))
			for i, s := range tc.samples {
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(s))
			}
			frame := alacFrame(pcm)
			if want := (23 + 16*len(tc.samples) + 3 + 7) / 8; len(frame) != want {
				t.Fatalf("frame is %d bytes, want %d", len(frame), want)
			}
			got, err := decodeALAC(frame)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.samples) {
				t.Fatalf("decoded %v, want %v", got, tc.samples)
			}
		})
	}
}

func TestPlayedFrames(t *testing.T) {
	tt := []struct {
		name    string
		elapsed time.Duration
		sent    int64
		want    int64
	}{
		{"inside the buffer", time.Second, 88200, 0},
		{"buffer crossed", 2500 * time.Millisecond, 200000, 22050},
		{"held at what was sent", time.Hour, 1000, 1000},
		{"clock went back", -time.Second, 1000, 0},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := playedFrames(tc.elapsed, tc.sent, 88200); got != tc.want {
				t.Fatalf("playedFrames = %d, want %d", got, tc.want)
			}
		})
	}
}

// stallingReader serves raw, stalling once for stall after at bytes, as a
// radio station that stops delivering does.
type stallingReader struct {
	raw   []byte
	at    int
	stall time.Duration
	done  bool
}

func (r *stallingReader) Read(p []byte) (int, error) {
	if len(r.raw) == 0 {
		return 0, io.EOF
	}
	if r.at == 0 && !r.done {
		r.done = true
		time.Sleep(r.stall)
	}
	n := len(p)
	if !r.done {
		n = min(n, r.at)
	}
	n = copy(p, r.raw[:min(n, len(r.raw))])
	r.raw, r.at = r.raw[n:], r.at-n
	return n, nil
}

func (r *stallingReader) Close() error { return nil }

// A source that stalls past the underrun limit restarts the stream from
// what the speaker played. Still holding audio, the speaker gets the
// unplayed part again. Run dry, as when the sender stalled, it gets
// silence first: a dry shairport-sync ignores the FLUSH and plays the
// first packets early, which must not be stale or skipped audio.
func TestAudioUnderrunReplaysUnplayedAudio(t *testing.T) {
	tt := []struct {
		name  string
		delay int64
		stall time.Duration
		// wantSilence packets open the restart; wantSample is its first
		// audio sample.
		wantSilence int
		wantSample  int16
	}{
		// 0.5 s buffered outlasts the stall: nothing had played yet.
		{name: "speaker still holds audio", delay: 22050, stall: framesDuration(30*audioSPF) + 150*time.Millisecond},
		{name: "speaker ran dry", delay: 2205, stall: 300 * time.Millisecond,
			wantSilence: int(durationFrames(audioDryPrime) / audioSPF), wantSample: 30 * audioSPF * AudioChannels},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, f := testAudioSession(t, true)
			a.delay, a.underrun = tc.delay, 40*time.Millisecond
			raw, _ := pcmSource(60)
			src := &stallingReader{raw: raw, at: 30 * audioPacketBytes, stall: tc.stall}
			ctx := context.Background()
			if err := a.Play(ctx, src, AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			waitAudioState(t, a, "stopped")
			if n := len(f.waitRequests("FLUSH", 2)); n != 2 {
				t.Fatalf("%d FLUSH requests, want 2: the underrun and the end", n)
			}
			pkts := f.packets()
			restart := slices.IndexFunc(pkts[1:], func(p rxPacket) bool { return p.marker }) + 1
			if restart == 0 {
				t.Fatal("no restarted run after the stall")
			}
			silent := func(p rxPacket) bool { return !slices.ContainsFunc(p.pcm, func(v int16) bool { return v != 0 }) }
			for i := range tc.wantSilence {
				if p := pkts[restart+i]; !silent(p) {
					t.Fatalf("restart packet %d carries audio, want %d silent packets first", i, tc.wantSilence)
				}
			}
			first := pkts[restart+tc.wantSilence]
			switch {
			case first.seq != pkts[restart].seq+uint16(tc.wantSilence) || first.rtp != pkts[restart].rtp+uint32(tc.wantSilence*audioSPF):
				t.Fatalf("audio after the silence at seq/rtp %d/%d, want it right after", first.seq, first.rtp)
			case tc.wantSilence > 0 && first.marker:
				t.Fatal("audio after the silence starts a new stream")
			case first.pcm[0] != tc.wantSample:
				t.Fatalf("restart resumed at sample %d, want %d: audio repeated or skipped", first.pcm[0], tc.wantSample)
			}
		})
	}
}

// ntpClock decodes a sync packet's NTP time.
func ntpClock(p []byte) time.Time {
	sec := int64(binary.BigEndian.Uint32(p[8:])) - ntpEpochOffset
	frac := int64(binary.BigEndian.Uint32(p[12:]))
	return time.Unix(sec, frac*int64(time.Second)>>32)
}

func TestAudioSyncStampsDueTime(t *testing.T) {
	a, f := testAudioSession(t, true)
	raw, _ := pcmSource(audioSyncEvery + 10)
	// The stall outlasts the read-ahead, so the packet that carries the first
	// periodic sync goes out late.
	at := (audioSyncEvery - 1) * audioPacketBytes
	src := &stallingReader{raw: raw, at: at, stall: framesDuration((audioReadAhead+20)*audioSPF) + 100*time.Millisecond}
	if err := a.Play(context.Background(), src, AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitAudioState(t, a, "stopped")
	// UDP delivery to the fake can trail the end of the stream.
	var syncs [][]byte
	for deadline := time.Now().Add(2 * time.Second); len(syncs) < 2 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		syncs = syncs[:0]
		for _, p := range f.controlPackets() {
			if len(p) == syncPacketLen && p[1] == 0xd4 {
				syncs = append(syncs, p)
			}
		}
	}
	if len(syncs) < 2 {
		t.Fatalf("%d sync packets, want a start and a periodic one", len(syncs))
	}
	got := ntpClock(syncs[1]).Sub(ntpClock(syncs[0]))
	want := framesDuration((audioSyncEvery - 1) * audioSPF)
	if d := got - want; d < -5*time.Millisecond || d > 5*time.Millisecond {
		t.Fatalf("periodic sync stamped %s after the start, want %s: a late send moved the timeline", got, want)
	}
}

// The dial checks NTP timing before any audio is opened (a piped source
// cannot be opened again for a PTP retry); a speaker that never asks for it
// needs PTP, unless it is Apple's.
func TestAudioDialChecksNTPTiming(t *testing.T) {
	tt := []struct {
		name    string
		model   string
		ntp     bool
		wantErr error
	}{
		{name: "NTP speaker", model: "Era 300", ntp: true},
		// Accepts an NTP session but never times with it.
		{name: "PTP-only speaker", model: "Era 300", wantErr: ErrNeedsPTP},
		{name: "PTP-only speaker without info", wantErr: ErrNeedsPTP},
		// Apple speakers always time with NTP: no PTP retry for them.
		{name: "Apple speaker", model: "AudioAccessory5,1"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testAudioSession(t, tc.ntp)
			a.s.info.Model = tc.model
			a.timingWait = 200 * time.Millisecond
			if err := a.awaitNTP(t.Context()); !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("awaitNTP = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// WaitStarted fails when the speaker never sent timing: it would play
// nothing. A silent PTP speaker is reported as such, never as needing PTP.
func TestAudioWaitStartedNeedsTiming(t *testing.T) {
	tt := []struct {
		name     string
		ptp      bool
		answered bool
		wantErr  error
	}{
		{name: "NTP speaker", answered: true},
		{name: "silent NTP speaker", wantErr: ErrCouldNotPlay},
		// nqptp, Sonos and Samsung send PTP messages to our clock.
		{name: "PTP speaker", ptp: true, answered: true},
		{name: "silent PTP speaker", ptp: true, wantErr: ErrNoPTPReply},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testAudioSession(t, tc.answered && !tc.ptp)
			a.timingWait = 200 * time.Millisecond
			if tc.ptp {
				peer := newFakePTPPeer(t)
				r := testPTPRegistry(peer)
				c, err := r.acquire(loopback)
				if err != nil {
					t.Fatal(err)
				}
				a.s.ptp = c
				if tc.answered {
					peer.request(r, testPTPRequest(t, ptpMsgDelayReq, strings.Repeat("00", 10)))
				}
			}
			raw, _ := pcmSource(200)
			if err := a.Play(t.Context(), io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			err := a.WaitStarted(t.Context())
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) || errors.Is(err, ErrNeedsPTP) {
				t.Fatalf("WaitStarted = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// A refused session SETUP means "needs PTP" only for non-Apple speakers;
// Apple receivers refuse it when the user declines the accept prompt.
func TestRefusedSetupNeedsPTP(t *testing.T) {
	refused := fmt.Errorf("setupRequest: %w", ErrNotAccepted)
	unreachable := errors.New("dial: refused")
	tt := []struct {
		name string
		// knownModel is what the session read from /info before the
		// refusal, or discovery announced (Options.Model).
		knownModel string
		model      string
		// probeErrs answer the /info lookups in turn; later ones succeed.
		probeErrs []error
		wantPTP   bool
	}{
		{name: "shairport-sync", model: "ShairportSync", wantPTP: true},
		{name: "third-party speaker", model: "Era 300", wantPTP: true},
		{name: "Mac declined", model: "iMac19,1"},
		{name: "HomePod declined", model: "AudioAccessory5,1"},
		// ~1 in 50 casts to a PTP-only Pi: its /info missed one lookup.
		{name: "speaker misses a lookup", model: "ShairportSync", probeErrs: []error{unreachable}, wantPTP: true},
		{name: "receiver unreachable", probeErrs: []error{unreachable, unreachable, unreachable}},
		{name: "model already known", knownModel: "ShairportSync", probeErrs: []error{unreachable}, wantPTP: true},
		{name: "Apple model already known", knownModel: "AudioAccessory5,1", model: "ShairportSync"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			oldProbe, oldRetry := probeModel, ntpRefusalProbeRetry
			t.Cleanup(func() { probeModel, ntpRefusalProbeRetry = oldProbe, oldRetry })
			ntpRefusalProbeRetry = 0
			probes := 0
			probeModel = func(context.Context, string) (string, error) {
				probes++
				if probes <= len(tc.probeErrs) {
					return "", tc.probeErrs[probes-1]
				}
				return tc.model, nil
			}
			err := ntpRefusal(t.Context(), "192.0.2.1:7000", tc.knownModel, refused)
			if errors.Is(err, ErrNeedsPTP) != tc.wantPTP || errors.Is(err, ErrNotAccepted) == tc.wantPTP {
				t.Fatalf("err = %v, want needs-PTP %v", err, tc.wantPTP)
			}
		})
	}
}
