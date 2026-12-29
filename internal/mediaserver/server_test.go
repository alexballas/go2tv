package mediaserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/playback"
)

type readSeekCloser struct{ *bytes.Reader }

func (readSeekCloser) Close() error { return nil }

func byteOpener(data []byte) playback.SourceOpener {
	return func(context.Context) (io.ReadSeekCloser, time.Time, error) {
		return readSeekCloser{bytes.NewReader(data)}, time.Unix(1, 0), nil
	}
}

func mediaRequest(data []byte, extension, mediaType string) playback.ServerRequest {
	return playback.ServerRequest{Media: byteOpener(data), MediaExt: extension, MediaType: mediaType}
}

func startTestServer(t *testing.T, server *Server, request playback.ServerRequest) playback.MediaRoute {
	t.Helper()
	route, err := server.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop(context.Background()) })
	return route
}

func TestListenerFirstActualAddressAndStartupError(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	route := startTestServer(t, server, mediaRequest([]byte("media"), ".mp4", "video/mp4"))
	u, err := url.Parse(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != server.Addr() || strings.HasSuffix(u.Host, ":0") {
		t.Fatalf("route host %q, addr %q", u.Host, server.Addr())
	}
	if strings.Contains(route.URL, "movie") || strings.Contains(route.URL, "private") {
		t.Fatalf("route leaks filename: %q", route.URL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || len(parts[1]) != tokenBytes*2 || len(strings.TrimSuffix(parts[3], ".mp4")) != tokenBytes*2 {
		t.Fatalf("route token shape %q", u.Path)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	blocked := New(Config{ListenAddr: listener.Addr().String()})
	if _, err := blocked.Start(context.Background(), mediaRequest(nil, "", "")); err == nil {
		t.Fatal("expected bind error")
	}
}

func TestTargetAwareRouteLocalBind(t *testing.T) {
	server := New(Config{})
	request := mediaRequest([]byte("media"), ".mp4", "video/mp4")
	request.Target = playback.Device{ID: "renderer", Endpoint: "http://127.0.0.1:1400/desc.xml"}
	route := startTestServer(t, server, request)
	u, err := url.Parse(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, _, err := net.SplitHostPort(u.Host)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("route host = %q err=%v", u.Host, err)
	}
}

// A link-local target needs the interface its zone names to listen, and must
// get a route without that zone.
func TestLinkLocalTargetRoute(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("no interfaces: %v", err)
	}
	for _, iface := range ifaces {
		target := (&net.UDPAddr{IP: net.ParseIP("fe80::1"), Zone: iface.Name, Port: 1400}).String()
		conn, err := net.Dial("udp", target)
		if err != nil {
			continue
		}
		local := conn.LocalAddr().(*net.UDPAddr)
		_ = conn.Close()
		if !local.IP.IsLinkLocalUnicast() {
			continue
		}

		server := New(Config{})
		request := mediaRequest([]byte("media"), ".mp4", "video/mp4")
		request.Target = playback.Device{ID: "renderer", Endpoint: "http://" + strings.Replace(target, "%", "%25", 1) + "/desc.xml"}
		route := startTestServer(t, server, request)
		u, err := url.Parse(route.URL)
		if err != nil {
			t.Fatal(err)
		}
		if u.Hostname() != local.IP.String() {
			t.Fatalf("route host = %q, want %q", u.Hostname(), local.IP)
		}
		return
	}
	t.Skip("no usable link-local IPv6 address")
}

func TestTokenRotationRevocationAndStaleRoutes(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	first := startTestServer(t, server, mediaRequest([]byte("media"), ".mp4", "video/mp4"))
	firstURL, _ := url.Parse(first.URL)
	added, err := server.Add(context.Background(), playback.RouteRequest{ID: "caller-name.vtt", MediaType: "text/vtt", Contents: []byte("WEBVTT")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(added.URL, "caller-name") {
		t.Fatalf("caller ID leaked in route: %q", added.URL)
	}
	if err := server.Remove(context.Background(), added.ID); err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(added.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked status %d", response.StatusCode)
	}
	if err := server.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := server.Start(context.Background(), mediaRequest([]byte("media"), ".mp4", "video/mp4"))
	if err != nil {
		t.Fatal(err)
	}
	secondURL, err := url.Parse(second.URL)
	if err != nil {
		t.Fatal(err)
	}
	if firstURL.Path == secondURL.Path {
		t.Fatal("session route reused")
	}
	stale := *secondURL
	stale.Path = firstURL.Path
	response, err = http.Get(stale.String())
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("stale status %d", response.StatusCode)
	}
}

func TestAddMediaKeepsChromecastListenerAndRevokesPreviousRoute(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	firstRequest := mediaRequest([]byte("first"), ".jpg", "image/jpeg")
	firstRequest.Target.Protocol = "Chromecast"
	first := startTestServer(t, server, firstRequest)
	addr := server.Addr()

	secondRequest := mediaRequest([]byte("second"), ".png", "image/png")
	secondRequest.Target.Protocol = "Chromecast"
	second, err := server.AddMedia(context.Background(), secondRequest)
	if err != nil {
		t.Fatal(err)
	}
	secondURL, _ := url.Parse(second.URL)
	if secondURL.Host != addr {
		t.Fatalf("listener changed: %q != %q", secondURL.Host, addr)
	}
	response, err := http.Get(second.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "second" || response.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("replacement status=%d cors=%q body=%q", response.StatusCode, response.Header.Get("Access-Control-Allow-Origin"), body)
	}
	if err := server.Remove(context.Background(), first.ID); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(first.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("old route status = %d", response.StatusCode)
	}
}

func TestAddMediaRegistersRemovableSubtitleRoute(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	startTestServer(t, server, mediaRequest([]byte("first"), ".mp3", "audio/mpeg"))
	route, err := server.AddMedia(context.Background(), playback.ServerRequest{
		Media: byteOpener([]byte("second")), MediaExt: ".mp4", MediaType: "video/mp4",
		Subtitle: byteOpener([]byte("subtitle")), SubtitleExt: ".srt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if route.SubtitleURL == "" || route.SubtitleID == "" {
		t.Fatalf("subtitle route = %#v", route)
	}
	response, err := http.Get(route.SubtitleURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "subtitle" {
		t.Fatalf("subtitle status=%d body=%q", response.StatusCode, body)
	}
	if err := server.Remove(context.Background(), route.SubtitleID); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(route.SubtitleURL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("removed subtitle status=%d", response.StatusCode)
	}
}

func TestSRTSubtitleRegisteredBeforeReady(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	route := startTestServer(t, server, playback.ServerRequest{
		Media: byteOpener([]byte("media")), MediaExt: ".mp4",
		Subtitle: byteOpener([]byte("subtitle")), SubtitleExt: ".srt", MediaType: "video/mp4",
	})
	if route.SubtitleURL == "" || strings.Contains(route.SubtitleURL, "words") {
		t.Fatalf("subtitle route %q", route.SubtitleURL)
	}
	response, err := http.Get(route.SubtitleURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "subtitle" || response.Header.Get("Content-Type") != "text/srt; charset=utf-8" {
		t.Fatalf("subtitle status=%d type=%q body=%q", response.StatusCode, response.Header.Get("Content-Type"), body)
	}
}

func TestGETHEADMethodRangeAndCallbackCoexist(t *testing.T) {
	payload := []byte("0123456789")
	var callbacks atomic.Int32
	server := New(Config{
		ListenAddr: "127.0.0.1:0",
		Callback: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callbacks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}),
	})
	route := startTestServer(t, server, mediaRequest(payload, ".mp4", "video/mp4"))

	request, _ := http.NewRequest(http.MethodGet, route.URL, nil)
	request.Header.Set("Range", "bytes=2-5")
	request.Header.Set("getcontentFeatures.dlna.org", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusPartialContent || string(body) != "2345" {
		t.Fatalf("range status=%d body=%q", response.StatusCode, body)
	}
	if features := response.Header.Get("contentFeatures.dlna.org"); !strings.Contains(features, "DLNA.ORG_OP=01") {
		t.Fatalf("content features = %q", features)
	}
	if mode := response.Header.Get("transferMode.dlna.org"); mode != "Streaming" {
		t.Fatalf("transfer mode = %q", mode)
	}
	request, _ = http.NewRequest(http.MethodHead, route.URL, nil)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD status=%d length=%d", response.StatusCode, response.ContentLength)
	}
	request, _ = http.NewRequest(http.MethodPost, route.URL, nil)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d", response.StatusCode)
	}
	request, _ = http.NewRequest("NOTIFY", server.CallbackURL(), strings.NewReader("event"))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || callbacks.Load() != 1 {
		t.Fatalf("callback status=%d calls=%d", response.StatusCode, callbacks.Load())
	}
}

func TestAirPlayMediaRouteServesTrueTypeWithoutDLNAHeaders(t *testing.T) {
	tt := []struct {
		name, ext, mediaType string
		transcode            bool
	}{
		{"direct mp4", ".mp4", "video/mp4", false},
		// DLNA would rewrite this type and pipe it through FFmpeg.
		{"produced output is never re-encoded", ".mov", "video/quicktime", true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			server := New(Config{ListenAddr: "127.0.0.1:0", Transcode: func(context.Context, http.ResponseWriter, io.ReadCloser, playback.ServerRequest) error {
				t.Error("AirPlay media routed through the DLNA/Chromecast transcoder")
				return nil
			}})
			request := mediaRequest([]byte("0123456789"), tc.ext, tc.mediaType)
			request.Target, request.Transcode = playback.Device{Protocol: "AirPlay"}, tc.transcode
			route := startTestServer(t, server, request)

			// AVPlayer opens every item with a two-byte probe.
			get, _ := http.NewRequest(http.MethodGet, route.URL, nil)
			get.Header.Set("Range", "bytes=0-1")
			get.Header.Set("getcontentFeatures.dlna.org", "1")
			response, err := http.DefaultClient.Do(get)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != http.StatusPartialContent || string(body) != "01" || response.Header.Get("Content-Range") != "bytes 0-1/10" {
				t.Fatalf("range status=%d body=%q range=%q", response.StatusCode, body, response.Header.Get("Content-Range"))
			}
			if got := response.Header.Get("Content-Type"); got != tc.mediaType {
				t.Fatalf("content type = %q, want %q", got, tc.mediaType)
			}
			for _, header := range []string{"transferMode.dlna.org", "realTimeInfo.dlna.org", "contentFeatures.dlna.org"} {
				if got := response.Header.Get(header); got != "" {
					t.Fatalf("%s = %q on AirPlay route", header, got)
				}
			}
		})
	}
}

func TestAddDirectoryServesAirPlayHLS(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	// A distinctive name: TempDir's "001" can occur in the route's hashes.
	dir := filepath.Join(t.TempDir(), "private-media-dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := server.AddDirectory(context.Background(), dir); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("AddDirectory before Listen = %v, want ErrNotStarted", err)
	}
	playlist := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg_00000.m4s\n"
	for name, data := range map[string]string{"stream.m3u8": playlist, "seg_00000.m4s": "segment-bytes"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.Listen(context.Background(), playback.Device{Protocol: "AirPlay"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop(context.Background()) })
	route, err := server.AddDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(route.URL, "/") || route.ID == "" || strings.Contains(route.URL, filepath.Base(dir)) {
		t.Fatalf("route = %+v", route)
	}
	get := func(name, byteRange string) (*http.Response, string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodGet, route.URL+name, nil)
		if byteRange != "" {
			request.Header.Set("Range", byteRange)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		return response, string(body)
	}

	response, body := get("stream.m3u8", "")
	if response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" ||
		response.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || !strings.Contains(body, "#EXT-X-START:TIME-OFFSET=0") {
		t.Fatalf("playlist status=%d headers=%v body=%q", response.StatusCode, response.Header, body)
	}
	if response.Header.Get("transferMode.dlna.org") != "" {
		t.Fatalf("DLNA header on AirPlay playlist: %v", response.Header)
	}
	response, body = get("seg_00000.m4s", "bytes=0-6")
	if response.StatusCode != http.StatusPartialContent || body != "segment" {
		t.Fatalf("segment status=%d body=%q", response.StatusCode, body)
	}
	if response, _ = get("missing.m4s", ""); response.StatusCode != http.StatusNotFound {
		t.Fatalf("missing segment status=%d", response.StatusCode)
	}

	if err := server.Remove(context.Background(), route.ID); err != nil {
		t.Fatal(err)
	}
	if response, _ = get("stream.m3u8", ""); response.StatusCode != http.StatusNotFound {
		t.Fatalf("removed playlist status=%d", response.StatusCode)
	}
}

func TestImageRouteUsesInteractiveTransferMode(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	startTestServer(t, server, mediaRequest([]byte("media"), ".mp4", "video/mp4"))
	route, err := server.Add(context.Background(), playback.RouteRequest{MediaType: "image/jpeg", Contents: []byte("jpeg")})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, route.URL, nil)
	request.Header.Set("getcontentFeatures.dlna.org", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got := response.Header.Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("content type = %q", got)
	}
	if got := response.Header.Get("transferMode.dlna.org"); got != "Interactive" {
		t.Fatalf("transfer mode = %q, want Interactive", got)
	}
	if got := response.Header.Get("contentFeatures.dlna.org"); got != "DLNA.ORG_OP=01;DLNA.ORG_CI=0" {
		t.Fatalf("content features = %q", got)
	}
}

func TestTranscodedDLNAKeepsPlayableResourceContract(t *testing.T) {
	requests := make(chan playback.ServerRequest, 1)
	server := New(Config{
		ListenAddr: "127.0.0.1:0",
		Transcode: func(_ context.Context, w http.ResponseWriter, _ io.ReadCloser, request playback.ServerRequest) error {
			requests <- request
			_, _ = w.Write([]byte("transcoded"))
			return nil
		},
	})
	request := mediaRequest([]byte("media"), ".mkv", "video/x-matroska")
	request.Transcode = true
	request.Duration = 6176.17
	request.SeekOffset = 12
	request.Target.Protocol = "DLNA"
	route := startTestServer(t, server, request)
	if !strings.HasSuffix(route.URL, ".mkv") {
		t.Fatalf("transcoded route = %q", route.URL)
	}

	httpRequest, _ := http.NewRequest(http.MethodHead, route.URL, nil)
	httpRequest.Header.Set("getcontentFeatures.dlna.org", "1")
	httpRequest.Header.Set("getAvailableSeekRange.dlna.org", "1")
	httpRequest.Header.Set("TimeSeekRange.dlna.org", "npt=01:01:20.500-")
	response, err := http.DefaultClient.Do(httpRequest)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status=%d", response.StatusCode)
	}
	if features := response.Header.Get("contentFeatures.dlna.org"); features != "DLNA.ORG_CI=1" {
		t.Fatalf("content features = %q", features)
	}
	if got := response.Header.Get("Content-Type"); got != "video/mpeg" {
		t.Fatalf("content type = %q", got)
	}
	if features := response.Header.Get("contentFeatures.dlna.org"); strings.Contains(features, "DLNA.ORG_OP") || strings.Contains(features, "DLNA.ORG_FLAGS") {
		t.Fatalf("transcode profile = %q", features)
	}
	if got := response.Header.Get("TimeSeekRange.dlna.org"); got != "" {
		t.Fatalf("unexpected time seek range = %q", got)
	}
	if got := response.Header.Get("availableSeekRange.dlna.org"); got != "" {
		t.Fatalf("unexpected available seek range = %q", got)
	}

	httpRequest, _ = http.NewRequest(http.MethodGet, route.URL, nil)
	response, err = http.DefaultClient.Do(httpRequest)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "transcoded" {
		t.Fatalf("GET status=%d body=%q", response.StatusCode, body)
	}
	if got := <-requests; got.SeekOffset != 12 {
		t.Fatalf("restart transcode seek offset = %d", got.SeekOffset)
	}
}

func TestDLNANonVideoTranscodeMatchesLegacyDirectServing(t *testing.T) {
	var transcodeCalls atomic.Int32
	server := New(Config{
		ListenAddr: "127.0.0.1:0",
		Transcode: func(context.Context, http.ResponseWriter, io.ReadCloser, playback.ServerRequest) error {
			transcodeCalls.Add(1)
			return nil
		},
	})
	request := mediaRequest([]byte("audio"), ".mp3", "audio/mpeg")
	request.Transcode = true
	request.Target.Protocol = "DLNA"
	route := startTestServer(t, server, request)

	response, err := http.Get(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "audio" || transcodeCalls.Load() != 0 {
		t.Fatalf("status=%d body=%q transcode calls=%d", response.StatusCode, body, transcodeCalls.Load())
	}
}

func TestStopDuringTranscodeRepeatedCloseAndDone(t *testing.T) {
	entered := make(chan struct{})
	exited := make(chan struct{})
	server := New(Config{
		ListenAddr: "127.0.0.1:0",
		Transcode: func(ctx context.Context, _ http.ResponseWriter, _ io.ReadCloser, _ playback.ServerRequest) error {
			close(entered)
			<-ctx.Done()
			close(exited)
			return ctx.Err()
		},
	})
	request := mediaRequest([]byte("media"), ".mp4", "video/mp4")
	request.Transcode = true
	route := startTestServer(t, server, request)
	requestDone := make(chan struct{})
	go func() {
		response, err := http.Get(route.URL)
		if err == nil {
			response.Body.Close()
		}
		close(requestDone)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("transcode did not start")
	}
	if err := server.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := server.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("transcode did not stop")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("request goroutine leaked")
	}
	if err, ok := <-server.Done(); !ok || err != nil {
		t.Fatalf("done err=%v ok=%v", err, ok)
	}
}

func TestChromecastTranscodeResponseHeaders(t *testing.T) {
	server := New(Config{
		ListenAddr: "127.0.0.1:0",
		Transcode: func(_ context.Context, w http.ResponseWriter, _ io.ReadCloser, _ playback.ServerRequest) error {
			_, err := w.Write([]byte("transcoded"))
			return err
		},
	})
	request := mediaRequest([]byte("media"), ".mp4", "video/mp4")
	request.Transcode = true
	request.Target.Protocol = "Chromecast"
	route := startTestServer(t, server, request)
	response, err := http.Get(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "transcoded" {
		t.Fatalf("response status=%d body=%q", response.StatusCode, body)
	}
	if got := response.Header.Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("content type = %q", got)
	}
	if got := response.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("CORS = %q", got)
	}
}

func TestChromecastSubtitleRouteSupportsCrossOriginFetch(t *testing.T) {
	subtitle := []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nHello\n")
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	request := mediaRequest([]byte("media"), ".mp4", "video/mp4")
	request.Target.Protocol = "Chromecast"
	request.Subtitle = byteOpener(subtitle)
	request.SubtitleExt = ".vtt"
	route := startTestServer(t, server, request)

	httpRequest, err := http.NewRequest(http.MethodGet, route.SubtitleURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	httpRequest.Header.Set("Origin", "https://www.gstatic.com")
	response, err := http.DefaultClient.Do(httpRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, subtitle) {
		t.Fatalf("subtitle response status=%d body=%q", response.StatusCode, body)
	}
	if got := response.Header.Get("Content-Type"); got != "text/vtt; charset=utf-8" {
		t.Fatalf("subtitle content type = %q", got)
	}
	if got := response.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("subtitle CORS = %q", got)
	}
}

func TestArtworkContentAddressedImmutable(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	startTestServer(t, server, mediaRequest(nil, ".mp4", "video/mp4"))
	one, err := server.AddArtwork(context.Background(), "image/jpeg", []byte("cover"))
	if err != nil {
		t.Fatal(err)
	}
	two, err := server.AddArtwork(context.Background(), "image/jpeg", []byte("cover"))
	if err != nil {
		t.Fatal(err)
	}
	if one.URL != two.URL {
		t.Fatalf("same content routes differ: %q %q", one.URL, two.URL)
	}
	if one.ID == two.ID {
		t.Fatalf("duplicate registrations share ownership ID %q", one.ID)
	}
	response, err := http.Get(one.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got := response.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("cache control %q", got)
	}
	if err := server.Remove(context.Background(), one.ID); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(two.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("shared route status after first removal = %d, want 200", response.StatusCode)
	}
	if err := server.Remove(context.Background(), two.ID); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(two.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("shared route status after final removal = %d, want 404", response.StatusCode)
	}
}

func TestLiveRouteRelaysStationAndStripsMetadata(t *testing.T) {
	block := append([]byte{2}, []byte("StreamTitle='M\xeaka A';")...)
	block = append(block, make([]byte, 33-len(block))...)
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		if r.Header.Get("Icy-MetaData") != "1" {
			t.Error("relay did not request station titles")
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("icy-metaint", "8")
		_, _ = w.Write(append(append([]byte("abcdefgh"), block...), "ijklmnop"...))
	}))
	defer upstream.Close()
	var titles []string
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	route := startTestServer(t, server, playback.ServerRequest{MediaExt: ".mp3", MediaType: "audio/mpeg", Target: playback.Device{Protocol: "DLNA"}, Live: &playback.LiveSource{URL: upstream.URL, OnTitle: func(title string) { titles = append(titles, title) }, Country: "PL"}})

	head, err := http.NewRequest(http.MethodHead, route.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	head.Header.Set("getcontentFeatures.dlna.org", "1")
	response, err := http.DefaultClient.Do(head)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK || upstreamRequests.Load() != 0 {
		t.Fatalf("probe status %d opened %d station connections", response.StatusCode, upstreamRequests.Load())
	}
	if features := response.Header.Get("contentFeatures.dlna.org"); strings.Contains(features, "OP=") || response.Header.Get("transferMode.dlna.org") != "Streaming" {
		t.Fatalf("live stream advertised seeking or non-streaming transfer: %q", features)
	}

	response, err = http.Get(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "abcdefghijklmnop" || response.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("relayed body %q (%s), want station audio without metadata", body, response.Header.Get("Content-Type"))
	}
	if len(titles) != 1 || titles[0] != "Męka A" {
		t.Fatalf("titles = %q", titles)
	}

	request, _ := http.NewRequest(http.MethodGet, route.URL, nil)
	request.Header.Set("Icy-MetaData", "1")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.Header.Get("icy-metaint") == "" {
		t.Fatal("renderer requesting ICY titles got no metadata interval")
	}
}

func TestLiveRouteReportsUnavailableStation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	route := startTestServer(t, server, playback.ServerRequest{MediaType: "audio/mpeg", Live: &playback.LiveSource{URL: upstream.URL, OnTitle: func(string) {}}})
	request, _ := http.NewRequest(http.MethodGet, route.URL, nil)
	request.Header.Set("Icy-MetaData", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadGateway || response.Header.Get("icy-metaint") != "" {
		t.Fatalf("offline station status %d, icy-metaint %q", response.StatusCode, response.Header.Get("icy-metaint"))
	}
}

func TestLiveRouteTranscodesStationWithTitles(t *testing.T) {
	var got playback.ServerRequest
	server := New(Config{ListenAddr: "127.0.0.1:0", Transcode: func(_ context.Context, w http.ResponseWriter, input io.ReadCloser, request playback.ServerRequest) error {
		got = request
		if input != nil {
			t.Error("live transcode received a pre-opened input")
		}
		request.Live.OnTitle("Song C")
		_, err := io.WriteString(w, "aac")
		return err
	}})
	var titles []string
	route := startTestServer(t, server, playback.ServerRequest{MediaExt: ".aac", MediaType: "audio/aac", Transcode: true, Target: playback.Device{Protocol: "DLNA"}, Live: &playback.LiveSource{URL: "http://station.test/live", OnTitle: func(title string) { titles = append(titles, title) }}})
	response, err := http.Get(route.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "aac" || response.Header.Get("Content-Type") != "audio/aac" {
		t.Fatalf("transcoded station = %q (%s)", body, response.Header.Get("Content-Type"))
	}
	if got.Live == nil || got.Live.URL != "http://station.test/live" || len(titles) != 1 || titles[0] != "Song C" {
		t.Fatalf("transcoder request = %+v, titles %q", got, titles)
	}
}

// stalledWriter models a receiver that stopped reading: writes block until
// a write deadline is set, as on a half-open socket.
type stalledWriter struct {
	header   http.Header
	entered  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	deadline chan struct{}
}

func (w *stalledWriter) Header() http.Header { return w.header }
func (w *stalledWriter) WriteHeader(int)     {}
func (w *stalledWriter) Write([]byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.deadline
	return 0, errors.New("write deadline exceeded")
}

func (w *stalledWriter) SetWriteDeadline(time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.deadline:
	default:
		close(w.deadline)
	}
	return nil
}

// Remove must end a segment GET blocked on a stalled receiver, or the open
// segment keeps the remux dir from being deleted (Windows).
func TestRemoveEndsStalledAirPlaySegmentGet(t *testing.T) {
	server := New(Config{ListenAddr: "127.0.0.1:0"})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.m4s"), make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.Listen(context.Background(), playback.Device{Protocol: "AirPlay"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop(context.Background()) })
	route, err := server.AddDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(route.URL)
	if err != nil {
		t.Fatal(err)
	}

	w := &stalledWriter{header: http.Header{}, entered: make(chan struct{}), deadline: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.serveHTTP(w, httptest.NewRequest(http.MethodGet, u.Path+"seg_00000.m4s", nil))
	}()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("segment GET did not start writing")
	}
	if err := server.Remove(context.Background(), route.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled segment GET survived Remove")
	}
}
