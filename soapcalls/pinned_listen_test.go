package soapcalls

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

// linkLocalAddr returns a link-local IPv6 address of this machine with its zone.
func linkLocalAddr(t *testing.T) netip.Addr {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("no interfaces: %v", err)
	}
	for _, iface := range ifaces {
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil || !prefix.Addr().Is6() || !prefix.Addr().IsLinkLocalUnicast() {
				continue
			}
			addr := prefix.Addr().WithZone(iface.Name)
			// An interface that is down has the address, but can't use it.
			if l, err := net.Listen("tcp", netip.AddrPortFrom(addr, 0).String()); err == nil {
				l.Close()
				return addr
			}
		}
	}
	t.Skip("no usable link-local IPv6 address")
	return netip.Addr{}
}

// A link-local renderer is only reachable, and media can only be served to it,
// through the interface its zone names. The zone means nothing to the renderer,
// so the URLs it gets must not have one.
func TestNewTVPayloadLinkLocalRenderer(t *testing.T) {
	addr := linkLocalAddr(t)
	listener, err := net.Listen("tcp", netip.AddrPortFrom(addr, 0).String())
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	zoneless := "http://" + netip.AddrPortFrom(addr.WithZone(""), port).String()
	played := make(chan struct{}, 1)
	renderer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/control" {
			select {
			case played <- struct{}{}:
			default:
			}
			return
		}
		// One endpoint is relative, the other absolute and without a zone.
		_, _ = io.WriteString(w, strings.Replace(secureRendererXML, ">/event", ">"+zoneless+"/event", 1))
	})}
	go func() { _ = renderer.Serve(listener) }()
	defer renderer.Close()

	payload, err := NewTVPayload(&Options{
		DMR:   "http://" + strings.Replace(netip.AddrPortFrom(addr, port).String(), "%", "%25", 1) + "/desc.xml",
		Media: "video.mp4", Mtype: "video/mp4",
	})
	if err != nil {
		t.Fatalf("NewTVPayload: %v", err)
	}

	// The address is one we can listen on.
	server, err := net.Listen("tcp", payload.ListenAddress())
	if err != nil {
		t.Fatalf("listen on %q: %v", payload.ListenAddress(), err)
	}
	defer server.Close()
	for _, u := range []string{payload.MediaURL, payload.SubtitlesURL, payload.CallbackURL} {
		if strings.Contains(u, "%") || !strings.HasPrefix(u, "http://["+addr.WithZone("").String()+"]:") {
			t.Errorf("URL for the renderer = %q, want host %s without a zone", u, addr.WithZone(""))
		}
	}

	if err := payload.SendtoTV("Play1"); err != nil {
		// The fake renderer's empty answers are not what's tested.
		t.Logf("SendtoTV: %v", err)
	}
	select {
	case <-played:
	default:
		t.Fatal("control request didn't reach the renderer")
	}
}
