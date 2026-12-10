//go:build !android

package main

import (
	"errors"
	"testing"

	"go2tv.app/go2tv/v2/devices"
)

// -pair must fail before contacting anything when the target cannot be an
// AirPlay receiver or when media/list flags would be silently ignored.
func TestCheckPairFlags(t *testing.T) {
	origMedia, origURL, origTarget, origList := *mediaArg, *urlArg, *targetPtr, *listPtr
	t.Cleanup(func() { *mediaArg, *urlArg, *targetPtr, *listPtr = origMedia, origURL, origTarget, origList })
	tt := []struct {
		name, media, url, target string
		list                     bool
		want                     error
	}{
		{name: "no target", want: errPairTarget},
		{name: "DLNA target", target: "http://192.168.1.20:9197/dmr", want: errPairTarget},
		{name: "no port", target: "airplay://192.168.1.40", want: devices.ErrAirPlayTargetPort},
		{name: "with media file", media: "movie.mp4", target: "airplay://192.168.1.40:7000", want: errPairCombi},
		{name: "with media URL", url: "https://example.com/a.mp4", target: "airplay://192.168.1.40:7000", want: errPairCombi},
		{name: "with list", list: true, target: "airplay://192.168.1.40:7000", want: errPairCombi},
		{name: "valid", target: "airplay://192.168.1.40:7000"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			*mediaArg, *urlArg, *targetPtr, *listPtr = tc.media, tc.url, tc.target, tc.list
			if err := checkPairFlags(); !errors.Is(err, tc.want) {
				t.Fatalf("checkPairFlags() = %v, want %v", err, tc.want)
			}
		})
	}
}

// A cast to airplay://host without a port must be refused with a clear error,
// and an airplay:// target on 8009 is still AirPlay, not Chromecast.
func TestAirPlayTarget(t *testing.T) {
	origTarget := *targetPtr
	t.Cleanup(func() { *targetPtr = origTarget })
	tt := []struct {
		name, target string
		want         error
		proto        castProtocol
	}{
		{name: "airplay without port", target: "airplay://192.168.1.40", want: devices.ErrAirPlayTargetPort},
		{name: "airplay", target: "airplay://192.168.1.40:7000", proto: protoAirPlay},
		{name: "airplay on the Chromecast port", target: "airplay://192.168.1.40:8009", proto: protoAirPlay},
		{name: "chromecast", target: "http://192.168.1.30:8009", proto: protoChromecast},
		{name: "dlna", target: "http://192.168.1.20:9197/dmr", proto: protoDLNA},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			*targetPtr = tc.target
			res := &flagResults{}
			err := checkTflag(res)
			if !errors.Is(err, tc.want) {
				t.Fatalf("checkTflag() = %v, want %v", err, tc.want)
			}
			if err == nil && targetProtocol(res.targetURL) != tc.proto {
				t.Fatalf("targetProtocol(%q) = %v, want %v", res.targetURL, targetProtocol(res.targetURL), tc.proto)
			}
		})
	}
}
