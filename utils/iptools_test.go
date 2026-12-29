package utils

import (
	"net"
	"strconv"
	"strings"
	"testing"
)

func TestURLtoListenIPandPort(t *testing.T) {
	tt := []struct {
		name         string
		input        string
		wantFromPort int
		wantToPort   int
	}{
		{
			`Test #1`,
			`http://192.168.88.244:9197/dmr`,
			3500,
			4500,
		},
		{
			`Test #2`,
			`http://192.168.2.211/dmr`,
			3500,
			4500,
		},
		{
			`Test #3`,
			`https://192.168.1.2/dmr`,
			3500,
			4500,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			out, err := URLtoListenIPandPort(tc.input)
			if err != nil {
				t.Fatalf("%s: Failed to call URLtoListenIPandPort due to %s", tc.name, err.Error())
			}
			outSplit := strings.Split(out, ":")

			if len(outSplit) < 2 {
				t.Fatalf("%s: Not in ip:port format: %s", tc.name, out)
			}

			outInt, _ := strconv.Atoi(outSplit[1])

			if outInt < tc.wantFromPort || outInt > tc.wantToPort {
				t.Fatalf("%s: got: %s, wanted port between: %d - %d.", tc.name, out, tc.wantFromPort, tc.wantToPort)
			}
		})
	}
}

func TestURLtoListenIPandPortIPv6(t *testing.T) {
	probe, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	probe.Close()

	out, err := URLtoListenIPandPort("http://[::1]:7000/")
	if err != nil {
		t.Fatalf("URLtoListenIPandPort: %v", err)
	}
	host, port, err := net.SplitHostPort(out)
	if err != nil {
		t.Fatalf("not host:port: %q: %v", out, err)
	}
	if host != "::1" {
		t.Fatalf("host = %q, want ::1", host)
	}
	if n, _ := strconv.Atoi(port); n < 3500 || n > 4500 {
		t.Fatalf("port = %s, want 3500-4500", port)
	}
}

func TestListenBaseURL(t *testing.T) {
	tt := []struct {
		name  string
		input string
		want  string
	}{
		{"ipv4", "192.168.1.10:3500", "http://192.168.1.10:3500"},
		{"ipv6", "[2001:db8::1]:3500", "http://[2001:db8::1]:3500"},
		{"link-local", "[fe80::1%eth0]:3500", "http://[fe80::1]:3500"},
		{"host name", "localhost:3500", "http://localhost:3500"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := ListenBaseURL(tc.input); got != tc.want {
				t.Fatalf("ListenBaseURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestListenFromPort(t *testing.T) {
	tt := []struct {
		name     string
		occupied bool
	}{
		{name: "free port is kept", occupied: false},
		// A leftover media server on the start port must not block casting.
		{name: "taken port moves on", occupied: true},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			if tc.occupied {
				defer ln.Close()
			} else {
				ln.Close()
			}

			picked, got, err := listenFromPort("127.0.0.1", port)
			if err != nil {
				t.Fatalf("listenFromPort(%d): %v", port, err)
			}
			defer picked.Close()
			if kept := got == net.JoinHostPort("127.0.0.1", strconv.Itoa(port)); kept == tc.occupied {
				t.Fatalf("listenFromPort(%d) = %s, occupied %v", port, got, tc.occupied)
			}
		})
	}
}

// Preparing media can take seconds between picking the address, which is
// already in the media URL, and serving on it. Nothing may take it meanwhile.
func TestReserveListenAddress(t *testing.T) {
	reserve := func() (string, func()) {
		t.Helper()
		addr, release, err := ReserveListenAddress("http://127.0.0.1:80")
		if err != nil {
			t.Fatalf("ReserveListenAddress: %v", err)
		}
		return addr, release
	}
	bindable := func(addr string) bool {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		ln.Close()
		return true
	}

	addr, release := reserve()
	if bindable(addr) {
		t.Fatal("reserved address could be taken")
	}
	if other, releaseOther := reserve(); other == addr {
		t.Fatalf("%s reserved twice", addr)
	} else {
		releaseOther()
	}
	ln, err := ListenReserved(addr)
	if err != nil {
		t.Fatalf("ListenReserved: %v", err)
	}
	defer ln.Close()
	release()
	if bindable(addr) {
		t.Fatal("release closed the server's listener")
	}

	// A cast given up before serving must free the port.
	addr, release = reserve()
	release()
	again, err := ListenReserved(addr)
	if err != nil {
		t.Fatalf("released address stays taken: %v", err)
	}
	again.Close()
}

func TestHostPortIsAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("HostPortIsAlive: failed to start server")
	}
	go func() {
		defer ln.Close()
		_, _ = ln.Accept()
	}()

	if !HostPortIsAlive(ln.Addr().String()) {
		t.Fatalf("HostPortIsAlive: expected true")
	}
}
