package httphandlers

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

// airplayRemoveWait bounds how long removal waits for in-flight reads to
// release their files, so callers can delete HLS work dirs (Windows).
const airplayRemoveWait = 2 * time.Second

// eventStartTag makes Apple players start EVENT playlists at the beginning
// instead of near the live edge.
const eventStartTag = "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES"

// receiverRoute is a removable AirPlay media file or HLS directory, or a
// Chromecast HLS job.
type receiverRoute struct {
	mimeType string // media: explicit MIME, "" = by extension
	prefix   string // HLS: URL prefix
	dir      string // HLS: work dir
	// hls is the Chromecast HLS job the route owns and serves under
	// prefix, instead of dir.
	hls      *utils.ChromecastHLS
	ctx      context.Context
	cancel   context.CancelFunc
	inflight sync.WaitGroup
}

func newReceiverRoute() *receiverRoute {
	ctx, cancel := context.WithCancel(context.Background())
	return &receiverRoute{ctx: ctx, cancel: cancel}
}

// finish cancels in-flight requests and waits briefly for them to exit.
func (r *receiverRoute) finish() {
	r.cancel()
	done := make(chan struct{})
	go func() {
		r.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(airplayRemoveWait):
	}
}

// AddAirPlayMedia serves media to an AirPlay receiver at path. media is a
// file path, a mediasource logical path, a MediaReaderSeeker or an *os.File.
// Responses always support Range, carry no DLNA headers and never transcode.
// An empty mimeType picks one from the file extension.
func (s *HTTPserver) AddAirPlayMedia(path string, media any, mimeType string) {
	route := newReceiverRoute()
	route.mimeType = mimeType
	s.mu.Lock()
	old := s.handlers[path].airplay
	s.handlers[path] = handler{media: media, airplay: route}
	delete(s.transcodes, path)
	s.mu.Unlock()
	if old != nil {
		old.cancel()
	}
}

// RemoveAirPlayMedia removes an AirPlay media path and cancels its requests.
func (s *HTTPserver) RemoveAirPlayMedia(path string) {
	s.mu.Lock()
	route := s.handlers[path].airplay
	if route != nil {
		delete(s.handlers, path)
	}
	s.mu.Unlock()
	if route != nil {
		route.finish()
	}
}

// AddAirPlayHLS serves files of dir under the URL prefix (e.g. "/airplay/x/").
// Unlike AddHLSHandler it can be replaced and removed.
func (s *HTTPserver) AddAirPlayHLS(prefix, dir string) {
	prefix = normalizeAirPlayPrefix(prefix)
	route := newReceiverRoute()
	route.prefix, route.dir = prefix, dir
	s.mu.Lock()
	if s.prefixRoutes == nil {
		s.prefixRoutes = make(map[string]*receiverRoute)
	}
	old := s.prefixRoutes[prefix]
	s.prefixRoutes[prefix] = route
	s.mu.Unlock()
	if old != nil {
		old.cancel()
	}
}

// RemoveAirPlayHLS unmounts prefix, cancels its requests and waits briefly
// for them to close their files.
func (s *HTTPserver) RemoveAirPlayHLS(prefix string) {
	prefix = normalizeAirPlayPrefix(prefix)
	s.mu.Lock()
	route := s.prefixRoutes[prefix]
	delete(s.prefixRoutes, prefix)
	s.mu.Unlock()
	if route != nil {
		route.finish()
	}
}

func normalizeAirPlayPrefix(prefix string) string {
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix
}

// lookupAirPlayHLS finds the longest HLS prefix for urlPath. s.mu must be held.
func (s *HTTPserver) lookupAirPlayHLS(urlPath string) (*receiverRoute, bool) {
	var best *receiverRoute
	for prefix, route := range s.prefixRoutes {
		if strings.HasPrefix(urlPath, prefix) && (best == nil || len(prefix) > len(best.prefix)) {
			best = route
		}
	}
	return best, best != nil
}

// serveAirPlay serves one request of a route; inflight was added under s.mu.
func serveAirPlay(w http.ResponseWriter, r *http.Request, route *receiverRoute, media any) {
	defer route.inflight.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	r = r.WithContext(ctx)

	// Route removal must also fail writes blocked on a stalled receiver.
	defer context.AfterFunc(route.ctx, cancel)()
	defer FailWritesOnCancel(route.ctx, w)()

	if route.hls != nil {
		ServeChromecastHLS(w, r, route.hls, strings.TrimPrefix(r.URL.Path, route.prefix))
		return
	}
	if route.dir != "" {
		ServeAirPlayHLSFile(w, r, route.dir, strings.TrimPrefix(r.URL.Path, route.prefix))
		return
	}
	serveAirPlayMedia(w, r, media, route.mimeType)
}

// FailWritesOnCancel sets an immediate write deadline once ctx ends, so a
// write blocked on a client that stopped reading returns. Call the returned
// stop before the handler returns.
func FailWritesOnCancel(ctx context.Context, w http.ResponseWriter) (stop func()) {
	var mu sync.Mutex
	done := false
	stopAfter := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
		}
	})
	return func() {
		stopAfter()
		mu.Lock()
		done = true
		mu.Unlock()
	}
}

func allowAirPlayMethod(w http.ResponseWriter, r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	default:
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
}

func serveAirPlayMedia(w http.ResponseWriter, r *http.Request, media any, mimeType string) {
	if !allowAirPlayMethod(w, r) {
		return
	}
	name := path.Base(r.URL.Path)
	setType := func(fallback string) {
		if mimeType == "" {
			mimeType = fallback
		}
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Accept-Ranges", "bytes")
	}

	switch m := media.(type) {
	case string:
		if source, ok := mediasource.Lookup(m); ok {
			reader, err := source.Open(r.Context())
			if err != nil {
				http.Error(w, "media unavailable", http.StatusServiceUnavailable)
				return
			}
			defer reader.Close()
			setType(source.MIME())
			http.ServeContent(w, r, name, time.Time{}, reader)
			return
		}
		f, err := os.Open(m)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		setType(airplayContentType(m))
		http.ServeContent(w, r, name, info.ModTime(), f)
	case *os.File:
		info, err := m.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		setType(airplayContentType(m.Name()))
		// ReadAt keeps concurrent requests on one shared descriptor independent.
		http.ServeContent(w, r, name, info.ModTime(), io.NewSectionReader(m, 0, info.Size()))
	case MediaReaderSeeker:
		reader, err := m()
		if err != nil {
			http.Error(w, "media unavailable", http.StatusServiceUnavailable)
			return
		}
		defer reader.Close()
		setType(airplayContentType(r.URL.Path))
		http.ServeContent(w, r, name, time.Time{}, reader)
	default:
		http.Error(w, "unsupported media", http.StatusInternalServerError)
	}
}

// ServeAirPlayHLSFile serves name from an HLS work dir for AirPlay receivers.
// Playlists are never cached and EVENT playlists start at the beginning.
func ServeAirPlayHLSFile(w http.ResponseWriter, r *http.Request, dir, name string) {
	if !allowAirPlayMethod(w, r) {
		return
	}
	rel, ok := airplayHLSName(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(dir, rel)
	contentType := airplayContentType(rel)

	if strings.EqualFold(filepath.Ext(rel), ".m3u8") {
		// Read fully: FFmpeg rewrites playlists while the receiver polls.
		data, err := os.ReadFile(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		// Zero modtime: no Last-Modified, so no stale 304s.
		http.ServeContent(w, r, path.Base(rel), time.Time{}, bytes.NewReader(injectEventStart(data)))
		return
	}

	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, path.Base(rel), info.ModTime(), f)
}

// airplayHLSName cleans a request name; false for traversal or absolute paths.
func airplayHLSName(name string) (string, bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsRune(name, '\\') {
		return "", false
	}
	rel := filepath.FromSlash(path.Clean(name))
	if !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// injectEventStart adds EXT-X-START to EVENT media playlists lacking one.
func injectEventStart(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	event, start := false, false
	at, header := -1, -1
	for i, line := range lines {
		tag := strings.TrimSpace(line)
		switch {
		case tag == "#EXT-X-PLAYLIST-TYPE:EVENT":
			event = true
		case strings.HasPrefix(tag, "#EXT-X-START:"):
			start = true
		case at < 0 && strings.HasPrefix(tag, "#EXT-X-VERSION:"):
			at = i
		case header < 0 && tag == "#EXTM3U":
			header = i
		}
	}
	if !event || start {
		return data
	}
	if at < 0 {
		at = header
	}
	if at < 0 {
		return data
	}
	tag := eventStartTag
	if strings.HasSuffix(lines[at], "\r") {
		tag += "\r"
	}
	return []byte(strings.Join(slices.Insert(lines, at+1, tag), "\n"))
}

// airplayContentType returns an explicit MIME so receivers never get a
// sniffed or OS-table dependent type.
func airplayContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".m4s":
		return "video/iso.segment"
	case ".mp4":
		return "video/mp4"
	case ".ts":
		return "video/mp2t"
	case ".vtt", ".webvtt":
		return "text/vtt"
	case ".aac":
		return "audio/aac"
	case ".mov":
		return "video/quicktime"
	case ".m4v":
		return "video/x-m4v"
	case ".m4a":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}
