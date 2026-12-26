//go:build !windows

package airplay

import "syscall"

// linkControl is nil: Linux, Android and macOS retransmit for minutes
// before they drop a connection.
var linkControl func(network, address string, c syscall.RawConn) error
