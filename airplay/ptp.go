package airplay

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"
)

// PTP timing for speakers that refuse NTP (shairport-sync with nqptp, Sonos
// Era, Samsung). go2tv is the grandmaster: it announces its clock and sends
// two-step Sync/Follow_Up unicast to every speaker in a PTP session, IPv4
// only, and answers their delay probes. One engine serves the process.
const (
	// ptpEventPort and ptpGeneralPort are the PTP ports. nqptp drops PTP
	// packets whose source port differs from the destination port, so the
	// engine sends from them too.
	ptpEventPort   = 319
	ptpGeneralPort = 320

	ptpAnnounceEvery = time.Second
	ptpSyncEvery     = 125 * time.Millisecond

	ptpHeaderLen = 34
	// ptpPortNumber is the sourcePortIdentity port number, as iOS sends.
	ptpPortNumber = 0x8005

	ptpMsgSync             = 0x0
	ptpMsgDelayReq         = 0x1
	ptpMsgPdelayReq        = 0x2
	ptpMsgPdelayResp       = 0x3
	ptpMsgFollowUp         = 0x8
	ptpMsgDelayResp        = 0x9
	ptpMsgPdelayRespFollow = 0xa
	ptpMsgAnnounce         = 0xb
	ptpMsgSignaling        = 0xc

	ptpFlagTwoStep   = 0x0200
	ptpFlagUnicast   = 0x0400
	ptpFlagTimescale = 0x0008

	ptpTLVOrgExt           = 0x0003
	ptpTLVRequestUnicast   = 0x0004
	ptpTLVGrantUnicast     = 0x0005
	ptpTLVPathTrace        = 0x0008
	ptpLogSyncInterval     = -3 // 125 ms
	ptpLogAnnounceInterval = 0  // 1 s

	// Grandmaster dataset, as iOS announces it.
	ptpPriority     = 128
	ptpClockClass   = 6
	ptpClockAcc     = 0x21
	ptpLogVariance  = 0x436a
	ptpTimeSourceGP = 0x20 // GPS

	// ptpSyncPacketLen is the RTCP time announce of a PTP stream.
	ptpSyncPacketLen = 28
	// ptpAnchorLatency is frame_2 - frame_1 of a time announce, as Apple
	// senders send it; shairport-sync takes it as the stream latency.
	ptpAnchorLatency = 77175
)

var (
	// ErrPTPPorts reports that the PTP ports could not be opened: another
	// app holds them, or the system reserves ports below 1024.
	ErrPTPPorts = fmt.Errorf("%w: cannot open UDP ports 319 and 320 "+
		"(quit apps that use them, such as nqptp, shairport-sync or OwnTone; on Linux allow them with "+
		"`sudo setcap cap_net_bind_service=+ep` on the go2tv binary)", ErrNeedsPTP)
	// errPTPIPv6 reports a speaker reached over IPv6: PTP runs over IPv4.
	errPTPIPv6 = fmt.Errorf("%w over IPv4, and the speaker was reached over IPv6", ErrNeedsPTP)
)

// ptpConfig is where the engine listens and where peers listen. Both are
// 319/320 except in tests, which cannot bind them.
type ptpConfig struct {
	event, general         int
	peerEvent, peerGeneral int
	clockID                uint64 // 0: random
}

// ptpClocks is the process PTP engine, opened on first use.
var ptpClocks = &ptpRegistry{cfg: ptpConfig{
	event: ptpEventPort, general: ptpGeneralPort,
	peerEvent: ptpEventPort, peerGeneral: ptpGeneralPort,
}}

// ptpRegistry shares one engine between the sessions using it; the last
// to leave closes it and frees the ports.
type ptpRegistry struct {
	cfg ptpConfig

	mu    sync.Mutex
	e     *ptpEngine
	users int
}

// acquire serves peer, opening the engine if needed.
func (r *ptpRegistry) acquire(peer netip.Addr) (*ptpClock, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.e == nil {
		e, err := listenPTP(r.cfg)
		if err != nil {
			return nil, fmt.Errorf("acquire: %w: %w", ErrPTPPorts, err)
		}
		r.e = e
	}
	r.users++
	return &ptpClock{r: r, e: r.e, peer: peer, heard: r.e.addPeer(peer)}, nil
}

// ptpClock is one session's use of the engine: its clock serves peer
// until Close.
type ptpClock struct {
	r    *ptpRegistry
	e    *ptpEngine
	peer netip.Addr
	// heard is closed once peer sent a PTP message.
	heard <-chan struct{}
	once  sync.Once
}

// id is the clock identity the session announces and anchors audio to.
func (c *ptpClock) id() uint64 { return c.e.clockID }

// nanos is t on the PTP timeline.
func (c *ptpClock) nanos(t time.Time) uint64 { return c.e.nanos(t) }

// kick sends Announce and Sync now: a speaker that just started listening
// locks on without waiting for the next round.
func (c *ptpClock) kick() {
	select {
	case c.e.kicks <- struct{}{}:
	default:
	}
}

func (c *ptpClock) Close() error {
	c.once.Do(func() {
		c.r.mu.Lock()
		defer c.r.mu.Unlock()
		c.e.removePeer(c.peer)
		c.r.users--
		if c.r.users == 0 && c.r.e == c.e {
			c.e.close()
			c.r.e = nil
		}
	})
	return nil
}

// ptpEngine is a unicast PTP grandmaster.
type ptpEngine struct {
	cfg            ptpConfig
	clockID        uint64
	epoch          time.Time
	event, general *net.UDPConn
	kicks          chan struct{}
	done           chan struct{}
	wg             sync.WaitGroup

	mu    sync.Mutex
	peers map[netip.Addr]*ptpPeer
}

type ptpPeer struct {
	refs  int
	heard chan struct{}
	once  sync.Once
}

func listenPTP(cfg ptpConfig) (*ptpEngine, error) {
	event, err := net.ListenUDP("udp4", &net.UDPAddr{Port: cfg.event})
	if err != nil {
		return nil, fmt.Errorf("listenPTP: %w", err)
	}
	general, err := net.ListenUDP("udp4", &net.UDPAddr{Port: cfg.general})
	if err != nil {
		event.Close()
		return nil, fmt.Errorf("listenPTP: %w", err)
	}
	id := cfg.clockID
	if id == 0 {
		id = randUint(1<<63)<<1 | 1
	}
	e := &ptpEngine{
		cfg: cfg, clockID: id, epoch: time.Now(),
		event: event, general: general,
		kicks: make(chan struct{}, 1), done: make(chan struct{}),
		peers: make(map[netip.Addr]*ptpPeer),
	}
	e.wg.Add(3)
	go e.serve(event)
	go e.serve(general)
	go e.run()
	return e, nil
}

// nanos maps t onto the engine's timeline: Unix time at the epoch, then
// the monotonic clock, so wall clock steps never move it.
func (e *ptpEngine) nanos(t time.Time) uint64 {
	return uint64(e.epoch.UnixNano() + int64(t.Sub(e.epoch)))
}

func (e *ptpEngine) addPeer(a netip.Addr) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.peers[a]
	if p == nil {
		p = &ptpPeer{heard: make(chan struct{})}
		e.peers[a] = p
	}
	p.refs++
	return p.heard
}

func (e *ptpEngine) removePeer(a netip.Addr) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.peers[a]; p != nil {
		if p.refs--; p.refs <= 0 {
			delete(e.peers, a)
		}
	}
}

// peer reports whether a is served, and marks it heard.
func (e *ptpEngine) peer(a netip.Addr) bool {
	e.mu.Lock()
	p := e.peers[a]
	e.mu.Unlock()
	if p == nil {
		return false
	}
	p.once.Do(func() { close(p.heard) })
	return true
}

func (e *ptpEngine) peerList() []netip.Addr {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]netip.Addr, 0, len(e.peers))
	for a := range e.peers {
		out = append(out, a)
	}
	return out
}

func (e *ptpEngine) close() {
	close(e.done)
	e.event.Close()
	e.general.Close()
	e.wg.Wait()
}

// run sends Announce every second and Sync/Follow_Up every 125 ms.
func (e *ptpEngine) run() {
	defer e.wg.Done()
	tick := time.NewTicker(ptpSyncEvery)
	defer tick.Stop()
	var announceSeq, syncSeq uint16
	var announced time.Time
	for {
		select {
		case <-e.done:
			return
		case <-tick.C:
		case <-e.kicks:
			announced = time.Time{}
		}
		peers := e.peerList()
		if len(peers) == 0 {
			continue
		}
		if time.Since(announced) >= ptpAnnounceEvery {
			msg := ptpAnnounce(e.clockID, announceSeq)
			for _, a := range peers {
				_, _ = e.general.WriteToUDPAddrPort(msg, netip.AddrPortFrom(a, uint16(e.cfg.peerGeneral)))
			}
			announceSeq++
			announced = time.Now()
		}
		syncMsg := ptpSyncMsg(e.clockID, syncSeq)
		for _, a := range peers {
			_, _ = e.event.WriteToUDPAddrPort(syncMsg, netip.AddrPortFrom(a, uint16(e.cfg.peerEvent)))
			// Software egress time: what the Follow_Up reports.
			sent := e.nanos(time.Now())
			_, _ = e.general.WriteToUDPAddrPort(ptpFollowUp(e.clockID, syncSeq, sent),
				netip.AddrPortFrom(a, uint16(e.cfg.peerGeneral)))
		}
		syncSeq++
	}
}

// serve answers the peers' requests on one port. Their Announces (nqptp
// sends two to wake a clock up) are ignored: go2tv stays the master.
func (e *ptpEngine) serve(pc *net.UDPConn) {
	defer e.wg.Done()
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		rx := e.nanos(time.Now())
		src := from.Addr().Unmap()
		if n < ptpHeaderLen || ptpSource(buf) == e.clockID || !e.peer(src) {
			continue
		}
		for _, out := range ptpReplies(e.clockID, buf[:n], rx, func() uint64 { return e.nanos(time.Now()) }) {
			conn, port := e.general, e.cfg.peerGeneral
			if out.event {
				conn, port = e.event, e.cfg.peerEvent
			}
			_, _ = conn.WriteToUDPAddrPort(out.msg, netip.AddrPortFrom(src, uint16(port)))
		}
	}
}

// ptpOut is a reply and whether it goes to the event port.
type ptpOut struct {
	msg   []byte
	event bool
}

// ptpReplies answers a peer's message received at rx: Delay_Req with
// Delay_Resp, Pdelay_Req with Pdelay_Resp and its Follow_Up (stamped with
// now), Signaling unicast requests with grants. Others need no reply.
func ptpReplies(clockID uint64, req []byte, rx uint64, now func() uint64) []ptpOut {
	if len(req) < ptpHeaderLen {
		return nil
	}
	switch req[0] & 0x0f {
	case ptpMsgDelayReq:
		return []ptpOut{{msg: ptpDelayResp(clockID, req, rx)}}
	case ptpMsgPdelayReq:
		resp := ptpPdelayResp(clockID, ptpMsgPdelayResp, req, rx)
		return []ptpOut{
			{msg: resp, event: true},
			{msg: ptpPdelayResp(clockID, ptpMsgPdelayRespFollow, req, now())},
		}
	case ptpMsgSignaling:
		if g := ptpGrant(clockID, req); g != nil {
			return []ptpOut{{msg: g}}
		}
	}
	return nil
}

// ptpSource is the clock identity of a message's sourcePortIdentity.
func ptpSource(msg []byte) uint64 { return binary.BigEndian.Uint64(msg[20:]) }

// ptpHeader writes the common header: majorSdoId 1 (receivers running the
// 802.1AS profile drop 0), version 2, domain 0, no correction.
func ptpHeader(b []byte, msgType byte, flags uint16, clockID uint64, seq uint16, control byte, logInterval int8) {
	b[0] = 0x10 | msgType
	b[1] = 0x02
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	binary.BigEndian.PutUint16(b[6:], flags)
	binary.BigEndian.PutUint64(b[20:], clockID)
	binary.BigEndian.PutUint16(b[28:], ptpPortNumber)
	binary.BigEndian.PutUint16(b[30:], seq)
	b[32] = control
	b[33] = byte(logInterval)
}

// ptpTimestamp writes ns as 48 bit seconds and 32 bit nanoseconds.
func ptpTimestamp(b []byte, ns uint64) {
	sec := ns / uint64(time.Second)
	binary.BigEndian.PutUint16(b, uint16(sec>>32))
	binary.BigEndian.PutUint32(b[2:], uint32(sec))
	binary.BigEndian.PutUint32(b[6:], uint32(ns%uint64(time.Second)))
}

// ptpAnnounce offers clockID as grandmaster, with a PATH_TRACE TLV.
func ptpAnnounce(clockID uint64, seq uint16) []byte {
	b := make([]byte, ptpHeaderLen+30+12)
	ptpHeader(b, ptpMsgAnnounce, ptpFlagUnicast|ptpFlagTimescale, clockID, seq, 0, ptpLogAnnounceInterval)
	body := b[ptpHeaderLen:]
	// originTimestamp and currentUtcOffset stay 0, as iOS sends them.
	body[13] = ptpPriority
	body[14] = ptpClockClass
	body[15] = ptpClockAcc
	binary.BigEndian.PutUint16(body[16:], ptpLogVariance)
	body[18] = ptpPriority
	binary.BigEndian.PutUint64(body[19:], clockID)
	body[29] = ptpTimeSourceGP
	binary.BigEndian.PutUint16(body[30:], ptpTLVPathTrace)
	binary.BigEndian.PutUint16(body[32:], 8)
	binary.BigEndian.PutUint64(body[34:], clockID)
	return b
}

// ptpSyncMsg is a two-step Sync: the time follows in its Follow_Up.
func ptpSyncMsg(clockID uint64, seq uint16) []byte {
	b := make([]byte, ptpHeaderLen+10)
	ptpHeader(b, ptpMsgSync, ptpFlagUnicast|ptpFlagTimescale|ptpFlagTwoStep, clockID, seq, 0, ptpLogSyncInterval)
	return b
}

// ptpFollowUp carries the Sync's send time and the TLVs iOS appends: 802.1AS
// Follow_Up information (zero rates) and Apple's clock identity.
func ptpFollowUp(clockID uint64, seq uint16, sent uint64) []byte {
	b := make([]byte, ptpHeaderLen+10+32+20)
	ptpHeader(b, ptpMsgFollowUp, ptpFlagUnicast|ptpFlagTimescale, clockID, seq, 0, ptpLogSyncInterval)
	ptpTimestamp(b[ptpHeaderLen:], sent)
	tlv := b[ptpHeaderLen+10:]
	binary.BigEndian.PutUint16(tlv, ptpTLVOrgExt)
	binary.BigEndian.PutUint16(tlv[2:], 28)
	copy(tlv[4:], []byte{0x00, 0x80, 0xc2, 0x00, 0x00, 0x01})
	tlv = tlv[32:]
	binary.BigEndian.PutUint16(tlv, ptpTLVOrgExt)
	binary.BigEndian.PutUint16(tlv[2:], 16)
	copy(tlv[4:], []byte{0x00, 0x0d, 0x93, 0x00, 0x00, 0x04})
	binary.BigEndian.PutUint64(tlv[10:], clockID)
	return b
}

// ptpDelayResp answers a Delay_Req received at rx.
func ptpDelayResp(clockID uint64, req []byte, rx uint64) []byte {
	return ptpResponse(clockID, ptpMsgDelayResp, ptpFlagUnicast|ptpFlagTimescale|ptpFlagTwoStep, req, rx)
}

// ptpPdelayResp builds a Pdelay_Resp (ts: when the request came) or its
// Follow_Up (ts: when the response left) for a Pdelay_Req.
func ptpPdelayResp(clockID uint64, msgType byte, req []byte, ts uint64) []byte {
	flags := uint16(ptpFlagUnicast | ptpFlagTimescale)
	if msgType == ptpMsgPdelayResp {
		flags |= ptpFlagTwoStep
	}
	return ptpResponse(clockID, msgType, flags, req, ts)
}

// ptpResponse answers req with its sequence number, ts and the requester's
// port identity.
func ptpResponse(clockID uint64, msgType byte, flags uint16, req []byte, ts uint64) []byte {
	b := make([]byte, ptpHeaderLen+20)
	ptpHeader(b, msgType, flags, clockID, binary.BigEndian.Uint16(req[30:]), 0, ptpLogSyncInterval)
	ptpTimestamp(b[ptpHeaderLen:], ts)
	copy(b[ptpHeaderLen+10:], req[20:30]) // requestingPortIdentity
	return b
}

// ptpGrant grants every unicast transmission a Signaling message requests,
// or returns nil when it requests none.
func ptpGrant(clockID uint64, req []byte) []byte {
	var grants []byte
	for off := ptpHeaderLen + 10; off+4 <= len(req); {
		typ := binary.BigEndian.Uint16(req[off:])
		n := int(binary.BigEndian.Uint16(req[off+2:]))
		val := req[off+4:]
		if len(val) < n {
			break
		}
		if typ == ptpTLVRequestUnicast && n >= 6 {
			dur := binary.BigEndian.Uint32(val[2:])
			if dur == 0 {
				dur = 300
			}
			g := make([]byte, 12)
			binary.BigEndian.PutUint16(g, ptpTLVGrantUnicast)
			binary.BigEndian.PutUint16(g[2:], 8)
			g[4] = val[0] & 0xf0 // messageType
			g[5] = val[1]        // logInterMessagePeriod
			binary.BigEndian.PutUint32(g[6:], dur)
			g[11] = 1 // renewal invited
			grants = append(grants, g...)
		}
		off += 4 + n
	}
	if grants == nil {
		return nil
	}
	b := make([]byte, ptpHeaderLen+10, ptpHeaderLen+10+len(grants))
	b = append(b, grants...)
	ptpHeader(b, ptpMsgSignaling, ptpFlagUnicast, clockID, binary.BigEndian.Uint16(req[30:]), 0x05, 0x7f)
	copy(b[ptpHeaderLen:], req[20:30]) // targetPortIdentity: the requester
	return b
}

// syncPacketPTP is the RTCP time announce of a PTP stream: rtp-ahead is
// frame_1 and, as in syncPacket, plays latencyMin after at (shairport-sync
// plays frame_1 - 11025 at at); at is on the timeline of clockID.
func syncPacketPTP(first bool, rtp, ahead uint32, at, clockID uint64) []byte {
	p := make([]byte, ptpSyncPacketLen)
	p[0] = 0x80
	if first {
		p[0] = 0x90
	}
	p[1], p[2], p[3] = 0xd7, 0x00, 0x06
	frame := rtp - ahead
	binary.BigEndian.PutUint32(p[4:], frame)
	binary.BigEndian.PutUint64(p[8:], at)
	binary.BigEndian.PutUint32(p[16:], frame+ptpAnchorLatency)
	binary.BigEndian.PutUint64(p[20:], clockID)
	return p
}
