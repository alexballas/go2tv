package devices

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/mdns"
)

func receiveSnapshot(t *testing.T, ch <-chan []Device) []Device {
	t.Helper()
	select {
	case snapshot := <-ch:
		return snapshot
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for discovery snapshot")
		return nil
	}
}

func snapshotHasName(snapshot []Device, name string) bool {
	for _, device := range snapshot {
		if device.Name == name {
			return true
		}
	}
	return false
}

func awaitSnapshotWithName(t *testing.T, ch <-chan []Device, name string, want bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case snapshot := <-ch:
			if snapshotHasName(snapshot, name) == want {
				return
			}
		case <-deadline:
			t.Fatalf("never observed snapshot with %q presence=%v", name, want)
		}
	}
}

func TestSubscribeDiscoveryPublishesInitialSnapshot(t *testing.T) {
	t.Parallel()
	f := newDiscoveryFeed(func() []Device { return nil })
	ch, cancel := f.subscribe(1)
	defer cancel()
	if snapshot := receiveSnapshot(t, ch); len(snapshot) != 0 {
		t.Fatalf("initial snapshot = %v, want empty", snapshot)
	}
}

func TestDiscoveryFeedPublishesChangesIncludingEmpty(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var current []Device
	f := newDiscoveryFeed(func() []Device {
		mu.Lock()
		defer mu.Unlock()
		return append([]Device(nil), current...)
	})
	ch, cancel := f.subscribe(1)
	defer cancel()
	receiveSnapshot(t, ch)

	mu.Lock()
	current = []Device{{Name: "TV", Addr: "http://192.168.1.20:1400/device.xml", Type: DeviceTypeDLNA}}
	mu.Unlock()
	f.publish()
	if snapshot := receiveSnapshot(t, ch); len(snapshot) != 1 || snapshot[0].Name != "TV" {
		t.Fatalf("snapshot = %v, want one TV", snapshot)
	}

	mu.Lock()
	current = nil
	mu.Unlock()
	f.publish()
	if snapshot := receiveSnapshot(t, ch); len(snapshot) != 0 {
		t.Fatalf("snapshot after removal = %v, want empty", snapshot)
	}
}

func TestDiscoveryFeedSkipsUnchangedSnapshots(t *testing.T) {
	t.Parallel()
	devicesList := []Device{{Name: "TV", Addr: "http://192.168.1.20:1400/device.xml", Type: DeviceTypeDLNA}}
	f := newDiscoveryFeed(func() []Device { return append([]Device(nil), devicesList...) })
	ch, cancel := f.subscribe(2)
	defer cancel()
	receiveSnapshot(t, ch)

	f.publish()
	f.publish()
	select {
	case snapshot := <-ch:
		if len(snapshot) != 1 || snapshot[0].Name != "TV" {
			t.Fatalf("unexpected snapshot: %v", snapshot)
		}
		// The first publish after subscribe may legitimately deliver once when
		// the subscriber snapshot predates publish-side change tracking; a
		// second identical publish must not deliver again.
		select {
		case extra := <-ch:
			t.Fatalf("unexpected duplicate snapshot: %v", extra)
		case <-time.After(100 * time.Millisecond):
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDiscoveryFeedWiringDLNACacheSwap(t *testing.T) {
	const planted = "Feed Wiring DLNA Device"
	ch, cancel := SubscribeDiscovery(4)
	defer cancel()
	receiveSnapshot(t, ch)

	setDLNADevices([]Device{{Name: planted, Addr: "http://192.0.2.10:1400/device.xml", Type: DeviceTypeDLNA}})
	awaitSnapshotWithName(t, ch, planted, true)

	setDLNADevices(nil)
	awaitSnapshotWithName(t, ch, planted, false)
}

func TestDiscoveryFeedWiringChromecastUpsertAndEviction(t *testing.T) {
	const planted = "Feed Wiring Chromecast"

	ch, cancel := SubscribeDiscovery(4)
	defer cancel()
	receiveSnapshot(t, ch)

	upsertChromecastFromMDNSEntry(&mdns.ServiceEntry{
		Name:       planted + "._googlecast._tcp.local.",
		AddrV4:     []byte{192, 0, 2, 30},
		Port:       8009,
		InfoFields: []string{"fn=" + planted, "ca=2"},
	})
	awaitSnapshotWithName(t, ch, planted, true)

	// Health-check eviction pass: the planted device is unreachable.
	evictDeadChromecastDevices(func(address string) bool { return address != "192.0.2.30:8009" })
	awaitSnapshotWithName(t, ch, planted, false)

	ccMu.Lock()
	_, stillCached := chromeCastDevices["192.0.2.30:8009"]
	ccMu.Unlock()
	if stillCached {
		t.Fatal("evicted Chromecast still cached")
	}
}

func TestChromecastAudioOnlyFlagPropagates(t *testing.T) {
	f := newDiscoveryFeed(func() []Device {
		return []Device{{Name: "Speaker", Addr: "http://192.0.2.31:8009", Type: DeviceTypeChromecast, IsAudioOnly: true}}
	})
	ch, cancel := f.subscribe(1)
	defer cancel()
	snapshot := receiveSnapshot(t, ch)
	if len(snapshot) != 1 || !snapshot[0].IsAudioOnly || !strings.EqualFold(snapshot[0].Type, DeviceTypeChromecast) {
		t.Fatalf("snapshot = %v, want one audio-only Chromecast", snapshot)
	}
}

// joinedContext reports when refresh waits on it: the caller has then joined
// the in-flight operation.
type joinedContext struct {
	context.Context
	joined func()
}

func (c joinedContext) Done() <-chan struct{} {
	c.joined()
	return c.Context.Done()
}

// startRefresh runs refresh in the background and returns once it waits for
// scans, so scans reported from then on count for it.
func startRefresh(t *testing.T, f *discoveryFeed) <-chan error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	joined := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.refresh(joinedContext{ctx, sync.OnceFunc(func() { close(joined) })})
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never waited for scans")
	}
	return done
}

func TestRefreshDiscoveryCoalescesAndCompletes(t *testing.T) {
	t.Parallel()
	f := newDiscoveryFeed(func() []Device { return nil })
	first, second := startRefresh(t, f), startRefresh(t, f)
	f.notifyDLNAScan()
	f.notifyChromecastScan()
	f.notifyAirPlayScan()

	for _, done := range []<-chan error{first, second} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("refresh error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("refresh did not complete")
		}
	}
}

func TestRefreshDiscoveryHonorsCallerContext(t *testing.T) {
	t.Parallel()
	f := newDiscoveryFeed(func() []Device { return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := f.refresh(ctx); err != context.DeadlineExceeded {
		t.Fatalf("refresh error = %v, want context deadline", err)
	}
	// Unblock the in-flight wait so its goroutine exits.
	f.notifyDLNAScan()
	f.notifyChromecastScan()
	f.notifyAirPlayScan()
}

// A rescan must not report done before AirPlay receivers had their scan.
func TestRefreshDiscoveryWaitsForAirPlayScan(t *testing.T) {
	t.Parallel()
	f := newDiscoveryFeed(func() []Device { return nil })
	done := startRefresh(t, f)
	f.notifyDLNAScan()
	f.notifyChromecastScan()
	select {
	case err := <-done:
		t.Fatalf("refresh returned %v before the AirPlay scan", err)
	case <-time.After(100 * time.Millisecond):
	}

	f.notifyAirPlayScan()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("refresh error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not complete after the AirPlay scan")
	}
}

func TestDiscoveryFeedWiringAirPlayUpsertAndExpiry(t *testing.T) {
	const planted = "Feed Wiring AirPlay"
	isolateAirPlayCache(t)

	ch, cancel := SubscribeDiscovery(4)
	defer cancel()
	receiveSnapshot(t, ch)

	announceAirPlay(strings.ReplaceAll(planted, " ", `\ `), net.IPv4(192, 0, 2, 40), 7000, iMacTXT)
	awaitSnapshotWithName(t, ch, planted, true)

	for range airplayExpiryPolls + 1 {
		finishAirPlayRound(1)
	}
	awaitSnapshotWithName(t, ch, planted, false)
}
