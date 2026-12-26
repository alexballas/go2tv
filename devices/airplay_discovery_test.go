package devices

import (
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/mdns"
)

const iMacPSI = "B1CB83CE-75BB-4E87-873C-757630995176"

// iMacTXT is the _airplay._tcp TXT of the macOS 26 receiver go2tv was verified
// on, as the mDNS client hands it over.
var iMacTXT = []string{
	"acl=0",
	"at=4",
	"deviceid=B2:CB:83:CE:75:BB",
	"features=0x4A7FCFD5,0x38174FCE",
	"fex=1c9/Ss5PFzg2IQxA",
	"flags=0x4",
	"model=iMac19,1",
	"pi=03c5a1c4-6a5e-4e0b-9b8e-1d0f5c0c3c2a",
	"psi=" + iMacPSI,
	"srcvers=960.13.25",
}

// homePodTXT is a HomePod mini: it sets the video bit but has no screen.
var homePodTXT = []string{
	"acl=0",
	"deviceid=D4:A3:3D:11:22:33",
	"features=0x4A7FDFD5,0xBC157FDE",
	"flags=0x18644",
	"model=AudioAccessory5,1",
	"psi=0A1B2C3D-4E5F-4A6B-8C7D-9E0F1A2B3C4D",
	"srcvers=860.7.1",
}

var ownTestIP = net.IPv4(192, 0, 2, 99)

func withTXTField(base []string, key, value string) []string {
	out := slices.DeleteFunc(slices.Clone(base), func(f string) bool { return strings.HasPrefix(f, key+"=") })
	return append(out, key+"="+value)
}

// isolateAirPlayCache gives the test an empty AirPlay cache and a fixed set of
// host addresses, restoring both afterwards.
func isolateAirPlayCache(t *testing.T) {
	t.Helper()
	apMu.Lock()
	origDevices := airplayDevices
	airplayDevices = make(map[string]airplayDevice)
	apMu.Unlock()
	ownAddrsMu.Lock()
	origIfaceAddrs := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: ownTestIP, Mask: net.CIDRMask(24, 32)}}, nil
	}
	ownAddrs = nil
	ownAddrsMu.Unlock()
	t.Cleanup(func() {
		apMu.Lock()
		airplayDevices = origDevices
		apMu.Unlock()
		ownAddrsMu.Lock()
		interfaceAddrs, ownAddrs = origIfaceAddrs, nil
		ownAddrsMu.Unlock()
	})
}

func announceAirPlay(label string, ip net.IP, port int, txt []string) {
	announceAirPlayOn(1, label, ip, port, txt)
}

func announceAirPlayOn(iface int, label string, ip net.IP, port int, txt []string) {
	upsertAirPlayFromMDNSEntry(iface, &mdns.ServiceEntry{
		Name:       label + "._airplay._tcp.local.",
		Host:       "host.local.",
		AddrV4:     ip,
		Port:       port,
		InfoFields: txt,
	})
}

func airplaySnapshotByID(id string) (Device, bool) {
	for _, d := range getAirPlayDevicesSnapshot() {
		if d.ID == id {
			return d, true
		}
	}
	return Device{}, false
}

func TestAirPlayDiscoveryUpsert(t *testing.T) {
	tt := []struct {
		name    string
		entry   *mdns.ServiceEntry
		want    Device
		skipped bool
	}{
		{
			name:  "macOS receiver listed by pairing ID",
			entry: &mdns.ServiceEntry{Name: "iMac._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 88, 87), Port: 7000, InfoFields: iMacTXT},
			want:  Device{ID: iMacPSI, Name: "iMac", Addr: "http://192.168.88.87:7000", Type: DeviceTypeAirPlay},
		},
		{
			name:  "UTF-8 instance name and escaped dot",
			entry: &mdns.ServiceEntry{Name: `Caf\195\169\ TV\.2._airplay._tcp.local.`, AddrV4: net.IPv4(192, 168, 1, 51), Port: 7000, InfoFields: iMacTXT},
			want:  Device{ID: iMacPSI, Name: "Café TV.2", Addr: "http://192.168.1.51:7000", Type: DeviceTypeAirPlay},
		},
		{
			name:  "SRV port kept",
			entry: &mdns.ServiceEntry{Name: "UxPlay._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 52), Port: 7100, InfoFields: iMacTXT},
			want:  Device{ID: iMacPSI, Name: "UxPlay", Addr: "http://192.168.1.52:7100", Type: DeviceTypeAirPlay},
		},
		{
			name:  "HomePod listed as audio only",
			entry: &mdns.ServiceEntry{Name: "Kitchen._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 53), Port: 7000, InfoFields: homePodTXT},
			want: Device{ID: "0A1B2C3D-4E5F-4A6B-8C7D-9E0F1A2B3C4D", Name: "Kitchen", Addr: "http://192.168.1.53:7000",
				Type: DeviceTypeAirPlay, IsAudioOnly: true},
		},
		{
			name:    "AirPlay 1 only speaker skipped",
			entry:   &mdns.ServiceEntry{Name: "Express._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 54), Port: 7000, InfoFields: []string{"features=0x77", "model=AirPort4,107", "deviceid=11:22:33:44:55:66"}},
			skipped: true,
		},
		{
			// go2tv asks for the password when casting.
			name:  "password receiver listed",
			entry: &mdns.ServiceEntry{Name: "Locked._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 55), Port: 7000, InfoFields: withTXTField(iMacTXT, "pw", "true")},
			want:  Device{ID: iMacPSI, Name: "Locked", Addr: "http://192.168.1.55:7000", Type: DeviceTypeAirPlay},
		},
		{
			name:    "receiver limited to its own user skipped",
			entry:   &mdns.ServiceEntry{Name: "Locked._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 55), Port: 7000, InfoFields: withTXTField(iMacTXT, "acl", "1")},
			skipped: true,
		},
		{
			name:    "other service ignored",
			entry:   &mdns.ServiceEntry{Name: "iMac._googlecast._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 56), Port: 7000, InfoFields: iMacTXT},
			skipped: true,
		},
		{
			name:    "own address rejected",
			entry:   &mdns.ServiceEntry{Name: "This Mac._airplay._tcp.local.", AddrV4: ownTestIP, Port: 7000, InfoFields: iMacTXT},
			skipped: true,
		},
		{
			name:    "loopback rejected",
			entry:   &mdns.ServiceEntry{Name: "Loop._airplay._tcp.local.", AddrV4: net.IPv4(127, 0, 0, 1), Port: 7000, InfoFields: iMacTXT},
			skipped: true,
		},
		{
			name:    "no identifier skipped",
			entry:   &mdns.ServiceEntry{Name: "Anon._airplay._tcp.local.", AddrV4: net.IPv4(192, 168, 1, 57), Port: 7000, InfoFields: []string{"features=0x4A7FCFD5,0x38174FCE"}},
			skipped: true,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			isolateAirPlayCache(t)
			upsertAirPlayFromMDNSEntry(1, tc.entry)
			got := getAirPlayDevicesSnapshot()
			switch {
			case tc.skipped && len(got) != 0:
				t.Fatalf("listed %+v, want skipped", got)
			case !tc.skipped && (len(got) != 1 || got[0] != tc.want):
				t.Fatalf("snapshot = %+v, want [%+v]", got, tc.want)
			}
		})
	}
}

func TestAirPlayReceiverLookup(t *testing.T) {
	isolateAirPlayCache(t)
	announceAirPlay("iMac", net.IPv4(192, 168, 88, 87), 7000, iMacTXT)

	for _, key := range []string{iMacPSI, "airplay://192.168.88.87:7000", "192.168.88.87:7000"} {
		t.Run(key, func(t *testing.T) {
			info, ok := AirPlayReceiver(key)
			if !ok || info.PairingID != iMacPSI || info.Model != "iMac19,1" || info.Name != "iMac" {
				t.Fatalf("AirPlayReceiver(%q) = %+v, %v", key, info, ok)
			}
		})
	}
	if _, ok := AirPlayReceiver("http://192.168.88.87:7001"); ok {
		t.Fatal("unknown address resolved")
	}
}

// A dual-homed Apple TV announces two addresses; the list must not flip
// between them, yet must follow a receiver that really moved.
func TestAirPlayStickyAddress(t *testing.T) {
	isolateAirPlayCache(t)
	wired, wifi := net.IPv4(192, 168, 1, 10), net.IPv4(192, 168, 1, 11)
	addr := func() string {
		d, _ := airplaySnapshotByID(iMacPSI)
		return d.Addr
	}

	for range airplayStickyPolls * 3 {
		announceAirPlay("Apple TV", wired, 7000, iMacTXT)
		announceAirPlay("Apple TV", wifi, 7000, iMacTXT)
		finishAirPlayRound(1)
		if got := addr(); got != "http://192.168.1.10:7000" {
			t.Fatalf("addr = %q, want the first address while it keeps answering", got)
		}
	}

	for range airplayStickyPolls + 1 {
		announceAirPlay("Apple TV", wifi, 7000, iMacTXT)
		finishAirPlayRound(1)
	}
	announceAirPlay("Apple TV", wifi, 7000, iMacTXT)
	if got := addr(); got != "http://192.168.1.11:7000" {
		t.Fatalf("addr = %q, want the new address once the old one went quiet", got)
	}
}

func TestAirPlayCacheBounds(t *testing.T) {
	isolateAirPlayCache(t)
	withID := func(id string) []string { return withTXTField(iMacTXT, "psi", id) }

	flooder := net.IPv4(192, 168, 1, 66)
	for i := range maxAirPlaysPerIP + 4 {
		announceAirPlay("flood", flooder, 7000+i, withID("flood-"+string(rune('a'+i))))
	}
	if n := airplayCount(); n != maxAirPlaysPerIP {
		t.Fatalf("cached %d receivers from one IP, want cap %d", n, maxAirPlaysPerIP)
	}
	announceAirPlay("Living Room", net.IPv4(192, 168, 1, 30), 7000, iMacTXT)
	if _, ok := airplaySnapshotByID(iMacPSI); !ok {
		t.Fatal("real receiver kept out by a flooding host")
	}

	for i := range maxAirPlays {
		announceAirPlay("many", net.IPv4(10, 2, byte(i>>8), byte(i)), 7000, withID("many-"+net.IPv4(10, 2, byte(i>>8), byte(i)).String()))
	}
	if n := airplayCount(); n != maxAirPlays {
		t.Fatalf("cache size = %d, want cap %d", n, maxAirPlays)
	}

	// The real receiver keeps answering; everything else goes quiet.
	for range airplayExpiryPolls + 1 {
		announceAirPlay("Living Room", net.IPv4(192, 168, 1, 30), 7000, iMacTXT)
		finishAirPlayRound(1)
	}
	if n := airplayCount(); n != 1 {
		t.Fatalf("cache size after expiry = %d, want only the answering receiver", n)
	}
	if _, ok := airplaySnapshotByID(iMacPSI); !ok {
		t.Fatal("answering receiver expired")
	}

	// It then limits AirPlay to its own user: it must leave the list, not
	// linger until expiry.
	announceAirPlay("Living Room", net.IPv4(192, 168, 1, 30), 7000, withTXTField(iMacTXT, "acl", "1"))
	if _, ok := airplaySnapshotByID(iMacPSI); ok {
		t.Fatal("receiver limited to its own user is still listed")
	}
}

// A receiver that comes back with a new ID at its address is listed once,
// not again until the old entry expires; receivers sharing an IP on other
// ports stay apart.
func TestAirPlayNewIDAtSameAddress(t *testing.T) {
	isolateAirPlayCache(t)
	pi := net.IPv4(192, 168, 1, 40)
	announceAirPlay("Pi Speaker", pi, 7000, withTXTField(iMacTXT, "psi", "before-reboot"))
	announceAirPlay("Kitchen", pi, 7001, withTXTField(iMacTXT, "psi", "second-instance"))
	announceAirPlay("Pi Speaker", pi, 7000, withTXTField(iMacTXT, "psi", "after-reboot"))

	var got []string
	for _, d := range getAirPlayDevicesSnapshot() {
		got = append(got, d.ID+" "+d.Name)
	}
	slices.Sort(got)
	want := []string{"after-reboot Pi Speaker", "second-instance Kitchen"}
	if !slices.Equal(got, want) {
		t.Fatalf("listed %q, want %q", got, want)
	}
}

func TestAirPlaySnapshotDisambiguatesNames(t *testing.T) {
	isolateAirPlayCache(t)
	announceAirPlay("Apple TV", net.IPv4(192, 168, 1, 20), 7000, withTXTField(iMacTXT, "psi", "tv-1"))
	announceAirPlay("Apple TV", net.IPv4(192, 168, 1, 21), 7000, withTXTField(iMacTXT, "psi", "tv-2"))

	var names []string
	for _, d := range getAirPlayDevicesSnapshot() {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	want := []string{"Apple TV (192.168.1.20:7000)", "Apple TV (192.168.1.21:7000)"}
	if !slices.Equal(names, want) {
		t.Fatalf("names = %q, want %q", names, want)
	}
}

// After a network change a Mac announces its own receiver at its new address
// at once; go2tv must not list it until the 20s interface cache expires.
func TestAirPlayOwnAddressChange(t *testing.T) {
	newIP := net.IPv4(10, 0, 0, 5)
	tt := []struct {
		name string
		// listedBefore announces at newIP before it becomes own.
		listedBefore bool
	}{
		{name: "new own address rejected before the cache expires"},
		{name: "receiver listed before its address became own is dropped", listedBefore: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			isolateAirPlayCache(t)
			announceAirPlay("Apple TV", net.IPv4(192, 168, 1, 20), 7000, withTXTField(iMacTXT, "psi", "other-tv"))
			if tc.listedBefore {
				announceAirPlay("This Mac", newIP, 7000, iMacTXT)
				if _, ok := airplaySnapshotByID(iMacPSI); !ok {
					t.Fatal("receiver at a foreign address not listed")
				}
			}
			ownAddrsMu.Lock()
			interfaceAddrs = func() ([]net.Addr, error) {
				return []net.Addr{&net.IPNet{IP: newIP, Mask: net.CIDRMask(24, 32)}}, nil
			}
			ownAddrsAt = time.Now().Add(-2 * ownAddrsMissRefresh) // well inside ownAddrsTTL
			ownAddrsMu.Unlock()

			announceAirPlay("This Mac", newIP, 7000, iMacTXT)
			if _, ok := airplaySnapshotByID(iMacPSI); ok {
				t.Fatal("own receiver listed after the host took its address")
			}
			if _, ok := airplaySnapshotByID("other-tv"); !ok {
				t.Fatal("receiver at another address dropped")
			}
		})
	}
}

// Docker, VPN and VM adapters are polled too but never hear the receiver:
// however often they are, they must not age it, nor delay its removal.
func TestAirPlayOtherInterfaces(t *testing.T) {
	isolateAirPlayCache(t)
	const lan, docker, vpn = 1, 2, 3
	listed := func() bool {
		_, ok := airplaySnapshotByID(iMacPSI)
		return ok
	}
	announceAirPlayOn(lan, "iMac", net.IPv4(192, 168, 1, 10), 7000, iMacTXT)
	finishAirPlayRound(lan)
	for range 3 * airplayExpiryPolls {
		finishAirPlayRound(docker)
		finishAirPlayRound(vpn)
	}
	if !listed() || len(silentAirPlay(1)) != 0 {
		t.Fatal("polls on other interfaces aged an answering receiver")
	}

	// The LAN adapter goes away: not dialed, but not listed forever either.
	keepAirPlayInterfaces(func(iface int) bool { return iface == docker })
	finishAirPlayRound(docker)
	if !listed() || len(silentAirPlay(1)) != 0 {
		t.Fatal("receiver judged by an interface that never heard it")
	}
	for range airplayExpiryPolls {
		finishAirPlayRound(docker)
	}
	if listed() {
		t.Fatal("receiver of a removed interface listed forever")
	}
}

// An unplugged receiver leaves the list right after its first missed poll,
// but a lost reply, an outage or a suspend of this host must not drop it.
func TestAirPlaySilentReceiver(t *testing.T) {
	const wired, wifi = "192.168.1.10:7000", "192.168.1.11:7000"
	announceWired := func() { announceAirPlay("Apple TV", net.IPv4(192, 168, 1, 10), 7000, iMacTXT) }
	announceWifi := func() { announceAirPlay("Apple TV", net.IPv4(192, 168, 1, 11), 7000, iMacTXT) }
	announceOther := func() {
		announceAirPlay("Other TV", net.IPv4(192, 168, 1, 11), 7000, withTXTField(iMacTXT, "psi", "other"))
	}

	tt := []struct {
		name      string
		answered  bool   // answers the last poll
		onQuery   func() // answers to the confirming query
		queryFail bool
		suspended bool // the host sleeps during the dial
		alive     bool
		wantAddr  string
		wantDials int
	}{
		{name: "answering receiver not dialed", answered: true, wantAddr: wired},
		{name: "lost reply not dialed", onQuery: announceWired, wantAddr: wired},
		{name: "failed query is no evidence", queryFail: true, wantAddr: wired},
		{name: "unplugged receiver dropped", wantDials: 1},
		{name: "reachable receiver kept and dialed once", alive: true, wantAddr: wired, wantDials: 1},
		{name: "dial across a suspend ignored", suspended: true, wantAddr: wired, wantDials: 1},
		{name: "Ethernet unplugged moves to Wi-Fi", onQuery: announceWifi, wantAddr: wifi, wantDials: 1},
		{name: "Wi-Fi address since taken by another receiver", onQuery: func() { announceWifi(); announceOther() }, wantDials: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			isolateAirPlayCache(t)
			announceWired()
			finishAirPlayRound(1)
			if !tc.answered {
				finishAirPlayRound(1)
			}
			query := func() {
				if tc.onQuery != nil {
					tc.onQuery()
				}
				if !tc.queryFail {
					finishAirPlayRound(1)
				}
			}
			now := time.Now()
			dials := 0
			alive := func(string) bool {
				dials++
				if tc.suspended {
					now = now.Add(time.Hour)
				}
				return tc.alive
			}
			checks := 2
			if tc.suspended {
				checks = 1
			}
			for range checks {
				checkSilentAirPlay(query, alive, func() time.Time { return now })
			}

			got, ok := airplaySnapshotByID(iMacPSI)
			if ok != (tc.wantAddr != "") || (ok && got.Addr != "http://"+tc.wantAddr) {
				t.Fatalf("listed = %v at %q, want %q", ok, got.Addr, tc.wantAddr)
			}
			if dials != tc.wantDials {
				t.Fatalf("dials = %d, want %d", dials, tc.wantDials)
			}
		})
	}
}

// Wi-Fi is still reconnecting right after a laptop or phone wakes: receivers
// that seem silent then must not be dropped.
func TestResumeGuard(t *testing.T) {
	var g resumeGuard
	now := time.Now()
	if !g.settled(now) || !g.settled(now.Add(airplayCheckInterval)) {
		t.Fatal("held back without a suspend")
	}
	resumed := now.Add(time.Hour)
	if g.settled(resumed) {
		t.Fatal("not held back on resume")
	}
	for at := time.Second; at < airplayResumeGrace; at += time.Second {
		if g.settled(resumed.Add(at)) {
			t.Fatalf("not held back %s after resume", at)
		}
	}
	if !g.settled(resumed.Add(airplayResumeGrace)) {
		t.Fatal("still held back after the grace period")
	}
}
