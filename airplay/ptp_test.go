package airplay

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"howett.net/plist"
)

const (
	testClock = 0x0011223344556677
	// testNanos is 1700000000 s and 123456789 ns.
	testNanos = 1700000000123456789
)

// fixture strips the spaces a hex fixture is laid out with.
func fixture(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// testPTPRequest is a receiver's message: its clock aabbccddeeff0011, port 1,
// sequence 0x0a0b, then body.
func testPTPRequest(t *testing.T, msgType byte, body string) []byte {
	return fixture(t, "1"+string("0123456789abcdef"[msgType])+" 02 0000 00 00 0000 0000000000000000 00000000"+
		" aabbccddeeff0011 0001 0a0b 00 00 "+body)
}

// The fixtures follow the messages owntone (libairptp), Music Assistant's
// airplay-cli (ap2_ptp.c) and iOS send, which nqptp, Sonos and Samsung
// speakers sync to: majorSdoId 1, unicast flags, port 0x8005.
func TestPTPMessagesMatchReference(t *testing.T) {
	ts := "0000 6553f100 075bcd15" // testNanos
	hdr := func(typeLen, flags, seq, control string) string {
		return typeLen + " 0000 " + flags + " 0000000000000000 00000000 0011223344556677 8005 " + seq + " " + control
	}
	delayReq := testPTPRequest(t, ptpMsgDelayReq, strings.Repeat("00", 10))
	tt := []struct {
		name string
		got  []byte
		want string
	}{
		{name: "announce", got: ptpAnnounce(testClock, 0x0102), want: hdr("1b02 004c", "0408", "0102", "00 00") +
			" 00000000000000000000 0000 00 80 06 21 436a 80 0011223344556677 0000 20" + // GM dataset, GPS
			" 0008 0008 0011223344556677"}, // PATH_TRACE
		{name: "sync", got: ptpSyncMsg(testClock, 0x0102), want: hdr("1002 002c", "0608", "0102", "00 fd") +
			" 00000000000000000000"},
		{name: "follow up", got: ptpFollowUp(testClock, 0x0102, testNanos), want: hdr("1802 0060", "0408", "0102", "00 fd") +
			" " + ts +
			" 0003 001c 0080c2 000001 " + strings.Repeat("00", 22) + // 802.1AS Follow_Up information
			" 0003 0010 000d93 000004 0011223344556677 0000"}, // Apple clock identity
		{name: "delay response", got: ptpDelayResp(testClock, delayReq, testNanos), want: hdr("1902 0036", "0608", "0a0b", "00 fd") +
			" " + ts + " aabbccddeeff0011 0001"},
		{name: "pdelay response", got: ptpPdelayResp(testClock, ptpMsgPdelayResp, delayReq, testNanos), want: hdr("1302 0036", "0608", "0a0b", "00 fd") +
			" " + ts + " aabbccddeeff0011 0001"},
		{name: "pdelay response follow up", got: ptpPdelayResp(testClock, ptpMsgPdelayRespFollow, delayReq, testNanos), want: hdr("1a02 0036", "0408", "0a0b", "00 fd") +
			" " + ts + " aabbccddeeff0011 0001"},
		{name: "unicast grant", got: ptpGrant(testClock, testPTPRequest(t, ptpMsgSignaling, "ffffffffffffffff ffff"+
			" 0004 0006 b0 00 0000003c"+ // Announce, 1 s, for 60 s
			" 0004 0006 00 fd 00000000"+ // Sync, 125 ms, no duration
			" 0003 0004 000d9300")), // other TLVs are skipped
			want: hdr("1c02 0044", "0400", "0a0b", "05 7f") + " aabbccddeeff0011 0001" +
				" 0005 0008 b0 00 0000003c 00 01" +
				" 0005 0008 00 fd 0000012c 00 01"},
		{name: "signaling without requests", got: ptpGrant(testClock, testPTPRequest(t, ptpMsgSignaling, "ffffffffffffffff ffff")), want: ""},
		// shairport-sync rtp.c (type 215): frame_1 - 11025 plays at the time,
		// frame_2 - frame_1 is the latency (77175 from Apple senders), and the
		// clock must be the grandmaster's.
		{name: "rtcp time announce", got: syncPacketPTP(true, 100000, 88200, testNanos, testClock),
			want: "90 d7 0006 00002e18 17979cfe3d85cd15 00015b8f 0011223344556677"},
		{name: "rtcp time announce, later", got: syncPacketPTP(false, 100000, 88200, testNanos, testClock),
			want: "80 d7 0006 00002e18 17979cfe3d85cd15 00015b8f 0011223344556677"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if want := fixture(t, tc.want); !bytes.Equal(tc.got, want) {
				t.Fatalf("got\n%x\nwant\n%x", tc.got, want)
			}
		})
	}
}

// fakePTPPeer is a speaker's PTP side on loopback: it receives what the
// engine sends to its event and general ports.
type fakePTPPeer struct {
	t              *testing.T
	event, general *net.UDPConn
	msgs           chan ptpRx
	// seen holds what next skipped: the ports race each other.
	seen []ptpRx
}

type ptpRx struct {
	msg   []byte
	event bool
}

func newFakePTPPeer(t *testing.T) *fakePTPPeer {
	t.Helper()
	p := &fakePTPPeer{t: t, msgs: make(chan ptpRx, 256)}
	for _, pc := range []**net.UDPConn{&p.event, &p.general} {
		var err error
		if *pc, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}); err != nil {
			t.Fatal(err)
		}
		go func(pc *net.UDPConn, event bool) {
			buf := make([]byte, 1500)
			for {
				n, err := pc.Read(buf)
				if err != nil {
					return
				}
				p.msgs <- ptpRx{msg: bytes.Clone(buf[:n]), event: event}
			}
		}(*pc, pc == &p.event)
	}
	t.Cleanup(func() {
		p.event.Close()
		p.general.Close()
	})
	return p
}

// next returns the first message of msgType that match accepts (nil: any).
func (p *fakePTPPeer) next(msgType byte, match func([]byte) bool) ptpRx {
	p.t.Helper()
	ok := func(rx ptpRx) bool { return rx.msg[0]&0x0f == msgType && (match == nil || match(rx.msg)) }
	for i, rx := range p.seen {
		if ok(rx) {
			p.seen = append(p.seen[:i], p.seen[i+1:]...)
			return rx
		}
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case rx := <-p.msgs:
			if ok(rx) {
				return rx
			}
			p.seen = append(p.seen, rx)
		case <-deadline:
			p.t.Fatalf("no PTP message type %#x", msgType)
		}
	}
}

// testPTPRegistry serves peers on ephemeral loopback ports; the peer's
// ports are peer's.
func testPTPRegistry(peer *fakePTPPeer) *ptpRegistry {
	return &ptpRegistry{cfg: ptpConfig{
		peerEvent:   peer.event.LocalAddr().(*net.UDPAddr).Port,
		peerGeneral: peer.general.LocalAddr().(*net.UDPAddr).Port,
	}}
}

var loopback = netip.MustParseAddr("127.0.0.1")

// request sends msg to the engine of r: Signaling and Announce to its
// general port, others to its event port.
func (p *fakePTPPeer) request(r *ptpRegistry, msg []byte) {
	p.t.Helper()
	pc, conn := r.e.event, p.event
	if t := msg[0] & 0x0f; t == ptpMsgSignaling || t == ptpMsgAnnounce {
		pc, conn = r.e.general, p.general
	}
	if _, err := conn.WriteToUDP(msg, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: pc.LocalAddr().(*net.UDPAddr).Port}); err != nil {
		p.t.Fatal(err)
	}
}

// The engine is the speaker's grandmaster: Announce, then Sync and a
// Follow_Up carrying the send time on the timeline audio is anchored to.
func TestPTPEngineServesGrandmaster(t *testing.T) {
	peer := newFakePTPPeer(t)
	c, err := testPTPRegistry(peer).acquire(loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.kick()
	ann := peer.next(ptpMsgAnnounce, nil)
	if ann.event || binary.BigEndian.Uint64(ann.msg[ptpHeaderLen+19:]) != c.id() {
		t.Fatalf("announce on event port %t, grandmaster %x, want %x on general", ann.event, ann.msg[ptpHeaderLen+19:ptpHeaderLen+27], c.id())
	}
	sync := peer.next(ptpMsgSync, nil)
	fu := peer.next(ptpMsgFollowUp, func(m []byte) bool { return bytes.Equal(m[30:32], sync.msg[30:32]) })
	now := c.nanos(time.Now())
	if !sync.event || fu.event || !bytes.Equal(sync.msg[30:32], fu.msg[30:32]) {
		t.Fatalf("sync (event port %t) and follow up (event port %t) seq %x/%x, want matching on event/general",
			sync.event, fu.event, sync.msg[30:32], fu.msg[30:32])
	}
	b := fu.msg[ptpHeaderLen:]
	sent := (uint64(binary.BigEndian.Uint16(b))<<32|uint64(binary.BigEndian.Uint32(b[2:])))*uint64(time.Second) + uint64(binary.BigEndian.Uint32(b[6:]))
	if d := time.Duration(now - sent); d < 0 || d > time.Second {
		t.Fatalf("follow up time %d is %s before the anchor clock's now", sent, d)
	}
}

func TestPTPEngineAnswersPeer(t *testing.T) {
	tt := []struct {
		name string
		req  []byte
		// want lists the replies' types, on the event port when event.
		want []ptpRx
	}{
		// Sonos Era and Samsung measure path delay with Delay_Req.
		{name: "delay request", req: testPTPRequest(t, ptpMsgDelayReq, strings.Repeat("00", 10)),
			want: []ptpRx{{msg: []byte{ptpMsgDelayResp}}}},
		{name: "peer delay request", req: testPTPRequest(t, ptpMsgPdelayReq, strings.Repeat("00", 20)),
			want: []ptpRx{{msg: []byte{ptpMsgPdelayResp}, event: true}, {msg: []byte{ptpMsgPdelayRespFollow}}}},
		{name: "unicast request", req: testPTPRequest(t, ptpMsgSignaling, "ffffffffffffffff ffff 0004 0006 00 fd 0000003c"),
			want: []ptpRx{{msg: []byte{ptpMsgSignaling}}}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			peer := newFakePTPPeer(t)
			r := testPTPRegistry(peer)
			c, err := r.acquire(loopback)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			port := r.e.general.LocalAddr().(*net.UDPAddr).Port
			if tc.req[0]&0x0f != ptpMsgSignaling {
				port = r.e.event.LocalAddr().(*net.UDPAddr).Port
			}
			if _, err := peer.event.WriteToUDP(tc.req, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				got := peer.next(w.msg[0], nil)
				if got.event != w.event || !bytes.Equal(got.msg[30:32], tc.req[30:32]) || !bytes.Equal(got.msg[ptpHeaderLen+10:ptpHeaderLen+20], tc.req[20:30]) &&
					!bytes.Equal(got.msg[ptpHeaderLen:ptpHeaderLen+10], tc.req[20:30]) {
					t.Fatalf("reply %x (event port %t) does not answer %x", got.msg, got.event, tc.req)
				}
			}
			select {
			case <-c.heard:
			default:
				t.Fatalf("peer not marked heard after its request")
			}
		})
	}
}

// nqptp sends two Announces with a better priority to wake a clock up; the
// engine must stay the grandmaster.
func TestPTPEngineIgnoresPeerAnnounce(t *testing.T) {
	peer := newFakePTPPeer(t)
	r := testPTPRegistry(peer)
	c, err := r.acquire(loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	wake := testPTPRequest(t, ptpMsgAnnounce, "00000000000000000000 0025 00 7f f8fe436a 80 aabbccddeeff0011 0000 a0")
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: r.e.general.LocalAddr().(*net.UDPAddr).Port}
	for range 2 {
		if _, err := peer.general.WriteToUDP(wake, dst); err != nil {
			t.Fatal(err)
		}
	}
	c.kick()
	peer.next(ptpMsgAnnounce, nil)
	ann := peer.next(ptpMsgAnnounce, nil) // a round after the wake-up
	if gm := binary.BigEndian.Uint64(ann.msg[ptpHeaderLen+19:]); gm != c.id() {
		t.Fatalf("announces grandmaster %x after the peer's, want ours %x", gm, c.id())
	}
}

// Sessions share the engine; the last one frees the ports for other apps.
func TestPTPRegistrySharesAndFreesPorts(t *testing.T) {
	peer := newFakePTPPeer(t)
	r := testPTPRegistry(peer)
	a, err := r.acquire(loopback)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.acquire(netip.MustParseAddr("127.0.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	if a.id() != b.id() {
		t.Fatalf("sessions got clocks %x and %x, want one", a.id(), b.id())
	}
	port := r.e.event.LocalAddr().(*net.UDPAddr).Port
	bindable := func() bool {
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
		if err == nil {
			pc.Close()
		}
		return err == nil
	}
	a.Close()
	if bindable() {
		t.Fatalf("event port freed while a session still uses it")
	}
	b.Close()
	if !bindable() {
		t.Fatalf("event port still held after the last session")
	}
}

func TestPTPPortsTaken(t *testing.T) {
	taken, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	r := &ptpRegistry{cfg: ptpConfig{general: taken.LocalAddr().(*net.UDPAddr).Port}}
	_, err = r.acquire(loopback)
	if !errors.Is(err, ErrPTPPorts) || !errors.Is(err, ErrNeedsPTP) {
		t.Fatalf("acquire = %v, want ErrPTPPorts (needs PTP)", err)
	}
	if r.e != nil {
		t.Fatalf("a failed open kept an engine")
	}
	// The event port it did open is closed again.
	if c, err := (&ptpRegistry{cfg: ptpConfig{}}).acquire(loopback); err != nil {
		t.Fatalf("acquire after a failed open: %v", err)
	} else {
		c.Close()
	}
}

// receiverConn is a control connection to a receiver at remote.
type receiverConn struct {
	net.Conn
	remote *net.TCPAddr
}

func (c receiverConn) RemoteAddr() net.Addr { return c.remote }

// testPTPSession is a session over loopback TCP to a receiver that seems to
// be at 192.0.2.7 and answers every request 200. Its PTP engine uses
// ephemeral ports.
func testPTPSession(t *testing.T) (*Session, *recorder) {
	t.Helper()
	old := ptpClocks
	// Above MaxInt64, as random identities often are.
	ptpClocks = &ptpRegistry{cfg: ptpConfig{clockID: 0xfedcba9876543210}}
	t.Cleanup(func() { ptpClocks = old })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	go func() {
		br := bufio.NewReader(server)
		for {
			req, err := readMessage(br)
			if err != nil {
				return
			}
			rec.add(req)
			reply(server, req, 200, "")
		}
	}()
	s := newSession(receiverConn{Conn: nc, remote: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 7000}}, Options{})
	t.Cleanup(func() {
		s.Close()
		server.Close()
	})
	return s, rec
}

// PTP receivers (shairport-sync, Sonos) take the session SETUP keys iOS
// sends them; NTP ones get our timing port.
func TestSessionSetupTiming(t *testing.T) {
	tt := []struct {
		name string
		ptp  bool
	}{
		{name: "NTP"},
		{name: "PTP", ptp: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testPTPSession(t)
			var err error
			if tc.ptp {
				err = s.usePTP()
			} else {
				s.timing, err = listenTiming(s.ctl.localAddr())
			}
			if err != nil {
				t.Fatal(err)
			}
			body, _ := plistNorm(t, s.sessionSetup()).(map[string]any)
			if !tc.ptp {
				if body["timingProtocol"] != "NTP" || body["timingPort"] != uint64(s.timing.port()) || body["timingPeerInfo"] != nil {
					t.Fatalf("NTP setup %v", body)
				}
				return
			}
			want := map[string]any{
				"ID": s.timingPeerID, "DeviceType": uint64(0), "ClockID": int64(-0x123456789abcdf0), // signed
				"SupportsClockPortMatchingOverride": false, "Addresses": []any{"127.0.0.1"},
			}
			list, _ := body["timingPeerList"].([]any)
			switch {
			case body["timingProtocol"] != "PTP", body["timingPort"] != nil,
				body["groupUUID"] == nil, body["groupContainsGroupLeader"] != false:
				t.Fatalf("PTP setup %v", body)
			case !equalPlist(body["timingPeerInfo"], want), len(list) != 1 || !equalPlist(list[0], want):
				t.Fatalf("timing peers %v / %v, want %v", body["timingPeerInfo"], list, want)
			}
		})
	}
}

func equalPlist(a, b any) bool {
	am, _ := a.(map[string]any)
	bm, _ := b.(map[string]any)
	if len(am) != len(bm) {
		return false
	}
	for k, v := range bm {
		if s, ok := v.([]any); ok {
			got, _ := am[k].([]any)
			if len(got) != len(s) || (len(s) > 0 && got[0] != s[0]) {
				return false
			}
			continue
		}
		if am[k] != v {
			return false
		}
	}
	return true
}

// A PTP speaker gets the 0xD7 time announce anchored on the PTP clock, and
// plays without ever asking for NTP timing.
func TestAudioPTPSession(t *testing.T) {
	a, f := testAudioSession(t, false)
	peer := newFakePTPPeer(t)
	c, err := testPTPRegistry(peer).acquire(loopback)
	if err != nil {
		t.Fatal(err)
	}
	a.s.ptp = c
	a.timingWait = time.Second
	// shairport-sync's nqptp wakes our clock up; no NTP timing ever comes.
	peer.request(c.r, testPTPRequest(t, ptpMsgAnnounce, strings.Repeat("00", 30)))
	first := a.rtp
	raw, _ := pcmSource(20)
	began := c.nanos(time.Now())
	if err := a.Play(t.Context(), io.NopCloser(bytes.NewReader(raw)), AudioOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if err := a.WaitStarted(t.Context()); err != nil {
		t.Fatalf("WaitStarted = %v, want PTP speakers to play on PTP timing alone", err)
	}
	var sync []byte
	for deadline := time.Now().Add(2 * time.Second); sync == nil && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, p := range f.controlPackets() {
			if len(p) == ptpSyncPacketLen && p[0] == 0x90 && p[1] == 0xd7 {
				sync = p
			}
		}
	}
	if sync == nil {
		t.Fatalf("no PTP time announce among %x", f.controlPackets())
	}
	at := binary.BigEndian.Uint64(sync[8:])
	switch {
	case binary.BigEndian.Uint32(sync[4:]) != first-uint32(a.ahead):
		t.Fatalf("anchors frame %d, want %d", binary.BigEndian.Uint32(sync[4:]), first-uint32(a.ahead))
	case binary.BigEndian.Uint64(sync[20:]) != c.id():
		t.Fatalf("anchored to clock %x, want the grandmaster %x", sync[20:], c.id())
	case at < began || time.Duration(at-began) > time.Second:
		t.Fatalf("anchor time %d is not on the PTP timeline (play began at %d)", at, began)
	}
}

// SETPEERS names the timing group: the receiver, then us.
func TestSetPeers(t *testing.T) {
	s, rec := testPTPSession(t)
	s.setPeers(t.Context())
	var peers []any
	for _, m := range rec.all() {
		if m.first[0] == "SETPEERS" {
			if _, err := plist.Unmarshal(m.body, &peers); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(peers) != 2 || peers[0] != "192.0.2.7" || peers[1] != "127.0.0.1" {
		t.Fatalf("SETPEERS %v, want [receiver, us]", peers)
	}
}
