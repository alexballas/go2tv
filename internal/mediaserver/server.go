package mediaserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mkvsubs"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/internal/radiometadata"
	"go2tv.app/go2tv/v3/utils"
)

const tokenBytes = 32

var (
	ErrAlreadyStarted = errors.New("media server already started")
	ErrNotStarted     = errors.New("media server not started")
	ErrOpenRequired   = errors.New("media opener required")
	ErrTargetRequired = errors.New("renderer target required")
	ErrDirRequired    = errors.New("media directory required")
)

// protocolAirPlay targets get true MIME types, Range and no DLNA headers.
const protocolAirPlay = "AirPlay"

// TranscodeFunc streams transcoded output. It must stop when ctx is canceled.
type TranscodeFunc func(context.Context, http.ResponseWriter, io.ReadCloser, playback.ServerRequest) error

type Config struct {
	ListenAddr string
	Transcode  TranscodeFunc
	Callback   http.Handler
	Rand       io.Reader
}

type activeRequest struct {
	cancel context.CancelFunc
	closer io.Closer
	path   string
}

func (a activeRequest) stop() {
	a.cancel()
	if a.closer != nil {
		_ = a.closer.Close()
	}
}

type route struct {
	id        string
	path      string
	mediaType string
	open      playback.SourceOpener
	extension string
	contents  []byte
	request   playback.ServerRequest
	artwork   bool
	handler   http.Handler
	live      *playback.LiveSource
	// dir serves an AirPlay HLS work dir under path (a prefix).
	dir string
	// hls serves a Chromecast HLS job under path (a prefix).
	hls *utils.ChromecastHLS
}

// prefixed reports a route serving named files under path.
func (r route) prefixed() bool {
	return r.dir != "" || r.hls != nil
}

// produced reports server-produced output, which is deleted right after
// removal: AirPlay's, or a Chromecast HLS job's.
func (r route) produced() bool {
	return r.prefixed() || r.request.Target.Protocol == protocolAirPlay
}

// Server owns one renderer-facing listener and one playback session at a time.
type Server struct {
	cfg Config

	mu       sync.Mutex
	listener net.Listener
	http     *http.Server
	routes   map[string]route
	byID     map[string]string
	active   map[uint64]activeRequest
	next     uint64
	ready    chan struct{}
	done     chan error
	session  string
	wg       sync.WaitGroup
}

func New(cfg Config) *Server {
	if cfg.Rand == nil {
		cfg.Rand = rand.Reader
	}
	return &Server{cfg: cfg, routes: make(map[string]route), byID: make(map[string]string), active: make(map[uint64]activeRequest)}
}

func (s *Server) Done() <-chan error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

func (s *Server) Start(ctx context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	if request.Media == nil && request.Live == nil {
		return playback.MediaRoute{}, ErrOpenRequired
	}
	return s.start(ctx, request, true)
}

// Listen starts the listener for target without a media route. AirPlay
// media is produced first and added with AddMedia or AddDirectory.
func (s *Server) Listen(ctx context.Context, target playback.Device) error {
	_, err := s.start(ctx, playback.ServerRequest{Target: target}, false)
	return err
}

func (s *Server) start(ctx context.Context, request playback.ServerRequest, withMedia bool) (playback.MediaRoute, error) {
	listenAddr := s.cfg.ListenAddr
	if listenAddr == "" {
		var err error
		listenAddr, err = targetListenAddr(ctx, request.Target.Endpoint)
		if err != nil {
			return playback.MediaRoute{}, err
		}
	}

	s.mu.Lock()
	if s.listener != nil {
		s.mu.Unlock()
		return playback.MediaRoute{}, ErrAlreadyStarted
	}
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		s.mu.Unlock()
		return playback.MediaRoute{}, fmt.Errorf("listen media server: %w", err)
	}
	session, err := randomToken(s.cfg.Rand)
	if err != nil {
		_ = listener.Close()
		s.mu.Unlock()
		return playback.MediaRoute{}, fmt.Errorf("media session token: %w", err)
	}
	s.listener = listener
	s.session = session
	s.ready = make(chan struct{})
	s.done = make(chan error, 1)
	s.routes = make(map[string]route)
	s.byID = make(map[string]string)
	s.active = make(map[uint64]activeRequest)
	var mediaRoute route
	if withMedia {
		mediaRoute, err = s.newMediaRouteLocked(request)
		if err != nil {
			s.resetLocked()
			_ = listener.Close()
			s.mu.Unlock()
			return playback.MediaRoute{}, err
		}
	}
	var subtitleRoute route
	if request.Subtitle != nil && !request.BurnSubtitle {
		subtitleRequest := playback.ServerRequest{Media: request.Subtitle, MediaExt: request.SubtitleExt, MediaType: subtitleMediaType(request.SubtitleExt), Target: request.Target}
		subtitleRoute, err = s.newSourceRouteLocked("subtitle", request.Subtitle, request.SubtitleExt, subtitleRequest.MediaType, subtitleRequest)
		if err != nil {
			s.resetLocked()
			_ = listener.Close()
			s.mu.Unlock()
			return playback.MediaRoute{}, err
		}
	}
	torrentSubtitleRoute, err := s.newTorrentSubtitleRouteLocked(request)
	if err != nil {
		s.resetLocked()
		_ = listener.Close()
		s.mu.Unlock()
		return playback.MediaRoute{}, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.serveHTTP)
	if s.cfg.Callback != nil {
		callbackToken, tokenErr := randomToken(s.cfg.Rand)
		if tokenErr != nil {
			s.resetLocked()
			_ = listener.Close()
			s.mu.Unlock()
			return playback.MediaRoute{}, fmt.Errorf("callback token: %w", tokenErr)
		}
		callbackPath := "/renderer/" + s.session + "/callback/" + callbackToken
		s.routes[callbackPath] = route{path: callbackPath}
		mux.Handle(callbackPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "NOTIFY" {
				w.Header().Set("Allow", "NOTIFY")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.cfg.Callback.ServeHTTP(w, r)
		}))
	}
	httpServer := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       30 * time.Second,
		// Streaming responses deliberately have no WriteTimeout.
	}
	s.http = httpServer
	ready := s.ready
	done := s.done
	s.wg.Go(func() {
		close(ready)
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		done <- err
		close(done)
	})
	base := utils.ListenBaseURL(listener.Addr().String())
	s.mu.Unlock()

	select {
	case <-ready:
		if !withMedia {
			return playback.MediaRoute{}, nil
		}
		result := playback.MediaRoute{URL: base + mediaRoute.path, ID: mediaRoute.id}
		if subtitleRoute.path != "" {
			result.SubtitleURL = base + subtitleRoute.path
			result.SubtitleID = subtitleRoute.id
		}
		if torrentSubtitleRoute.path != "" {
			result.TorrentSubtitleURL = base + torrentSubtitleRoute.path
			result.TorrentSubtitleID = torrentSubtitleRoute.id
		}
		return result, nil
	case <-ctx.Done():
		_ = s.Stop(context.Background())
		return playback.MediaRoute{}, ctx.Err()
	}
}

func subtitleMediaType(extension string) string {
	switch strings.ToLower(extension) {
	case ".srt":
		return "text/srt; charset=utf-8"
	case ".ass", ".ssa":
		return "text/x-ssa; charset=utf-8"
	}
	return "text/vtt; charset=utf-8"
}

func (s *Server) CallbackURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	for path := range s.routes {
		if strings.Contains(path, "/callback/") {
			return utils.ListenBaseURL(s.listener.Addr().String()) + path
		}
	}
	return ""
}

func (s *Server) Add(_ context.Context, request playback.RouteRequest) (playback.MediaRoute, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return playback.MediaRoute{}, ErrNotStarted
	}
	purpose := "subtitle"
	if strings.HasPrefix(request.MediaType, "image/") {
		purpose = "artwork"
	}
	var r route
	var err error
	if request.Open != nil {
		r, err = s.newSourceRouteLocked(purpose, request.Open, request.Extension, request.MediaType, playback.ServerRequest{Media: request.Open, MediaExt: request.Extension, MediaType: request.MediaType})
	} else {
		r, err = s.newBytesRouteLocked(purpose, request.MediaType, request.Contents)
	}
	if err != nil {
		return playback.MediaRoute{}, err
	}
	return playback.MediaRoute{URL: utils.ListenBaseURL(s.listener.Addr().String()) + r.path, ID: r.id}, nil
}

// AddMedia registers another media and optional subtitle route without
// restarting the listener. The caller removes superseded routes after the
// renderer accepts the replacement load.
func (s *Server) AddMedia(_ context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	if request.Media == nil && request.Live == nil {
		return playback.MediaRoute{}, ErrOpenRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return playback.MediaRoute{}, ErrNotStarted
	}
	r, err := s.newMediaRouteLocked(request)
	if err != nil {
		return playback.MediaRoute{}, err
	}
	var subtitle route
	if request.Subtitle != nil && !request.BurnSubtitle {
		subtitleRequest := playback.ServerRequest{Media: request.Subtitle, MediaExt: request.SubtitleExt, MediaType: subtitleMediaType(request.SubtitleExt), Target: request.Target}
		subtitle, err = s.newSourceRouteLocked("subtitle", request.Subtitle, request.SubtitleExt, subtitleRequest.MediaType, subtitleRequest)
		if err != nil {
			delete(s.routes, r.path)
			delete(s.byID, r.id)
			return playback.MediaRoute{}, err
		}
	}
	torrentSubtitle, err := s.newTorrentSubtitleRouteLocked(request)
	if err != nil {
		for _, owned := range []route{r, subtitle} {
			delete(s.routes, owned.path)
			delete(s.byID, owned.id)
		}
		return playback.MediaRoute{}, err
	}
	base := utils.ListenBaseURL(s.listener.Addr().String())
	result := playback.MediaRoute{URL: base + r.path, ID: r.id}
	if subtitle.path != "" {
		result.SubtitleURL = base + subtitle.path
		result.SubtitleID = subtitle.id
	}
	if torrentSubtitle.path != "" {
		result.TorrentSubtitleURL = base + torrentSubtitle.path
		result.TorrentSubtitleID = torrentSubtitle.id
	}
	return result, nil
}

func (s *Server) newTorrentSubtitleRouteLocked(request playback.ServerRequest) (route, error) {
	if request.TorrentSource == nil || request.Target.Protocol != "Chromecast" || request.Subtitle != nil || (request.Transcode && request.BurnSubtitle) {
		return route{}, nil
	}
	r, err := s.newSourceRouteLocked("torrent-subtitles", request.Media, ".json", "application/json", request)
	if err != nil {
		return route{}, err
	}
	offset := 0
	if request.Transcode {
		offset = request.SeekOffset
	}
	r.handler = mkvsubs.Handler(mkvsubs.New(request.TorrentSource), float64(offset), request.Transcode)
	s.routes[r.path] = r
	return r, nil
}

// AddArtwork registers content-addressed immutable renderer artwork.
func (s *Server) AddArtwork(ctx context.Context, mediaType string, contents []byte) (playback.MediaRoute, error) {
	return s.Add(ctx, playback.RouteRequest{MediaType: mediaType, Contents: contents})
}

// AddDirectory serves the files of an AirPlay HLS work dir under one
// revocable prefix. The returned URL ends in "/"; append a file name.
func (s *Server) AddDirectory(_ context.Context, dir string) (playback.MediaRoute, error) {
	if dir == "" {
		return playback.MediaRoute{}, ErrDirRequired
	}
	return s.addPrefixRoute(route{dir: dir})
}

// AddChromecastHLS serves an on-demand Chromecast HLS job under one
// revocable prefix. The returned URL ends in "/"; append the playlist name.
// The caller closes the job after removing the route.
func (s *Server) AddChromecastHLS(_ context.Context, job *utils.ChromecastHLS) (playback.MediaRoute, error) {
	return s.addPrefixRoute(route{hls: job})
}

// addPrefixRoute mounts r under a fresh token below the HLS prefix.
func (s *Server) addPrefixRoute(r route) (playback.MediaRoute, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return playback.MediaRoute{}, ErrNotStarted
	}
	token, err := randomToken(s.cfg.Rand)
	if err != nil {
		return playback.MediaRoute{}, fmt.Errorf("hls token: %w", err)
	}
	r.id, err = randomToken(s.cfg.Rand)
	if err != nil {
		return playback.MediaRoute{}, fmt.Errorf("route id: %w", err)
	}
	r.path = s.hlsPrefixLocked() + token + "/"
	s.routes[r.path] = r
	s.byID[r.id] = r.path
	return playback.MediaRoute{URL: utils.ListenBaseURL(s.listener.Addr().String()) + r.path, ID: r.id}, nil
}

func (s *Server) hlsPrefixLocked() string {
	return "/renderer/" + s.session + "/hls/"
}

// lookupLocked finds the route of urlPath; name is the file inside an HLS
// directory route.
func (s *Server) lookupLocked(urlPath string) (r route, name string, ok bool) {
	if r, ok = s.routes[urlPath]; ok {
		return r, "", !r.prefixed()
	}
	prefix := s.hlsPrefixLocked()
	rest, found := strings.CutPrefix(urlPath, prefix)
	if s.session == "" || !found {
		return route{}, "", false
	}
	token, name, found := strings.Cut(rest, "/")
	if !found {
		return route{}, "", false
	}
	r, ok = s.routes[prefix+token+"/"]
	return r, name, ok && r.prefixed()
}

func (s *Server) Remove(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, ok := s.byID[id]
	if !ok {
		return nil
	}
	delete(s.byID, id)
	for _, ownedPath := range s.byID {
		if ownedPath == path {
			return nil
		}
	}
	removed := s.routes[path]
	delete(s.routes, path)
	// Produced output is deleted right after removal: release its files.
	if removed.produced() {
		for _, active := range s.active {
			if active.path == path {
				active.stop()
			}
		}
	}
	return nil
}

func (s *Server) Stop(_ context.Context) error {
	s.mu.Lock()
	if s.listener == nil {
		s.mu.Unlock()
		return nil
	}
	listener := s.listener
	httpServer := s.http
	for _, active := range s.active {
		active.stop()
	}
	s.routes = make(map[string]route)
	s.byID = make(map[string]string)
	s.listener = nil
	s.http = nil
	s.session = ""
	s.mu.Unlock()

	err := listener.Close()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close media listener: %w", err)
	}
	if httpServer != nil {
		_ = httpServer.Close()
	}
	s.wg.Wait()
	s.mu.Lock()
	s.active = make(map[uint64]activeRequest)
	s.mu.Unlock()
	return nil
}

func (s *Server) newMediaRouteLocked(request playback.ServerRequest) (route, error) {
	if request.Live == nil {
		return s.newSourceRouteLocked("media", request.Media, request.MediaExt, request.MediaType, request)
	}
	token, err := randomToken(s.cfg.Rand)
	if err != nil {
		return route{}, fmt.Errorf("media token: %w", err)
	}
	id, err := randomToken(s.cfg.Rand)
	if err != nil {
		return route{}, fmt.Errorf("route id: %w", err)
	}
	ext := safeExtension(request.MediaExt)
	r := route{id: id, path: "/renderer/" + s.session + "/media/" + token + ext, extension: ext, mediaType: request.MediaType, request: request, live: request.Live}
	s.routes[r.path] = r
	s.byID[id] = r.path
	return r, nil
}

func (s *Server) newSourceRouteLocked(purpose string, open playback.SourceOpener, extension, mediaType string, request playback.ServerRequest) (route, error) {
	if open == nil {
		return route{}, ErrOpenRequired
	}
	token, err := randomToken(s.cfg.Rand)
	if err != nil {
		return route{}, fmt.Errorf("%s token: %w", purpose, err)
	}
	id, err := randomToken(s.cfg.Rand)
	if err != nil {
		return route{}, fmt.Errorf("route id: %w", err)
	}
	ext := safeExtension(extension)
	r := route{id: id, path: "/renderer/" + s.session + "/" + purpose + "/" + token + ext, open: open, extension: ext, mediaType: mediaType, request: request}
	s.routes[r.path] = r
	s.byID[id] = r.path
	return r, nil
}

func (s *Server) newBytesRouteLocked(purpose, mediaType string, contents []byte) (route, error) {
	ext := extensionForType(mediaType)
	path := ""
	artwork := purpose == "artwork"
	if artwork {
		hash := sha256.Sum256(contents)
		path = "/renderer/" + s.session + "/artwork/" + hex.EncodeToString(hash[:]) + ext
	} else {
		token, err := randomToken(s.cfg.Rand)
		if err != nil {
			return route{}, fmt.Errorf("%s token: %w", purpose, err)
		}
		path = "/renderer/" + s.session + "/" + purpose + "/" + token + ext
	}
	id, err := randomToken(s.cfg.Rand)
	if err != nil {
		return route{}, fmt.Errorf("route id: %w", err)
	}
	if existing, ok := s.routes[path]; artwork && ok {
		existing.id = id
		s.byID[id] = path
		return existing, nil
	}
	r := route{id: id, path: path, mediaType: mediaType, contents: append([]byte(nil), contents...), artwork: artwork}
	s.routes[path] = r
	s.byID[id] = path
	return r, nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, request *http.Request) {
	s.mu.Lock()
	r, name, ok := s.lookupLocked(request.URL.Path)
	if !ok {
		s.mu.Unlock()
		http.NotFound(w, request)
		return
	}
	ctx, cancel := context.WithCancel(request.Context())
	s.next++
	requestID := s.next
	s.active[requestID] = activeRequest{cancel: cancel, path: r.path}
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.active, requestID)
		s.mu.Unlock()
	}()

	if r.produced() {
		// Remove deletes produced output: fail writes stalled on the receiver.
		defer httphandlers.FailWritesOnCancel(ctx, w)()
	}

	if r.handler != nil {
		r.handler.ServeHTTP(w, request.WithContext(ctx))
		return
	}
	if r.dir != "" {
		httphandlers.ServeAirPlayHLSFile(w, request.WithContext(ctx), r.dir, name)
		return
	}
	if r.hls != nil {
		httphandlers.ServeChromecastHLS(w, request.WithContext(ctx), r.hls, name)
		return
	}
	switch request.Method {
	case http.MethodGet, http.MethodHead:
	default:
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	airplay := r.request.Target.Protocol == protocolAirPlay
	wireMediaType := r.mediaType
	if r.request.Target.Protocol != "Chromecast" && !airplay {
		wireMediaType = utils.DLNAResourceMediaType(r.mediaType, r.request.Transcode)
	}
	if wireMediaType != "" {
		w.Header().Set("Content-Type", wireMediaType)
		if !airplay {
			w.Header().Set("transferMode.dlna.org", utils.DLNATransferMode(wireMediaType))
			w.Header().Set("realTimeInfo.dlna.org", "DLNA.ORG_TLAG=*")
		}
	}
	if r.request.Target.Protocol == "Chromecast" {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	if request.Header.Get("getcontentFeatures.dlna.org") == "1" && !airplay {
		w.Header().Set("contentFeatures.dlna.org", utils.BuildDLNAContentFeatures(utils.DLNAContentFeaturesOptions{
			ByteSeek:  !r.request.Transcode && (r.open != nil || r.contents != nil),
			Converted: r.request.Transcode,
		}))
	}
	if r.artwork {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("ETag", `"`+strings.TrimSuffix(filepath.Base(r.path), filepath.Ext(r.path))+`"`)
		if request.Header.Get("If-None-Match") == w.Header().Get("ETag") {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if r.contents != nil {
		http.ServeContent(w, request.WithContext(ctx), "content", time.Time{}, bytes.NewReader(r.contents))
		return
	}
	if r.live != nil {
		s.serveLive(w, request.WithContext(ctx), r)
		return
	}
	reader, modTime, err := r.open(ctx)
	if err != nil {
		http.NotFound(w, request)
		return
	}
	defer reader.Close()
	s.mu.Lock()
	if active, exists := s.active[requestID]; exists {
		active.closer = reader
		s.active[requestID] = active
	}
	s.mu.Unlock()
	// AirPlay output is produced before it is served.
	if r.request.Transcode && !airplay && strings.Contains(r.mediaType, "video") {
		if s.cfg.Transcode == nil {
			http.Error(w, "transcoding unavailable", http.StatusServiceUnavailable)
			return
		}
		if request.Method == http.MethodHead {
			return
		}
		if err := s.cfg.Transcode(ctx, w, reader, r.request); err != nil && ctx.Err() == nil {
			http.Error(w, "transcode failed", http.StatusInternalServerError)
		}
		return
	}
	http.ServeContent(w, request.WithContext(ctx), "media", modTime, reader)
}

// serveLive opens one upstream connection per renderer request. HEAD probes
// get headers only, so they never hold a station connection.
func (s *Server) serveLive(w http.ResponseWriter, request *http.Request, r route) {
	if request.Method == http.MethodHead {
		return
	}
	relay, onTitle := radiometadata.Relay(w, request, r.live.OnTitle)
	if r.request.Transcode {
		if s.cfg.Transcode == nil {
			delete(w.Header(), "icy-metaint")
			http.Error(w, "transcoding unavailable", http.StatusServiceUnavailable)
			return
		}
		live := *r.live
		live.OnTitle = onTitle
		transcoded := r.request
		transcoded.Live = &live
		if err := s.cfg.Transcode(request.Context(), relay, nil, transcoded); err != nil && request.Context().Err() == nil {
			delete(w.Header(), "icy-metaint")
			http.Error(w, "transcode failed", http.StatusInternalServerError)
		}
		return
	}
	body, err := utils.OpenRemoteAudio(request.Context(), utils.RemoteAudio{URL: r.live.URL, OnTitle: onTitle, Country: r.live.Country})
	if err != nil {
		delete(w.Header(), "icy-metaint")
		http.Error(w, "live stream unavailable", http.StatusBadGateway)
		return
	}
	defer body.Close()
	_, _ = io.Copy(flushWriter{Writer: relay, flusher: http.NewResponseController(w)}, body)
}

// flushWriter delivers each chunk immediately; low-bitrate audio would
// otherwise sit in the response buffer and delay renderer startup.
type flushWriter struct {
	io.Writer
	flusher *http.ResponseController
}

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil {
		err = w.flusher.Flush()
	}
	return n, err
}

func (s *Server) resetLocked() {
	s.listener = nil
	s.http = nil
	s.session = ""
	s.routes = make(map[string]route)
	s.byID = make(map[string]string)
}

func randomToken(source io.Reader) (string, error) {
	buf := make([]byte, tokenBytes)
	if _, err := io.ReadFull(source, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func safeExtension(extension string) string {
	ext := strings.ToLower(extension)
	if len(ext) < 2 || len(ext) > 11 {
		return ""
	}
	for _, r := range ext[1:] {
		if r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return ""
		}
	}
	return ext
}

func targetListenAddr(ctx context.Context, endpoint string) (string, error) {
	if endpoint == "" {
		return "", ErrTargetRequired
	}
	hostport := endpoint
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
		hostport = parsed.Host
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
		port = "80"
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(host, port))
	if err != nil {
		return "", fmt.Errorf("renderer route address: %w", err)
	}
	local := conn.LocalAddr().(*net.UDPAddr)
	_ = conn.Close()
	return (&net.TCPAddr{IP: local.IP, Zone: local.Zone}).String(), nil
}

func extensionForType(mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(strings.Split(mediaType, ";")[0]))
	switch mediaType {
	case "text/vtt":
		return ".vtt"
	case "application/x-subrip":
		return ".srt"
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	default:
		return ""
	}
}
