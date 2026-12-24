package devices

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/mdns"
	"github.com/miekg/dns"
)

// A host the A query misses on one network (say a VPN) is still found on the
// network it lives on.
func TestFillMDNSv4PerInterface(t *testing.T) {
	old := resolveA
	t.Cleanup(func() {
		resolveA = old
		mdnsResolveMu.Lock()
		clear(mdnsResolveCache)
		mdnsResolveMu.Unlock()
	})
	resolveA = func(iface *net.Interface, _ string) net.IP {
		if iface != nil && iface.Name == "lan0" {
			return net.ParseIP("192.0.2.7").To4()
		}
		return nil
	}
	vpn := &mdns.ServiceEntry{Host: "speaker.local."}
	fillMDNSv4(&net.Interface{Name: "vpn0"}, vpn)
	lan := &mdns.ServiceEntry{Host: "speaker.local."}
	fillMDNSv4(&net.Interface{Name: "lan0"}, lan)
	if vpn.AddrV4 != nil || !lan.AddrV4.Equal(net.ParseIP("192.0.2.7")) {
		t.Fatalf("vpn0 = %v, lan0 = %v; want none, 192.0.2.7", vpn.AddrV4, lan.AddrV4)
	}
}

// Address lookups of one round run together: each may wait out its timeout,
// and in turn they would hold back the device list for seconds.
func TestMDNSBrowserFillsInParallel(t *testing.T) {
	const n = 3
	started := make(chan struct{}, n)
	all := make(chan struct{})
	var upserted []string
	b := &mdnsBrowser{
		fill: func(_ *net.Interface, e *mdns.ServiceEntry) {
			started <- struct{}{}
			select {
			case <-all: // every lookup is waiting at once
				e.AddrV4 = net.IPv4(192, 0, 2, 1)
			case <-time.After(2 * time.Second):
			}
		},
		upsert: func(_ int, e *mdns.ServiceEntry) {
			if e.AddrV4 != nil {
				upserted = append(upserted, e.Name)
			}
		},
	}
	go func() {
		for range n {
			<-started
		}
		close(all)
	}()
	var answers []mdnsAnswer
	for i := range n {
		answers = append(answers, mdnsAnswer{entry: &mdns.ServiceEntry{Name: fmt.Sprint("speaker", i)}})
	}
	b.add(answers)
	if len(upserted) != n {
		t.Fatalf("upserted with an address %v, want all %d: lookups ran one at a time", upserted, n)
	}
}

// A speaker that answered the service query without IPv4 is found by its
// host's A record, never by another host's.
func TestMDNSAnswerV4(t *testing.T) {
	const host = "speaker.local."
	a := func(name, ip string) dns.RR {
		return &dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.ParseIP(ip).To4()}
	}
	tt := []struct {
		name   string
		answer []dns.RR
		extra  []dns.RR
		want   string
	}{
		{name: "answer", answer: []dns.RR{a("Speaker.local.", "192.0.2.7")}, want: "192.0.2.7"},
		{name: "additional", extra: []dns.RR{a(host, "192.0.2.8")}, want: "192.0.2.8"},
		{name: "other host only", answer: []dns.RR{a("tv.local.", "192.0.2.9")}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			m := new(dns.Msg)
			m.Response = true
			m.Answer, m.Extra = tc.answer, tc.extra
			raw, err := m.Pack()
			if err != nil {
				t.Fatal(err)
			}
			got := mdnsAnswerV4(raw, host)
			if (tc.want == "" && got != nil) || (tc.want != "" && !got.Equal(net.ParseIP(tc.want))) {
				t.Fatalf("address = %v, want %q", got, tc.want)
			}
		})
	}
}
