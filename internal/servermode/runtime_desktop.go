//go:build !(android || ios)

package servermode

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/controller"
	"go2tv.app/go2tv/v3/internal/library"
	"go2tv.app/go2tv/v3/internal/mediaserver"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/internal/playbackadapter"
	"go2tv.app/go2tv/v3/internal/webui"
	"go2tv.app/go2tv/v3/utils"
)

type runtime struct {
	library    *library.Library
	controller *controller.Controller
	callbacks  *playbackadapter.CallbackBridge
	web        *webui.Handler
	media      *runtimeMediaServer
}

// newRuntime builds the server runtime. A nil discovery keeps the standalone
// scanner-backed construction; managed children inject a pipe-fed discovery.
func newRuntime(cfg Config, log *serverLogger, discovery playback.Discovery) (*runtime, error) {
	lib, err := library.Open(library.Config{Roots: cfg.MediaRoots})
	if err != nil {
		return nil, err
	}
	callbacks := playbackadapter.NewCallbackBridge()
	ffmpeg, ffmpegErr := verifiedFFmpegPath(cfg.FFmpegPath)
	if ffmpegErr != nil {
		// The GUI forwards whatever ffmpeg path the user typed, so a managed
		// child degrades to transcode-off instead of blocking the session.
		if !cfg.ManagedChild {
			callbacks.Close()
			_ = lib.Close()
			return nil, fmt.Errorf("verify ffmpeg %q: %w", cfg.FFmpegPath, ffmpegErr)
		}
		log.Warning("Configured ffmpeg unusable; transcoding disabled: " + ffmpegErr.Error())
	}
	var transcodeFunc mediaserver.TranscodeFunc
	if ffmpeg != "" {
		transcodeFunc = func(ctx context.Context, w http.ResponseWriter, input io.ReadCloser, request playback.ServerRequest) error {
			return transcode(ctx, w, input, request, ffmpeg)
		}
	}
	base := mediaserver.New(mediaserver.Config{Callback: callbacks, Transcode: transcodeFunc})
	media := &runtimeMediaServer{Server: base, ffmpeg: ffmpeg, logOutput: log.protocolOutput(), log: log, confine: lib.Contain}
	airplayStore := airplayStore(log)
	artwork := controller.NewArtworkCache(controller.ArtworkCacheBytes)
	var durationProbe func(context.Context, playback.SourceOpener) (float64, error)
	var audioTracksProbe func(context.Context, playback.SourceOpener) ([]utils.AudioTrack, error)
	if ffmpeg != "" {
		durationProbe = sourceProbe(ffmpeg, utils.DurationForMediaReaderSeconds)
		audioTracksProbe = sourceProbe(ffmpeg, utils.AudioTracksReaderContext)
	}
	control := controller.New(controller.NewRuntimeConfig(controller.RuntimeConfig{MediaServer: media, Callbacks: callbacks, LogOutput: log.protocolOutput(), Logger: log, Artwork: artwork, DurationProbe: durationProbe, AudioTracksProbe: audioTracksProbe, Discovery: discovery, AirPlayStore: airplayStore, FFmpegPath: ffmpeg}))
	web, err := webui.New(webui.Config{Version: cfg.Version, Controller: control, Library: lib, Artwork: artwork, FFmpegPath: ffmpeg, TranscodeAvailable: ffmpeg != "", Logger: log, ManagedByGUI: cfg.ManagedChild, RelaxedDiscovery: cfg.RelaxedDiscovery, RadioStorePath: radioStorePath(), AirPlayStore: airplayStore})
	if err != nil {
		control.Close()
		_ = media.Stop(context.Background())
		callbacks.Close()
		_ = lib.Close()
		return nil, err
	}
	return &runtime{library: lib, controller: control, callbacks: callbacks, web: web, media: media}, nil
}

// sourceProbe runs an FFmpeg reader probe on the opened source.
func sourceProbe[T any](ffmpeg string, probe func(context.Context, string, io.ReadSeekCloser) (T, error)) func(context.Context, playback.SourceOpener) (T, error) {
	return func(ctx context.Context, open playback.SourceOpener) (T, error) {
		media, _, err := open(ctx)
		if err != nil {
			var zero T
			return zero, err
		}
		defer media.Close()
		return probe(ctx, ffmpeg, media)
	}
}

// airplayStore opens the AirPlay pairing file shared with the GUI and CLI.
// Without a config directory, receivers that need a PIN report
// pairing_required.
func airplayStore(log *serverLogger) airplaycreds.Store {
	path, err := airplaycreds.DefaultPath()
	if err != nil {
		log.Warning("AirPlay pairings unavailable: " + err.Error())
		return nil
	}
	return airplaycreds.NewFileStore(path)
}

// radioStorePath keeps Web radio favorites with the user's configuration;
// without a config directory they last for the server's lifetime.
func radioStorePath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "go2tv", "webui-radio.json")
}

// verifiedFFmpegPath resolves and verifies ffmpeg. An explicitly configured
// path that fails verification is an error; auto-discovery failures return ""
// so the server runs with transcoding disabled.
func verifiedFFmpegPath(preferred string) (string, error) {
	ffmpeg, err := utils.ResolveFFmpegPath(preferred)
	if err == nil {
		err = utils.CheckFFmpeg(ffmpeg)
	}
	if err != nil {
		if preferred != "" {
			return "", err
		}
		return "", nil
	}
	return ffmpeg, nil
}

func (r *runtime) Close() {
	r.web.Close()
	r.controller.Close()
	// Stops AirPlay FFmpeg jobs and removes their work dirs.
	_ = r.media.Stop(context.Background())
	r.callbacks.Close()
	_ = r.library.Close()
}

type runtimeMediaServer struct {
	*mediaserver.Server
	ffmpeg    string
	logOutput io.Writer
	log       runtimeLogger

	// confine resolves a library path and reports whether it still lies
	// inside a media root (library.Contain).
	confine func(string) (string, bool)

	// produced holds AirPlay output and Chromecast HLS jobs until Stop or
	// Remove.
	mu       sync.Mutex
	produced []*producedItem
}

type runtimeLogger interface {
	Info(string)
	Warning(string)
}

func (s *runtimeMediaServer) Start(ctx context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	request = s.prepareRequest(request)
	if request.Target.Protocol == devices.DeviceTypeAirPlay {
		return s.startAirPlay(ctx, request, true)
	}
	route, err := s.Server.Start(ctx, request)
	if err != nil {
		return route, err
	}
	return s.chromecastHLS(ctx, request, route), nil
}

func (s *runtimeMediaServer) AddMedia(ctx context.Context, request playback.ServerRequest) (playback.MediaRoute, error) {
	request = s.prepareRequest(request)
	if request.Target.Protocol == devices.DeviceTypeAirPlay {
		return s.startAirPlay(ctx, request, false)
	}
	return s.Server.AddMedia(ctx, request)
}

// AirPlayStartupProbe captures the current producer. The controller restarts
// the server for each AirPlay item and each seek that replaces the HLS job.
func (s *runtimeMediaServer) AirPlayStartupProbe() func() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.produced) == 0 {
		return nil
	}
	prepared := s.produced[len(s.produced)-1].prepared
	if prepared == nil {
		return nil
	}
	return prepared.JobRunning
}

// TranscodeError is the failure of the Chromecast HLS job being served,
// nil while it encodes or after a receiver simply stopped asking.
func (s *runtimeMediaServer) TranscodeError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.produced {
		if item.hls == nil {
			continue
		}
		if _, err := item.hls.Status(); err != nil {
			return err
		}
	}
	return nil
}

// Stop also ends AirPlay producers and removes their output.
func (s *runtimeMediaServer) Stop(ctx context.Context) error {
	err := s.Server.Stop(ctx)
	s.mu.Lock()
	items := s.produced
	s.produced = nil
	s.mu.Unlock()
	for _, item := range items {
		item.cleanup()
	}
	return err
}

// Remove also cleans up the AirPlay item served by route id.
func (s *runtimeMediaServer) Remove(ctx context.Context, id string) error {
	err := s.Server.Remove(ctx, id)
	if id == "" {
		return err
	}
	s.mu.Lock()
	var removed *producedItem
	s.produced = slices.DeleteFunc(s.produced, func(item *producedItem) bool {
		if item.routeID == id {
			removed = item
			return true
		}
		return false
	})
	s.mu.Unlock()
	if removed != nil {
		removed.cleanup()
	}
	return err
}

func (s *runtimeMediaServer) prepareRequest(request playback.ServerRequest) playback.ServerRequest {
	// AirPlay shows text subtitles as a WebVTT HLS rendition and burns them
	// on request even without a transcode: airplaymedia decides.
	if request.Target.Protocol == devices.DeviceTypeAirPlay {
		return request
	}
	if (request.Subtitle != nil || request.TorrentSource != nil) && request.Transcode && request.Target.Protocol == "DLNA" {
		request.BurnSubtitle = true
	}
	// Burn-in is meaningful only for a transcoded stream.
	request.BurnSubtitle = request.BurnSubtitle && request.Transcode
	if request.Subtitle != nil && request.Target.Protocol == "Chromecast" && !request.BurnSubtitle {
		original := request.Subtitle
		extension := request.SubtitleExt
		offset := 0
		if request.Transcode {
			offset = request.SeekOffset
		}
		request.Subtitle = func(ctx context.Context) (io.ReadSeekCloser, time.Time, error) {
			source, mod, err := original(ctx)
			if err != nil {
				return nil, time.Time{}, err
			}
			defer source.Close()
			converted, err := utils.SubtitlesReaderForPlayback(source, extension, offset, s.ffmpeg)
			if err != nil {
				return nil, time.Time{}, err
			}
			return &memoryFile{Reader: *bytes.NewReader(converted)}, mod, nil
		}
		request.SubtitleExt = ".vtt"
	}
	if request.Subtitle != nil && request.Target.Protocol == "DLNA" && !request.Transcode {
		extension := strings.ToLower(request.SubtitleExt)
		switch extension {
		case ".srt", ".ass", ".ssa", ".vtt":
			original := request.Subtitle
			request.Subtitle = func(ctx context.Context) (io.ReadSeekCloser, time.Time, error) {
				source, mod, err := original(ctx)
				if err != nil {
					return nil, time.Time{}, err
				}
				defer source.Close()
				converted, err := utils.SubtitlesReaderToSRT(ctx, source, extension, s.ffmpeg)
				if err != nil {
					return nil, time.Time{}, err
				}
				return &memoryFile{Reader: *bytes.NewReader(converted)}, mod, nil
			}
			request.SubtitleExt = ".srt"
		}
	}
	return request
}

func isChromecastRequest(request playback.ServerRequest) bool {
	return request.Target.Protocol == "Chromecast"
}

type memoryFile struct{ bytes.Reader }

func (*memoryFile) Close() error { return nil }

func transcode(ctx context.Context, w http.ResponseWriter, input io.ReadCloser, request playback.ServerRequest, ffmpeg string) error {
	if live := request.Live; live != nil {
		// FFmpeg reads the station itself, including HLS playlists.
		var command exec.Cmd
		return utils.ServeAudioTranscodedStream(ctx, w, utils.RemoteAudio{URL: live.URL, OnTitle: live.OnTitle, Country: live.Country}, &command, &utils.TranscodeOptions{FFmpegPath: ffmpeg, AudioOnly: true})
	}
	opts, cleanup, err := transcodeOptions(ctx, request, ffmpeg)
	if err != nil {
		return err
	}
	defer cleanup()
	var command exec.Cmd
	if isChromecastRequest(request) {
		return utils.ServeChromecastTranscodedStream(ctx, w, input, &command, opts)
	}
	return utils.ServeDLNATranscodedStream(ctx, w, input, &command, opts)
}

// transcodeOptions builds the FFmpeg options of a video transcode. FFmpeg
// reads a burned subtitle from a private copy, which cleanup removes.
func transcodeOptions(ctx context.Context, request playback.ServerRequest, ffmpeg string) (*utils.TranscodeOptions, func(), error) {
	subtitlePath := ""
	fontsDir := ""
	if request.BurnSubtitle && request.Subtitle != nil {
		subtitle, _, err := request.Subtitle(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer subtitle.Close()
		if file, ok := subtitle.(*os.File); ok {
			fontsDir = filepath.Dir(file.Name())
		}
		extension := strings.ToLower(request.SubtitleExt)
		if extension != ".ass" && extension != ".ssa" && extension != ".vtt" {
			extension = ".srt"
		}
		temp, err := os.CreateTemp("", "go2tv-subtitle-*"+extension)
		if err != nil {
			return nil, nil, err
		}
		subtitlePath = temp.Name()
		if _, err = io.Copy(temp, subtitle); err == nil {
			err = temp.Close()
		} else {
			_ = temp.Close()
		}
		if err != nil {
			_ = os.Remove(subtitlePath)
			return nil, nil, err
		}
	}
	opts := &utils.TranscodeOptions{
		FFmpegPath: ffmpeg, SubsPath: subtitlePath,
		SubtitleFontsDir: fontsDir,
		SeekSeconds:      request.SeekOffset, SubtitleSize: utils.SubtitleSizeMedium,
		AudioTrack: request.AudioTrack,
	}
	if request.BurnSubtitle && request.Subtitle == nil {
		opts.TorrentSource = request.TorrentSource
	}
	return opts, func() {
		if subtitlePath != "" {
			_ = os.Remove(subtitlePath)
		}
	}, nil
}

// chromecastHLS switches an eligible Chromecast transcode (a local file or
// torrent of known length) from the progressive route to on-demand VOD
// HLS, which the receiver seeks natively. Encoding starts right away. If
// the job cannot start, the progressive route stands.
func (s *runtimeMediaServer) chromecastHLS(ctx context.Context, request playback.ServerRequest, route playback.MediaRoute) playback.MediaRoute {
	if !isChromecastRequest(request) || s.ffmpeg == "" || !utils.ChromecastHLSEligible(utils.ChromecastHLSCandidate{
		Media: request.SourcePath, MediaType: request.SourceType, Transcode: request.Transcode,
		External: request.Live != nil, Duration: request.Duration,
	}) {
		return route
	}
	url, err := s.startChromecastHLS(ctx, request, route.ID)
	if err != nil {
		s.warn("Chromecast HLS unavailable, using progressive transcode: " + err.Error())
		return route
	}
	route.URL = url
	route.MediaType, route.Seekable, route.VODHLS = "application/vnd.apple.mpegurl", true, true
	return route
}

// startChromecastHLS starts the job and returns its playlist URL. The job
// is removed with the media route routeID it replaces, or on Stop.
func (s *runtimeMediaServer) startChromecastHLS(ctx context.Context, request playback.ServerRequest, routeID string) (string, error) {
	// FFmpeg opens the source by name, outside the library's root
	// handles: a path that left its media root since (a swapped symlink)
	// keeps the progressive stream, read through the confined opener.
	// Torrents are fetched from their own local URL.
	input := request.SourcePath
	if _, torrent := mediasource.Lookup(input); !torrent {
		resolved, ok := s.confine(input)
		if !ok {
			return "", errors.New("media path left its library root")
		}
		input = resolved
	}
	opts, cleanup, err := transcodeOptions(ctx, request, s.ffmpeg)
	if err != nil {
		return "", err
	}
	opts.LogOutput = s.logOutput
	job, err := utils.StartChromecastHLS(utils.ChromecastHLSConfig{
		Input: input, Duration: request.Duration, Options: opts, StartSeconds: request.SeekOffset,
	})
	if err != nil {
		cleanup()
		return "", err
	}
	hls, err := s.Server.AddChromecastHLS(ctx, job)
	if err != nil {
		job.Close()
		cleanup()
		return "", err
	}
	item := &producedItem{hls: job, routeID: routeID, release: func() {
		_ = s.Server.Remove(context.Background(), hls.ID)
		job.Close()
		cleanup()
	}}
	s.mu.Lock()
	s.produced = append(s.produced, item)
	s.mu.Unlock()
	return hls.URL + utils.ChromecastHLSPlaylist, nil
}

// prepareAirPlayMedia and newAirPlayWorkDir are test seams.
var (
	prepareAirPlayMedia = airplaymedia.Prepare
	newAirPlayWorkDir   = airplaymedia.NewWorkDir
)

// producedItem is server-produced output behind a route: a prepared AirPlay
// item and its private work dir, or a Chromecast HLS job.
type producedItem struct {
	prepared *airplaymedia.Prepared
	hls      *utils.ChromecastHLS
	routeID  string
	release  func()
	cancel   context.CancelFunc
	once     sync.Once
}

// cleanup stops the producer, releases source readers and removes all
// output. Idempotent.
func (i *producedItem) cleanup() {
	i.once.Do(func() {
		if i.prepared != nil {
			i.prepared.Cleanup()
		}
		if i.cancel != nil {
			i.cancel()
		}
		if i.release != nil {
			i.release()
		}
	})
}

// startAirPlay runs the shared AirPlay decision (direct, remux, transcode,
// still, audio file, live HLS) and serves its output. listen starts the
// listener; AddMedia reuses a running one.
func (s *runtimeMediaServer) startAirPlay(ctx context.Context, request playback.ServerRequest, listen bool) (playback.MediaRoute, error) {
	if request.Media == nil && request.Live == nil {
		return playback.MediaRoute{}, mediaserver.ErrOpenRequired
	}
	if listen {
		if err := s.Server.Listen(ctx, request.Target); err != nil {
			return playback.MediaRoute{}, fmt.Errorf("runtimeMediaServer.startAirPlay: %w", err)
		}
	}
	fail := func(item *producedItem, err error) (playback.MediaRoute, error) {
		if item != nil {
			item.cleanup()
		}
		if listen {
			_ = s.Server.Stop(context.Background())
		}
		return playback.MediaRoute{}, fmt.Errorf("runtimeMediaServer.startAirPlay: %w", err)
	}
	item, err := s.prepareAirPlay(ctx, request)
	if err != nil {
		return fail(nil, err)
	}
	route, err := s.serveAirPlay(ctx, request, item)
	if err != nil {
		return fail(item, err)
	}
	s.mu.Lock()
	s.produced = append(s.produced, item)
	s.mu.Unlock()
	return route, nil
}

func (s *runtimeMediaServer) prepareAirPlay(ctx context.Context, request playback.ServerRequest) (*producedItem, error) {
	// Disk-backed and locked: a remux would fill a tmpfs /tmp, and the
	// sweep removes it if this process dies.
	dir, release, err := newAirPlayWorkDir()
	if err != nil {
		return nil, fmt.Errorf("work dir: %w", err)
	}
	// Readers outlive the request: an HLS job reads its source until Stop.
	itemCtx, cancel := context.WithCancel(context.Background())
	item := &producedItem{release: release, cancel: cancel}
	req := airplaymedia.Request{
		// A speaker's client decodes the media as served.
		Speaker:          request.Target.AudioOnly,
		MediaType:        request.MediaType,
		EmbeddedSubtitle: -1,
		BurnSubtitles:    request.BurnSubtitle,
		ForceTranscode:   request.Transcode,
		ForceSDR:         request.ForceSDR,
		SubtitleSize:     utils.SubtitleSizeMedium,
		AudioTrack:       request.AudioTrack,
		SeekSeconds:      request.SeekOffset,
		FFmpegPath:       s.ffmpeg,
		WorkDir:          dir,
		TorrentSource:    request.TorrentSource,
		ImageDuration:    request.ImageDuration,
		LogOutput:        s.logOutput,
	}
	switch live := request.Live; {
	case live != nil:
		req.Media, req.External, req.Live, req.OnTitle, req.Country = live.URL, true, true, live.OnTitle, live.Country
	default:
		// Media only names the source; the confined opener reads it.
		req.Media = "media" + strings.ToLower(filepath.Ext("x"+request.MediaExt))
		open := request.Media
		req.Open = func() (io.ReadSeekCloser, error) {
			reader, _, err := open(itemCtx)
			return reader, err
		}
		if request.Subtitle != nil {
			req.SubtitlePath, err = writeAirPlaySubtitle(ctx, request.Subtitle, request.SubtitleExt, dir)
			if err != nil {
				item.cleanup()
				return nil, err
			}
		}
	}
	prepared, err := prepareAirPlayMedia(ctx, req)
	if err != nil {
		item.cleanup()
		switch {
		case errors.Is(err, airplaymedia.ErrFFmpegRequired), errors.Is(err, airplaymedia.ErrImageNeedsFFmpeg):
			s.warn(err.Error())
			return nil, fmt.Errorf("%w: %w: %w", playback.ErrUnsupported, playback.ErrFFmpegRequired, err)
		case errors.Is(err, airplaymedia.ErrNotMedia):
			return nil, fmt.Errorf("%w: %w: %w", playback.ErrUnsupported, playback.ErrNotMedia, err)
		case errors.Is(err, airplaymedia.ErrDolbyVisionFFmpeg):
			s.warn(err.Error())
			return nil, fmt.Errorf("%w: %w", playback.ErrUnsupported, err)
		case errors.Is(err, airplaymedia.ErrSpeakerAudioOnly):
			// An image, or a video stream the probe found: the controller
			// lets video containers reach a speaker for their audio.
			return nil, fmt.Errorf("%w: %w", controller.ErrAudioOnly, err)
		}
		return nil, err
	}
	item.prepared = prepared
	if prepared.Reason != "" {
		s.info("AirPlay: " + prepared.Reason)
	}
	return item, nil
}

// serveAirPlay mounts the prepared output and describes it to the controller.
func (s *runtimeMediaServer) serveAirPlay(ctx context.Context, request playback.ServerRequest, item *producedItem) (playback.MediaRoute, error) {
	p := item.prepared
	result := playback.MediaRoute{MediaType: p.MediaType, Seekable: p.Seekable, Transcoded: p.Transcoded(), HDR: p.SDRFallback}
	if !p.Image {
		// The receiver reports 0 while an EVENT playlist grows.
		result.Duration = p.Duration
	}
	switch {
	case p.Speaker && p.Live && request.Live != nil && !utils.IsHLSStream(request.Live.URL, request.MediaType):
		// The speaker's client decodes the station through the relay, which
		// reports its ICY titles. HLS stations are fetched directly.
		route, err := s.Server.AddMedia(ctx, playback.ServerRequest{Live: request.Live, MediaExt: request.MediaExt, MediaType: request.MediaType, Target: request.Target})
		if err != nil {
			return playback.MediaRoute{}, err
		}
		item.routeID, result.ID, result.URL = route.ID, route.ID, route.URL
		result.MediaType = cmp.Or(result.MediaType, request.MediaType)
	case p.Form == airplaymedia.FormDirectURL:
		// The receiver fetches the remote URL itself.
		result.URL = p.URL
		result.MediaType = cmp.Or(result.MediaType, request.MediaType)
	case p.Form == airplaymedia.FormHLS, p.Form == airplaymedia.FormLiveHLS:
		if p.Job == nil {
			return playback.MediaRoute{}, airplaymedia.ErrNoMedia
		}
		route, err := s.Server.AddDirectory(ctx, p.Job.Dir())
		if err != nil {
			return playback.MediaRoute{}, err
		}
		item.routeID, result.ID = route.ID, route.ID
		result.URL = route.URL + p.Job.Playlist()
		result.Offset, result.HasOffset = p.Offset, true
		if p.SubtitleTrack >= 0 {
			// Signals the rendition to select; the master references it.
			result.SubtitleURL = route.URL + utils.AirPlaySubtitlePlaylist
		}
	default:
		open, ext := request.Media, request.MediaExt
		if p.Form == airplaymedia.FormFile || open == nil {
			if p.Path == "" {
				return playback.MediaRoute{}, airplaymedia.ErrNoMedia
			}
			open, ext = fileOpener(p.Path), filepath.Ext(p.Path)
		}
		route, err := s.Server.AddMedia(ctx, playback.ServerRequest{Media: open, MediaExt: ext, MediaType: p.MediaType, Target: request.Target})
		if err != nil {
			return playback.MediaRoute{}, err
		}
		item.routeID, result.ID, result.URL = route.ID, route.ID, route.URL
	}
	if result.MediaType == "" {
		result.MediaType = "application/octet-stream"
	}
	return result, nil
}

// writeAirPlaySubtitle copies the confined subtitle into dir for FFmpeg.
func writeAirPlaySubtitle(ctx context.Context, open playback.SourceOpener, extension, dir string) (string, error) {
	source, _, err := open(ctx)
	if err != nil {
		return "", fmt.Errorf("open subtitle: %w", err)
	}
	defer source.Close()
	extension = strings.ToLower(extension)
	switch extension {
	case ".srt", ".vtt", ".ass", ".ssa":
	default:
		extension = ".srt"
	}
	path := filepath.Join(dir, "subtitle"+extension)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create subtitle: %w", err)
	}
	_, err = io.Copy(file, source)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("copy subtitle: %w", err)
	}
	return path, nil
}

func fileOpener(path string) playback.SourceOpener {
	return func(context.Context) (io.ReadSeekCloser, time.Time, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, time.Time{}, err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return nil, time.Time{}, err
		}
		return file, info.ModTime(), nil
	}
}

func (s *runtimeMediaServer) info(message string) {
	if s.log != nil {
		s.log.Info(message)
	}
}

func (s *runtimeMediaServer) warn(message string) {
	if s.log != nil {
		s.log.Warning(message)
	}
}
