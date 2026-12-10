package airplaymedia

import (
	"testing"

	"go2tv.app/go2tv/v2/airplay"
)

// Mime-only and no-FFmpeg cases; the rest run end to end in TestPrepare.
func TestExternalURLPolicy(t *testing.T) {
	tt := []struct {
		name         string
		url, mime    string
		live, ffmpeg bool
		wantForm     Form
		wantPlay     airplay.MediaType
		wantLive     bool
		wantSeekable bool
		wantProbe    bool
	}{
		{name: "hls by mime streams and never transcodes", url: "https://cdn.example/play", mime: "application/x-mpegURL", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeStreaming, wantSeekable: true},
		{name: "ogg radio without ffmpeg is best effort", url: "http://radio.example/stream.ogg", mime: "audio/ogg; codecs=opus", live: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantLive: true},
		{name: "remote mp4 by mime plays directly", url: "https://media.example/get?id=7", mime: "video/mp4", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSeekable: true},
		{name: "remote mkv without ffmpeg is best effort", url: "https://media.example/movie.mkv",
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSeekable: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got := ExternalURLPolicy(tc.url, tc.mime, tc.live, tc.ffmpeg)
			if got.Form != tc.wantForm || got.PlayType != tc.wantPlay || got.Live != tc.wantLive ||
				got.Seekable != tc.wantSeekable || got.Probe != tc.wantProbe {
				t.Fatalf("ExternalURLPolicy() = form %s play %s live %v seekable %v probe %v; want %s %s %v %v %v",
					got.Form, got.PlayType, got.Live, got.Seekable, got.Probe,
					tc.wantForm, tc.wantPlay, tc.wantLive, tc.wantSeekable, tc.wantProbe)
			}
			if got.Reason == "" {
				t.Fatalf("ExternalURLPolicy() has no reason")
			}
		})
	}
}
