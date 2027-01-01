package httphandlers

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/radiometadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// HTTPserver - new http.Server instance.
type HTTPserver struct {
	http *http.Server
	Mux  *http.ServeMux
	// Requests own their encoders; shutdown cancels and joins them all.
	active       map[*http.Request]context.CancelFunc
	requests     sync.WaitGroup
	stopping     bool
	rawInput     sync.Mutex
	videoMu      sync.Mutex
	videoCancel  context.CancelFunc
	videoDone    <-chan struct{}
	handlers     map[string]handler
	dirHandlers  map[string]string // Handlers for serving entire directories (e.g. HLS)
	prefixRoutes map[string]*receiverRoute
	// chromecastHLSSeq numbers Chromecast HLS jobs, mounted in prefixRoutes.
	chromecastHLSSeq int
	transcodes       map[string]*transcodeState
	mu               sync.Mutex
	sent             atomic.Int64
}

// handler holds the configuration for a registered media path.
// For DLNA: payload is set, transcode is nil
// For Chromecast with transcoding: transcode is set, payload is nil
// For Chromecast without transcoding: both are nil
type handler struct {
	payload   *soapcalls.TVPayload    // For DLNA (may be nil for Chromecast)
	transcode *utils.TranscodeOptions // For Chromecast transcoding (may be nil)
	media     any
	mediaType string
	static    bool
	state     *transcodeState
	airplay   *receiverRoute // AirPlay: plain Range serving, no DLNA/transcode
}

// Screen interface is used to push message back to the user
// as these are returned by the subscriptions.
type Screen interface {
	EmitMsg(string)
	Fini()
	SetMediaType(string)
}

// We use this type to be able to test
// the serveContent function without the
// need of os.Open in the tests.
type osFileType struct {
	time time.Time
	file io.ReadSeeker
	path string
	// onTitle marks path as a remote station relayed by audio transcoding.
	onTitle func(string)
	country string
}

// AddHandler dynamically adds a new handler. Currently used by the gapless playback logic where we use
// the same server to serve multiple media files.
// For DLNA: pass payload, transcode=nil
// For Chromecast with transcoding: pass payload=nil, transcode options
// For Chromecast without transcoding: pass both as nil
func (s *HTTPserver) AddHandler(path string, payload *soapcalls.TVPayload, transcode *utils.TranscodeOptions, media any) {
	s.mu.Lock()
	state := &transcodeState{}
	s.transcodes[path] = state
	s.handlers[path] = handler{payload: payload, transcode: transcode, media: media, state: state}
	s.mu.Unlock()
}

// SetDLNATranscodeSeek publishes media seek options and receiver captions at
// the same point. HTTP requests snapshot both under the handler lock.
func (s *HTTPserver) SetDLNATranscodeSeek(payload *soapcalls.TVPayload, seconds int, subsPath string, embedded *utils.EmbeddedSubtitle, subtitleRoute string, subtitles any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	payload.SetTranscodeSeek(seconds, subsPath, embedded)
	for path, out := range s.handlers {
		if out.payload == payload {
			out.state = &transcodeState{}
			s.transcodes[path] = out.state
			s.handlers[path] = out
		}
	}
	if subtitleRoute != "" {
		s.handlers[subtitleRoute] = handler{media: subtitles}
		delete(s.transcodes, subtitleRoute)
	}
}

type dlnaTranscodeOptionsKey struct{}

// DLNATranscodeOptionsForRequest returns the seek configuration captured when
// this request selected its handler, including custom media HTTP handlers.
func DLNATranscodeOptionsForRequest(r *http.Request) *utils.TranscodeOptions {
	options, _ := r.Context().Value(dlnaTranscodeOptionsKey{}).(*utils.TranscodeOptions)
	return options
}

// AddStaticHandler adds GET/HEAD static content with explicit MIME and CORS.
// media may be a file path, []byte, or MediaReaderSeeker.
func (s *HTTPserver) AddStaticHandler(path, mediaType string, media any) {
	s.mu.Lock()
	s.handlers[path] = handler{media: media, mediaType: mediaType, static: true}
	delete(s.transcodes, path)
	s.mu.Unlock()
}

// RemoveHandler dynamically removes a handler.
func (s *HTTPserver) RemoveHandler(path string) {
	s.mu.Lock()
	delete(s.handlers, path)
	delete(s.transcodes, path)
	s.mu.Unlock()
}

// AddDirectoryHandler registers a directory to be served under a URL prefix.
// Used for HLS serving where multiple .ts files are requested.
func (s *HTTPserver) AddDirectoryHandler(urlPrefix, fsPath string) {
	s.mu.Lock()
	s.dirHandlers[urlPrefix] = fsPath
	s.mu.Unlock()
}

// RemoveDirectoryHandler removes a directory handler.
func (s *HTTPserver) RemoveDirectoryHandler(urlPrefix string) {
	s.mu.Lock()
	delete(s.dirHandlers, urlPrefix)
	s.mu.Unlock()
}

// GetAddr returns the server's listen address (ip:port).
func (s *HTTPserver) GetAddr() string {
	return s.http.Addr
}

// StartSimpleServerWithTranscode starts HTTP server with optional transcoding.
// Used by Chromecast when media needs transcoding.
// Pass tcOpts=nil for direct streaming (no transcoding).
func (s *HTTPserver) StartSimpleServerWithTranscode(
	serverStarted chan<- error,
	mediaPath string,
	tcOpts *utils.TranscodeOptions,
) {
	// Register media handler
	// Use filepath.Base because r.URL.Path is already URL-decoded by Go's HTTP server
	mediaFilename := "/" + filepath.Base(mediaPath)
	s.AddHandler(mediaFilename, nil, tcOpts, mediaPath)

	s.Mux.HandleFunc("/", s.ServeMediaHandler())

	ln, err := utils.ListenReserved(s.http.Addr)
	if err != nil {
		serverStarted <- fmt.Errorf("server listen error: %w", err)
		return
	}

	serverStarted <- nil
	_ = s.http.Serve(ln)
}

// StartServing starts the HTTP server after handlers have been added via AddHandler.
// Used by mobile Chromecast which adds handlers separately with io.ReadCloser media.
func (s *HTTPserver) StartServing(serverStarted chan<- error) {
	s.Mux.HandleFunc("/", s.ServeMediaHandler())

	ln, err := utils.ListenReserved(s.http.Addr)
	if err != nil {
		serverStarted <- fmt.Errorf("server listen error: %w", err)
		return
	}

	serverStarted <- nil
	_ = s.http.Serve(ln)
}

// StartServer will start a HTTP server to serve the selected media files and
// also handle the subscriptions requests from the DMR devices.
func (s *HTTPserver) StartServer(serverStarted chan<- error, media, subtitles any,
	tvpayload *soapcalls.TVPayload, screen Screen,
) {
	if !tvpayload.Transcode {
		preparedURL, preparedSubtitles, err := PrepareDLNASubtitles(tvpayload.Context(), tvpayload.SubtitlesURL, subtitles, tvpayload.FFmpegPath)
		if err != nil {
			serverStarted <- err
			return
		}
		tvpayload.SubtitlesURL, subtitles = preparedURL, preparedSubtitles
		if tvpayload.HideEmbeddedSubtitles {
			if noSubsURL, noSubs, ok := DLNANoSubtitles(tvpayload.MediaURL, tvpayload.SubtitlesURL, tvpayload.MediaType); ok {
				tvpayload.SubtitlesURL, subtitles = noSubsURL, noSubs
			}
		}
	}

	mURL, err := url.Parse(tvpayload.MediaURL)
	if err != nil {
		serverStarted <- fmt.Errorf("failed to parse MediaURL: %w", err)
		return
	}

	sURL, err := url.Parse(tvpayload.SubtitlesURL)
	if err != nil {
		serverStarted <- fmt.Errorf("failed to parse SubtitlesURL: %w", err)
		return
	}

	// Dynamically add handlers to better support gapless playback where we're
	// required to serve new files with our existing HTTP server.
	s.AddHandler(mURL.Path, tvpayload, nil, media)

	if sURL.Path != "/." && !tvpayload.Transcode {
		s.AddHandler(sURL.Path, nil, nil, subtitles)
	}

	callbackURL, err := url.Parse(tvpayload.CallbackURL)
	if err != nil {
		serverStarted <- fmt.Errorf("failed to parse CallbackURL: %w", err)
		return
	}

	s.Mux.HandleFunc("/", s.ServeMediaHandler())
	s.Mux.HandleFunc(callbackURL.Path, s.callbackHandler(tvpayload, screen))

	ln, err := utils.ListenReserved(s.http.Addr)
	if err != nil {
		serverStarted <- fmt.Errorf("server listen error: %w", err)
		return
	}

	serverStarted <- nil
	_ = s.http.Serve(ln)
}

// ServeMediaHandler is a helper method used to properly handle media and subtitle streaming.
func (s *HTTPserver) ServeMediaHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		r = r.WithContext(ctx)
		request := r
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			cancel()
			http.NotFound(w, r)
			return
		}
		if s.active == nil {
			s.active = make(map[*http.Request]context.CancelFunc)
		}
		s.active[request] = cancel
		s.requests.Add(1)
		s.mu.Unlock()
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.active, request)
			s.mu.Unlock()
			s.requests.Done()
		}()
		// A receiver that stops reading (Wi-Fi drop, power cycle) leaves a
		// half-open socket; cancellation must still fail its pending writes,
		// or the encoder copying into it can never be reaped.
		defer FailWritesOnCancel(ctx, w)()
		w = &sentWriter{ResponseWriter: w, sent: &s.sent}
		requestPathLower := strings.ToLower(r.URL.Path)

		// Add CORS headers for subtitle files (needed for Chromecast)
		if strings.HasSuffix(requestPathLower, ".vtt") || strings.HasSuffix(requestPathLower, ".srt") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

			// Handle OPTIONS preflight request
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusOK)
				return
			}
		}

		s.mu.Lock()
		out, exists := s.handlers[r.URL.Path]
		if !exists {
			out.airplay, exists = s.lookupAirPlayHLS(r.URL.Path)
		}
		if out.airplay != nil {
			out.airplay.inflight.Add(1)
		}
		if !exists {
			// Check for directory handlers
			for prefix, dirPath := range s.dirHandlers {
				if after, ok := strings.CutPrefix(r.URL.Path, prefix); ok {
					// Found a match. Build candidate path and enforce it stays under dirPath.
					relPath := filepath.Clean(strings.TrimPrefix(after, "/"))
					baseAbs, err := filepath.Abs(filepath.Clean(dirPath))
					if err != nil {
						continue
					}

					fullAbs, err := filepath.Abs(filepath.Join(baseAbs, relPath))
					if err != nil {
						continue
					}

					relToBase, err := filepath.Rel(baseAbs, fullAbs)
					if err != nil {
						continue
					}

					if relToBase == ".." ||
						strings.HasPrefix(relToBase, ".."+string(filepath.Separator)) ||
						filepath.IsAbs(relToBase) {
						continue
					}

					out = handler{media: fullAbs}
					exists = true
					break
				}
			}
		}
		var dlnaOpts *utils.TranscodeOptions
		if out.payload != nil {
			dlnaOpts = out.payload.TranscodeOptionsSnapshot()
		}
		if dlnaOpts != nil {
			r = r.WithContext(context.WithValue(r.Context(), dlnaTranscodeOptionsKey{}, dlnaOpts))
		}
		r = r.WithContext(context.WithValue(r.Context(), transcodeServerKey{}, s))
		if out.state != nil {
			r = r.WithContext(context.WithValue(r.Context(), transcodeStateKey{}, out.state))
		}
		s.mu.Unlock()

		if !exists {
			http.Error(w, "not exists", http.StatusNotFound)
			return
		}

		if out.airplay != nil {
			serveAirPlay(w, r, out.airplay, out.media)
			return
		}

		if out.static {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.Header().Set("Content-Type", out.mediaType)
			if etag := artworkETag(r.URL.Path); etag != "" {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				w.Header().Set("ETag", etag)
			}
			switch r.Method {
			case http.MethodOptions:
				w.WriteHeader(http.StatusOK)
				return
			case http.MethodGet, http.MethodHead:
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
		}

		// Explicitly set Content-Type for HLS files.
		// .mov/.m4v/.vtt/.m4a too: OS mime tables differ (Android has none).
		if !out.static {
			switch filepath.Ext(requestPathLower) {
			case ".srt":
				w.Header().Set("Content-Type", "text/srt; charset=utf-8")
			case ".m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			case ".ts":
				w.Header().Set("Content-Type", "video/mp2t")
			case ".mp4", ".m4s":
				w.Header().Set("Content-Type", "video/mp4")
			case ".mov":
				w.Header().Set("Content-Type", "video/quicktime")
			case ".m4v":
				w.Header().Set("Content-Type", "video/x-m4v")
			case ".vtt":
				w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
			case ".m4a":
				w.Header().Set("Content-Type", "audio/mp4")
			}
		}

		switch f := out.media.(type) {
		case http.Handler:
			f.ServeHTTP(w, r)
			return
		case string:
			if source, ok := mediasource.Lookup(f); ok {
				reader, err := source.Open(r.Context())
				if err != nil {
					http.Error(w, "media unavailable", http.StatusServiceUnavailable)
					return
				}
				defer reader.Close()
				if out.transcode == nil && (out.payload == nil || !out.payload.Transcode) {
					w.Header().Set("Content-Type", source.MIME())
				}
				// FFmpeg receives the source URL, never the sparse cache or stdin.
				// Its range requests then use fresh piece-aware readers too.
				out.media = osFileType{file: reader, path: source.URL()}
				break
			}
			m, err := os.Open(f)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer m.Close()

			info, err := m.Stat()
			if err != nil {
				http.NotFound(w, r)
				return
			}

			out.media = osFileType{
				time: info.ModTime(),
				file: m,
				path: f,
			}
		}

		if out.transcode != nil && out.transcode.RawInput != nil && r.Method == http.MethodGet {
			if !s.rawInput.TryLock() {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			defer s.rawInput.Unlock()
		}
		if out.transcode != nil && !out.transcode.AudioOnly && out.transcode.RawInput == nil && r.Method == http.MethodGet {
			// A replacing Chromecast GET must reap the preceding encoder before
			// starting another, without sharing its mutable exec.Cmd.
			s.videoMu.Lock()
			if s.videoCancel != nil {
				s.videoCancel()
				<-s.videoDone
			}
			if ctx.Err() != nil {
				s.videoMu.Unlock()
				return
			}
			done := make(chan struct{})
			s.videoCancel, s.videoDone = cancel, done
			s.videoMu.Unlock()
			defer func() {
				close(done)
				s.videoMu.Lock()
				if s.videoDone == done {
					s.videoCancel, s.videoDone = nil, nil
				}
				s.videoMu.Unlock()
			}()
		}
		serveContentWithDLNAOptions(w, r, out.payload, out.transcode, out.media, dlnaOpts)
	}
}

func artworkETag(requestPath string) string {
	const (
		artworkPrefix = "/artwork/"
		sha256Length  = 64
	)

	if !strings.HasPrefix(requestPath, artworkPrefix) || !strings.HasSuffix(requestPath, ".jpg") {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimPrefix(requestPath, artworkPrefix), ".jpg")
	if len(id) != sha256Length {
		return ""
	}
	for _, char := range id {
		if !('0' <= char && char <= '9' || 'a' <= char && char <= 'f') {
			return ""
		}
	}
	return `"` + id + `"`
}

func (s *HTTPserver) callbackHandler(tv *soapcalls.TVPayload, screen Screen) http.HandlerFunc {
	sink := &legacyScreenSink{tv: tv, screen: screen}
	return func(w http.ResponseWriter, req *http.Request) {
		reqParsed, _ := io.ReadAll(req.Body)
		sidVal, sidExists := req.Header["Sid"]

		if !sidExists || (len(sidVal) > 0 && sidVal[0] == "") {
			http.NotFound(w, req)
			return
		}

		uuid := strings.TrimPrefix(sidVal[0], "uuid:")

		reqParsedUnescape := html.UnescapeString(string(reqParsed))
		event, err := soapcalls.ParseEventNotify(reqParsedUnescape)
		if err != nil {
			http.NotFound(w, req)
			return
		}

		sink.HandleCallbackEvent(req.Context(), CallbackEvent{SID: uuid, Source: req.RemoteAddr, TransportState: event.TransportState, MediaType: tv.MediaType})
	}
}

// legacyScreenSink keeps existing GUI/CLI behavior outside HTTP parsing.
type legacyScreenSink struct {
	tv     *soapcalls.TVPayload
	screen Screen
}

func (s *legacyScreenSink) HandleCallbackEvent(ctx context.Context, event CallbackEvent) {
	processStop, err := s.tv.GetProcessStop(event.SID)
	if err != nil {
		return
	}
	if !processStop && event.TransportState == "STOPPED" {
		s.tv.SetProcessStopTrue(event.SID)
		return
	}
	if !s.tv.UpdateMRstate(event.TransportState, event.SID) {
		return
	}
	if sink, ok := s.screen.(CallbackEventSink); ok {
		if event.TransportState == "PLAYING" {
			s.tv.SetProcessStopTrue(event.SID)
		}
		sink.HandleCallbackEvent(ctx, event)
		return
	}
	switch event.TransportState {
	case "PLAYING":
		if event.MediaType != "" {
			s.screen.SetMediaType(event.MediaType)
		}
		s.screen.EmitMsg("Playing")
		s.tv.SetProcessStopTrue(event.SID)
	case "PAUSED_PLAYBACK":
		s.screen.EmitMsg("Paused")
	case "STOPPED":
		s.screen.EmitMsg("Stopped")
		_ = s.tv.UnsubscribeSoapCall(event.SID)
		s.screen.Fini()
	}
}

// AddHLSHandler configures the server to serve HLS content from a directory
func (s *HTTPserver) AddHLSHandler(urlPrefix, dir string) {
	fileServer := http.FileServer(http.Dir(dir))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPathLower := strings.ToLower(r.URL.Path)

		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		if strings.HasSuffix(requestPathLower, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else if strings.HasSuffix(requestPathLower, ".ts") {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else if strings.HasSuffix(requestPathLower, ".mp4") || strings.HasSuffix(requestPathLower, ".m4s") {
			w.Header().Set("Content-Type", "video/mp4")
		}

		fileServer.ServeHTTP(w, r)
	})

	s.Mux.Handle(urlPrefix, http.StripPrefix(urlPrefix, handler))
}

const stopServerJoinTimeout = 5 * time.Second

// StopServer forcefully closes the HTTP server, canceling and joining requests.
func (s *HTTPserver) StopServer() {
	s.mu.Lock()
	s.stopping = true
	for _, cancel := range s.active {
		cancel()
	}
	hls := s.takeChromecastHLSLocked()
	s.mu.Unlock()
	_ = s.http.Close()
	closeChromecastHLS(hls)
	// Encoders die on cancel; only a read that ignores cancellation (e.g. a
	// stalled stdin producer) can outlive it, and must not block shutdown.
	joined := make(chan struct{})
	go func() {
		s.requests.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(stopServerJoinTimeout):
	}
}

// NewServer constractor generates a new HTTPserver type.
func NewServer(a string) *HTTPserver {
	mux := http.NewServeMux()
	srv := HTTPserver{
		http:        &http.Server{Addr: a, Handler: mux},
		Mux:         mux,
		handlers:    make(map[string]handler),
		dirHandlers: make(map[string]string),
		transcodes:  make(map[string]*transcodeState),
	}

	return &srv
}

func serveContent(w http.ResponseWriter, r *http.Request, tv *soapcalls.TVPayload, tcOpts *utils.TranscodeOptions, mf any) {
	var dlnaOpts *utils.TranscodeOptions
	if tv != nil {
		dlnaOpts = tv.TranscodeOptionsSnapshot()
	}
	serveContentWithDLNAOptions(w, r, tv, tcOpts, mf, dlnaOpts)
}

func serveContentWithDLNAOptions(w http.ResponseWriter, r *http.Request, tv *soapcalls.TVPayload, tcOpts *utils.TranscodeOptions, mf any, dlnaOpts *utils.TranscodeOptions) {
	var (
		isMedia   bool
		transcode bool
		seek      bool
		mediaType string
	)

	if tv != nil {
		isMedia = true
		transcode = tv.Transcode
		mediaType = utils.DLNAResourceMediaType(tv.MediaType, transcode)
		seek = tv.Seekable
		tv.Log().Debug("", "Method", "DLNAMediaHTTP", "Action", "Request", "HTTP Method", r.Method, "Path", r.URL.Path,
			"TimeSeekRange", r.Header.Get("TimeSeekRange.dlna.org"), "Range", r.Header.Get("Range"),
			"GetContentFeatures", r.Header.Get("getcontentFeatures.dlna.org"),
			"GetAvailableSeekRange", r.Header.Get("getAvailableSeekRange.dlna.org"))
	}

	// Chromecast transcoding takes precedence
	if tcOpts != nil {
		isMedia = true
		transcode = true
		mediaType = "video/mp4" // Chromecast video outputs fragmented MP4
		if tcOpts.AudioOnly {
			mediaType = utils.AudioTranscodeMediaType
		}
	}

	w.Header()["transferMode.dlna.org"] = []string{utils.DLNATransferMode(mediaType)}

	if isMedia {
		w.Header()["realTimeInfo.dlna.org"] = []string{"DLNA.ORG_TLAG=*"}
		w.Header()["Content-Type"] = []string{mediaType}
	}

	switch f := mf.(type) {
	case RemoteMediaURL:
		w, f.OnTitle = radiometadata.Relay(w, r, f.OnTitle)
		if !transcode {
			if r.Method != http.MethodGet {
				serveContentReadClose(w, r, tv, tcOpts, mediaType, false, http.NoBody, dlnaOpts)
				return
			}
			rc, err := utils.OpenRemoteAudio(r.Context(), utils.RemoteAudio{URL: f.URL, OnTitle: f.OnTitle, Country: f.Country})
			if err != nil {
				if tv != nil {
					tv.Log().Debug("remote media acquisition failed", "Method", "DLNAMediaHTTP", "Action", "UpstreamError", "Path", r.URL.Path, "Error", err)
				}
				http.Error(w, "remote media unavailable", http.StatusBadGateway)
				return
			}
			serveContentReadClose(w, r, tv, tcOpts, mediaType, false, rc, dlnaOpts)
			return
		}
		serveContentCustomType(w, r, tv, tcOpts, mediaType, transcode, false, osFileType{path: f.URL, onTitle: f.OnTitle, country: f.Country}, dlnaOpts)
	case osFileType:
		serveContentCustomType(w, r, tv, tcOpts, mediaType, transcode, seek, f, dlnaOpts)
	case MediaReaderSeeker:
		rsc, err := f()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if transcode {
			serveContentReadClose(w, r, tv, tcOpts, mediaType, transcode, rsc, dlnaOpts)
			return
		}
		serveContentSeekCloser(w, r, seek, rsc)
	case []byte:
		serveContentBytes(w, r, f)
	case LiveStream:
		// A probe must not take the reader, or the GET that follows it finds
		// the stream busy and the renderer never starts playing.
		if r.Method != http.MethodGet {
			serveContentReadClose(w, r, tv, tcOpts, mediaType, transcode, http.NoBody, dlnaOpts)
			return
		}

		rc, err := f()
		if err != nil {
			http.Error(w, "stream busy", http.StatusServiceUnavailable)
			return
		}
		serveContentReadClose(w, r, tv, tcOpts, mediaType, transcode, borrowedLiveReader{rc}, dlnaOpts)
	case io.ReadCloser:
		// Single-use stream: a HEAD probe (Samsung sends two) must not close
		// it, or the GET that follows gets an empty body.
		if r.Method != http.MethodGet {
			serveContentReadClose(w, r, tv, tcOpts, mediaType, transcode, http.NoBody, dlnaOpts)
			return
		}
		serveContentReadClose(w, r, tv, tcOpts, mediaType, transcode, f, dlnaOpts)
	default:
		http.NotFound(w, r)
		return
	}
}

func serveContentBytes(w http.ResponseWriter, r *http.Request, f []byte) {
	// Add CORS for subtitle files (needed for Chromecast)
	requestPathLower := strings.ToLower(r.URL.Path)
	if strings.HasSuffix(requestPathLower, ".vtt") || strings.HasSuffix(requestPathLower, ".srt") {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}

	if r.Header.Get("getcontentFeatures.dlna.org") == "1" {
		w.Header()["contentFeatures.dlna.org"] = []string{utils.BuildDLNAContentFeatures(utils.DLNAContentFeaturesOptions{ByteSeek: true})}
	}

	bReader := bytes.NewReader(f)
	name := strings.TrimLeft(r.URL.Path, "/")
	http.ServeContent(w, r, name, time.Now(), bReader)
}

func serveContentReadClose(w http.ResponseWriter, r *http.Request, tv *soapcalls.TVPayload, tcOpts *utils.TranscodeOptions, mediaType string, transcode bool, f io.ReadCloser, dlnaOpts *utils.TranscodeOptions) {
	var closeOnce sync.Once
	closeReader := func() { closeOnce.Do(func() { _ = f.Close() }) }
	defer closeReader()
	if _, borrowed := f.(borrowedLiveReader); !borrowed {
		stopClosing := context.AfterFunc(r.Context(), closeReader)
		defer stopClosing()
	}

	if r.Header.Get("getcontentFeatures.dlna.org") == "1" {
		w.Header()["contentFeatures.dlna.org"] = []string{utils.BuildDLNAContentFeatures(utils.DLNAContentFeaturesOptions{Converted: transcode})}
	}
	// In ffmpeg we can emulate seek support for live streams
	if transcode && r.Method == http.MethodGet && (strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")) {
		// Route based on which config is provided
		switch {
		case strings.HasPrefix(mediaType, "audio/"):
			opts := dlnaOpts
			if tcOpts != nil {
				opts = tcOpts
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
			serveAudioTranscode(w, r, f, opts)

		case tcOpts != nil:
			// Chromecast transcoding (fragmented MP4)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			serveVideoTranscode(w, r, f, tcOpts, true)
		case tv != nil:
			// DLNA transcoding (MPEGTS)
			serveVideoTranscode(w, r, f, dlnaOpts, false)
		}
		return
	}

	// No seek support
	if r.Method == http.MethodGet {
		serveMediaStream(w, r, tv, mediaType, f)
	}
}

// RemoteMediaURL opens a fresh upstream per request. Direct streams use the
// receiver request context; transcoding lets FFmpeg open URLs, including HLS.
// OnTitle receives ICY track titles parsed from the relayed connection.
type RemoteMediaURL struct {
	URL     string
	OnTitle func(string)
	// Country is the station's ISO 3166 code, if known.
	Country string
}

// LiveStream borrows the reader of a live, non-seekable stream for the
// duration of one request. Unlike MediaReaderSeeker it cannot hand out a fresh
// reader per request, because there is only one stream: concurrent readers
// would split the packets between them and corrupt both. Implementations
// return an error while the stream is lent out, and the request is answered
// with 503 rather than a garbled body. Closing the returned reader returns the
// borrow; whether that also stops the producer is the implementation's call.
type LiveStream func() (io.ReadCloser, error)

// Closing a borrowed reader may only release its lease, without interrupting
// Read. Keep the lease until the handler exits so reconnects cannot read the
// same producer concurrently.
type borrowedLiveReader struct {
	io.ReadCloser
}

// MediaReaderSeeker returns a fresh seekable reader for the media on each call.
// It is used on mobile, where a content:// URI can provide a seekable file
// descriptor (via refyne storage.ReaderSeeker) but a new descriptor must be
// opened per HTTP request, since each request has its own read offset.
type MediaReaderSeeker func() (io.ReadSeekCloser, error)

// serveContentSeekCloser serves a seekable reader directly via
// http.ServeContent, giving full HTTP range-request support without copying the
// media to a temporary file. The reader is closed once the request completes.
func serveContentSeekCloser(w http.ResponseWriter, r *http.Request, seek bool, f io.ReadSeekCloser) {
	defer f.Close()

	if r.Header.Get("getcontentFeatures.dlna.org") == "1" {
		w.Header()["contentFeatures.dlna.org"] = []string{utils.BuildDLNAContentFeatures(utils.DLNAContentFeaturesOptions{ByteSeek: seek})}
	}

	name := strings.TrimLeft(r.URL.Path, "/")
	http.ServeContent(w, r, name, time.Now(), f)
}

func serveContentCustomType(w http.ResponseWriter, r *http.Request, tv *soapcalls.TVPayload, tcOpts *utils.TranscodeOptions, mediaType string, transcode, seek bool, f osFileType, dlnaOpts *utils.TranscodeOptions) {
	if r.Header.Get("getcontentFeatures.dlna.org") == "1" {
		w.Header()["contentFeatures.dlna.org"] = []string{utils.BuildDLNAContentFeatures(utils.DLNAContentFeaturesOptions{
			ByteSeek:  seek && !transcode,
			Converted: transcode,
		})}
	}
	if transcode && r.Method == http.MethodHead && f.file == nil {
		return
	}
	if transcode && r.Method == http.MethodGet && (strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")) {
		// Since we're dealing with an io.Reader we can't
		// allow any HEAD requests that some DMRs trigger.
		var input any = f.file
		// The only case where we should expect f.path to be ""
		// is only during our unit tests where we emulate the files.
		if f.path != "" {
			input = f.path
		}

		// Route based on which config is provided
		switch {
		case strings.HasPrefix(mediaType, "audio/"):
			opts := dlnaOpts
			if tcOpts != nil {
				opts = tcOpts
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
			if f.onTitle != nil {
				input = utils.RemoteAudio{URL: f.path, OnTitle: f.onTitle, Country: f.country}
			}
			serveAudioTranscode(w, r, input, opts)

		case tcOpts != nil:
			// Chromecast transcoding (fragmented MP4)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			serveVideoTranscode(w, r, input, tcOpts, true)
		case tv != nil:
			// DLNA transcoding (MPEGTS)
			serveVideoTranscode(w, r, input, dlnaOpts, false)
		}
		return
	}

	name := strings.TrimLeft(r.URL.Path, "/")

	if r.Method == http.MethodGet {
		http.ServeContent(w, r, name, f.time, f.file)
	}

	if r.Method == http.MethodHead {
		size, err := f.file.Seek(0, io.SeekEnd)
		if err != nil {
			http.Error(w, "cant get file size", 500)
		}
		_, err = f.file.Seek(0, io.SeekStart)
		if err != nil {
			http.Error(w, "cant get file size", 500)
		}

		w.Header()["Content-Length"] = []string{strconv.FormatInt(size, 10)}

		if !f.time.IsZero() && !f.time.Equal(time.Unix(0, 0)) {
			w.Header().Set("Last-Modified", f.time.UTC().Format(http.TimeFormat))
		}
	}
}

func serveAudioTranscode(w http.ResponseWriter, r *http.Request, input any, opts *utils.TranscodeOptions) {
	writer := newMediaStreamWriter(w, r, utils.AudioTranscodeMediaType)
	writer.transcoded = true
	if opts != nil && opts.LogOutput != nil {
		writer.log = opts.Log()
	}
	// Receiver probes/reconnects must not replace an active request's process.
	var command exec.Cmd
	err := utils.ServeAudioTranscodedStream(transcodeContext(r), writer, input, &command, opts)
	writer.logEnd(r, err)
	if err != nil {
		if opts != nil {
			opts.LogError("serveContent", "AudioTranscode", err)
		}
		if writer.bytes == 0 && r.Context().Err() == nil {
			http.Error(w, "audio transcode unavailable", http.StatusBadGateway)
		}
	}
}
