package gui

import (
	"net"
	"slices"
	"testing"

	"go2tv.app/go2tv/v3/devices"
)

func TestReachableRelayedDeviceDropsFromListInStrictMode(t *testing.T) {
	rendererAddress := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return "http://" + listener.Addr().String() + "/device.xml"
	}
	mode := devices.RelaxedDiscovery()
	t.Cleanup(func() { devices.SetRelaxedDiscovery(mode) })

	direct := devType{addr: rendererAddress(), deviceType: devices.DeviceTypeDLNA}
	relayed := devType{addr: rendererAddress(), deviceType: devices.DeviceTypeDLNA, requiresRelaxedDiscovery: true}
	// Discovery evicted it (password now required); port 7000 still answers.
	evictedAirPlay := devType{addr: rendererAddress(), deviceType: devices.DeviceTypeAirPlay}

	tt := []struct {
		name    string
		relaxed bool
		want    []devType
	}{
		{name: "relaxed", relaxed: true, want: []devType{relayed, direct}},
		{name: "strict", want: []devType{direct}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			devices.SetRelaxedDiscovery(tc.relaxed)
			if got := retainReachableDevices(nil, []devType{relayed, direct, evictedAirPlay}); !slices.Equal(got, tc.want) {
				t.Fatalf("device list = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeviceListCarriesIDAndOrdersByProtocol(t *testing.T) {
	list := guiDevices([]devices.Device{
		{ID: "psi-1", Name: "Apple TV", Addr: "http://192.0.2.10:7000", Type: devices.DeviceTypeAirPlay},
		{Name: "Bedroom", Addr: "http://192.0.2.11:1400/xml", Type: devices.DeviceTypeDLNA},
		{Name: "Zed Cast", Addr: "http://192.0.2.12:8009", Type: devices.DeviceTypeChromecast},
		{Name: "Attic", Addr: "http://192.0.2.13:1400/xml", Type: devices.DeviceTypeDLNA},
	})
	sortDevTypeSlice(list)

	tt := []struct {
		name, wantName, wantType, wantID string
	}{
		{name: "chromecast first", wantName: "Zed Cast", wantType: devices.DeviceTypeChromecast},
		{name: "dlna by name", wantName: "Attic", wantType: devices.DeviceTypeDLNA},
		{name: "dlna second", wantName: "Bedroom", wantType: devices.DeviceTypeDLNA},
		{name: "airplay last, with pairing id", wantName: "Apple TV", wantType: devices.DeviceTypeAirPlay, wantID: "psi-1"},
	}
	if len(list) != len(tt) {
		t.Fatalf("got %d devices, want %d", len(list), len(tt))
	}
	for i, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := list[i]; got.name != tc.wantName || got.deviceType != tc.wantType || got.id != tc.wantID {
				t.Fatalf("device %d = %+v, want %s %s id=%q", i, got, tc.wantType, tc.wantName, tc.wantID)
			}
		})
	}
}

func TestSelectedDeviceMissingFromList(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	// The port answers: only a DLNA selection may survive on a TCP check.
	live := "http://" + listener.Addr().String()

	tt := []struct {
		name       string
		deviceType string
		activeAddr string
		wantGone   bool
	}{
		{name: "reachable dlna stays", deviceType: devices.DeviceTypeDLNA},
		{name: "evicted airplay goes without a dial", deviceType: devices.DeviceTypeAirPlay, wantGone: true},
		{name: "evicted airplay that casts stays", deviceType: devices.DeviceTypeAirPlay, activeAddr: live},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectedDeviceGone(live, tc.deviceType, tc.activeAddr); got != tc.wantGone {
				t.Fatalf("gone = %v, want %v", got, tc.wantGone)
			}
		})
	}
}

func TestMergeDeviceOrderKeepsListedRows(t *testing.T) {
	tv := devType{name: "Zeta TV", addr: "http://10.0.0.9:1/", deviceType: devices.DeviceTypeDLNA}
	speaker := devType{name: "Mid Speaker", addr: "http://10.0.0.5:1/", deviceType: devices.DeviceTypeDLNA}
	alpha := devType{name: "Alpha TV", addr: "http://10.0.0.2:1/", deviceType: devices.DeviceTypeDLNA}
	twinA := devType{name: "Room", addr: "http://10.0.0.3:1/", deviceType: devices.DeviceTypeDLNA}
	twinB := devType{name: "Room", addr: "http://10.0.0.4:1/", deviceType: devices.DeviceTypeDLNA}
	renamed := tv
	renamed.name = "Zeta TV (renamed)"

	tt := []struct {
		name     string
		previous []devType
		current  []devType
		want     []devType
	}{
		{
			name:     "device sorting first is appended, not inserted",
			previous: []devType{speaker, tv},
			current:  []devType{alpha, speaker, tv},
			want:     []devType{speaker, tv, alpha},
		},
		{
			name:     "vanished device closes its gap only",
			previous: []devType{alpha, speaker, tv},
			current:  []devType{tv, alpha},
			want:     []devType{alpha, tv},
		},
		{
			name:     "listed device keeps row with fresh details",
			previous: []devType{alpha, tv},
			current:  []devType{renamed, alpha},
			want:     []devType{alpha, renamed},
		},
		{
			name:     "same-name newcomers order by address",
			previous: nil,
			current:  []devType{twinB, twinA},
			want:     []devType{twinA, twinB},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeDeviceOrder(tc.previous, tc.current); !slices.Equal(got, tc.want) {
				t.Fatalf("device rows = %v, want %v", got, tc.want)
			}
		})
	}
}
