package airplaymedia

import (
	"testing"

	"go2tv.app/go2tv/v2/airplay"
)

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
		{name: "hls by extension streams", url: "https://cdn.example/live/index.m3u8?x=1", live: true, ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeStreaming, wantLive: true},
		{name: "hls by mime streams and never transcodes", url: "https://cdn.example/play", mime: "application/x-mpegURL", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeStreaming, wantSeekable: true},
		{name: "mp3 radio plays directly as live file", url: "http://radio.example:8000/stream", mime: "audio/mpeg", live: true, ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantLive: true},
		{name: "aac radio plays directly as live file", url: "http://radio.example/aac", mime: "audio/aacp", live: true, ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantLive: true},
		{name: "ogg radio relays as live hls", url: "http://radio.example/stream.ogg", mime: "application/ogg", live: true, ffmpeg: true,
			wantForm: FormLiveHLS, wantPlay: airplay.MediaTypeStreaming, wantLive: true},
		{name: "ogg radio without ffmpeg is best effort", url: "http://radio.example/stream.ogg", mime: "audio/ogg; codecs=opus", live: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantLive: true},
		{name: "remote mp4 plays directly", url: "https://media.example/movie.MP4", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSeekable: true},
		{name: "remote mp4 by mime plays directly", url: "https://media.example/get?id=7", mime: "video/mp4", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSeekable: true},
		{name: "remote mkv is probed", url: "https://media.example/movie.mkv", mime: "video/x-matroska", ffmpeg: true,
			wantForm: FormDirectURL, wantPlay: airplay.MediaTypeFile, wantSeekable: true, wantProbe: true},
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
