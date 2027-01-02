package devices

import (
	"fmt"
	"net"
	"slices"
	"testing"

	"github.com/miekg/dns"
)

// Receivers on one machine announced in one packet are all found, and records
// that did not fit are asked for.
func TestMDNSRecords(t *testing.T) {
	const (
		service = "_airplay._tcp.local."
		mac     = "Mac." + service
		pi      = "Pi." + service
		host    = "host.local."
	)
	rr := func(format string, args ...any) dns.RR {
		t.Helper()
		r, err := dns.NewRR(fmt.Sprintf(format, args...))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ptr := func(name string) dns.RR { return rr("%s 10 IN PTR %s", service, name) }
	srv := func(name string, port int) dns.RR { return rr("%s 10 IN SRV 0 0 %d %s", name, port, host) }
	txt := func(name string) dns.RR { return rr("%s 10 IN TXT \"id=%s\"", name, name) }
	a := rr("Host.local. 10 IN A 192.0.2.7")

	type packet struct{ answer, extra []dns.RR }
	tt := []struct {
		name    string
		packets []packet
		want    []string
		asked   []string
	}{
		{
			name: "one packet, shared host",
			packets: []packet{{
				answer: []dns.RR{ptr(mac), ptr(pi)},
				extra:  []dns.RR{srv(mac, 7000), txt(mac), srv(pi, 5000), txt(pi), a},
			}},
			want: []string{mac + " 192.0.2.7:7000", pi + " 192.0.2.7:5000"},
		},
		{
			name: "two machines, same host name",
			packets: []packet{
				{answer: []dns.RR{ptr(mac)}, extra: []dns.RR{srv(mac, 7000), txt(mac), a}},
				{answer: []dns.RR{ptr(pi)}, extra: []dns.RR{srv(pi, 7000), txt(pi), rr("%s 10 IN A 192.0.2.8", host)}},
			},
			want: []string{mac + " 192.0.2.7:7000", pi + " 192.0.2.8:7000"},
		},
		{
			name: "records that did not fit",
			packets: []packet{
				{answer: []dns.RR{ptr(mac), ptr(pi)}, extra: []dns.RR{srv(mac, 7000), txt(mac), srv(pi, 5000)}},
				{answer: []dns.RR{txt(pi)}, extra: []dns.RR{a}},
			},
			want:  []string{mac + " 192.0.2.7:7000", pi + " 192.0.2.7:5000"},
			asked: []string{pi + " TXT"},
		},
		{
			name:    "no IPv4 address heard",
			packets: []packet{{answer: []dns.RR{ptr(mac)}, extra: []dns.RR{srv(mac, 7000), txt(mac)}}},
			want:    []string{mac + " :7000"},
		},
		{
			name:    "names only, asked for once",
			packets: []packet{{answer: []dns.RR{ptr(mac)}}, {answer: []dns.RR{ptr(mac)}}},
			asked:   []string{mac + " SRV", mac + " TXT"},
		},
		{
			name: "leaving receiver",
			packets: []packet{{answer: []dns.RR{
				rr("%s 0 IN PTR %s", service, mac), rr("%s 0 IN SRV 0 0 7000 %s", mac, host), rr("%s 0 IN TXT \"a=b\"", mac),
			}}},
		},
		{
			name:    "other service",
			packets: []packet{{answer: []dns.RR{rr("_ipp._tcp.local. 10 IN PTR Printer._ipp._tcp.local.")}}},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			r := newMDNSRecords(airplayService)
			var asked []string
			for _, p := range tc.packets {
				r.add(&dns.Msg{Answer: p.answer, Extra: p.extra})
				for _, q := range r.missing() {
					asked = append(asked, q.Name+" "+dns.TypeToString[q.Qtype])
				}
			}
			var got []string
			for _, e := range r.entries() {
				got = append(got, e.Name+" "+(&net.UDPAddr{IP: e.AddrV4, Port: e.Port}).String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("found %q, want %q", got, tc.want)
			}
			if !slices.Equal(asked, tc.asked) {
				t.Errorf("asked for %q, want %q", asked, tc.asked)
			}
		})
	}
}
