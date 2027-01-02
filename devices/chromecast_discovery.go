package devices

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
)

const (
	// CapabilityVideoOut is the bitmask for video output capability (bit 0)
	CapabilityVideoOut = 1
	// mDNS answers are unsolicited, so the cache is bounded: a host advertising
	// many entries cannot crowd out real devices, which share one IP per device
	// plus its cast groups on other ports.
	maxChromecastsPerIP = 8
	maxChromecasts      = 256
	// Entries unseen for this many completed mDNS query rounds expire. Counting
	// rounds, not wall time, keeps a suspended Android app from emptying the
	// list on resume.
	chromecastExpiryRounds = 150
)

var (
	// chromeCastDevices caches discovered Chromecast devices
	// map key: "host:port" address, value: castDevice struct
	chromeCastDevices = make(map[string]castDevice)
	ccMu              sync.Mutex
	// ccRound counts completed mDNS query rounds; guarded by ccMu.
	ccRound uint64
)

type castDevice struct {
	Name        string
	IsAudioOnly bool
	lastRound   uint64
}

func upsertChromecastFromMDNSEntry(entry *mdns.ServiceEntry) {
	if entry == nil || entry.AddrV4 == nil {
		return
	}
	if !strings.Contains(entry.Name, "_googlecast") {
		return
	}
	// mDNS answers are unsolicited input like SSDP replies; never cache (and so
	// never liveness-dial) an address discovery must not contact.
	ip, ok := netip.AddrFromSlice(entry.AddrV4)
	if !ok || blockedDiscoveryAddr(ip) {
		discoveryLimitedSummaryf("Chromecast discovery rejected", "Chromecast discovery rejected addr=%v reason=%q", entry.AddrV4, "address denied")
		return
	}

	address := fmt.Sprintf("%s:%d", entry.AddrV4, entry.Port)
	friendlyName := entry.Name

	for _, txt := range entry.InfoFields {
		if after, ok := strings.CutPrefix(txt, "fn="); ok {
			friendlyName = after
			break
		}
	}

	if idx := strings.Index(friendlyName, "._googlecast"); idx > 0 {
		friendlyName = friendlyName[:idx]
	}
	// fn= values and instance labels arrive DNS-escaped (UTF-8 as \DDD).
	friendlyName = sanitizeDeviceName(unescapeDNS(friendlyName))

	isAudioOnly := false
	for _, txt := range entry.InfoFields {
		if after, ok := strings.CutPrefix(txt, "ca="); ok {
			isAudioOnly = isChromecastAudioOnly(after)
			break
		}
	}

	ccMu.Lock()
	prev, existed := chromeCastDevices[address]
	if !existed && chromecastCacheFull(ip.Unmap().String()) {
		ccMu.Unlock()
		discoveryLimitedSummaryf("Chromecast discovery rejected", "Chromecast discovery rejected addr=%q reason=%q", address, "cache limit")
		return
	}
	chromeCastDevices[address] = castDevice{
		Name:        friendlyName,
		IsAudioOnly: isAudioOnly,
		lastRound:   ccRound,
	}
	ccMu.Unlock()
	feed.publish()

	if !existed {
		discoveryDebugf("Chromecast discovery added name=%q addr=%q audio_only=%t", friendlyName, address, isAudioOnly)
		return
	}

	if prev.Name != friendlyName || prev.IsAudioOnly != isAudioOnly {
		discoveryDebugf("Chromecast discovery updated name=%q addr=%q audio_only=%t", friendlyName, address, isAudioOnly)
	}
}

// chromecastCacheFull reports whether a new entry for host would exceed the
// cache bounds. Updates to cached entries are always allowed. Caller holds ccMu.
func chromecastCacheFull(host string) bool {
	if len(chromeCastDevices) >= maxChromecasts {
		return true
	}
	perIP := 0
	for address := range chromeCastDevices {
		if onHost(address, host) {
			perIP++
		}
	}
	return perIP >= maxChromecastsPerIP
}

// onHost reports whether the "host:port" addr is on host.
func onHost(addr, host string) bool {
	h, _, err := net.SplitHostPort(addr)
	return err == nil && h == host
}

// finishChromecastRound records a completed mDNS query round and expires
// entries unseen for chromecastExpiryRounds rounds. It only clears entries once
// their advertiser has gone quiet; it does not stop one that keeps advertising.
func finishChromecastRound() {
	ccMu.Lock()
	ccRound++
	var expired []string
	for address, device := range chromeCastDevices {
		if ccRound-device.lastRound > chromecastExpiryRounds {
			delete(chromeCastDevices, address)
			expired = append(expired, address)
		}
	}
	ccMu.Unlock()
	if len(expired) > 0 {
		discoveryDebugf("Chromecast discovery expired addrs=%q", expired)
		feed.publish()
	}
}

// chromecastBrowser browses _googlecast._tcp.
var chromecastBrowser = &mdnsBrowser{
	label:       "Chromecast",
	service:     "_googlecast._tcp",
	upsert:      func(_ int, entry *mdns.ServiceEntry) { upsertChromecastFromMDNSEntry(entry) },
	fill:        fillMDNSv4,
	finishRound: func(int) { finishChromecastRound() },
	notify:      func() { feed.notifyChromecastScan() },
	count:       chromecastCount,
}

func chromecastCount() int {
	ccMu.Lock()
	defer ccMu.Unlock()
	return len(chromeCastDevices)
}

func warmupChromecastCacheContext(ctx context.Context, timeout time.Duration) {
	chromecastBrowser.warmup(ctx, timeout)
}

// StartChromecastDiscoveryLoop continuously discovers Chromecast devices on the local network using mDNS.
// It runs indefinitely until the provided context is canceled, using adaptive polling.
// Discovered devices are stored in a global map with their network addresses as keys.
// The function runs background goroutines to handle device discovery and health checking.
func StartChromecastDiscoveryLoop(ctx context.Context) {
	go chromecastBrowser.run(ctx)
	go healthCheckChromecastDevices(ctx)
}

// healthCheckChromecastDevices periodically checks if cached Chromecast devices are still alive
// and removes stale devices from the cache
func healthCheckChromecastDevices(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			evictDeadChromecastDevices(HostPortIsAlive)
		}
	}
}

// evictDeadChromecastDevices removes unreachable cached devices and publishes
// the removal to discovery-feed subscribers.
func evictDeadChromecastDevices(alive func(string) bool) {
	ccMu.Lock()
	addresses := make([]string, 0, len(chromeCastDevices))
	for address := range chromeCastDevices {
		addresses = append(addresses, address)
	}
	ccMu.Unlock()

	evicted := false
	for _, address := range addresses {
		if alive(address) {
			continue
		}
		ccMu.Lock()
		if _, ok := chromeCastDevices[address]; ok {
			discoveryDebugf("Chromecast discovery removed addr=%q", address)
			delete(chromeCastDevices, address)
			evicted = true
		}
		ccMu.Unlock()
	}
	if evicted {
		feed.publish()
	}
}

func getChromecastDevicesSnapshot() []Device {
	ccMu.Lock()
	defer ccMu.Unlock()

	nameCounts := make(map[string]int, len(chromeCastDevices))
	for _, device := range chromeCastDevices {
		nameCounts[device.Name]++
	}

	result := make([]Device, 0, len(chromeCastDevices))
	for address, device := range chromeCastDevices {
		// Convert to URL format to match DLNA (GUI expects URLs)
		addressURL := "http://" + address
		friendlyName := device.Name
		if nameCounts[device.Name] > 1 {
			friendlyName += " (" + address + ")"
		}

		result = append(result, Device{
			Name:        friendlyName,
			Addr:        addressURL,
			Type:        DeviceTypeChromecast,
			IsAudioOnly: device.IsAudioOnly,
		})
	}

	return result
}

// HostPortIsAlive checks if a device at the given address is reachable via TCP connection.
// Returns true if the connection succeeds within 2 seconds.
func HostPortIsAlive(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// isChromecastAudioOnly checks if a device is audio-only based on the "ca" capability field.
// The "ca" field in mDNS TXT records is a bitmask where bit 0 (value 1) indicates Video Out support.
// If bit 0 is NOT set, the device is considered audio-only (e.g. Chromecast Audio, Google Home speakers).
// Returns true if audio-only, false if it supports video or if parsing fails.
func isChromecastAudioOnly(caField string) bool {
	ca, err := strconv.Atoi(caField)
	if err != nil {
		// If parsing fails, we default to false (assume it's a standard video device)
		// to avoid restricting functionality unnecessarily.
		return false
	}
	return (ca & CapabilityVideoOut) == 0
}
