package utils

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Track mapping is covered with real files below; cover art and moov
// placement are not visible in those fixtures.
func TestAudioFileArgs(t *testing.T) {
	args := audioFileArgs("ffmpeg", "in.flac", 0, audioFileAAC, "out.tmp")
	if !slices.Contains(args, "-vn") || argAfter(args, "-movflags") != "+faststart" {
		t.Fatalf("cover art must be dropped and moov placed first: %q", args)
	}
}

func TestTranscodeAudioFileWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	src := t.TempDir()
	ogg := filepath.Join(src, "sine.ogg")
	mka := filepath.Join(src, "two.mka")
	for _, c := range [][]string{
		{"-f", "lavfi", "-i", "sine=f=440:d=1", "-c:a", "libvorbis", ogg},
		// Track 1 lasts 1s, track 2 lasts 2s: duration tells them apart.
		{"-f", "lavfi", "-i", "sine=f=440:d=1", "-f", "lavfi", "-i", "sine=f=880:d=2", "-map", "0", "-map", "1", "-c:a", "libvorbis", mka},
	} {
		cmd := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, c...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("cannot render test audio (libvorbis?): %v: %s", err, out)
		}
	}

	tt := []struct {
		name     string
		input    string
		track    int
		duration float64
	}{
		{name: "ogg vorbis", input: ogg, duration: 1},
		{name: "selected second track", input: mka, track: 2, duration: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "audio.m4a")
			if err := TranscodeAudioFile(t.Context(), ffmpeg, tc.input, tc.track, out); err != nil {
				t.Fatalf("TranscodeAudioFile: %v", err)
			}
			info := probeOutput(t, ffmpeg, out)
			if len(info.Streams) != 1 || info.Streams[0].CodecName != "aac" || info.Streams[0].SampleRate != "48000" {
				t.Fatalf("streams = %+v, want one 48 kHz AAC stream", info.Streams)
			}
			if d := info.duration(t); math.Abs(d-tc.duration) > 0.2 {
				t.Fatalf("duration = %.2f, want %.0f (wrong track?)", d, tc.duration)
			}
			assertOnlyFiles(t, dir, "audio.m4a")
		})
	}
}

// FLAC is copied into MP4, not re-encoded.
func TestRemuxAudioFileWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	src := filepath.Join(t.TempDir(), "song.flac")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=f=440:d=2", "-c:a", "flac", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render flac: %v: %s", err, out)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "audio.m4a")
	if err := RemuxAudioFile(t.Context(), ffmpeg, src, 0, out); err != nil {
		t.Fatalf("RemuxAudioFile: %v", err)
	}
	info := probeOutput(t, ffmpeg, out)
	if len(info.Streams) != 1 || info.Streams[0].CodecName != "flac" || !strings.Contains(info.Format.FormatName, "mp4") {
		t.Fatalf("format %q streams %+v; want one FLAC stream in MP4", info.Format.FormatName, info.Streams)
	}
	if d := info.duration(t); math.Abs(d-2) > 0.1 {
		t.Fatalf("duration = %.2f, want 2", d)
	}
	assertOnlyFiles(t, dir, "audio.m4a")
}

// An MP3 without a Xing header is copied with one, so its duration is
// exact rather than guessed from the bitrate.
func TestRemuxMP3FileWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	src := filepath.Join(t.TempDir(), "song.mp3")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=f=440:d=2", "-c:a", "libmp3lame", "-q:a", "2", "-write_xing", "0", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render mp3: %v: %s", err, out)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "audio.mp3")
	if err := RemuxMP3File(t.Context(), ffmpeg, src, 0, out); err != nil {
		t.Fatalf("RemuxMP3File: %v", err)
	}
	got, err := GetMediaStreamsContext(t.Context(), ffmpeg, out)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(got.Audio) != 1 || got.Audio[0].Codec != "mp3" || got.FormatNames[0] != "mp3" || got.DurationEstimated {
		t.Fatalf("probe = %+v; want one MP3 stream in MP3 with a known duration", got)
	}
	if math.Abs(got.Duration-2) > 0.1 {
		t.Fatalf("duration = %.2f, want 2", got.Duration)
	}
	assertOnlyFiles(t, dir, "audio.mp3")
}

func TestAirPlayLiveAudioNeedsHLS(t *testing.T) {
	tt := []struct {
		mediaType string
		want      bool
	}{
		{"audio/mpeg", false},
		{"audio/aac; charset=binary", false},
		// Unknown types play directly, best effort.
		{"", false},
		{"Audio/Ogg", true},
		{"audio/flac", true},
	}
	for _, tc := range tt {
		t.Run(tc.mediaType, func(t *testing.T) {
			if got := AirPlayLiveAudioNeedsHLS(tc.mediaType); got != tc.want {
				t.Fatalf("AirPlayLiveAudioNeedsHLS(%q) = %v, want %v", tc.mediaType, got, tc.want)
			}
		})
	}
}

// Segment deletion and the output path are covered by the FFmpeg test.
func TestLiveAudioHLSArgs(t *testing.T) {
	// HLS demuxer options apply to the input; % is a template character.
	demuxer := []string{"-allowed_extensions", "ALL", "-f", "hls"}
	args := liveAudioHLSArgs("ffmpeg", "http://127.0.0.1:1/x", demuxer, filepath.FromSlash("/w/100%"))
	if at := slices.Index(args, demuxer[0]); at < 0 || at > slices.Index(args, "-i") || argAfter(args, "-f") != "hls" {
		t.Fatalf("demuxer options must precede -i: %q", args)
	}
	if got, want := argAfter(args, "-hls_segment_filename"), filepath.FromSlash("/w/100%%/seg_%05d.ts"); got != want {
		t.Fatalf("segment template = %q, want %q", got, want)
	}
}

// icyStation serves chunk forever like an Icecast server, with ICY metadata
// when asked, paced faster than real time to keep the test short.
func icyStation(t *testing.T, chunk []byte, title string) *httptest.Server {
	t.Helper()
	const metaint = 4096
	meta := "StreamTitle='" + title + "';"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		block := make([]byte, 1+(len(meta)+15)/16*16)
		block[0] = byte((len(meta) + 15) / 16)
		copy(block[1:], meta)
		icy := r.Header.Get("Icy-MetaData") == "1"
		w.Header().Set("Content-Type", "audio/mpeg")
		if icy {
			w.Header().Set("icy-metaint", "4096")
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		flusher, _ := w.(http.Flusher)
		sent := 0
		for {
			data := chunk
			for len(data) > 0 {
				n := len(data)
				if icy {
					n = min(n, metaint-sent)
				}
				if _, err := w.Write(data[:n]); err != nil {
					return
				}
				data, sent = data[n:], sent+n
				if icy && sent == metaint {
					if _, err := w.Write(block); err != nil {
						return
					}
					block = []byte{0}
					sent = 0
				}
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStartAirPlayLiveAudioHLSWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	// MP3 frames are independent, so repeating 2s makes an endless stream.
	chunk, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=f=440:d=2", "-c:a", "libmp3lame", "-b:a", "64k",
		"-write_xing", "0", "-id3v2_version", "0", "-f", "mp3", "pipe:1").Output()
	if err != nil || len(chunk) == 0 {
		t.Skipf("cannot render test MP3 (libmp3lame?): %v", err)
	}
	station := icyStation(t, chunk, "Test Song")

	var titleOnce sync.Once
	titled := make(chan string, 1)
	onTitle := func(title string) { titleOnce.Do(func() { titled <- title }) }
	dir := filepath.Join(t.TempDir(), "live")
	job, err := StartAirPlayLiveAudioHLS(t.Context(), ffmpeg, RemoteAudio{URL: station.URL + "/stream", OnTitle: onTitle}, dir)
	if err != nil {
		t.Fatalf("StartAirPlayLiveAudioHLS: %v", err)
	}
	defer job.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := job.Ready(ctx); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	master, err := os.ReadFile(filepath.Join(dir, job.Playlist()))
	if err != nil || !strings.Contains(string(master), `CODECS="mp4a.40.2"`) {
		t.Fatalf("master.m3u8 = %q, %v; want AAC-LC CODECS", master, err)
	}
	select {
	case title := <-titled:
		if title != "Test Song" {
			t.Fatalf("ICY title = %q, want Test Song", title)
		}
	case <-ctx.Done():
		t.Fatalf("no ICY title reported")
	}

	// The live window slides: early segments are deleted from disk.
	first := filepath.Join(dir, hlsSegmentPrefix+"00000.ts")
	for {
		if _, err := os.Stat(first); errors.Is(err, os.ErrNotExist) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("first segment never deleted")
		case <-time.After(100 * time.Millisecond):
		}
	}
	playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
	if err != nil || len(playlist.segments) > 6 || playlist.endList {
		t.Fatalf("live playlist = %+v, %v; want at most 6 segments, no ENDLIST", playlist, err)
	}

	if err := job.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !errors.Is(job.Err(), ErrHLSJobClosed) {
		t.Fatalf("Err after Close = %v, want ErrHLSJobClosed", job.Err())
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Close left %s: %v", dir, err)
	}
}

func TestStartAirPlayLiveAudioHLSStationDown(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	station := httptest.NewServer(http.NotFoundHandler())
	defer station.Close()
	dir := filepath.Join(t.TempDir(), "live")
	if _, err := StartAirPlayLiveAudioHLS(t.Context(), ffmpeg, RemoteAudio{URL: station.URL + "/gone"}, dir); err == nil {
		t.Fatalf("StartAirPlayLiveAudioHLS of a missing station succeeded")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed start left %s: %v", dir, err)
	}
}
