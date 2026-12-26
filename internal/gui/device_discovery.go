package gui

import (
	"fmt"
	"net/url"
	"sort"

	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/utils"
)

type devType struct {
	id                       string // devices.Device.ID; the AirPlay pairing ID
	name                     string
	addr                     string
	deviceType               string
	isAudioOnly              bool
	requiresRelaxedDiscovery bool
}

func (d devType) hiddenByDiscoveryPolicy() bool {
	return d.requiresRelaxedDiscovery && !devices.RelaxedDiscovery()
}

func getDevices() ([]devType, error) {
	deviceList, err := devices.LoadAllDevices()
	if err != nil {
		return nil, fmt.Errorf("getDevices error: %w", err)
	}
	return guiDevices(deviceList), nil
}

func guiDevices(deviceList []devices.Device) []devType {
	var guiDeviceList []devType
	for _, dev := range deviceList {
		guiDeviceList = append(guiDeviceList, devType{
			id:                       dev.ID,
			name:                     dev.Name,
			addr:                     dev.Addr,
			deviceType:               dev.Type,
			isAudioOnly:              dev.IsAudioOnly,
			requiresRelaxedDiscovery: dev.RequiresRelaxedDiscovery,
		})
	}
	return guiDeviceList
}

// Retain reachable devices across missed discovery replies. AirPlay
// receivers follow the discovery cache only: it evicts them on purpose
// (password now required, round expiry) and a TCP check could wake a
// receiver asleep behind the Bonjour Sleep Proxy.
func retainReachableDevices(current, previous []devType) []devType {
outer:
	for _, old := range previous {
		if old.hiddenByDiscoveryPolicy() || old.deviceType == devices.DeviceTypeAirPlay {
			continue
		}
		oldAddress, _ := url.Parse(old.addr)
		for _, seen := range current {
			newAddress, _ := url.Parse(seen.addr)
			if newAddress.Host == oldAddress.Host {
				continue outer
			}
		}
		if utils.HostPortIsAlive(oldAddress.Host) {
			current = append(current, old)
		}
	}
	return current
}

// selectedDeviceGone reports whether a selected device missing from the
// discovered list is gone. An AirPlay one is not dialed (see
// retainReachableDevices) and stays selected only while it casts.
func selectedDeviceGone(addr, deviceType, activeAddr string) bool {
	if deviceType == devices.DeviceTypeAirPlay {
		return addr != activeAddr
	}
	u, err := url.Parse(addr)
	return err != nil || !utils.HostPortIsAlive(u.Host)
}

// Keep a hidden renderer selected while it is casting so its controls keep
// working; the selection clears once that session ends.
func (s *FyneScreen) clearHiddenDeviceSelection() {
	if !s.selectedDevice.hiddenByDiscoveryPolicy() || s.getActiveDevice().addr == s.selectedDevice.addr {
		return
	}
	s.clearDeviceSelection()
	s.refreshPlaybackReadiness()
}

// sortDevTypeSlice sorts devices by protocol (devices.TypeRank: Chromecast,
// DLNA, AirPlay), then alphabetically by name; address breaks name ties so
// same-named devices keep one order across discovery rounds.
func sortDevTypeSlice(d []devType) {
	sort.SliceStable(d, func(i, j int) bool {
		if ri, rj := devices.TypeRank(d[i].deviceType), devices.TypeRank(d[j].deviceType); ri != rj {
			return ri < rj
		}
		if d[i].deviceType != d[j].deviceType {
			return d[i].deviceType < d[j].deviceType
		}
		if d[i].name != d[j].name {
			return d[i].name < d[j].name
		}
		return d[i].addr < d[j].addr
	})
}

// mergeDeviceOrder keeps listed devices in their rows and appends newly
// found ones, so discovery never moves a row under the user's pointer.
func mergeDeviceOrder(previous, current []devType) []devType {
	key := func(d devType) string { return d.deviceType + "\x00" + d.addr }
	found := make(map[string]devType, len(current))
	for _, d := range current {
		found[key(d)] = d
	}
	merged := make([]devType, 0, len(current))
	for _, old := range previous {
		if d, ok := found[key(old)]; ok {
			merged = append(merged, d)
			delete(found, key(old))
		}
	}
	added := make([]devType, 0, len(found))
	for _, d := range current {
		if _, ok := found[key(d)]; ok {
			added = append(added, d)
			delete(found, key(d))
		}
	}
	sortDevTypeSlice(added)
	return append(merged, added...)
}

// syncSelection highlights the row of the already selected device after a
// refresh. Selection side effects (renderer lookup, session reset) are skipped:
// the device itself did not change.
func (c *deviceList) syncSelection(id widget.ListItemID) {
	c.syncingSelection = true
	defer func() { c.syncingSelection = false }()
	c.Select(id)
}
