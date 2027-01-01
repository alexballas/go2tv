package playbackadapter

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"sync"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/utils"
)

type scanFunc func(context.Context, int) ([]devices.Device, error)

// NewScanner returns a production scanner that forgives missed search replies.
func NewScanner(dlnaDelay int) Scanner {
	return Scanner{DLNADelay: dlnaDelay, ScanFunc: retainReachable(devices.ScanAllDevices, utils.HostPortIsAlive)}
}

// retainReachable wraps scan so that a DLNA device missing from one round stays
// listed while it still accepts connections. Search replies are single UDP
// packets that Wi-Fi devices often miss, and dropping the device also clears
// the user's selection. Chromecast and AirPlay devices come from caches that
// forgive missed replies already, and dialing an AirPlay receiver could wake
// it. The returned func is not safe for concurrent use; DiscoveryService
// serializes its scans.
func retainReachable(scan scanFunc, alive func(hostPort string) bool) scanFunc {
	var previous []devices.Device
	return func(ctx context.Context, delay int) ([]devices.Device, error) {
		found, err := scan(ctx, delay)
		if err != nil && !errors.Is(err, devices.ErrNoDeviceAvailable) {
			return nil, err
		}
		if kept := reachableMissing(previous, found, alive); len(kept) > 0 {
			err = nil
			found = append(slices.Clone(found), kept...)
			slices.SortFunc(found, func(a, b devices.Device) int {
				return cmp.Or(
					cmp.Compare(devices.TypeRank(a.Type), devices.TypeRank(b.Type)), cmp.Compare(a.Type, b.Type),
					cmp.Compare(a.Name, b.Name), cmp.Compare(a.Addr, b.Addr),
				)
			})
		}
		previous = found
		return found, err
	}
}

// reachableMissing returns the previous DLNA devices that found lacks but that
// still accept connections. A device found at the same host and port under
// another description URL has restarted, so its old entry goes.
func reachableMissing(previous, found []devices.Device, alive func(string) bool) []devices.Device {
	seen := make(map[string]bool, len(found))
	for _, device := range found {
		seen[hostPort(device.Addr)] = true
	}
	missing := slices.DeleteFunc(slices.Clone(previous), func(device devices.Device) bool {
		return device.Type != devices.DeviceTypeDLNA || seen[hostPort(device.Addr)]
	})
	// Side by side: each dial to a switched-off device takes seconds.
	up := make([]bool, len(missing))
	var dials sync.WaitGroup
	for i, device := range missing {
		dials.Go(func() { up[i] = alive(hostPort(device.Addr)) })
	}
	dials.Wait()
	var kept []devices.Device
	for i, device := range missing {
		if up[i] {
			kept = append(kept, device)
		}
	}
	return kept
}

func hostPort(addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	return u.Host
}
