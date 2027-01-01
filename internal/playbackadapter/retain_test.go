package playbackadapter

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go2tv.app/go2tv/v3/devices"
)

func TestScannerKeepsReachableDLNADeviceThatMissedASearch(t *testing.T) {
	attic := devices.Device{Name: "Attic", Addr: "http://192.0.2.1:80/xml", Type: devices.DeviceTypeDLNA}
	pi := devices.Device{Name: "Pi", Addr: "http://192.0.2.2:49152/xml", Type: devices.DeviceTypeDLNA}
	restartedPi := devices.Device{Name: "Pi", Addr: "http://192.0.2.2:49152/new.xml", Type: devices.DeviceTypeDLNA}
	tv := devices.Device{Name: "TV", Addr: "http://192.0.2.3:80/xml", Type: devices.DeviceTypeDLNA}
	cast := devices.Device{Name: "Cast", Addr: "http://192.0.2.4:8009", Type: devices.DeviceTypeChromecast}
	airplay := devices.Device{Name: "iMac", Addr: "http://192.0.2.5:7000", Type: devices.DeviceTypeAirPlay}
	errScan := errors.New("network down")

	type round struct {
		found []devices.Device
		err   error
	}
	first := round{found: []devices.Device{cast, attic, pi, tv, airplay}}
	tt := []struct {
		name    string
		off     string // host:port that no longer accepts connections
		rounds  []round
		want    []devices.Device
		wantErr error
	}{
		{name: "stays in its place", rounds: []round{first, {found: []devices.Device{cast, attic, tv, airplay}}}, want: first.found},
		{name: "stays over several misses", rounds: []round{first, {found: []devices.Device{cast, attic, tv}}, {found: []devices.Device{cast, attic, tv}}}, want: []devices.Device{cast, attic, pi, tv}},
		{name: "stays when nothing answers", rounds: []round{{found: []devices.Device{pi}}, {err: devices.ErrNoDeviceAvailable}}, want: []devices.Device{pi}},
		{name: "stays after a failed scan", rounds: []round{{found: []devices.Device{pi}}, {err: errScan}, {err: devices.ErrNoDeviceAvailable}}, want: []devices.Device{pi}},
		{name: "leaves when switched off", off: "192.0.2.2:49152", rounds: []round{first, {found: []devices.Device{cast, attic, tv, airplay}}}, want: []devices.Device{cast, attic, tv, airplay}},
		{name: "last one leaves when switched off", off: "192.0.2.2:49152", rounds: []round{{found: []devices.Device{pi}}, {err: devices.ErrNoDeviceAvailable}}, wantErr: devices.ErrNoDeviceAvailable},
		{name: "restarted device is listed once", rounds: []round{first, {found: []devices.Device{cast, attic, restartedPi, tv, airplay}}}, want: []devices.Device{cast, attic, restartedPi, tv, airplay}},
		{name: "Chromecast and AirPlay follow their caches", rounds: []round{first, {found: []devices.Device{attic, pi, tv}}}, want: []devices.Device{attic, pi, tv}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var next round
			scan := retainReachable(func(context.Context, int) ([]devices.Device, error) { return next.found, next.err },
				func(hostPort string) bool { return hostPort != tc.off })
			var got []devices.Device
			var err error
			for _, next = range tc.rounds {
				got, err = scan(t.Context(), 1)
			}
			if !errors.Is(err, tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Fatalf("scan = %v, %v; want %v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
