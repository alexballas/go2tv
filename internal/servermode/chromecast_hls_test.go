//go:build !(android || ios)

package servermode

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go2tv.app/go2tv/v3/internal/library"
	"go2tv.app/go2tv/v3/internal/mediaserver"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/utils"
)

// Server mode serves a Chromecast video transcode of a seekable source as
// VOD HLS and ends its encoder with the item; anything else, or a job that
// cannot start, keeps the progressive route.
func TestChromecastTranscodeRouteWithFFmpeg(t *testing.T) {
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
	// A library path whose symlink now leads out of the media root.
	root := filepath.Dir(source)
	lib, err := library.Open(library.Config{Roots: []string{root}})
	if err != nil {
		t.Fatalf("library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.mkv")
	if err := os.Link(source, elsewhere); err != nil {
		t.Skipf("cannot hard link test media: %v", err)
	}
	outside := filepath.Join(root, "swapped.mkv")
	if err := os.Symlink(elsewhere, outside); err != nil {
		t.Skipf("cannot symlink: %v", err)
	}
	tt := []struct {
		name    string
		edit    func(*playback.ServerRequest)
		wantHLS bool
	}{
		{name: "seekable video transcode", edit: func(*playback.ServerRequest) {}, wantHLS: true},
		{name: "ineligible transcode", edit: func(r *playback.ServerRequest) { r.Duration = 0 }},
		// Also a seek restarting a session that began progressive.
		{name: "source FFmpeg cannot open itself", edit: func(r *playback.ServerRequest) { r.SourcePath = "" }},
		{name: "other protocol", edit: func(r *playback.ServerRequest) { r.Target.Protocol = "DLNA" }},
		// FFmpeg would open it by name, outside the library's confinement.
		{name: "path outside the media roots", edit: func(r *playback.ServerRequest) { r.SourcePath = outside }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			// Job directories of this cast only.
			cache := t.TempDir()
			for _, env := range []string{"XDG_CACHE_HOME", "HOME", "LocalAppData"} {
				t.Setenv(env, cache)
			}
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"}), ffmpeg: ffmpeg, confine: lib.Contain}
			ctx := context.Background()
			t.Cleanup(func() { _ = server.Stop(ctx) })
			request := playback.ServerRequest{
				Media: fileOpener(source), MediaExt: ".mp4", MediaType: "video/mp4",
				SourcePath: source, SourceType: "video/x-matroska",
				Transcode: true, Duration: 40,
				Target: playback.Device{Protocol: "Chromecast"},
			}
			tc.edit(&request)
			route, err := server.Start(ctx, request)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if route.VODHLS != tc.wantHLS || strings.HasSuffix(route.URL, "/"+utils.ChromecastHLSPlaylist) != tc.wantHLS {
				t.Fatalf("route = %+v, want HLS %v", route, tc.wantHLS)
			}
			jobs := func() []string {
				dirs, err := filepath.Glob(filepath.Join(utils.ChromecastHLSWorkRoot(), "*"))
				if err != nil {
					t.Fatalf("glob: %v", err)
				}
				return dirs
			}
			if !tc.wantHLS {
				if dirs := jobs(); len(dirs) != 0 {
					t.Fatalf("progressive route left job directories: %v", dirs)
				}
				return
			}
			if !route.Seekable || route.MediaType != "application/vnd.apple.mpegurl" {
				t.Fatalf("route = %+v", route)
			}
			base := strings.TrimSuffix(route.URL, utils.ChromecastHLSPlaylist)
			// Playlist, then a seek far past the encoder.
			for _, name := range []string{utils.ChromecastHLSPlaylist, "init.mp4", "seg_00000.m4s", "seg_00007.m4s"} {
				resp, err := http.Get(base + name)
				if err != nil {
					t.Fatalf("GET %s: %v", name, err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
					t.Fatalf("GET %s: status %d, %d bytes, %v", name, resp.StatusCode, len(body), err)
				}
			}
			// The next item replaces the route: the encoder goes with it.
			if err := server.Remove(ctx, route.ID); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if dirs := jobs(); len(dirs) != 0 {
				t.Fatalf("job directories left after Remove: %v", dirs)
			}
			resp, err := http.Get(route.URL)
			if err != nil {
				t.Fatalf("GET after Remove: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("playlist after Remove: status %d, want 404", resp.StatusCode)
			}
		})
	}
}
