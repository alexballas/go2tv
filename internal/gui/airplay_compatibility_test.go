//go:build !(android || ios)

package gui

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/utils"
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
		name       string
		streams    *utils.MediaStreams
		speaker    bool
		checks     int
		wantProbes int32
		wantNote   string
	}{
		{name: "unsupported codecs transcode", streams: transcode, checks: 1,
			wantProbes: 1, wantNote: "Will transcode for AirPlay"},
		{name: "a container change remuxes", streams: remux, checks: 1,
			wantProbes: 1, wantNote: "Will remux for AirPlay"},
		{name: "the result is cached per file", streams: remux, checks: 2,
			wantProbes: 1, wantNote: "Will remux for AirPlay"},
		// go2tv decodes speaker audio itself: a remux or transcode note would
		// be wrong.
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
			// A ticked box would re-encode the next file too.
			if s.Transcode || s.TranscodeCheckBox.Checked {
				t.Fatalf("Transcode = %v (box %v), want off", s.Transcode, s.TranscodeCheckBox.Checked)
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

// The check only feeds the note: Cast must not wait for a slow share or torrent.
func TestCastAvailableDuringAirPlayCheck(t *testing.T) {
	s, _ := newMediaCardTestScreen(t)
	s.playbackStatus = newPlaybackStatusLabel("")
	answer := make(chan struct{})
	old := airplayCompatStreams
	t.Cleanup(func() { airplayCompatStreams = old })
	t.Cleanup(func() { close(answer); s.workers.wait() })
	airplayCompatStreams = func(context.Context, string, string) (*utils.MediaStreams, error) {
		<-answer
		return nil, context.Canceled
	}
	s.mediafile = "/media/movie.mkv"
	s.selectedDevice, s.selectedDeviceType = testAirPlayDevice, testAirPlayDevice.deviceType
	s.checkChromecastCompatibility()
	fyne.DoAndWait(func() {})
	fyne.DoAndWait(func() {
		if want := "Checking media compatibility… · Den Mac"; s.playbackStatus.Text != want {
			t.Errorf("status = %q, want %q", s.playbackStatus.Text, want)
		}
		if s.PlayPause.Disabled() {
			t.Error("Cast waits for the check")
		}
	})
}

// The note names what the cast will do with the choices made, not what the
// file alone would need.
func TestAirPlayNoteFollowsChoices(t *testing.T) {
	video := func(transfer string) *utils.VideoStream {
		if transfer == "" {
			return &utils.VideoStream{Codec: "h264", Tag: "avc1", Profile: "High", PixFmt: "yuv420p", Level: 41, BitDepth: 8, Width: 1920, Height: 1080, FPS: 24}
		}
		return &utils.VideoStream{Codec: "hevc", Tag: "hvc1", Profile: "Main 10", PixFmt: "yuv420p10le", ColorTransfer: transfer, BitDepth: 10, Width: 3840, Height: 2160, FPS: 24}
	}
	audio := []utils.AudioStream{{Codec: "aac", Channels: 2, Default: true}, {Codec: "aac", Channels: 2}}
	text, bitmap := utils.SubtitleStream{Codec: "subrip"}, utils.SubtitleStream{Codec: "hdmv_pgs_subtitle", Bitmap: true}
	mkv := func(transfer string, subs ...utils.SubtitleStream) *utils.MediaStreams {
		return &utils.MediaStreams{FormatNames: []string{"matroska", "webm"}, Duration: 60, Video: video(transfer), Audio: audio, Subtitles: subs}
	}
	mp4 := &utils.MediaStreams{FormatNames: []string{"mov", "mp4"}, Duration: 60, Video: video(""), Audio: audio}
	const ready, remux, transcode = "Ready to cast", "Will remux for AirPlay", "Will transcode for AirPlay"

	transcodeOn := func(on bool) func(*FyneScreen, *mediaSelectionCard) {
		return func(s *FyneScreen, _ *mediaSelectionCard) { s.TranscodeCheckBox.SetChecked(on) }
	}
	audioTrack := func(index int) func(*FyneScreen, *mediaSelectionCard) {
		return func(s *FyneScreen, _ *mediaSelectionCard) { s.audioPicker.selectWidget.SetSelectedIndex(index) }
	}
	burn := func(on bool) func(*FyneScreen, *mediaSelectionCard) {
		return func(s *FyneScreen, _ *mediaSelectionCard) { s.burnSubtitlesCheck.SetChecked(on) }
	}
	subtitles := func(mode string) func(*FyneScreen, *mediaSelectionCard) {
		return func(_ *FyneScreen, c *mediaSelectionCard) { c.subtitles.SetSelected(lang.L(mode)) }
	}
	embedded := func(index int) func(*FyneScreen, *mediaSelectionCard) {
		return func(s *FyneScreen, _ *mediaSelectionCard) { s.SelectInternalSubs.SetSelectedIndex(index) }
	}
	type step struct {
		name   string
		choose func(*FyneScreen, *mediaSelectionCard)
		want   string
	}
	tt := []struct {
		name, file string
		streams    *utils.MediaStreams
		want       string
		steps      []step
	}{
		{"Transcode on a file to remux", "movie.mkv", mkv(""), remux, []step{
			{"on", transcodeOn(true), transcode},
			{"off", transcodeOn(false), remux},
		}},
		{"Transcode on a compatible file", "movie.mp4", mp4, ready, []step{
			{"on", transcodeOn(true), transcode},
			{"off", transcodeOn(false), ready},
		}},
		{"another audio track", "movie.mp4", mp4, ready, []step{
			{"second track", audioTrack(1), remux},
			{"default track", audioTrack(0), ready},
		}},
		{"burned subtitles", "movie.mkv", mkv("", text), remux, []step{
			{"burn", burn(true), transcode},
			{"no subtitles", subtitles(subtitleNone), remux},
		}},
		// HDR cannot start with a WebVTT track.
		{"subtitles on HDR", "movie.mkv", mkv("smpte2084", text), transcode, []step{
			{"no subtitles", subtitles(subtitleNone), remux},
		}},
		{"bitmap subtitles", "movie.mkv", mkv("", bitmap), remux, []step{
			{"chosen", embedded(0), transcode},
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, card := newMediaCardTestScreen(t)
			s.playbackStatus = newPlaybackStatusLabel("")
			s.TranscodeCheckBox = widget.NewCheck("", func(on bool) {
				s.Transcode = on
				s.audioTranscodeToggled(on)
			})
			s.ffmpegPath, s.ffmpegCheckPath, s.ffmpegCheckValid = "ffmpeg", "ffmpeg", true
			newChromecastSubtitleSettings(s)
			old := airplayCompatStreams
			t.Cleanup(func() { airplayCompatStreams = old })
			airplayCompatStreams = func(context.Context, string, string) (*utils.MediaStreams, error) { return tc.streams, nil }
			s.mediafile = filepath.Join(t.TempDir(), tc.file)
			s.selectedDevice, s.selectedDeviceType = testAirPlayDevice, testAirPlayDevice.deviceType
			s.audio.media = audioTrackKey(s.mediafile, s.ffmpegPath)
			s.audio.tracks = []utils.AudioTrack{{Number: 1, Default: true}, {Number: 2}}
			s.SelectInternalSubs.Options = make([]string, len(tc.streams.Subtitles))
			for i := range tc.streams.Subtitles {
				s.SelectInternalSubs.Options[i] = fmt.Sprintf("track %d", i+1)
			}
			checkAirPlayCompatibility(s, s.mediafile)
			fyne.DoAndWait(func() {})
			s.workers.wait()
			for _, step := range append([]step{{"selected", func(*FyneScreen, *mediaSelectionCard) { card.refresh() }, tc.want}}, tc.steps...) {
				fyne.DoAndWait(func() { step.choose(s, card) })
				fyne.DoAndWait(func() {
					if want := step.want + " · " + testAirPlayDevice.name; s.playbackStatus.Text != want {
						t.Errorf("%s: status = %q, want %q", step.name, s.playbackStatus.Text, want)
					}
				})
			}
		})
	}
}
