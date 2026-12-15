//go:build !(android || ios)

package gui

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/utils"
)

func TestAirPlayCompatibility(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	const path = "/media/movie.mkv"
	h264 := &utils.VideoStream{Codec: "h264", Profile: "High", PixFmt: "yuv420p", Level: 41, BitDepth: 8, Width: 1920, Height: 1080, FPS: 24}
	aac := []utils.AudioStream{{Codec: "aac", Channels: 2, SampleRate: 48000, Default: true}}
	remux := &utils.MediaStreams{FormatNames: []string{"matroska", "webm"}, Duration: 60, Video: h264, Audio: aac}
	transcode := &utils.MediaStreams{FormatNames: []string{"matroska", "webm"}, Duration: 60,
		Video: &utils.VideoStream{Codec: "vp9", PixFmt: "yuv420p", BitDepth: 8, Width: 1920, Height: 1080, FPS: 24},
		Audio: []utils.AudioStream{{Codec: "opus", Channels: 2, SampleRate: 48000, Default: true}}}

	tt := []struct {
		name          string
		streams       *utils.MediaStreams
		speaker       bool
		checks        int
		wantProbes    int32
		wantTranscode bool
		wantNote      string
	}{
		{name: "unsupported codecs tick Transcode", streams: transcode, checks: 1,
			wantProbes: 1, wantTranscode: true, wantNote: "Will transcode for AirPlay"},
		{name: "a remux leaves Transcode alone", streams: remux, checks: 1,
			wantProbes: 1, wantNote: "Will remux for AirPlay"},
		{name: "the result is cached per file", streams: remux, checks: 2,
			wantProbes: 1, wantNote: "Will remux for AirPlay"},
		// go2tv decodes speaker audio itself: a remux or transcode note, or a
		// ticked Transcode, would be wrong.
		{name: "speaker needs no decision", streams: transcode, speaker: true, checks: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			old := airplayCompatStreams
			t.Cleanup(func() { airplayCompatStreams = old })
			airplayCompatStreams = func(context.Context, string, string) (*utils.MediaStreams, error) {
				probes.Add(1)
				return tc.streams, nil
			}
			s := newQueueMediaSelectionTestScreen()
			s.mediafile = path
			s.ffmpegPath = "ffmpeg"
			// Chromecast already checked this file; AirPlay decides on its own.
			s.chromecastCheckedFile = path
			s.selectedDeviceType = devices.DeviceTypeAirPlay
			s.selectedDevice.isAudioOnly = tc.speaker
			s.TranscodeCheckBox = widget.NewCheck("", func(on bool) { s.Transcode = on })

			for range tc.checks {
				checkAirPlayCompatibility(s, path)
				s.workers.wait()
			}

			if got := probes.Load(); got != tc.wantProbes {
				t.Fatalf("probes = %d, want %d", got, tc.wantProbes)
			}
			if s.Transcode != tc.wantTranscode || s.TranscodeCheckBox.Checked != tc.wantTranscode {
				t.Fatalf("Transcode = %v (box %v), want %v", s.Transcode, s.TranscodeCheckBox.Checked, tc.wantTranscode)
			}
			if s.airplayCompatibilityPending() {
				t.Fatal("probe still pending")
			}
			if got := airplayCompatibilityNote(s); got != tc.wantNote {
				t.Fatalf("note = %q, want %q", got, tc.wantNote)
			}
			s.selectedDeviceType = devices.DeviceTypeChromecast
			if got := airplayCompatibilityNote(s); got != "" {
				t.Fatalf("Chromecast note = %q, want none", got)
			}
		})
	}
}
