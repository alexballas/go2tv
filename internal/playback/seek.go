package playback

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"go2tv.app/go2tv/v3/utils"
)

var (
	ErrSeekNegative     = errors.New("seek position negative")
	ErrSeekPastDuration = errors.New("seek position past duration")
	ErrSeekUnsupported  = errors.New("seek protocol unsupported")
	ErrStaleOperation   = errors.New("stale playback operation")
)

type SeekRequest struct {
	Protocol   string
	Transcoded bool
	Seconds    int
	Duration   int
	Server     ServerRequest
	Load       LoadRequest
}

// SeekEngine owns operation generations. Transport calls remain synchronous and cancellable.
type SeekEngine struct {
	mu         sync.Mutex
	generation uint64
	dlna       DLNATransport
	cast       ChromecastTransport
	airplay    AirPlayTransport
	server     MediaServer
}

// SeekResult reports how a seek was carried out.
type SeekResult struct {
	Generation uint64
	// Restarted: the media server restarted at SeekOffset; the renderer
	// timeline now starts there.
	Restarted  bool
	SeekOffset int
	// Reloaded: the restart loaded a new item on the renderer, replacing
	// the playing one, even when the seek then failed.
	Reloaded bool
	// RoutesDropped: the restart stopped the media server, and with it every
	// earlier route, even when the seek then failed.
	RoutesDropped bool
	// MediaURL is what the renderer plays after a restart: every server start
	// serves the media at a new URL. RouteIDs are the routes of that start.
	// Both are set even when the seek then failed.
	MediaURL string
	RouteIDs []string
}

func NewSeekEngine(dlna DLNATransport, cast ChromecastTransport, server MediaServer) *SeekEngine {
	return &SeekEngine{dlna: dlna, cast: cast, server: server}
}

// WithAirPlay sets the AirPlay transport and returns e.
func (e *SeekEngine) WithAirPlay(t AirPlayTransport) *SeekEngine {
	e.airplay = t
	return e
}

func (e *SeekEngine) Generation() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.generation
}

func (e *SeekEngine) nextGeneration() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.generation++
	return e.generation
}

func (e *SeekEngine) current(g uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.generation == g
}

func ValidateSeek(seconds, duration int) error {
	if seconds < 0 {
		return ErrSeekNegative
	}
	if duration < 0 || seconds > duration {
		return ErrSeekPastDuration
	}
	return nil
}

func (e *SeekEngine) Seek(ctx context.Context, req SeekRequest) (uint64, error) {
	result, err := e.SeekWithResult(ctx, req)
	return result.Generation, err
}

// SeekWithResult is Seek that also reports whether the stream was restarted, so
// callers know which timeline offset now applies.
func (e *SeekEngine) SeekWithResult(ctx context.Context, req SeekRequest) (SeekResult, error) {
	result := SeekResult{SeekOffset: req.Server.SeekOffset}
	if req.Protocol == "AirPlay" && req.Load.Live {
		// Endless streams report bogus durations; never seek them.
		result.Generation = e.Generation()
		return result, ErrSeekUnsupported
	}
	if err := ValidateSeek(req.Seconds, req.Duration); err != nil {
		result.Generation = e.Generation()
		return result, err
	}
	if ctx == nil {
		result.Generation = e.Generation()
		return result, errors.New("seek context required")
	}
	generation := e.nextGeneration()
	result.Generation = generation
	var err error
	restarted, offset := false, req.Seconds
	switch req.Protocol {
	case "DLNA":
		if e.dlna == nil {
			err = ErrSeekUnsupported
			break
		}
		if !req.Transcoded {
			err = e.dlna.Seek(ctx, clockTime(req.Seconds))
			break
		}
		err, restarted = e.restartDLNA(ctx, req, &result), true
	case "Chromecast":
		if e.cast == nil {
			err = ErrSeekUnsupported
			break
		}
		if !req.Transcoded {
			err = e.cast.Seek(ctx, req.Seconds)
			break
		}
		err, restarted = e.restartCast(ctx, req, &result), true
	case "AirPlay":
		if e.airplay == nil {
			err = ErrSeekUnsupported
			break
		}
		if target, ok := e.airplayNativeTarget(ctx, req); ok {
			err = e.airplay.Seek(ctx, target)
			break
		}
		offset, err = e.restartAirPlay(ctx, req, &result)
		restarted = true
	default:
		err = ErrSeekUnsupported
	}
	if err != nil {
		return result, err
	}
	if restarted {
		result.Restarted, result.SeekOffset = true, offset
	}
	if !e.current(generation) {
		return result, ErrStaleOperation
	}
	return result, nil
}

// airplayNativeTarget returns the item-timeline position for a native seek.
// Direct media always seek natively; server-produced streams only inside the
// range the receiver reports seekable, else they restart at the target.
func (e *SeekEngine) airplayNativeTarget(ctx context.Context, req SeekRequest) (int, bool) {
	if !req.Transcoded {
		return req.Seconds, true
	}
	offset := req.Server.SeekOffset
	if req.Seconds < offset {
		return 0, false
	}
	status, err := e.airplay.Status(ctx)
	if err != nil || req.Seconds-offset > status.SeekableEnd {
		return 0, false
	}
	return req.Seconds - offset, true
}

// restartServer serves the media from req.Seconds on, points req.Load at it and
// notes the new routes in result.
func (e *SeekEngine) restartServer(ctx context.Context, req *SeekRequest, result *SeekResult) (MediaRoute, error) {
	if err := e.server.Stop(ctx); err != nil {
		return MediaRoute{}, fmt.Errorf("stop media server: %w", err)
	}
	result.RoutesDropped = true
	req.Server.SeekOffset = req.Seconds
	route, err := e.server.Start(ctx, req.Server)
	if err != nil {
		return MediaRoute{}, fmt.Errorf("restart media server: %w", err)
	}
	req.Load.MediaURL, req.Load.Start = route.URL, 0
	req.Load.SubtitleURL = route.SubtitleURL
	req.Load.TorrentSubtitleURL = route.TorrentSubtitleURL
	artworkID := e.restoreArtwork(ctx, &req.Load)
	result.MediaURL = route.URL
	for _, id := range []string{route.ID, route.SubtitleID, route.TorrentSubtitleID, artworkID} {
		if id != "" {
			result.RouteIDs = append(result.RouteIDs, id)
		}
	}
	return route, nil
}

// restartDLNA reloads the renderer at req.Seconds.
func (e *SeekEngine) restartDLNA(ctx context.Context, req SeekRequest, result *SeekResult) error {
	if e.server == nil {
		return errors.New("media server unavailable")
	}
	if err := e.dlna.Stop(ctx); err != nil {
		return fmt.Errorf("stop DLNA: %w", err)
	}
	if _, err := e.restartServer(ctx, &req, result); err != nil {
		return err
	}
	if err := e.dlna.Load(ctx, req.Load); err != nil {
		return fmt.Errorf("reload DLNA: %w", err)
	}
	if err := e.dlna.Play(ctx); err != nil {
		return fmt.Errorf("replay DLNA: %w", err)
	}
	return nil
}

func (e *SeekEngine) restartCast(ctx context.Context, req SeekRequest, result *SeekResult) error {
	if e.server == nil {
		return errors.New("media server unavailable")
	}
	if _, err := e.restartServer(ctx, &req, result); err != nil {
		return err
	}
	if err := e.cast.LoadOnExisting(ctx, req.Load); err != nil {
		return fmt.Errorf("reload Chromecast: %w", err)
	}
	return nil
}

// restartAirPlay restarts production at req.Seconds and returns the source
// second the new stream really starts at (a stream copy begins on a keyframe).
func (e *SeekEngine) restartAirPlay(ctx context.Context, req SeekRequest, result *SeekResult) (offset int, err error) {
	if e.server == nil {
		return 0, errors.New("media server unavailable")
	}
	route, err := e.restartServer(ctx, &req, result)
	if err != nil {
		return 0, err
	}
	// Prepare starts the output of a seek at the end a few seconds before
	// it: the receiver starts there too, not past the end.
	target := utils.AirPlayHLSSeek(req.Seconds, route.Duration)
	offset = target
	if route.HasOffset {
		offset = int(math.Round(route.Offset))
	}
	// A stream copy begins on the keyframe before the target: start the
	// receiver at the target inside it instead of replaying up to a GOP.
	req.Load.Start = max(target-offset, 0)
	if route.MediaType != "" {
		req.Load.MediaType = route.MediaType
	}
	result.Reloaded = true
	if err := e.airplay.LoadOnExisting(ctx, req.Load); err != nil {
		return 0, fmt.Errorf("reload AirPlay: %w", err)
	}
	return offset, nil
}

// restoreArtwork serves the artwork again and returns its route ID, "" for none.
func (e *SeekEngine) restoreArtwork(ctx context.Context, load *LoadRequest) string {
	if e.server == nil || load == nil || len(load.ArtworkData) == 0 || load.Metadata.Artwork == nil {
		return ""
	}
	route, err := e.server.Add(ctx, RouteRequest{MediaType: load.Metadata.Artwork.MIMEType, Contents: load.ArtworkData})
	if err != nil {
		load.Metadata.Artwork = nil
		return ""
	}
	load.Metadata.Artwork.URL = route.URL
	return route.ID
}

func clockTime(seconds int) string {
	h := seconds / 3600
	m := seconds % 3600 / 60
	s := seconds % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}
