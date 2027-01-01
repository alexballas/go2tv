package devices

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
	"go2tv.app/go2tv/v3/airplay"
)

const (
	airplayService = "_airplay._tcp"
	airplaySuffix  = "._airplay._tcp.local."
	// Same bounds as Chromecast: one host may announce a few receivers, but
	// not crowd out real ones.
	maxAirPlaysPerIP = 8
	maxAirPlays      = 256
	// A receiver that still accepts TCP but stopped announcing leaves the list
	// after missing this many polls: about 40s, enough to ride out lost
	// multicast on Wi-Fi. Unreachable ones go sooner, see checkSilentAirPlay.
	airplayExpiryPolls = 8
	// A receiver keeps its address until it has been silent there this many
	// polls, so a dual-homed Apple TV (Ethernet + Wi-Fi) does not flip. Below
	// airplayExpiryPolls, so one that moved never leaves the list.
	airplayStickyPolls   = 5
	airplayCheckInterval = 250 * time.Millisecond
	// airplayCheckBackoff spaces confirming queries.
	airplayCheckBackoff = time.Second
	// A wall-clock gap of airplayResumeGap between checks means the host was
	// suspended; nothing is dialed for airplayResumeGrace after it, while the
	// network comes back.
	airplayResumeGap   = 5 * time.Second
	airplayResumeGrace = 15 * time.Second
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
	// misses counts, per interface that heard the receiver at addr, the
	// polls it left unanswered since; -1 until the answering poll ends.
	misses map[int]int
	// orphan is set once every interface that heard it is gone. misses then
	// counts the polls of the remaining ones.
	orphan bool
	// reachable is set when the receiver, silent since its last announcement,
	// accepted TCP: it is not dialed again until it announces.
	reachable bool
	// alt is the receiver at another address it announced since it was last
	// heard at addr, or nil.
	alt *airplayDevice
}

// missed returns how many polls in a row the receiver left unanswered. An
// interface that never heard it says nothing about it, and one that still
// hears it is enough. Caller holds apMu.
func (d airplayDevice) missed() int {
	if len(d.misses) == 0 {
		return 0
	}
	counts := slices.Collect(maps.Values(d.misses))
	if d.orphan {
		return slices.Max(counts)
	}
	return slices.Min(counts)
}

// airplayBrowser browses _airplay._tcp.
var airplayBrowser = &mdnsBrowser{
	label:       "AirPlay",
	service:     airplayService,
	upsert:      upsertAirPlayFromMDNSEntry,
	fill:        fillMDNSv4,
	finishRound: finishAirPlayRound,
	keepIfaces:  keepAirPlayInterfaces,
	notify:      func() { feed.notifyAirPlayScan() },
	count:       airplayCount,
}

// StartAirPlayDiscoveryLoop continuously discovers AirPlay 2 receivers and speakers
// using mDNS until ctx ends.
func StartAirPlayDiscoveryLoop(ctx context.Context) {
	go airplayBrowser.run(ctx)
	go healthCheckAirPlayDevices(ctx)
}

// healthCheckAirPlayDevices drops unplugged receivers within seconds.
func healthCheckAirPlayDevices(ctx context.Context) {
	ticker := time.NewTicker(airplayCheckInterval)
	defer ticker.Stop()

	query := func() { warmupAirPlayCacheContext(ctx, mdnsQueryTimeout) }
	var guard resumeGuard
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !guard.settled(time.Now()) || time.Now().Before(next) {
			continue
		}
		if checkSilentAirPlay(query, HostPortIsAlive, time.Now) {
			next = time.Now().Add(airplayCheckBackoff)
		}
	}
}

// resumeGuard notices that the host was suspended between two checks.
type resumeGuard struct{ last, until time.Time }

// settled reports whether now is clear of any resume.
func (g *resumeGuard) settled(now time.Time) bool {
	if !g.last.IsZero() && wallSince(g.last, now) > airplayResumeGap {
		g.until = now.Add(airplayResumeGrace)
	}
	g.last = now
	return !now.Before(g.until)
}

// wallSince is the wall-clock time from start to now: the monotonic clock may
// stand still while the host is suspended.
func wallSince(start, now time.Time) time.Duration {
	return now.Round(0).Sub(start.Round(0))
}

// silentAirPlay returns the address by ID of receivers that missed at least
// polls polls and are not yet known to be reachable. Orphans are left to
// expiry: their network is gone, which says nothing about them.
func silentAirPlay(polls int) map[string]string {
	apMu.Lock()
	defer apMu.Unlock()
	silent := make(map[string]string)
	for id, device := range airplayDevices {
		if device.missed() >= polls && !device.reachable && !device.orphan {
			silent[id] = device.addr
		}
	}
	return silent
}

// checkSilentAirPlay re-queries when a receiver missed a poll, then drops
// those still silent that refuse TCP. Only silent receivers are dialed: one
// asleep behind a Bonjour Sleep Proxy keeps being announced, and dialing it
// would wake it. query runs one poll on every interface. It reports whether it
// queried.
func checkSilentAirPlay(query func(), alive func(string) bool, now func() time.Time) bool {
	if len(silentAirPlay(1)) == 0 {
		return false
	}
	start := now()
	query()
	if wallSince(start, now()) > airplayResumeGap {
		return true
	}

	var wg sync.WaitGroup
	for id, addr := range silentAirPlay(2) {
		wg.Go(func() {
			ok := alive(addr)
			// A dial that spans a suspend proves nothing.
			if !ok && wallSince(start, now()) > airplayResumeGap {
				return
			}
			settleSilentAirPlay(id, addr, ok)
		})
	}
	wg.Wait()
	return true
}

// settleSilentAirPlay applies a dial result, unless the receiver announced
// itself meanwhile.
func settleSilentAirPlay(id, addr string, alive bool) {
	apMu.Lock()
	device, ok := airplayDevices[id]
	if !ok || device.addr != addr || device.missed() < 2 || device.orphan {
		apMu.Unlock()
		return
	}
	moved := false
	if alive {
		device.reachable = true
		airplayDevices[id] = device
	} else {
		delete(airplayDevices, id)
		if device.alt != nil {
			// Say Ethernet was unplugged and Wi-Fi still answers.
			if host, _, err := net.SplitHostPort(device.alt.addr); err == nil && !airplayCacheFull(host) {
				putAirPlay(id, *device.alt)
				moved = true
			}
		}
	}
	apMu.Unlock()
	if !alive {
		discoveryDebugf("AirPlay discovery unreachable addr=%q id=%q moved=%t", addr, id, moved)
		feed.publish()
	}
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

func upsertAirPlayFromMDNSEntry(iface int, entry *mdns.ServiceEntry) {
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
		listed := cached && prev.addr == address
		if listed {
			delete(airplayDevices, info.PairingID)
		}
		apMu.Unlock()
		if listed {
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
		full := airplayCacheFull(ip.String())
		if full || prev.missed() < airplayStickyPolls {
			if !full {
				prev.alt = &airplayDevice{name: name, addr: address, info: info, misses: map[int]int{iface: -1}}
				airplayDevices[id] = prev
			}
			apMu.Unlock()
			return
		}
	}
	misses := prev.misses
	if prev.addr != address || prev.orphan {
		misses = make(map[int]int)
	}
	misses[iface] = -1
	putAirPlay(id, airplayDevice{name: name, addr: address, info: info, misses: misses})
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

// putAirPlay caches device under id. One receiver listens at an address:
// another ID there is stale (a receiver that changed its ID, say after a reset
// or reboot, or a new device on the old one's IP). Caller holds apMu.
func putAirPlay(id string, device airplayDevice) {
	for other, cached := range airplayDevices {
		switch {
		case other == id:
		case cached.addr == device.addr:
			delete(airplayDevices, other)
			discoveryDebugf("AirPlay discovery replaced id=%q addr=%q by id=%q", other, device.addr, id)
		case cached.alt != nil && cached.alt.addr == device.addr:
			cached.alt = nil
			airplayDevices[other] = cached
		}
	}
	airplayDevices[id] = device
}

// evictAirPlayHost drops every cached receiver at host and reports whether
// any was cached.
func evictAirPlayHost(host string) bool {
	apMu.Lock()
	defer apMu.Unlock()
	removed := false
	for id, device := range airplayDevices {
		if onHost(device.addr, host) {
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
		if onHost(device.addr, host) {
			perIP++
		}
	}
	return perIP >= maxAirPlaysPerIP
}

// finishAirPlayRound records a completed mDNS query round on iface and expires
// receivers unseen for airplayExpiryPolls polls. Counting polls, not wall time,
// keeps a suspended Android app from emptying the list on resume.
func finishAirPlayRound(iface int) {
	apMu.Lock()
	var expired []string
	for id, device := range airplayDevices {
		if _, heard := device.misses[iface]; !heard && !device.orphan {
			continue
		}
		device.misses[iface]++
		if device.missed() >= airplayExpiryPolls {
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

// keepAirPlayInterfaces forgets interfaces no longer polled. Receivers heard
// only there are left to expire on the polls of the others.
func keepAirPlayInterfaces(polled func(iface int) bool) {
	apMu.Lock()
	defer apMu.Unlock()
	for id, device := range airplayDevices {
		maps.DeleteFunc(device.misses, func(iface, _ int) bool { return !polled(iface) })
		if len(device.misses) == 0 {
			device.orphan = true
			airplayDevices[id] = device
		}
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
