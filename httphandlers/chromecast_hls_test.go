package httphandlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go2tv.app/go2tv/v3/utils"
)

// chromecastHLSTestServer starts an HLS cast of source on a test HTTP
// server and returns the URL of the job's directory.
func chromecastHLSTestServer(t *testing.T, ffmpeg, source string, duration float64) (*HTTPserver, string) {
	t.Helper()
	// Job directories of this cast only.
	cache := t.TempDir()
	for _, env := range []string{"XDG_CACHE_HOME", "HOME", "LocalAppData"} {
		t.Setenv(env, cache)
	}
	server := NewServer("127.0.0.1:0")
	web := httptest.NewServer(server.ServeMediaHandler())
	t.Cleanup(web.Close)
	t.Cleanup(server.StopServer)
	playlist := server.StartChromecastHLS(utils.ChromecastHLSCandidate{
		Media: source, MediaType: "video/x-matroska", Transcode: true, Duration: duration,
	}, &utils.TranscodeOptions{FFmpegPath: ffmpeg}, 0)
	path, ok := strings.CutPrefix(playlist, "http://"+server.GetAddr())
	if !ok || !strings.HasSuffix(path, "/master.m3u8") {
		t.Fatalf("playlist URL = %q", playlist)
	}
	return server, web.URL + strings.TrimSuffix(path, "master.m3u8")
}

// A receiver's view of a cast: playlist first, then init and segments by
// XHR, any of them possibly before FFmpeg wrote it.
func TestChromecastHLSServedToReceiverWithFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	source := filepath.Join(t.TempDir(), "source.mkv")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=40",
		"-f", "lavfi", "-i", "sine=f=440:d=40",
		"-c:v", "mpeg2video", "-c:a", "ac3", source).CombinedOutput(); err != nil {
		t.Skipf("cannot render test media: %v: %s", err, out)
	}
	server, base := chromecastHLSTestServer(t, ffmpeg, source, 40)

	// name, content type, body prefix (at offset 4 for MP4 boxes).
	files := [][3]string{
		{"master.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U"},
		{"stream.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U"},
		{"init.mp4", "video/mp4", "ftyp"},
		{"seg_00000.m4s", "video/mp4", "styp"},
		// A seek far past the encoder, then back: two restarts.
		{"seg_00007.m4s", "video/mp4", "styp"},
		{"seg_00001.m4s", "video/mp4", "styp"},
		{"seg_00002.m4s", "video/mp4", "styp"},
	}
	for _, file := range files {
		resp, err := http.Get(base + file[0])
		if err != nil {
			t.Fatalf("GET %s: %v", file[0], err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, %v: %s", file[0], resp.StatusCode, err, body)
		}
		if got := resp.Header.Get("Content-Type"); got != file[1] {
			t.Fatalf("%s Content-Type = %q, want %q", file[0], got, file[1])
		}
		// Without CORS the receiver's player cannot read the reply.
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("%s Access-Control-Allow-Origin = %q", file[0], got)
		}
		offset := 0
		if file[1] == "video/mp4" {
			offset = 4
		}
		if len(body) < offset+len(file[2]) || string(body[offset:offset+len(file[2])]) != file[2] {
			t.Fatalf("%s does not start with %q", file[0], file[2])
		}
	}

	resp, err := http.Get(base + "seg_00009.m4s")
	if err != nil {
		t.Fatalf("GET past the end: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("segment past the end: status %d, want 404", resp.StatusCode)
	}
	if status := server.TranscodeStatus(""); status.Err != nil {
		t.Fatalf("TranscodeStatus after playback and seeks = %+v", status)
	}

	// Switching to media that needs no transcode keeps the server: the
	// encoder and its output must still go.
	server.StopChromecastHLS()
	leftovers, err := filepath.Glob(filepath.Join(utils.ChromecastHLSWorkRoot(), "*"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("job directories left after StopChromecastHLS: %v", leftovers)
	}
	resp, err = http.Get(base + "stream.m3u8")
	if err != nil {
		t.Fatalf("GET after stop: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("playlist after StopChromecastHLS: status %d, want 404", resp.StatusCode)
	}
}

// An encoder that cannot start must show up where the GUI looks for
// transcode failures, or the cast ends silently.
func TestChromecastHLSFailureReachesTranscodeStatusWithFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	server, base := chromecastHLSTestServer(t, ffmpeg, filepath.Join(t.TempDir(), "missing.mkv"), 600)
	resp, err := http.Get(base + "master.m3u8")
	if err != nil {
		t.Fatalf("GET master: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("master of a failed encoder: status %d, want 502", resp.StatusCode)
	}
	if status := server.TranscodeStatus(""); status.Err == nil {
		t.Fatalf("TranscodeStatus after the failed request = %+v, want the encoder error", status)
	}
	// A DLNA session asks about its own media URL only.
	if status := server.TranscodeStatus("http://host/other.mkv"); status.Err != nil {
		t.Fatalf("TranscodeStatus of another route = %+v", status)
	}
}
