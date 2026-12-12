package devicecolors

import (
	"testing"

	"go2tv.app/go2tv/v2/devices"
)

// Each protocol badge must be tellable apart at a glance, in both themes.
func TestAirPlayPaletteIsDistinct(t *testing.T) {
	tt := []struct {
		name    string
		palette func(string) Palette
	}{
		{"light", LightPalette},
		{"dark", DarkPalette},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			airplay := tc.palette(devices.DeviceTypeAirPlay)
			for _, other := range []string{devices.DeviceTypeDLNA, devices.DeviceTypeChromecast, "unknown"} {
				p := tc.palette(other)
				if p.Fill == airplay.Fill || p.Text == airplay.Text {
					t.Fatalf("AirPlay palette %v matches %s palette %v", airplay, other, p)
				}
			}
		})
	}
}
