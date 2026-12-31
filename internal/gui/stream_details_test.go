//go:build !(android || ios)

package gui

import (
	"testing"

	"github.com/alexballas/refyne/v2/test"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/utils"
)

func TestStreamDetailsFollowTheCast(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	server := httphandlers.NewServer("127.0.0.1:0")
	server.AddHandler("/movie.mkv", nil, &utils.TranscodeOptions{}, "movie.mkv")
	s := &FyneScreen{
		httpserver: server, castingMediaType: "video/mp4", State: "Playing", playingMediaPath: "missing.mkv",
		activeDevice: devType{name: "TV", addr: "http://tv", deviceType: devices.DeviceTypeChromecast},
	}
	var probe streamDetailsProbe
	check := func(want string) {
		t.Helper()
		if got := s.streamDetailsMarkup(t.Context(), &probe); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	check("# Original\nvideo/mp4\n# Sent, converted by FFmpeg")

	// The next item needs no conversion; the same cast session goes on.
	server.RemoveHandler("/movie.mkv")
	server.AddHandler("/next.mp4", nil, nil, "next.mp4")
	s.playingMediaPath = "next.mp4"
	check("# Sent without conversion\nvideo/mp4")

	s.SetMediaType("image/png")
	check("")
}

func TestStreamDetailsHideWhenTheCastStops(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	s := &FyneScreen{State: "Stopped", streamDetails: newStreamDetailsView()}
	stopped := false
	s.streamDetails.stop = func() { stopped = true }
	s.streamDetails.show("# Sent without conversion\nMP4")
	if !s.streamDetails.card.Visible() {
		t.Fatal("card hidden while casting")
	}
	s.refreshStreamDetails()
	if s.streamDetails.card.Visible() || !stopped {
		t.Fatalf("after the cast: visible %v, watcher stopped %v", s.streamDetails.card.Visible(), stopped)
	}
}

func TestStreamDetailsMarkup(t *testing.T) {
	source := &utils.MediaStreams{
		FormatNames: []string{"matroska", "webm"},
		Video:       &utils.VideoStream{Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, FPS: 24000.0 / 1001, ColorTransfer: "smpte2084"},
		Audio:       []utils.AudioStream{{Codec: "aac", Channels: 2, SampleRate: 44100}, {Codec: "ac3", Channels: 6, SampleRate: 48000, Default: true}},
	}
	const video = "MKV/WebM\nHEVC (H.265) Main 10 · 3840×2160 · 23.98 fps · HDR (PQ)\n"
	tt := []struct {
		name    string
		details streamDetails
		want    string
	}{
		{"direct", streamDetails{source: source}, "# Sent without conversion\n" + video + "Dolby Digital (AC-3) · 5.1 · 48 kHz"},
		{"direct without ffprobe", streamDetails{mediaType: "video/mp4"}, "# Sent without conversion\nvideo/mp4"},
		{"conversion still starting", streamDetails{mediaType: "video/mp4", converted: true}, "# Original\nvideo/mp4\n# Sent, converted by FFmpeg"},
		{
			"converted with another audio track",
			streamDetails{source: source, converted: true, sent: utils.TranscodeInfo{
				Input: utils.MediaStreams{Audio: source.Audio[:1]},
				Output: utils.MediaStreams{
					FormatNames: []string{"mpegts"},
					Video:       &utils.VideoStream{Codec: "h264", Width: 1920, Height: 1080},
					Audio:       []utils.AudioStream{{Codec: "aac", Channels: 2, SampleRate: 48000}},
				},
				Encoder: "libx264", Bitrate: 8123, Speed: 2.31,
			}},
			"# Original\n" + video + "AAC · stereo · 44.1 kHz\n" +
				"# Sent, converted by FFmpeg\nMPEG-TS\nH.264 · 1920×1080\nAAC · stereo · 48 kHz\nlibx264 · 8.1 Mb/s · speed 2.3×",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.details.markup(); got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
