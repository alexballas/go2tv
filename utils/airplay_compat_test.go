package utils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadProbeFixture(t *testing.T, name string) *MediaStreams {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "airplay", "probe", name+".json"))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	streams, err := parseMediaStreams(data)
	if err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	// name.frames.json is the frame probe's output, as probeMediaStreams runs it.
	if streams.Video.mayHideTransfer() {
		if frames, err := os.ReadFile(filepath.Join("testdata", "airplay", "probe", name+".frames.json")); err == nil {
			if streams.Video.ColorTransfer, err = parseFrameTransfer(frames); err != nil {
				t.Fatalf("parse frames fixture %s: %v", name, err)
			}
		}
	}
	return streams
}

func TestAirPlayDecide(t *testing.T) {
	tt := []struct {
		name    string
		fixture string // "" = probe failed
		ext     string // defaults to the fixture extension
		kind    string
		mutate  func(*MediaStreams)
		in      AirPlayDecisionInput
		mode    AirPlayMode
		tag     string
		audio   string
		copyA   bool
		track   int
		burn    bool
		webVTT  bool
		hdr     string
		toneMap bool
		delay   float64
		reason  string
	}{
		{name: "row0 user transcode re-encodes audio too", fixture: "h264_aac.mp4", kind: "video",
			in:   AirPlayDecisionInput{ForceTranscode: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 1},
		{name: "row0 bitmap subtitles burn and keep compatible audio", fixture: "hevc_hvc1_eac3.mp4", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleBitmap},
			mode: AirPlayTranscode, tag: "avc1", audio: "eac3", copyA: true, track: 1, burn: true},
		{name: "row0 burn requested for text subtitles", fixture: "h264_aac.mp4", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleText, Burn: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", copyA: true, track: 1, burn: true},
		{name: "row0 burn without subtitles is ignored", fixture: "h264_aac.mp4", kind: "video",
			in:   AirPlayDecisionInput{Burn: true},
			mode: AirPlayDirect, tag: "avc1", audio: "aac", copyA: true},
		{name: "row4 image becomes still video", ext: "jpg", kind: "image",
			mode: AirPlayStill, tag: "avc1"},
		{name: "row5 mp3 with mjpeg cover plays directly", fixture: "attached_pic.mp3", kind: "audio",
			mode: AirPlayDirect, audio: "mp3", copyA: true},
		{name: "row5 mp3 without seek header remuxes to m4a", fixture: "attached_pic.mp3", kind: "audio",
			mutate: func(s *MediaStreams) { s.DurationEstimated = true },
			mode:   AirPlayAudioFile, audio: "mp3", copyA: true},
		{name: "row5 audio without probe plays directly", ext: "flac", kind: "audio",
			mode: AirPlayDirect},
		{name: "row6 flac in matroska remuxes to m4a", fixture: "flac.mkv", kind: "video",
			mode: AirPlayAudioFile, audio: "flac", copyA: true},
		{name: "row6 flac file remuxes to m4a", fixture: "flac.mkv", ext: "flac", kind: "audio",
			mutate: func(s *MediaStreams) { s.FormatNames = []string{"flac"} },
			mode:   AirPlayAudioFile, audio: "flac", copyA: true},
		{name: "row6 ogg without probe needs conversion", ext: "ogg", kind: "audio",
			mode: AirPlayAudioFile, audio: "aac"},
		{name: "row7 mp4 h264 aac plays directly", fixture: "h264_aac.mp4", kind: "video",
			mode: AirPlayDirect, tag: "avc1", audio: "aac", copyA: true},
		{name: "row7 mp4 hevc hvc1 eac3 plays directly", fixture: "hevc_hvc1_eac3.mp4", kind: "video",
			mode: AirPlayDirect, tag: "hvc1", audio: "eac3", copyA: true},
		{name: "row7 mp4 mp3 audio converts to aac, macos plays it silently", fixture: "h264_aac.mp4", kind: "video",
			mutate: func(s *MediaStreams) { s.Audio[0].Codec = "mp3" },
			mode:   AirPlayRemux, tag: "avc1", audio: "aac", track: 1, reason: "MP3 audio: converting to AAC"},
		{name: "row7 misnamed matroska is not direct", fixture: "mkv_h264_ac3.mkv", ext: "mp4", kind: "video",
			mode: AirPlayRemux, tag: "avc1", audio: "ac3", copyA: true, track: 1, reason: "MKV container"},
		{name: "row8 text subtitle adds webvtt rendition", fixture: "h264_aac.mp4", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleText},
			mode: AirPlayRemux, tag: "avc1", audio: "aac", copyA: true, track: 1, webVTT: true},
		{name: "row9 hev1 retagged as hvc1", fixture: "hevc_hev1.mp4", kind: "video",
			mode: AirPlayRemux, tag: "hvc1", audio: "aac", copyA: true, track: 1, reason: "hev1"},
		{name: "row10 mkv compatible streams remux", fixture: "mkv_h264_ac3.mkv", kind: "video",
			mode: AirPlayRemux, tag: "avc1", audio: "ac3", copyA: true, track: 1, reason: "MKV container: remuxing to HLS"},
		{name: "row10 small ffprobe numeric h264 profile remuxes", fixture: "android_small_h264_aac.mkv", kind: "video",
			mode: AirPlayRemux, tag: "avc1", audio: "aac", copyA: true, track: 1, reason: "MKV container: remuxing to HLS"},
		{name: "row16 android ffprobe hdr10 mkv remuxes keeping HDR", fixture: "android_small_hevc_main10.mkv", kind: "video",
			mode: AirPlayRemux, tag: "hvc1", audio: "ac3", copyA: true, track: 1, hdr: "smpte2084", reason: "MKV container: remuxing to HLS, keeping HDR"},
		{name: "row11 opus becomes aac with hevc copy", fixture: "mkv_hevc_opus.mkv", kind: "video",
			mode: AirPlayRemux, tag: "hvc1", audio: "aac", track: 1},
		{name: "row11 non-default track is mapped and copied", fixture: "h264_aac.mp4", kind: "video",
			mutate: func(s *MediaStreams) {
				s.Audio = append(s.Audio, AudioStream{Index: 2, Codec: "ac3", Channels: 6})
			},
			in:   AirPlayDecisionInput{AudioTrack: 2},
			mode: AirPlayRemux, tag: "avc1", audio: "ac3", copyA: true, track: 2},
		{name: "row11 default-flagged track is the one checked and mapped", fixture: "mkv_h264_dts.mkv", kind: "video",
			mutate: func(s *MediaStreams) {
				s.Audio[0].Default = false
				s.Audio = append(s.Audio, AudioStream{Index: 2, Codec: "aac", Channels: 2, Default: true})
			},
			mode: AirPlayRemux, tag: "avc1", audio: "aac", copyA: true, track: 2},
		{name: "row11 surround dts becomes eac3", fixture: "mkv_h264_dts.mkv", kind: "video",
			mutate: func(s *MediaStreams) { s.Audio[0].Channels = 6 },
			mode:   AirPlayRemux, tag: "avc1", audio: "eac3", track: 1},
		{name: "row12 dolby vision 5 mp4 dvh1 plays directly", fixture: "dv5.mp4", kind: "video",
			mode: AirPlayDirect, tag: "dvh1", audio: "aac", copyA: true},
		{name: "row12 dolby vision 5 in matroska keeps dvh1", fixture: "mkv_hevc_opus.mkv", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.DVProfile = 5 },
			mode:   AirPlayRemux, tag: "dvh1", audio: "aac", track: 1},
		{name: "row13 dolby vision 8 in matroska remuxes as hvc1", fixture: "mkv_hevc_opus.mkv", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.DVProfile = 8 },
			mode:   AirPlayRemux, tag: "hvc1", audio: "aac", track: 1},
		{name: "row14 dolby vision 7 transcodes, tone-mapping its HDR10 base", fixture: "dv7.mkv", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "eac3", track: 1, toneMap: true},
		{name: "row14 dolby vision 7 keeps HDR with an HEVC 10-bit encoder", fixture: "dv7.mkv", kind: "video",
			in:   AirPlayDecisionInput{HDREncoder: true},
			mode: AirPlayTranscode, tag: "hvc1", audio: "eac3", track: 1, hdr: "smpte2084", reason: "keeping HDR"},
		{name: "row16 hdr10 mkv remuxes keeping HDR", fixture: "hdr10.mkv", kind: "video",
			mode: AirPlayRemux, tag: "hvc1", audio: "ac3", copyA: true, track: 1, hdr: "smpte2084", reason: "MKV container: remuxing to HLS, keeping HDR"},
		{name: "row16 hdr10 with text subtitles tone-maps for webvtt", fixture: "hdr10.mkv", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleText, HDREncoder: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "ac3", copyA: true, track: 1, webVTT: true, toneMap: true, reason: "tone-mapping HDR to SDR"},
		{name: "row16 hdr10 user transcode keeps HDR with an HEVC 10-bit encoder", fixture: "hdr10.mkv", kind: "video",
			in:   AirPlayDecisionInput{ForceTranscode: true, HDREncoder: true},
			mode: AirPlayTranscode, tag: "hvc1", audio: "aac", track: 1, hdr: "smpte2084", reason: "Transcoding requested, keeping HDR"},
		{name: "row16 hdr10 user transcode tone-maps without one", fixture: "hdr10.mkv", kind: "video",
			in:   AirPlayDecisionInput{ForceTranscode: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 1, toneMap: true, reason: "Transcoding requested, tone-mapping HDR to SDR"},
		{name: "row16 hdr10 burn-in tone-maps", fixture: "hdr10.mkv", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleText, Burn: true, HDREncoder: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "ac3", copyA: true, track: 1, burn: true, toneMap: true},
		{name: "row16 hdr10 retry forces SDR", fixture: "hdr10.mkv", kind: "video",
			in:   AirPlayDecisionInput{ForceSDR: true, HDREncoder: true},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 1, toneMap: true, reason: "HDR did not start"},
		{name: "row16 hlg mp4 plays directly", fixture: "hevc_hvc1_eac3.mp4", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.ColorTransfer = "arib-std-b67" },
			mode:   AirPlayDirect, tag: "hvc1", audio: "eac3", copyA: true},
		{name: "row16 hlg mp4 retry forces SDR", fixture: "hevc_hvc1_eac3.mp4", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.ColorTransfer = "arib-std-b67" },
			in:     AirPlayDecisionInput{ForceSDR: true},
			mode:   AirPlayTranscode, tag: "avc1", audio: "eac3", track: 1, toneMap: true},
		{name: "row14 vp9 transcodes", fixture: "vp9.webm", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 1},
		{name: "row14 hi10p transcodes", fixture: "hi10p.mp4", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", copyA: true, track: 1},
		{name: "row14 interlaced transcodes", fixture: "interlaced.ts", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", copyA: true, track: 1},
		{name: "row14 above 60fps transcodes", fixture: "h264_aac.mp4", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.FPS = 120 },
			mode:   AirPlayTranscode, tag: "avc1", audio: "aac", copyA: true, track: 1},
		{name: "row14 avi with b-frames transcodes", fixture: "mkv_h264_ac3.mkv", ext: "avi", kind: "video",
			mutate: func(s *MediaStreams) { s.FormatNames = []string{"avi"} },
			mode:   AirPlayTranscode, tag: "avc1", audio: "ac3", copyA: true, track: 1, delay: 0.08, reason: "B-frames in AVI: transcoding"},
		{name: "row14 avi without b-frames remuxes", fixture: "mkv_h264_ac3.mkv", ext: "avi", kind: "video",
			mutate: func(s *MediaStreams) { s.FormatNames, s.Video.ReorderFrames = []string{"avi"}, 0 },
			mode:   AirPlayRemux, tag: "avc1", audio: "ac3", copyA: true, track: 1},
		{name: "row14 vfw mkv with b-frames transcodes", fixture: "mkv_h264_vfw.mkv", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "ac3", copyA: true, track: 1, delay: 0.08, reason: "B-frames in VFW MKV: transcoding"},
		{name: "row14 vfw mkv without b-frames remuxes", fixture: "mkv_h264_vfw.mkv", kind: "video",
			mutate: func(s *MediaStreams) { s.Video.ReorderFrames = 0 },
			mode:   AirPlayRemux, tag: "avc1", audio: "ac3", copyA: true, track: 1},
		{name: "row14 text subtitles survive transcode as webvtt", fixture: "vp9.webm", kind: "video",
			in:   AirPlayDecisionInput{Subtitle: AirPlaySubtitleText},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 1, webVTT: true},
		{name: "row15 unprobed mp4 plays directly", ext: ".MP4", kind: "video",
			mode: AirPlayDirect},
		// Direct play would silently use the default track.
		{name: "row15 unprobed mp4 with a chosen track transcodes", ext: "mp4", kind: "video",
			in:   AirPlayDecisionInput{AudioTrack: 2},
			mode: AirPlayTranscode, tag: "avc1", audio: "aac", track: 2},
		{name: "row15 unprobed avi needs ffmpeg", ext: "avi", kind: "video",
			mode: AirPlayTranscode, tag: "avc1", audio: "aac"},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			in.Kind = tc.kind
			in.Ext = tc.ext
			if tc.fixture != "" {
				in.Streams = loadProbeFixture(t, tc.fixture)
				if in.Ext == "" {
					in.Ext = filepath.Ext(tc.fixture)
				}
			}
			if tc.mutate != nil {
				tc.mutate(in.Streams)
			}
			got := AirPlayDecide(in)
			if got.Mode != tc.mode || got.VideoTag != tc.tag || got.AudioCodec != tc.audio ||
				got.AudioCopy != tc.copyA || got.AudioTrack != tc.track || got.Burn != tc.burn || got.WebVTT != tc.webVTT ||
				got.HDR != tc.hdr || got.ToneMap != tc.toneMap || got.VideoDelay != tc.delay {
				t.Fatalf("AirPlayDecide() = %+v, want mode=%v tag=%q audio=%q copy=%v track=%d burn=%v webvtt=%v hdr=%q tonemap=%v delay=%v",
					got, tc.mode, tc.tag, tc.audio, tc.copyA, tc.track, tc.burn, tc.webVTT, tc.hdr, tc.toneMap, tc.delay)
			}
			if got.Reason == "" || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("Reason = %q, want it to contain %q", got.Reason, tc.reason)
			}
		})
	}
}
