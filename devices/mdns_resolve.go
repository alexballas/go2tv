package devices

import (
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

const (
	// mdnsResolveTimeout bounds one A query for a host.
	mdnsResolveTimeout = 750 * time.Millisecond
	// mdnsResolveTTL keeps an answer; mdnsResolveMissTTL keeps a miss.
	mdnsResolveTTL     = 2 * time.Minute
	mdnsResolveMissTTL = 30 * time.Second
)

var mdnsGroupV4 = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// resolveA is the A query seam for tests.
var resolveA = resolveMDNSv4

type mdnsResolved struct {
	ip net.IP
	at time.Time
}

var (
	mdnsResolveMu    sync.Mutex
	mdnsResolveCache = map[string]mdnsResolved{}
)

// fillMDNSv4 sets a missing IPv4 address from an A query for the entry's
// host. Some speakers (avahi, e.g. shairport-sync) answer a service query
// with only their IPv6 link-local address.
func fillMDNSv4(iface *net.Interface, entry *mdns.ServiceEntry) {
	if entry == nil || entry.AddrV4 != nil || entry.Host == "" {
		return
	}
	host := strings.ToLower(dns.Fqdn(entry.Host))
	// Per interface: a miss on one network must not hide the host on another.
	key := host
	if iface != nil {
		key = iface.Name + "/" + host
	}
	mdnsResolveMu.Lock()
	cached, ok := mdnsResolveCache[key]
	mdnsResolveMu.Unlock()
	ttl := mdnsResolveTTL
	if ok && cached.ip == nil {
		ttl = mdnsResolveMissTTL
	}
	if !ok || time.Since(cached.at) > ttl {
		cached = mdnsResolved{ip: resolveA(iface, host), at: time.Now()}
		mdnsResolveMu.Lock()
		mdnsResolveCache[key] = cached
		mdnsResolveMu.Unlock()
	}
	if cached.ip != nil {
		entry.AddrV4 = cached.ip
	}
}

// resolveMDNSv4 asks for host's A record on iface (nil: OS default), asking
// for a unicast reply so it needs no port 5353.
func resolveMDNSv4(iface *net.Interface, host string) net.IP {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil
	}
	defer conn.Close()
	if iface != nil {
		if err := ipv4.NewPacketConn(conn).SetMulticastInterface(iface); err != nil {
			return nil
		}
	}
	q := new(dns.Msg)
	q.SetQuestion(host, dns.TypeA)
	q.RecursionDesired = false
	q.Question[0].Qclass |= 1 << 15 // unicast response
	raw, err := q.Pack()
	if err != nil {
		return nil
	}
	if _, err := conn.WriteToUDP(raw, mdnsGroupV4); err != nil {
		return nil
	}
	_ = conn.SetReadDeadline(time.Now().Add(mdnsResolveTimeout))
	buf := make([]byte, 9000)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return nil
		}
		if ip := mdnsAnswerV4(buf[:n], host); ip != nil {
			return ip
		}
	}
}

// mdnsAnswerV4 returns the A record for host in a reply, if any.
func mdnsAnswerV4(raw []byte, host string) net.IP {
	var m dns.Msg
	if err := m.Unpack(raw); err != nil {
		return nil
	}
	for _, rr := range append(m.Answer, m.Extra...) {
		if a, ok := rr.(*dns.A); ok && strings.EqualFold(a.Hdr.Name, host) {
			return a.A
		}
	}
	return nil
}
