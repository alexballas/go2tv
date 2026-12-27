package soapcalls

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
)

// The name behind a renderer can stop resolving, or resolve elsewhere, once
// its description is validated. Media must still be served from the interface
// that reaches the address control traffic is pinned to.
func TestNewTVPayloadListensTowardPinnedIP(t *testing.T) {
	var described atomic.Bool
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		described.Store(true)
		// Literal endpoints: validating them needs no lookup.
		base := "http://" + r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
		_, _ = io.WriteString(w, strings.NewReplacer(">/control", ">"+base+"/control", ">/event", ">"+base+"/event").Replace(secureRendererXML))
	}))
	defer renderer.Close()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen DNS: %v", err)
	}
	server := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(req)
		switch q := req.Question[0]; {
		case described.Load():
			reply.Rcode = dns.RcodeNameError
		case q.Qtype == dns.TypeA:
			reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(127, 0, 0, 1)}}
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = server.ActivateAndServe() }()
	defer conn.Close()

	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
	defer func() { net.DefaultResolver = previous }()

	_, port, err := net.SplitHostPort(renderer.Listener.Addr().String())
	if err != nil {
		t.Fatalf("renderer address: %v", err)
	}
	payload, err := NewTVPayload(&Options{DMR: "http://renderer.example.:" + port + "/desc.xml"})
	if err != nil {
		t.Fatalf("NewTVPayload: %v", err)
	}
	if host, _, err := net.SplitHostPort(payload.ListenAddress()); err != nil || host != "127.0.0.1" {
		t.Fatalf("listen address = %q (%v), want host 127.0.0.1", payload.ListenAddress(), err)
	}
}
