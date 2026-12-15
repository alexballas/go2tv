//go:build !(android || ios)

package servermode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/internal/airplaymedia"
	"go2tv.app/go2tv/v2/internal/controller"
	"go2tv.app/go2tv/v2/internal/mediaserver"
	"go2tv.app/go2tv/v2/internal/mediasource"
	"go2tv.app/go2tv/v2/internal/playback"
)

func subtitleTestOpener(text string) playback.SourceOpener {
	return func(context.Context) (io.ReadSeekCloser, time.Time, error) {
		return &memoryFile{Reader: *bytes.NewReader([]byte(text))}, time.Time{}, nil
	}
}

func TestTorrentSubtitleRenderingPolicy(t *testing.T) {
	tt := []struct {
		name, protocol                     string
		transcode, fallback, burn, overlay bool
	}{
		{"DLNA transcode burns", "DLNA", true, false, true, false},
		{"DLNA direct", "DLNA", false, false, false, false},
		{"Chromecast receiver", "Chromecast", true, false, false, true},
		{"Chromecast burn", "Chromecast", true, true, true, false},
		{"Chromecast direct ignores burn", "Chromecast", false, true, false, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
			ctx := context.Background()
			t.Cleanup(func() {
				if err := server.Stop(ctx); err != nil {
					t.Error(err)
				}
			})
			request := playback.ServerRequest{Media: subtitleTestOpener("video"), MediaExt: ".mkv", MediaType: "video/x-matroska", Target: playback.Device{Protocol: tc.protocol}, Transcode: tc.transcode, BurnSubtitle: tc.fallback, TorrentSource: &struct{ mediasource.Source }{}}
			if prepared := server.prepareRequest(request); prepared.BurnSubtitle != tc.burn {
				t.Fatalf("burn=%v want %v", prepared.BurnSubtitle, tc.burn)
			}
			route, err := server.Start(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if (route.TorrentSubtitleURL != "") != tc.overlay || route.SubtitleURL != "" {
				t.Fatalf("unexpected duplicate/missing receiver captions: %+v", route)
			}
		})
	}
}

type subtitleSeekCast struct{ load playback.LoadRequest }

func (c *subtitleSeekCast) LoadOnExisting(_ context.Context, load playback.LoadRequest) error {
	c.load = load
	return nil
}
func (*subtitleSeekCast) Seek(context.Context, int) error { return nil }
func (*subtitleSeekCast) Status(context.Context) (playback.CastStatus, error) {
	return playback.CastStatus{}, nil
}

func TestReceiverSubtitlesSurviveRepeatedTranscodedSeeks(t *testing.T) {
	tt := []struct{ name, extension, captions string }{
		{"SRT", ".srt", "1\n00:00:05,000 --> 00:00:10,000\nFirst\n\n2\n00:00:35,000 --> 00:00:40,000\nSecond\n"},
		{"VTT", ".vtt", "WEBVTT\n\n00:00:05.000 --> 00:00:10.000\nFirst\n\n00:00:35.000 --> 00:00:40.000 align:start\nSecond\n"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
			ctx := context.Background()
			t.Cleanup(func() {
				if err := server.Stop(ctx); err != nil {
					t.Error(err)
				}
			})
			request := playback.ServerRequest{Media: subtitleTestOpener("video"), MediaExt: ".mp4", MediaType: "video/mp4", Target: playback.Device{Protocol: "Chromecast"}, Subtitle: subtitleTestOpener(tc.captions), SubtitleExt: tc.extension, Transcode: true}
			route, err := server.Start(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			cast := &subtitleSeekCast{}
			engine := playback.NewSeekEngine(nil, cast, server)
			load := playback.LoadRequest{MediaURL: route.URL, SubtitleURL: route.SubtitleURL}
			for _, offset := range []int{30, 0, 30} {
				if _, err := engine.Seek(ctx, playback.SeekRequest{Protocol: "Chromecast", Transcoded: true, Seconds: offset, Duration: 60, Server: request, Load: load}); err != nil {
					t.Fatal(err)
				}
				if cast.load.Start != 0 || cast.load.SubtitleURL == "" || cast.load.SubtitleURL == load.SubtitleURL {
					t.Fatalf("seek LOAD: %+v", cast.load)
				}
				response, err := http.Get(cast.load.SubtitleURL)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				text := string(data)
				if response.StatusCode != http.StatusOK || !strings.HasPrefix(text, "WEBVTT") || !strings.Contains(text, "Second") {
					t.Fatalf("captions: %d %q", response.StatusCode, text)
				}
				if offset == 30 {
					if strings.Contains(text, "First") || !strings.Contains(text, "00:00:05.000 --> 00:00:10.000") {
						t.Fatalf("shifted captions: %q", text)
					}
				} else if !strings.Contains(text, "First") || !strings.Contains(text, "00:00:35.000 --> 00:00:40.000") {
					t.Fatalf("original captions: %q", text)
				}
				if tc.extension == ".vtt" && !strings.Contains(text, "align:start") {
					t.Fatalf("lost VTT cue settings: %q", text)
				}
			}
		})
	}
}

func TestSubtitleRenderingPolicy(t *testing.T) {
	tt := []struct {
		name, protocol            string
		transcode, fallback, burn bool
	}{
		{"Chromecast receiver", "Chromecast", true, false, false},
		{"Chromecast compatibility", "Chromecast", true, true, true},
		{"Chromecast direct ignores fallback", "Chromecast", false, true, false},
		{"DLNA transcode", "DLNA", true, false, true},
		{"DLNA direct", "DLNA", false, false, false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
			ctx := context.Background()
			t.Cleanup(func() {
				if err := server.Stop(ctx); err != nil {
					t.Error(err)
				}
			})
			request := playback.ServerRequest{Media: subtitleTestOpener("video"), MediaExt: ".mp4", MediaType: "video/mp4", Subtitle: subtitleTestOpener("1\n00:00:01,000 --> 00:00:02,000\nCaption\n"), SubtitleExt: ".srt", Target: playback.Device{Protocol: tc.protocol}, Transcode: tc.transcode, BurnSubtitle: tc.fallback}
			prepared := server.prepareRequest(request)
			if prepared.BurnSubtitle != tc.burn {
				t.Fatalf("burn=%v want %v", prepared.BurnSubtitle, tc.burn)
			}
			route, err := server.Start(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if (route.SubtitleURL == "") != tc.burn {
				t.Fatalf("subtitle route: %+v", route)
			}
			if !tc.burn {
				response, err := http.Get(route.SubtitleURL)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				want := "00:00:01,000"
				if tc.protocol == "Chromecast" {
					want = "00:00:01.000"
				}
				if !strings.Contains(string(data), want) {
					t.Fatalf("captions: %q", data)
				}
			}
		})
	}
}

func TestDirectDLNAVTTSubtitleRouteServesSRT(t *testing.T) {
	server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
	ctx := context.Background()
	t.Cleanup(func() { _ = server.Stop(ctx) })
	request := playback.ServerRequest{
		Media: subtitleTestOpener("video"), MediaExt: ".mp4", MediaType: "video/mp4",
		Subtitle: subtitleTestOpener("WEBVTT\n\n00:00:01.000 --> 00:00:03.000 align:start\nVisible caption\n"), SubtitleExt: ".vtt",
		Target: playback.Device{Protocol: "DLNA"},
	}
	route, err := server.Start(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(route.SubtitleURL, ".srt") {
		t.Fatalf("advertised subtitle URL = %q", route.SubtitleURL)
	}
	response, err := http.Get(route.SubtitleURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/srt") ||
		!strings.Contains(string(data), "00:00:01,000 --> 00:00:03,000") || !strings.Contains(string(data), "Visible caption") || strings.Contains(string(data), "WEBVTT") {
		t.Fatalf("receiver captions: status=%d MIME=%q body=%q", response.StatusCode, response.Header.Get("Content-Type"), data)
	}
}

type fakeAirPlayJob struct {
	dir    string
	subs   bool
	closed atomic.Bool
}

func (j *fakeAirPlayJob) Dir() string               { return j.dir }
func (*fakeAirPlayJob) Playlist() string            { return "master.m3u8" }
func (*fakeAirPlayJob) HDR() bool                   { return false }
func (*fakeAirPlayJob) Ready(context.Context) error { return nil }
func (*fakeAirPlayJob) Done() <-chan struct{}       { return nil }
func (*fakeAirPlayJob) Err() error                  { return nil }
func (*fakeAirPlayJob) Complete() bool              { return false }
func (j *fakeAirPlayJob) Subtitles() bool           { return j.subs }
func (*fakeAirPlayJob) Origin() float64             { return 0 }
func (j *fakeAirPlayJob) Close() error {
	j.closed.Store(true)
	return nil
}

// fakeAirPlayHLS writes what utils.StartAirPlayHLS leaves in the work dir.
func fakeAirPlayHLS(t *testing.T, req airplaymedia.Request, subs bool) *airplaymedia.Prepared {
	t.Helper()
	dir := filepath.Join(req.WorkDir, "go2tv-airplay-item", "hls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nstream.m3u8\n"
	files := map[string]string{"stream.m3u8": "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n"}
	track := -1
	if subs {
		master = "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",URI=\"subs.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1,SUBTITLES=\"subs\"\nstream.m3u8\n"
		files["subs.m3u8"] = "#EXTM3U\nsubs.vtt\n"
		track = 0
	}
	files["master.m3u8"] = master
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Job: &fakeAirPlayJob{dir: dir, subs: subs}, MediaType: "application/vnd.apple.mpegurl", Duration: 90, Seekable: true, SubtitleTrack: track}
}

// useFakeAirPlayPrepare replaces the FFmpeg-backed decision; the last
// request and result are kept for cleanup checks.
func useFakeAirPlayPrepare(t *testing.T, fn func(*testing.T, airplaymedia.Request) (*airplaymedia.Prepared, error)) (last func() (airplaymedia.Request, *airplaymedia.Prepared)) {
	t.Helper()
	var mu sync.Mutex
	var request airplaymedia.Request
	var prepared *airplaymedia.Prepared
	original, originalWorkDir := prepareAirPlayMedia, newAirPlayWorkDir
	root := t.TempDir()
	newAirPlayWorkDir = func() (string, func(), error) {
		dir, err := os.MkdirTemp(root, "item-*")
		return dir, func() { _ = os.RemoveAll(dir) }, err
	}
	prepareAirPlayMedia = func(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		p, err := fn(t, req)
		mu.Lock()
		request, prepared = req, p
		mu.Unlock()
		return p, err
	}
	t.Cleanup(func() { prepareAirPlayMedia, newAirPlayWorkDir = original, originalWorkDir })
	return func() (airplaymedia.Request, *airplaymedia.Prepared) {
		mu.Lock()
		defer mu.Unlock()
		return request, prepared
	}
}

func readAll(t *testing.T, open func() (io.ReadSeekCloser, error)) string {
	t.Helper()
	reader, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func httpGet(t *testing.T, target, byteRange string) (*http.Response, string) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, target, nil)
	if byteRange != "" {
		request.Header.Set("Range", byteRange)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return response, string(data)
}

func TestAirPlayServerRoutesPreparedMedia(t *testing.T) {
	airplayTarget := playback.Device{Protocol: "AirPlay", Endpoint: "http://127.0.0.1:7000"}
	const station = "http://radio.invalid/stream"
	srt := "1\n00:00:01,000 --> 00:00:02,000\nCaption\n"
	tt := []struct {
		name    string
		request playback.ServerRequest
		prepare func(*testing.T, airplaymedia.Request) (*airplaymedia.Prepared, error)
		check   func(*testing.T, playback.MediaRoute)
	}{
		{
			name:    "direct mp4 keeps Range on the source",
			request: playback.ServerRequest{Media: subtitleTestOpener("0123456789"), MediaExt: ".mp4", MediaType: "video/mp4", Target: airplayTarget},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if req.Media != "media.mp4" || readAll(t, req.Open) != "0123456789" || req.ForceTranscode || req.EmbeddedSubtitle != -1 {
					t.Errorf("request = %+v", req)
				}
				return &airplaymedia.Prepared{Form: airplaymedia.FormDirectFile, MediaType: "video/mp4", Duration: 42, Seekable: true, SubtitleTrack: -1}, nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.MediaType != "video/mp4" || route.Duration != 42 || !route.Seekable || route.SubtitleURL != "" {
					t.Fatalf("route = %+v", route)
				}
				response, body := httpGet(t, route.URL, "bytes=0-1")
				if response.StatusCode != http.StatusPartialContent || body != "01" || response.Header.Get("Content-Type") != "video/mp4" || response.Header.Get("transferMode.dlna.org") != "" {
					t.Fatalf("probe status=%d body=%q headers=%v", response.StatusCode, body, response.Header)
				}
			},
		},
		{
			name:    "mkv is served as HLS",
			request: playback.ServerRequest{Media: subtitleTestOpener("mkv"), MediaExt: ".mkv", MediaType: "video/x-matroska", Target: airplayTarget, Transcode: true, SeekOffset: 12, AudioTrack: 2},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if !req.ForceTranscode || req.SeekSeconds != 12 || req.AudioTrack != 2 {
					t.Errorf("request = %+v", req)
				}
				return fakeAirPlayHLS(t, req, false), nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.MediaType != "application/vnd.apple.mpegurl" || !strings.HasSuffix(route.URL, "/master.m3u8") || route.SubtitleURL != "" || route.Duration != 90 {
					t.Fatalf("route = %+v", route)
				}
				response, body := httpGet(t, route.URL, "")
				if response.StatusCode != http.StatusOK || !strings.Contains(body, "stream.m3u8") {
					t.Fatalf("master status=%d headers=%v body=%q", response.StatusCode, response.Header, body)
				}
			},
		},
		{
			name:    "HDR output is reported for an SDR retry",
			request: playback.ServerRequest{Media: subtitleTestOpener("mkv"), MediaExt: ".mkv", MediaType: "video/x-matroska", Target: airplayTarget},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				p := fakeAirPlayHLS(t, req, false)
				p.SDRFallback = true
				return p, nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if !route.HDR {
					t.Fatalf("route = %+v, want HDR", route)
				}
			},
		},
		{
			name:    "SDR retry tone-maps",
			request: playback.ServerRequest{Media: subtitleTestOpener("mkv"), MediaExt: ".mkv", MediaType: "video/x-matroska", Target: airplayTarget, Transcode: true, ForceSDR: true},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if !req.ForceSDR || !req.ForceTranscode {
					t.Errorf("request = %+v", req)
				}
				return fakeAirPlayHLS(t, req, false), nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.HDR {
					t.Fatalf("route = %+v, want SDR", route)
				}
			},
		},
		{
			name:    "external SRT becomes a WebVTT rendition",
			request: playback.ServerRequest{Media: subtitleTestOpener("mp4"), MediaExt: ".mp4", MediaType: "video/mp4", Subtitle: subtitleTestOpener(srt), SubtitleExt: ".SRT", Target: airplayTarget},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				data, err := os.ReadFile(req.SubtitlePath)
				if err != nil || string(data) != srt || filepath.Ext(req.SubtitlePath) != ".srt" || req.BurnSubtitles {
					t.Errorf("subtitle %q: %q %v burn=%v", req.SubtitlePath, data, err, req.BurnSubtitles)
				}
				return fakeAirPlayHLS(t, req, true), nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.SubtitleURL == "" || route.MediaType != "application/vnd.apple.mpegurl" {
					t.Fatalf("route = %+v", route)
				}
				if response, body := httpGet(t, route.SubtitleURL, ""); response.StatusCode != http.StatusOK || !strings.Contains(body, "subs.vtt") {
					t.Fatalf("rendition status=%d body=%q", response.StatusCode, body)
				}
			},
		},
		{
			name:    "burn request survives without transcode",
			request: playback.ServerRequest{Media: subtitleTestOpener("mp4"), MediaExt: ".mp4", MediaType: "video/mp4", Subtitle: subtitleTestOpener(srt), SubtitleExt: ".srt", BurnSubtitle: true, Target: airplayTarget},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if !req.BurnSubtitles || req.SubtitlePath == "" {
					t.Errorf("burn=%v subtitle=%q", req.BurnSubtitles, req.SubtitlePath)
				}
				return fakeAirPlayHLS(t, req, false), nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.SubtitleURL != "" {
					t.Fatalf("burned subtitles also selected as rendition: %+v", route)
				}
			},
		},
		{
			name:    "MP3 radio plays from the station",
			request: playback.ServerRequest{MediaType: "audio/mpeg", Target: airplayTarget, Live: &playback.LiveSource{URL: station}},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if req.Media != station || !req.External || !req.Live || req.Open != nil {
					t.Errorf("request = %+v", req)
				}
				return &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, URL: station, MediaType: "audio/mpeg", Live: true, SubtitleTrack: -1}, nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.URL != station || route.Seekable || route.Duration != 0 || route.MediaType != "audio/mpeg" {
					t.Fatalf("route = %+v", route)
				}
			},
		},
		{
			// go2tv decodes speaker audio: through the relay, ICY titles reach the Web UI.
			name: "speaker radio goes through the title relay",
			request: playback.ServerRequest{MediaType: "audio/ogg", Live: &playback.LiveSource{URL: station},
				Target: playback.Device{Protocol: "AirPlay", Endpoint: "http://127.0.0.1:7000", AudioOnly: true}},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if !req.Speaker || !req.Live {
					t.Errorf("request = %+v, want a live speaker request", req)
				}
				return &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, URL: station, MediaType: "audio/ogg", Live: true, Speaker: true, SubtitleTrack: -1}, nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.URL == station || !strings.HasPrefix(route.URL, "http://127.0.0.1:") || route.Seekable || route.MediaType != "audio/ogg" {
					t.Fatalf("route = %+v, want the server's relay of the station", route)
				}
			},
		},
		{
			name:    "image is served as a still video without a fake duration",
			request: playback.ServerRequest{Media: subtitleTestOpener("jpeg"), MediaExt: ".jpg", MediaType: "image/jpeg", Target: airplayTarget, ImageDuration: 20 * time.Second},
			prepare: func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
				if req.ImageDuration != 20*time.Second {
					t.Errorf("still must outlast auto-skip: ImageDuration = %v", req.ImageDuration)
				}
				still := filepath.Join(req.WorkDir, "still.mp4")
				if err := os.WriteFile(still, []byte("still-video"), 0o600); err != nil {
					t.Fatal(err)
				}
				return &airplaymedia.Prepared{Form: airplaymedia.FormFile, Path: still, MediaType: "video/mp4", Image: true, Duration: 35, SubtitleTrack: -1}, nil
			},
			check: func(t *testing.T, route playback.MediaRoute) {
				if route.Duration != 0 || route.Seekable {
					t.Fatalf("route = %+v", route)
				}
				if response, body := httpGet(t, route.URL, ""); response.StatusCode != http.StatusOK || body != "still-video" || response.Header.Get("Content-Type") != "video/mp4" {
					t.Fatalf("still status=%d body=%q type=%q", response.StatusCode, body, response.Header.Get("Content-Type"))
				}
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			last := useFakeAirPlayPrepare(t, tc.prepare)
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
			ctx := context.Background()
			route, err := server.Start(ctx, tc.request)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, route)
			// Artwork needs the listener even when the receiver fetches a remote URL.
			if _, err := server.Add(ctx, playback.RouteRequest{MediaType: "image/png", Contents: []byte("png")}); err != nil {
				t.Fatalf("artwork route: %v", err)
			}

			request, prepared := last()
			if err := server.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(request.WorkDir); !os.IsNotExist(err) {
				t.Fatalf("work dir survived Stop: %v", err)
			}
			if job, ok := prepared.Job.(*fakeAirPlayJob); ok && !job.closed.Load() {
				t.Fatal("HLS producer survived Stop")
			}
		})
	}
}

func TestAirPlayServerStartFailureCleansUp(t *testing.T) {
	tt := []struct {
		name    string
		err     error
		wantErr error
	}{
		{"FFmpeg missing is unsupported", airplaymedia.ErrFFmpegRequired, playback.ErrUnsupported},
		{"image without FFmpeg is unsupported", airplaymedia.ErrImageNeedsFFmpeg, playback.ErrUnsupported},
		{"unreadable file is not media", airplaymedia.ErrNotMedia, playback.ErrNotMedia},
		{"video for a speaker is audio-only", airplaymedia.ErrSpeakerAudioOnly, controller.ErrAudioOnly},
		{"other failures pass through", context.DeadlineExceeded, context.DeadlineExceeded},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			last := useFakeAirPlayPrepare(t, func(*testing.T, airplaymedia.Request) (*airplaymedia.Prepared, error) {
				return nil, tc.err
			})
			server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
			request := playback.ServerRequest{Media: subtitleTestOpener("mkv"), MediaExt: ".mkv", MediaType: "video/x-matroska", Subtitle: subtitleTestOpener("1\n"), SubtitleExt: ".srt", Target: playback.Device{Protocol: "AirPlay"}}
			if _, err := server.Start(context.Background(), request); !errors.Is(err, tc.wantErr) || !errors.Is(err, tc.err) {
				t.Fatalf("Start error = %v, want %v wrapping %v", err, tc.wantErr, tc.err)
			}
			if server.Addr() != "" {
				t.Fatal("listener left running after a failed start")
			}
			req, _ := last()
			if _, err := os.Stat(req.WorkDir); !os.IsNotExist(err) {
				t.Fatalf("work dir survived failed start: %v", err)
			}
		})
	}
}

type airplaySeekTransport struct{ load playback.LoadRequest }

func (c *airplaySeekTransport) LoadOnExisting(_ context.Context, load playback.LoadRequest) error {
	c.load = load
	return nil
}
func (*airplaySeekTransport) Seek(context.Context, int) error { return nil }
func (*airplaySeekTransport) Status(context.Context) (playback.AirPlayStatus, error) {
	return playback.AirPlayStatus{PlayerState: "PLAYING", SeekableEnd: 10}, nil
}

func TestAirPlaySeekPastProducedRangeRestartsProducer(t *testing.T) {
	last := useFakeAirPlayPrepare(t, func(t *testing.T, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		p := fakeAirPlayHLS(t, req, true)
		if req.SeekSeconds > 0 {
			// Stream copy lands on the keyframe before the target.
			p.Offset = float64(req.SeekSeconds) - 2
		}
		return p, nil
	})
	server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{ListenAddr: "127.0.0.1:0"})}
	ctx := context.Background()
	t.Cleanup(func() { _ = server.Stop(ctx) })
	request := playback.ServerRequest{Media: subtitleTestOpener("mkv"), MediaExt: ".mkv", MediaType: "video/x-matroska", Subtitle: subtitleTestOpener("1\n"), SubtitleExt: ".srt", Target: playback.Device{Protocol: "AirPlay"}}
	route, err := server.Start(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	firstRequest, firstPrepared := last()
	cast := &airplaySeekTransport{}
	engine := playback.NewSeekEngine(nil, nil, server).WithAirPlay(cast)
	load := playback.LoadRequest{MediaURL: route.URL, MediaType: route.MediaType, SubtitleURL: route.SubtitleURL}
	result, err := engine.SeekWithResult(ctx, playback.SeekRequest{Protocol: "AirPlay", Transcoded: true, Seconds: 30, Duration: 90, Server: request, Load: load})
	if err != nil {
		t.Fatal(err)
	}
	secondRequest, _ := last()
	// Positions are offset by the real start, not the requested second.
	if !result.Restarted || secondRequest.SeekSeconds != 30 || result.SeekOffset != 28 {
		t.Fatalf("result = %+v, producer seek = %d", result, secondRequest.SeekSeconds)
	}
	if !firstPrepared.Job.(*fakeAirPlayJob).closed.Load() {
		t.Fatal("old producer kept running after restart")
	}
	if _, err := os.Stat(firstRequest.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("old work dir survived restart: %v", err)
	}
	// The receiver starts at the target inside the keyframe's segment, not
	// a GOP early.
	if cast.load.MediaURL == "" || cast.load.MediaURL == route.URL || cast.load.MediaType != "application/vnd.apple.mpegurl" || cast.load.SubtitleURL == "" || cast.load.Start != 2 {
		t.Fatalf("restart load = %+v", cast.load)
	}
	if response, _ := httpGet(t, cast.load.MediaURL, ""); response.StatusCode != http.StatusOK {
		t.Fatalf("restarted master status=%d", response.StatusCode)
	}
}
