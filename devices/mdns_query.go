package devices

import (
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

const (
	// Answers are unsolicited: a host announcing endless instances must not
	// exhaust memory or have go2tv flood the network with queries.
	maxMDNSInstances = 256
	maxMDNSFollowUps = 32
)

// mdnsInstance is an instance as far as its records were heard.
type mdnsInstance struct {
	entry  *mdns.ServiceEntry
	hasTXT bool
	asked  bool
}

// mdnsRecords collects one query's records. A packet may hold several
// instances that share one host address, and an instance's records may come in
// several packets.
type mdnsRecords struct {
	// service is the lower-case "_service._proto.local.".
	service   string
	instances []*mdnsInstance
	byName    map[string]*mdnsInstance
	hosts     map[string]net.IP
	followUps int
}

func newMDNSRecords(service string) *mdnsRecords {
	return &mdnsRecords{
		service: dns.CanonicalName(service + ".local"),
		byName:  make(map[string]*mdnsInstance),
		hosts:   make(map[string]net.IP),
	}
}

// instance returns the record set of name, or nil if name is not an instance
// of the service.
func (r *mdnsRecords) instance(name string) *mdnsInstance {
	key := dns.CanonicalName(name)
	if in, ok := r.byName[key]; ok {
		return in
	}
	if !strings.HasSuffix(key, "."+r.service) || len(r.instances) >= maxMDNSInstances {
		return nil
	}
	in := &mdnsInstance{entry: &mdns.ServiceEntry{Name: name}}
	r.byName[key] = in
	r.instances = append(r.instances, in)
	return in
}

func (r *mdnsRecords) add(m *dns.Msg) {
	rrs := append(m.Answer, m.Extra...)
	// Two machines may use one host name, so an instance takes the address in
	// its own packet before one heard elsewhere.
	addrs := make(map[string]net.IP)
	for _, rr := range rrs {
		if a, ok := rr.(*dns.A); ok && a.Hdr.Ttl != 0 {
			addrs[dns.CanonicalName(a.Hdr.Name)] = a.A
		}
	}
	maps.Copy(r.hosts, addrs)
	for _, rr := range rrs {
		if rr.Header().Ttl == 0 {
			continue // a goodbye: the receiver is leaving
		}
		switch rr := rr.(type) {
		case *dns.PTR:
			r.instance(rr.Ptr)
		case *dns.SRV:
			if in := r.instance(rr.Hdr.Name); in != nil {
				in.entry.Host, in.entry.Port = rr.Target, int(rr.Port)
				if ip := addrs[dns.CanonicalName(rr.Target)]; ip != nil {
					in.entry.AddrV4 = ip
				}
			}
		case *dns.TXT:
			if in := r.instance(rr.Hdr.Name); in != nil {
				in.entry.InfoFields, in.hasTXT = rr.Txt, true
			}
		}
	}
}

// missing returns questions for the records still needed, once per instance.
func (r *mdnsRecords) missing() []dns.Question {
	var questions []dns.Question
	for _, in := range r.instances {
		if in.asked || (in.entry.Port != 0 && in.hasTXT) || r.followUps >= maxMDNSFollowUps {
			continue
		}
		in.asked = true
		r.followUps++
		if in.entry.Port == 0 {
			questions = append(questions, dns.Question{Name: in.entry.Name, Qtype: dns.TypeSRV})
		}
		if !in.hasTXT {
			questions = append(questions, dns.Question{Name: in.entry.Name, Qtype: dns.TypeTXT})
		}
	}
	return questions
}

// entries returns the instances whose SRV and TXT were heard. AddrV4 is nil
// if the host's A record was not.
func (r *mdnsRecords) entries() []*mdns.ServiceEntry {
	var entries []*mdns.ServiceEntry
	for _, in := range r.instances {
		if in.entry.Port == 0 || !in.hasTXT {
			continue
		}
		if in.entry.AddrV4 == nil {
			in.entry.AddrV4 = r.hosts[dns.CanonicalName(in.entry.Host)]
		}
		entries = append(entries, in.entry)
	}
	return entries
}

// queryMDNS asks for instances of service on iface (nil: OS default) and
// returns those heard within timeout. mdns.Query reports only the instance of a
// packet's last record, so it loses receivers that one machine announces
// together.
func queryMDNS(service string, iface *net.Interface, timeout time.Duration) ([]*mdns.ServiceEntry, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	group, err := net.ListenMulticastUDP("udp4", nil, mdnsGroupV4)
	if err != nil {
		return nil, err
	}
	defer group.Close()
	if iface != nil {
		if err := ipv4.NewPacketConn(conn).SetMulticastInterface(iface); err != nil {
			return nil, err
		}
	}

	records := newMDNSRecords(service)
	if err := askMDNS(conn, dns.Question{Name: records.service, Qtype: dns.TypePTR}); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range []*net.UDPConn{conn, group} {
		_ = c.SetReadDeadline(deadline)
		wg.Go(func() {
			buf := make([]byte, 65536)
			for {
				n, _, err := c.ReadFromUDP(buf)
				if err != nil {
					return
				}
				var m dns.Msg
				if m.Unpack(buf[:n]) != nil {
					continue
				}
				mu.Lock()
				records.add(&m)
				questions := records.missing()
				mu.Unlock()
				for _, q := range questions {
					_ = askMDNS(conn, q)
				}
			}
		})
	}
	wg.Wait()
	return records.entries(), nil
}

// askMDNS multicasts q, asking for a unicast reply.
func askMDNS(conn *net.UDPConn, q dns.Question) error {
	q.Qclass = dns.ClassINET | 1<<15 // unicast response
	m := dns.Msg{Id: dns.Id(), Question: []dns.Question{q}}
	raw, err := m.Pack()
	if err != nil {
		return err
	}
	_, err = conn.WriteToUDP(raw, mdnsGroupV4)
	return err
}
