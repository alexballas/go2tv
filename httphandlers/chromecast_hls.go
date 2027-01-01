package httphandlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"go2tv.app/go2tv/v3/utils"
)

// chromecastHLSPrefix roots Chromecast HLS jobs; each gets its own number
// so a receiver never mixes segments of two casts.
const chromecastHLSPrefix = "/cchls/"

// StartChromecastHLS serves an eligible cast (utils.ChromecastHLSEligible)
// as on-demand HLS, encoding from startSeconds right away, and returns the
// playlist URL to LOAD: the receiver reads the duration from it and seeks
// natively. It returns "" for casts that keep the progressive stream,
// including when the job cannot start. The server owns the job: StopServer,
// StopChromecastHLS or the next StartChromecastHLS stops FFmpeg and removes
// its directory.
func (s *HTTPserver) StartChromecastHLS(c utils.ChromecastHLSCandidate, opts *utils.TranscodeOptions, startSeconds int) string {
	if !utils.ChromecastHLSEligible(c) {
		return ""
	}
	input, _ := c.Media.(string)
	job, err := utils.StartChromecastHLS(utils.ChromecastHLSConfig{
		Input: input, Duration: c.Duration, Options: opts, StartSeconds: startSeconds,
	})
	if err != nil {
		// Unwritable cache dir, FFmpeg before 4.4: progressive still works.
		opts.LogError("StartChromecastHLS", "fall back to progressive transcode", err)
		return ""
	}
	route := newReceiverRoute()
	route.hls = job

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		job.Close()
		return ""
	}
	if s.prefixRoutes == nil {
		s.prefixRoutes = make(map[string]*receiverRoute)
	}
	s.chromecastHLSSeq++
	route.prefix = fmt.Sprintf("%s%d/", chromecastHLSPrefix, s.chromecastHLSSeq)
	old := s.takeChromecastHLSLocked()
	s.prefixRoutes[route.prefix] = route
	s.mu.Unlock()
	closeChromecastHLS(old)
	return utils.ListenBaseURL(s.GetAddr()) + route.prefix + utils.ChromecastHLSPlaylist
}

// StopChromecastHLS ends the HLS job of a cast replaced by media that needs
// none, when the server itself keeps running.
func (s *HTTPserver) StopChromecastHLS() {
	s.mu.Lock()
	routes := s.takeChromecastHLSLocked()
	s.mu.Unlock()
	closeChromecastHLS(routes)
}

// takeChromecastHLSLocked unmounts every Chromecast HLS job. s.mu must be held.
func (s *HTTPserver) takeChromecastHLSLocked() []*receiverRoute {
	var routes []*receiverRoute
	for prefix, route := range s.prefixRoutes {
		if route.hls != nil {
			routes = append(routes, route)
			delete(s.prefixRoutes, prefix)
		}
	}
	return routes
}

// closeChromecastHLS stops FFmpeg and removes the segment directories.
func closeChromecastHLS(routes []*receiverRoute) {
	for _, route := range routes {
		route.finish()
		route.hls.Close()
	}
}

// chromecastHLSStatus merges the state of the HLS jobs serving path ("" for
// all) into status, so callers see them like progressive transcodes.
// s.mu must be held.
func (s *HTTPserver) chromecastHLSStatus(path string, status *TranscodeStatus) {
	for prefix, route := range s.prefixRoutes {
		if route.hls == nil || (path != "" && !strings.HasPrefix(path, prefix)) {
			continue
		}
		active, err := route.hls.Status()
		status.Active = status.Active || active
		if err != nil {
			status.Err = err
		}
	}
}

// ServeChromecastHLS serves name (a playlist, init.mp4 or a segment) of an
// HLS job to a receiver. It blocks while FFmpeg encodes a segment.
func ServeChromecastHLS(w http.ResponseWriter, r *http.Request, job *utils.ChromecastHLS, name string) {
	// The receiver fetches playlists and segments with XHR: all need CORS.
	header := w.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	header.Set("Access-Control-Allow-Headers", "Content-Type, Accept-Encoding, Range")
	header.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range")
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead:
	default:
		header.Set("Allow", "GET, HEAD, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	file, data, err := job.Open(r.Context(), name)
	switch {
	case err == nil:
	case r.Context().Err() != nil:
		return
	case errors.Is(err, utils.ErrChromecastHLSNoSegment):
		http.NotFound(w, r)
		return
	case errors.Is(err, utils.ErrChromecastHLSSuperseded), errors.Is(err, utils.ErrChromecastHLSClosed), errors.Is(err, context.Canceled):
		http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
		return
	default:
		http.Error(w, "video transcode unavailable", http.StatusBadGateway)
		return
	}

	contentType := "video/mp4"
	if path.Ext(name) == ".m3u8" {
		contentType = "application/vnd.apple.mpegurl"
	}
	header.Set("Content-Type", contentType)
	if file == "" {
		header.Set("Cache-Control", "no-store")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
		return
	}
	f, err := os.Open(file)
	if err != nil {
		// Evicted between Open and here: the receiver asks again.
		http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, name, time.Time{}, f)
}
