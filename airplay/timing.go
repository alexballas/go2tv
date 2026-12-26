package airplay

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
)

// ntpEpochOffset is seconds between 1900-01-01 and the Unix epoch.
const ntpEpochOffset = 2208988800

const timingPacketLen = 32

func ntpTime(t time.Time) (sec, frac uint32) {
	us := t.UnixMicro()
	sec = uint32(us/1_000_000 + ntpEpochOffset)
	frac = uint32((uint64(us%1_000_000) << 32) / 1_000_000)
	return sec, frac
}

// timingReply answers an NTP style timing request: our receive and send time,
// with the request's send time as reference.
func timingReply(req []byte, now time.Time) []byte {
	resp := make([]byte, timingPacketLen)
	resp[0] = req[0]
	resp[1] = 0x53 | 0x80
	binary.BigEndian.PutUint16(resp[2:], 7)
	copy(resp[8:16], req[24:32])
	sec, frac := ntpTime(now)
	binary.BigEndian.PutUint32(resp[16:], sec)
	binary.BigEndian.PutUint32(resp[20:], frac)
	binary.BigEndian.PutUint32(resp[24:], sec)
	binary.BigEndian.PutUint32(resp[28:], frac)
	return resp
}

// timingServer answers the receiver's clock sync requests until closed.
type timingServer struct {
	pc net.PacketConn
	// heard is closed on the first request: the receiver times with NTP.
	heard     chan struct{}
	heardOnce sync.Once
}

// listenTiming binds on the control connection's local address, keeping the
// IPv6 zone that link-local addresses need. The port is picked by the system.
func listenTiming(local *net.TCPAddr) (*timingServer, error) {
	var laddr net.UDPAddr
	if local != nil {
		laddr = net.UDPAddr{IP: local.IP, Zone: local.Zone}
	}
	pc, err := net.ListenUDP("udp", &laddr)
	if err != nil {
		return nil, fmt.Errorf("listenTiming: %w", err)
	}
	t := &timingServer{pc: pc, heard: make(chan struct{})}
	go t.serve()
	return t, nil
}

func (t *timingServer) port() int { return t.pc.LocalAddr().(*net.UDPAddr).Port }

func (t *timingServer) serve() {
	buf := make([]byte, 128)
	for {
		n, addr, err := t.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if n < timingPacketLen {
			continue
		}
		t.heardOnce.Do(func() { close(t.heard) })
		_, _ = t.pc.WriteTo(timingReply(buf[:n], time.Now()), addr)
	}
}

func (t *timingServer) Close() error { return t.pc.Close() }
