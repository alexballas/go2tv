package gui

import (
	"fmt"
	"net/url"
	"sort"

	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/utils"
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
// DLNA, AirPlay), then alphabetically by name.
func sortDevTypeSlice(d []devType) {
	sort.SliceStable(d, func(i, j int) bool {
		if ri, rj := devices.TypeRank(d[i].deviceType), devices.TypeRank(d[j].deviceType); ri != rj {
			return ri < rj
		}
		if d[i].deviceType != d[j].deviceType {
			return d[i].deviceType < d[j].deviceType
		}
		return d[i].name < d[j].name
	})
}
