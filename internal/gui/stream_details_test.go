//go:build !(android || ios)

package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2/test"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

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
		if got := rowsText(s.streamDetailsContent(t.Context(), &probe).rows); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	check("[warning] Converted by FFmpeg\nSubtitles: none\nContainer: video/mp4\nFFmpeg: converts\nWhy: Transcode is on")

	// The next item needs no conversion; the same cast session goes on.
	server.RemoveHandler("/movie.mkv")
	server.AddHandler("/next.mp4", nil, nil, "next.mp4")
	s.playingMediaPath = "next.mp4"
	check("[success] Direct playback\nSubtitles: none\nContainer: video/mp4\nFFmpeg: not in use")

	// Torrent captions show once the probe finds a text track.
	server.AddHandler("/torrent-subtitles.json", nil, nil, nil)
	probe.source = &utils.MediaStreams{Subtitles: []utils.SubtitleStream{{Bitmap: true}}}
	check("[success] Direct playback\nSubtitles: none\nContainer: video/mp4\nFFmpeg: not in use")
	probe.source.Subtitles[0].Bitmap = false
	check("[success] Direct playback\nSubtitles: separate track\nContainer: video/mp4\nFFmpeg: not in use")

	s.SetMediaType("image/png")
	check("")
}

func TestStreamDetailsHideWhenTheCastStops(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	s := &FyneScreen{State: "Stopped", streamDetails: newStreamDetailsView()}
	stopped := false
	s.streamDetails.stop = func() { stopped = true }
	s.streamDetails.show(streamDetailsContent{rows: []streamDetailsRow{{value: "Direct playback"}}, rate: 1, rates: []float64{0, 1}})
	if !s.streamDetails.card.Visible() {
		t.Fatal("card hidden while casting")
	}
	s.refreshStreamDetails()
	if s.streamDetails.card.Visible() || !stopped {
		t.Fatalf("after the cast: visible %v, watcher stopped %v", s.streamDetails.card.Visible(), stopped)
	}
}

func rowsText(rows []streamDetailsRow) string {
	var lines []string
	for _, row := range rows {
		line := row.value
		if row.mark != "" {
			line = "[" + string(row.mark) + "] " + line
		}
		if row.label != "" {
			line = row.label + ": " + line
		}
		if row.lines != "" {
			line += "\n" + row.lines
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func useNumbers(t *testing.T, tag language.Tag) {
	system := localNumbers
	localNumbers = func() *message.Printer { return message.NewPrinter(tag) }
	t.Cleanup(func() { localNumbers = system })
}

func TestStreamDetailsLocalDecimals(t *testing.T) {
	useNumbers(t, language.Make("es-CL"))
	got := []string{rateName(10.6), sizeName(3_250_000_000), videoName(&utils.VideoStream{Codec: "h264", FPS: 24000.0 / 1001})}
	if want := []string{"10,6 Mb/s", "3,25 GB", "H.264 · 23,98 fps"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStreamDetailsContent(t *testing.T) {
	useNumbers(t, language.English)
	source := &utils.MediaStreams{
		FormatNames: []string{"matroska", "webm"},
		Duration:    5025, Size: 3_250_000_000, BitRate: 5_174_000,
		Subtitles: make([]utils.SubtitleStream, 2),
		Video:     &utils.VideoStream{Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, FPS: 24000.0 / 1001, ColorTransfer: "smpte2084"},
		Audio:     []utils.AudioStream{{Codec: "aac", Channels: 2, SampleRate: 44100}, {Codec: "ac3", Channels: 6, SampleRate: 48000, Default: true}},
	}
	output := utils.MediaStreams{
		FormatNames: []string{"mpegts"},
		Video:       &utils.VideoStream{Codec: "h264", Width: 1920, Height: 1080},
		Audio:       []utils.AudioStream{{Codec: "aac", Channels: 2, SampleRate: 48000}},
	}
	const video = "HEVC (H.265) Main 10 · 3840×2160 · 23.98 fps · HDR (PQ)\n"
	tt := []struct {
		name    string
		details streamDetails
		want    string
	}{
		{
			"direct", streamDetails{source: source, subtitles: nativeSubtitles},
			"[success] Direct playback\nVideo: [success] Original\n" + video + "Audio: [success] Original\nDolby Digital (AC-3) · 5.1 · 48 kHz\n" +
				"Subtitles: 2 in the file; the TV decides whether to show subtitles\nContainer: MKV/WebM\nContent bitrate: 5.2 Mb/s\nFFmpeg: not in use",
		},
		{
			"direct without ffprobe", streamDetails{mediaType: "video/mp4", subtitles: nativeSubtitles},
			"[success] Direct playback\nContainer: video/mp4\nFFmpeg: not in use",
		},
		{
			"conversion still starting", streamDetails{source: &utils.MediaStreams{Audio: source.Audio[:1]}, converted: true},
			"[warning] Converted by FFmpeg\nAudio: \nAAC · stereo · 44.1 kHz\nSubtitles: none\nFFmpeg: converts",
		},
		{
			"converted with another audio track",
			streamDetails{source: source, converted: true, reason: "audio track 1 was chosen", subtitles: "burned into the video (a.srt)", sent: utils.TranscodeInfo{
				Input: utils.MediaStreams{Audio: source.Audio[:1]}, Output: output, Encoder: "h264_nvenc", Bitrate: 8123,
			}},
			"[warning] Converted by FFmpeg\nVideo: [warning] Converted\n" + video + "→ H.264 · 1920×1080\n" +
				"Audio: [warning] Converted\nAAC · stereo · 44.1 kHz\n→ AAC · stereo · 48 kHz\n" +
				"Subtitles: burned into the video (a.srt)\nContainer: MKV/WebM → MPEG-TS\nContent bitrate: 5.2 Mb/s → 8.1 Mb/s\n" +
				"FFmpeg: h264_nvenc (GPU)\nWhy: audio track 1 was chosen",
		},
		{
			"video kept, audio converted",
			streamDetails{converted: true, sent: utils.TranscodeInfo{
				Input: utils.MediaStreams{Video: source.Video, Audio: source.Audio[1:]}, Output: utils.MediaStreams{Video: source.Video, Audio: output.Audio},
			}},
			"[warning] Converted by FFmpeg\nVideo: [success] Original\n" + video + "Audio: [warning] Converted\nDolby Digital (AC-3) · 5.1 · 48 kHz\n→ AAC · stereo · 48 kHz\n" +
				"Subtitles: none\nFFmpeg: converts",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := rowsText(tc.details.content().rows); got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestStreamDetailsMoreLines(t *testing.T) {
	useNumbers(t, language.English)
	d := streamDetails{
		source: &utils.MediaStreams{Duration: 5025, Size: 3_250_000_000}, converted: true,
		sent: utils.TranscodeInfo{Speed: 2.31, Duplicated: 4},
	}
	want := "Duration: 01:23:45\nFile size: 3.25 GB\nConversion speed: 2.3×\nFrames repeated or dropped converting: 4 / 0\nFrames dropped by the device: not reported"
	if got := d.content().more; got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestNetworkRate(t *testing.T) {
	server, next := httphandlers.NewServer("127.0.0.1:0"), httphandlers.NewServer("127.0.0.1:0")
	start := time.Now()
	var rate networkRate
	at := func(server *httphandlers.HTTPserver, second int, sent int64) (float64, []float64) {
		return rate.update(server, sent, start.Add(time.Duration(second)*time.Second))
	}
	if got, _ := at(server, 0, 1_000_000); got >= 0 {
		t.Fatalf("one sample: %v, want unknown", got)
	}
	if got, _ := at(server, 1, 2_000_000); got != 8 {
		t.Fatalf("1 MB in 1 s: %v Mb/s, want 8", got)
	}
	// A device with a full buffer stops reading.
	for second := 2; second <= 5; second++ {
		at(server, second, 2_000_000)
	}
	if got, rates := at(server, 6, 2_000_000); got != 0 || !slices.Equal(rates, []float64{8, 0, 0, 0, 0, 0}) {
		t.Fatalf("idle for the whole window: %v, rates %v", got, rates)
	}
	for second := 7; second <= 90; second++ {
		at(server, second, 2_000_000)
	}
	if _, rates := at(server, 91, 2_000_000); len(rates) != networkChartPoints || slices.Max(rates) != 0 {
		t.Fatalf("after 90 s: %v, want the last %d", rates, networkChartPoints)
	}
	// A seek may start another server, counting from zero.
	if got, _ := at(next, 92, 500_000); got >= 0 {
		t.Fatalf("new server: %v, want unknown", got)
	}
}
