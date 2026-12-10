package devices

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
	"go2tv.app/go2tv/v2/airplay"
)

const (
	airplayService = "_airplay._tcp"
	airplaySuffix  = "._airplay._tcp.local."
	// Same bounds as Chromecast: one host may announce a few receivers, but
	// not crowd out real ones.
	maxAirPlaysPerIP = 8
	maxAirPlays      = 256
	// No TCP health check (it would wake receivers asleep behind a Bonjour
	// Sleep Proxy), so round expiry is the only eviction and is shorter than
	// Chromecast's.
	airplayExpiryRounds = 75
	// A receiver keeps its address until it has been silent there this many
	// rounds, so a dual-homed Apple TV (Ethernet + Wi-Fi) does not flip.
	airplayStickyRounds = 10
	// PairingIDs are UUIDs or MACs; longer ones are not real receivers.
	maxAirPlayIDBytes = 128
	ownAddrsTTL       = 20 * time.Second
	// ownAddrsMissRefresh rate-limits re-reading interface addresses when an
	// answer comes from an address not known as own: after a network change
	// the host's own receiver announces its new address at once.
	ownAddrsMissRefresh = time.Second
)

var (
	// airplayDevices caches receivers by PairingID (TXT psi, else pi, else
	// deviceid), which equals the stored Credentials.ReceiverID.
	airplayDevices = make(map[string]airplayDevice)
	apMu           sync.Mutex
	// apRound counts completed mDNS query rounds; guarded by apMu.
	apRound uint64

	ownAddrsMu     sync.Mutex
	ownAddrs       map[netip.Addr]struct{}
	ownAddrsAt     time.Time
	interfaceAddrs = net.InterfaceAddrs
)

type airplayDevice struct {
	name string
	// addr is "ip:port" (IPv4).
	addr string
	info airplay.ReceiverInfo
	// lastRound is when the receiver last announced at addr.
	lastRound uint64
}

// airplayBrowser browses _airplay._tcp.
var airplayBrowser = &mdnsBrowser{
	label:       "AirPlay",
	service:     airplayService,
	upsert:      upsertAirPlayFromMDNSEntry,
	fill:        fillMDNSv4,
	finishRound: finishAirPlayRound,
	notify:      func() { feed.notifyAirPlayScan() },
	count:       airplayCount,
}

// StartAirPlayDiscoveryLoop continuously discovers AirPlay 2 receivers and speakers
// using mDNS until ctx ends.
func StartAirPlayDiscoveryLoop(ctx context.Context) {
	go airplayBrowser.run(ctx)
}

func warmupAirPlayCacheContext(ctx context.Context, timeout time.Duration) {
	airplayBrowser.warmup(ctx, timeout)
}

func airplayCount() int {
	apMu.Lock()
	defer apMu.Unlock()
	return len(airplayDevices)
}

// airplayInstanceLabel returns the escaped instance label of an _airplay._tcp
// entry name, or false for other services.
func airplayInstanceLabel(name string) (string, bool) {
	if len(name) <= len(airplaySuffix) || !strings.EqualFold(name[len(name)-len(airplaySuffix):], airplaySuffix) {
		return "", false
	}
	label := name[:len(name)-len(airplaySuffix)]
	// An odd run of trailing backslashes escapes the separating dot, so the
	// suffix is really part of another label.
	trailing := len(label) - len(strings.TrimRight(label, `\`))
	if trailing%2 == 1 {
		return "", false
	}
	return label, true
}

// airplayTXT turns escaped "key=value" TXT strings into a map.
func airplayTXT(fields []string) map[string]string {
	txt := make(map[string]string, len(fields))
	for _, field := range fields {
		k, v, _ := strings.Cut(unescapeDNS(field), "=")
		if k = strings.ToLower(strings.TrimSpace(k)); k == "" {
			continue
		}
		if _, dup := txt[k]; !dup {
			txt[k] = v
		}
	}
	return txt
}

// airplayForceAudio is the GO2TV_AIRPLAY_FORCE_AUDIO=1 development override:
// every AirPlay receiver counts as a speaker, so the audio stream path can
// be tried on a Mac or Apple TV.
var airplayForceAudio = os.Getenv("GO2TV_AIRPLAY_FORCE_AUDIO") == "1"

// AirPlayAudioOnly reports a receiver go2tv streams audio to (an AirPlay 2
// speaker) instead of queueing URLs on.
func AirPlayAudioOnly(info airplay.ReceiverInfo) bool {
	return airplayForceAudio || info.Family() == airplay.FamilyV2Audio
}

// airplaySkipReason returns why a receiver is not listed, or "".
func airplaySkipReason(info airplay.ReceiverInfo) string {
	switch family := info.Family(); family {
	case airplay.FamilyV2Video, airplay.FamilyV2Audio:
	default:
		return family.String()
	}
	switch mode := info.PairingMode(); mode {
	case airplay.PairingUnsupported:
		return "pairing " + mode.String()
	}
	if len(info.PairingID) > maxAirPlayIDBytes {
		return "identifier too long"
	}
	return ""
}

func upsertAirPlayFromMDNSEntry(entry *mdns.ServiceEntry) {
	if entry == nil || entry.AddrV4 == nil {
		return
	}
	label, ok := airplayInstanceLabel(entry.Name)
	if !ok {
		return
	}
	ip, ok := netip.AddrFromSlice(entry.AddrV4)
	if !ok || blockedDiscoveryAddr(ip) {
		discoveryLimitedSummaryf("AirPlay discovery rejected", "AirPlay discovery rejected addr=%v reason=%q", entry.AddrV4, "address denied")
		return
	}
	ip = ip.Unmap()
	if !ip.Is4() || entry.Port <= 0 || entry.Port > 65535 {
		return
	}
	if isOwnAddr(ip) {
		// go2tv on a Mac must not list its own AirPlay Receiver.
		discoveryLimitedSummaryf("AirPlay discovery rejected", "AirPlay discovery rejected addr=%s reason=%q", ip, "own address")
		// It may have been listed before the address became known as own.
		if evictAirPlayHost(ip.String()) {
			feed.publish()
		}
		return
	}
	address := net.JoinHostPort(ip.String(), strconv.Itoa(entry.Port))
	name := sanitizeDeviceName(unescapeDNS(label))

	info, err := airplay.ParseTXT(airplayTXT(entry.InfoFields))
	if err != nil {
		discoveryLimitedSummaryf("AirPlay discovery skipped", "AirPlay discovery skipped name=%q addr=%q reason=%q", name, address, err.Error())
		return
	}
	if reason := airplaySkipReason(info); reason != "" {
		discoveryLimitedSummaryf("AirPlay discovery skipped", "AirPlay discovery skipped name=%q addr=%q model=%q reason=%q", name, address, info.Model, reason)
		// A listed receiver that now needs a password (say) leaves the list.
		apMu.Lock()
		prev, cached := airplayDevices[info.PairingID]
		if cached && prev.addr == address {
			delete(airplayDevices, info.PairingID)
		}
		apMu.Unlock()
		if cached && prev.addr == address {
			feed.publish()
		}
		return
	}
	info.Name = name

	id := info.PairingID
	apMu.Lock()
	prev, existed := airplayDevices[id]
	switch {
	case !existed:
		if airplayCacheFull(ip.String()) {
			apMu.Unlock()
			discoveryLimitedSummaryf("AirPlay discovery rejected", "AirPlay discovery rejected addr=%q reason=%q", address, "cache limit")
			return
		}
	case prev.addr != address:
		// Another address for a known receiver: switch only once the current
		// one has gone quiet, and never past the per-IP cap.
		if apRound-prev.lastRound <= airplayStickyRounds || airplayCacheFull(ip.String()) {
			apMu.Unlock()
			return
		}
	}
	// One receiver listens at an address: another ID there is stale (a
	// receiver that changed its ID, say after a reset or reboot, or a new
	// device on the old one's IP).
	for other, device := range airplayDevices {
		if other != id && device.addr == address {
			delete(airplayDevices, other)
			discoveryDebugf("AirPlay discovery replaced id=%q addr=%q by id=%q", other, address, id)
		}
	}
	airplayDevices[id] = airplayDevice{name: name, addr: address, info: info, lastRound: apRound}
	apMu.Unlock()
	feed.publish()

	switch {
	case !existed:
		discoveryDebugf("AirPlay discovery added name=%q addr=%q id=%q model=%q pairing=%s", name, address, id, info.Model, info.PairingMode())
	case prev.addr != address:
		discoveryDebugf("AirPlay discovery moved name=%q addr=%q from=%q id=%q", name, address, prev.addr, id)
	case prev.name != name || prev.info != info:
		discoveryDebugf("AirPlay discovery updated name=%q addr=%q id=%q", name, address, id)
	}
}

// evictAirPlayHost drops every cached receiver at host and reports whether
// any was cached.
func evictAirPlayHost(host string) bool {
	apMu.Lock()
	defer apMu.Unlock()
	removed := false
	for id, device := range airplayDevices {
		if h, _, err := net.SplitHostPort(device.addr); err == nil && h == host {
			delete(airplayDevices, id)
			removed = true
		}
	}
	if removed {
		discoveryDebugf("AirPlay discovery dropped own addr=%q", host)
	}
	return removed
}

// airplayCacheFull reports whether one more entry for host would exceed the
// cache bounds. Caller holds apMu.
func airplayCacheFull(host string) bool {
	if len(airplayDevices) >= maxAirPlays {
		return true
	}
	perIP := 0
	for _, device := range airplayDevices {
		if h, _, err := net.SplitHostPort(device.addr); err == nil && h == host {
			perIP++
		}
	}
	return perIP >= maxAirPlaysPerIP
}

// finishAirPlayRound records a completed mDNS query round and expires
// receivers unseen for airplayExpiryRounds rounds.
func finishAirPlayRound() {
	apMu.Lock()
	apRound++
	var expired []string
	for id, device := range airplayDevices {
		if apRound-device.lastRound > airplayExpiryRounds {
			delete(airplayDevices, id)
			expired = append(expired, device.addr)
		}
	}
	apMu.Unlock()
	if len(expired) > 0 {
		discoveryDebugf("AirPlay discovery expired addrs=%q", expired)
		feed.publish()
	}
}

func getAirPlayDevicesSnapshot() []Device {
	apMu.Lock()
	defer apMu.Unlock()

	nameCounts := make(map[string]int, len(airplayDevices))
	for _, device := range airplayDevices {
		nameCounts[device.name]++
	}

	result := make([]Device, 0, len(airplayDevices))
	for id, device := range airplayDevices {
		name := device.name
		if nameCounts[device.name] > 1 {
			name += " (" + device.addr + ")"
		}
		result = append(result, Device{
			ID:          id,
			Name:        name,
			Addr:        "http://" + device.addr,
			Type:        DeviceTypeAirPlay,
			IsAudioOnly: AirPlayAudioOnly(device.info),
		})
	}
	return result
}

// AirPlayReceiver returns what a discovered receiver announced, looked up by
// Device.ID (pairing ID) or by address ("http://ip:port", "airplay://ip:port"
// or "ip:port"). Name is the announced instance name.
func AirPlayReceiver(addrOrID string) (airplay.ReceiverInfo, bool) {
	apMu.Lock()
	defer apMu.Unlock()
	if device, ok := airplayDevices[addrOrID]; ok {
		return device.info, true
	}
	host := addrOrID
	if u, err := url.Parse(addrOrID); err == nil && u.Host != "" {
		host = u.Host
	}
	for _, device := range airplayDevices {
		if device.addr == host {
			return device.info, true
		}
	}
	return airplay.ReceiverInfo{}, false
}

// AirPlayReceiverFor is AirPlayReceiver by pairing id, then by address;
// empty keys are skipped.
func AirPlayReceiverFor(id, addr string) (airplay.ReceiverInfo, bool) {
	for _, key := range []string{id, addr} {
		if key == "" {
			continue
		}
		if info, ok := AirPlayReceiver(key); ok {
			return info, true
		}
	}
	return airplay.ReceiverInfo{}, false
}

// isOwnAddr reports whether ip belongs to this host. Interface addresses are
// cached for ownAddrsTTL; a miss re-reads them when older than
// ownAddrsMissRefresh, so a freshly assigned address is caught at once.
func isOwnAddr(ip netip.Addr) bool {
	ownAddrsMu.Lock()
	defer ownAddrsMu.Unlock()
	if ownAddrs == nil || time.Since(ownAddrsAt) > ownAddrsTTL {
		reloadOwnAddrs()
	}
	ip = ip.Unmap()
	_, own := ownAddrs[ip]
	if !own && time.Since(ownAddrsAt) > ownAddrsMissRefresh {
		reloadOwnAddrs()
		_, own = ownAddrs[ip]
	}
	return own
}

// reloadOwnAddrs re-reads the interface addresses, keeping the old set when
// that fails. Caller holds ownAddrsMu.
func reloadOwnAddrs() {
	addrs, err := interfaceAddrs()
	if err == nil || ownAddrs == nil {
		ownAddrs = make(map[netip.Addr]struct{}, len(addrs))
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				if own, ok := netip.AddrFromSlice(ipnet.IP); ok {
					ownAddrs[own.Unmap()] = struct{}{}
				}
			}
		}
	}
	ownAddrsAt = time.Now()
}
