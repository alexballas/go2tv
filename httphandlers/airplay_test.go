package httphandlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/internal/mediasource"
)

type airplayTestSource struct{ data []byte }

func (s *airplayTestSource) Open(context.Context) (io.ReadSeekCloser, error) {
	return readSeekNopCloser{bytes.NewReader(s.data)}, nil
}
func (s *airplayTestSource) URL() string  { return "http://127.0.0.1/torrent" }
func (s *airplayTestSource) MIME() string { return "video/x-matroska" }
func (s *airplayTestSource) Size() int64  { return int64(len(s.data)) }

type readSeekNopCloser struct{ io.ReadSeeker }

func (readSeekNopCloser) Close() error { return nil }

func writeAirPlayFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestAirPlayMediaRange(t *testing.T) {
	data := []byte("0123456789")
	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mp4")
	writeAirPlayFile(t, filePath, data)
	shared, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	torrentPath := filepath.Join(dir, "torrent", "movie.mkv")
	t.Cleanup(mediasource.Register(torrentPath, &airplayTestSource{data: data}))

	tt := []struct {
		name     string
		media    any
		mimeType string
		wantType string
	}{
		{name: "file path", media: filePath, wantType: "video/mp4"},
		{name: "shared os.File", media: shared, mimeType: "video/mp4", wantType: "video/mp4"},
		{name: "content reader", media: MediaReaderSeeker(func() (io.ReadSeekCloser, error) {
			return readSeekNopCloser{bytes.NewReader(data)}, nil
		}), mimeType: "video/quicktime", wantType: "video/quicktime"},
		{name: "torrent source", media: torrentPath, wantType: "video/x-matroska"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer("")
			server.AddAirPlayMedia("/media", tc.media, tc.mimeType)
			req := httptest.NewRequest(http.MethodGet, "/media", nil)
			req.Header.Set("Range", "bytes=0-1")
			rec := httptest.NewRecorder()
			server.ServeMediaHandler().ServeHTTP(rec, req)

			if rec.Code != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", rec.Code)
			}
			if got, want := rec.Header().Get("Content-Range"), "bytes 0-1/"+strconv.Itoa(len(data)); got != want {
				t.Fatalf("Content-Range = %q, want %q", got, want)
			}
			if got := rec.Body.String(); got != "01" {
				t.Fatalf("body = %q, want %q", got, "01")
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantType)
			}
			if got := rec.Header().Get("transferMode.dlna.org"); got != "" {
				t.Fatalf("AirPlay response carries DLNA header %q", got)
			}
		})
	}
}

func TestAirPlayMediaHeadMov(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mov")
	writeAirPlayFile(t, path, make([]byte, 1234))
	server := NewServer("")
	server.AddAirPlayMedia("/clip.mov", path, "")

	rec := httptest.NewRecorder()
	server.ServeMediaHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/clip.mov", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "video/quicktime" {
		t.Fatalf("Content-Type = %q, want video/quicktime", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "1234" {
		t.Fatalf("Content-Length = %q, want 1234", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD returned %d body bytes", rec.Body.Len())
	}
}

// AirPlay receivers keep one connection open while probing with another;
// the second must not cancel the first (Chromecast videoMu preemption).
func TestAirPlayMediaConcurrentGets(t *testing.T) {
	data := bytes.Repeat([]byte("airplay-"), 1<<19) // 4 MiB
	path := filepath.Join(t.TempDir(), "movie.mp4")
	writeAirPlayFile(t, path, data)
	server := NewServer("")
	server.AddAirPlayMedia("/movie.mp4", path, "video/mp4")
	ts := httptest.NewServer(server.ServeMediaHandler())
	t.Cleanup(ts.Close)

	first, err := http.Get(ts.URL + "/movie.mp4")
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	defer first.Body.Close()
	head := make([]byte, 1)
	if _, err := io.ReadFull(first.Body, head); err != nil {
		t.Fatalf("first GET read: %v", err)
	}

	second, err := http.Get(ts.URL + "/movie.mp4")
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	secondBody, err := io.ReadAll(second.Body)
	_ = second.Body.Close()
	if err != nil || !bytes.Equal(secondBody, data) {
		t.Fatalf("second GET: %d bytes, err %v", len(secondBody), err)
	}

	rest, err := io.ReadAll(first.Body)
	if err != nil {
		t.Fatalf("first GET was cut off after second GET: %v", err)
	}
	if !bytes.Equal(append(head, rest...), data) {
		t.Fatalf("first GET body: %d bytes, want %d", len(head)+len(rest), len(data))
	}
}

func TestServeAirPlayHLSFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "hls")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeAirPlayFile(t, filepath.Join(root, "secret"), []byte("secret"))

	const (
		event      = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg0.m4s\n"
		eventCRLF  = "#EXTM3U\r\n#EXT-X-VERSION:7\r\n#EXT-X-PLAYLIST-TYPE:EVENT\r\n#EXTINF:4.0,\r\nseg0.m4s\r\n"
		eventStart = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-START:TIME-OFFSET=10\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXTINF:4.0,\nseg0.m4s\n"
		vod        = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:4.0,\nseg0.m4s\n#EXT-X-ENDLIST\n"
		live       = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MEDIA-SEQUENCE:12\n#EXTINF:4.0,\nseg12.m4s\n"
	)
	files := map[string]string{
		"event.m3u8": event, "crlf.m3u8": eventCRLF, "start.m3u8": eventStart,
		"vod.m3u8": vod, "live.m3u8": live, "seg0.m4s": "segment", "sub.vtt": "WEBVTT\n",
	}
	for name, body := range files {
		writeAirPlayFile(t, filepath.Join(dir, name), []byte(body))
	}

	tt := []struct {
		name, file string
		wantCode   int
		wantType   string
		wantBody   string
	}{
		{name: "EVENT gets start", file: "event.m3u8", wantCode: 200, wantType: "application/vnd.apple.mpegurl",
			wantBody: strings.Replace(event, "#EXT-X-VERSION:7\n", "#EXT-X-VERSION:7\n"+eventStartTag+"\n", 1)},
		{name: "EVENT CRLF gets start", file: "crlf.m3u8", wantCode: 200, wantType: "application/vnd.apple.mpegurl",
			wantBody: strings.Replace(eventCRLF, "#EXT-X-VERSION:7\r\n", "#EXT-X-VERSION:7\r\n"+eventStartTag+"\r\n", 1)},
		{name: "EVENT with start untouched", file: "start.m3u8", wantCode: 200, wantType: "application/vnd.apple.mpegurl", wantBody: eventStart},
		{name: "VOD untouched", file: "vod.m3u8", wantCode: 200, wantType: "application/vnd.apple.mpegurl", wantBody: vod},
		{name: "live untouched", file: "live.m3u8", wantCode: 200, wantType: "application/vnd.apple.mpegurl", wantBody: live},
		{name: "fMP4 segment", file: "seg0.m4s", wantCode: 200, wantType: "video/iso.segment", wantBody: "segment"},
		{name: "WebVTT rendition", file: "sub.vtt", wantCode: 200, wantType: "text/vtt", wantBody: "WEBVTT\n"},
		{name: "not written yet", file: "seg1.m4s", wantCode: 404},
		{name: "traversal", file: "../secret", wantCode: 404},
		{name: "absolute", file: filepath.ToSlash(filepath.Join(root, "secret")), wantCode: 404},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ServeAirPlayHLSFile(rec, httptest.NewRequest(http.MethodGet, "/x", nil), dir, tc.file)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantCode != http.StatusOK {
				return
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantType)
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}
			if strings.HasSuffix(tc.file, ".m3u8") {
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Fatalf("playlist Cache-Control = %q, want no-store", got)
				}
				if got := rec.Header().Get("Last-Modified"); got != "" {
					t.Fatalf("playlist has Last-Modified %q", got)
				}
			}
		})
	}
}

func TestRemoveAirPlayHLS(t *testing.T) {
	dir := t.TempDir()
	writeAirPlayFile(t, filepath.Join(dir, "master.m3u8"), []byte("#EXTM3U\n"))
	server := NewServer("")
	server.AddAirPlayHLS("/airplay/abc/", dir)

	get := func() int {
		rec := httptest.NewRecorder()
		server.ServeMediaHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/airplay/abc/master.m3u8", nil))
		return rec.Code
	}
	if code := get(); code != http.StatusOK {
		t.Fatalf("mounted status = %d, want 200", code)
	}
	server.RemoveAirPlayHLS("/airplay/abc/")
	if code := get(); code != http.StatusNotFound {
		t.Fatalf("removed status = %d, want 404", code)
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

func newStalledWriter() *stalledWriter {
	return &stalledWriter{header: http.Header{}, entered: make(chan struct{}), deadline: make(chan struct{})}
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

func TestAirPlayHLSInFlightGetCancelled(t *testing.T) {
	tt := []struct {
		name string
		stop func(*HTTPserver)
	}{
		{name: "StopServer", stop: (*HTTPserver).StopServer},
		{name: "RemoveAirPlayHLS", stop: func(s *HTTPserver) { s.RemoveAirPlayHLS("/airplay/abc/") }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeAirPlayFile(t, filepath.Join(dir, "seg0.m4s"), make([]byte, 64<<10))
			server := NewServer("")
			t.Cleanup(server.StopServer)
			server.AddAirPlayHLS("/airplay/abc/", dir)

			w := newStalledWriter()
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.ServeMediaHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/airplay/abc/seg0.m4s", nil))
			}()
			select {
			case <-w.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("segment GET did not start writing")
			}

			stopped := make(chan struct{})
			go func() { tc.stop(server); close(stopped) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("in-flight segment GET survived")
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("stop did not return")
			}
		})
	}
}
