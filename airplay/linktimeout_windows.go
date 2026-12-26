//go:build windows

package airplay

import (
	"syscall"
	"time"
)

// tcpMaxRT is TCP_MAXRT (ws2ipdef.h): how long Windows retransmits
// unacknowledged data before it drops the connection, in seconds.
const tcpMaxRT = 5

// linkControl lets receiver connections ride out receiverLinkTimeout of
// network dropout: by default Windows drops one after five retransmissions,
// about 20 s, even when the network came back meanwhile. Best effort: a
// failure keeps the default.
func linkControl(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_TCP, tcpMaxRT, int(receiverLinkTimeout/time.Second))
	})
	return nil
}
