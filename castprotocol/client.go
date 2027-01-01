package castprotocol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/castprotocol/v2/application"
	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	"go2tv.app/go2tv/v3/internal/logging"
	"go2tv.app/go2tv/v3/metadata"
)

// CastClient wraps go-chromecast Application for simplified API
type CastClient struct {
	app          *application.Application
	conn         cast.Conn // keep reference to connection for custom commands
	mu           sync.RWMutex
	host         string
	port         int
	connected    bool
	forcedClosed atomic.Bool
	Logger       *slog.Logger
	LogOutput    io.Writer
	initLogOnce  sync.Once
}

// ErrCastDisconnected reports a connection closed before media loading finished.
var ErrCastDisconnected = errors.New("chromecast connection closed during load")

// ErrUnknownContentType reports media whose type could not be detected. The
// receiver drops such a LOAD without a reply, so it must fail here instead.
var ErrUnknownContentType = errors.New("media type not recognised by Chromecast, try enabling transcoding")

// checkContentType rejects malformed types such as the "/" left by an
// undetected sniff. Empty stays allowed: the receiver then infers from the URL.
func checkContentType(contentType string) error {
	if contentType == "" {
		return nil
	}
	// Only type/subtype: parameters the receiver ignores must not fail a load.
	mediaType, _, _ := strings.Cut(contentType, ";")
	main, sub, ok := strings.Cut(strings.TrimSpace(mediaType), "/")
	if !ok || strings.TrimSpace(main) == "" || strings.TrimSpace(sub) == "" {
		return fmt.Errorf("checkContentType %q: %w", contentType, ErrUnknownContentType)
	}
	return nil
}

// ErrMediaNotReplaced reports a receiver that never started media loaded over
// the playing session.
var ErrMediaNotReplaced = errors.New("chromecast did not start replacement media")

// replacementSessionTimeout bounds the wait for a receiver to report the
// session a LOAD over playing media creates.
var replacementSessionTimeout = 5 * time.Second

// Log returns the slog logger, initializing it lazily if LogOutput is set.
// Same pattern as TVPayload.Log() in soapcalls/soapcallers.go.
func (c *CastClient) Log() *slog.Logger {
	if c.LogOutput != nil {
		c.initLogOnce.Do(func() {
			c.Logger = logging.NewJSON(c.LogOutput)
		})
	}
	if c.Logger == nil {
		return logging.Discard
	}
	return c.Logger
}

func NewCastClient(deviceAddr string) (*CastClient, error) {
	u, err := url.Parse(deviceAddr)
	if err != nil {
		return nil, fmt.Errorf("parse device addr: %w", err)
	}

	host := u.Hostname()
	port := 8009 // default Chromecast port
	if u.Port() != "" {
		fmt.Sscanf(u.Port(), "%d", &port)
	}

	// Create our own connection that we can use for custom commands
	conn := cast.NewConnection()

	// Create application with our connection and retry configuration
	app := application.NewApplication(
		application.WithConnection(conn),
		application.WithConnectionRetries(5), // Retry up to 5 times on connection failures (slow TVs need time to wake)
	)

	return &CastClient{
		app:  app,
		conn: conn,
		host: host,
		port: port,
	}, nil
}

// Connect establishes connection to the Chromecast device.
// The library handles retries internally with WithConnectionRetries(3).
func (c *CastClient) Connect() error {
	return c.ConnectContext(context.Background())
}

func (c *CastClient) ConnectContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.forcedClosed.Load() {
		return net.ErrClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.app == nil {
		return fmt.Errorf("chromecast connect: app is nil")
	}

	c.Log().Debug("connecting", "Method", "Connect", "Host", c.host, "Port", c.port)
	if err := c.app.StartContext(ctx, c.host, c.port); err != nil {
		c.Log().Error("connection failed", "Method", "Connect", "error", err)
		return fmt.Errorf("chromecast connect: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.forcedClosed.Load() {
		return net.ErrClosed
	}
	c.connected = true
	c.Log().Debug("connected successfully", "Method", "Connect")
	return nil
}

// isTimeoutError checks if an error is a timeout/deadline exceeded error.
// This typically happens when the TV needs to wake from sleep.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}

	// 1. Check for context timeouts (context deadline exceeded)
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// 2. Check for network timeouts (net: i/o timeout)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	return false
}

func (c *CastClient) defaultReceiverReady() bool {
	app := c.app.App()
	return app != nil && app.AppId == cast.DefaultMediaReceiverAppID && app.TransportId != ""
}

func normalizeMediaTitle(title string, mediaURL string) string {
	if normalized := deriveMediaTitle(title); normalized != "" {
		return normalized
	}
	return deriveMediaTitle(mediaURL)
}

func deriveMediaTitle(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	if u, err := url.Parse(value); err == nil && u.Scheme != "" {
		if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
			return base
		}
		if host := strings.TrimSpace(u.Host); host != "" {
			return host
		}
	}

	if base := filepath.Base(value); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}

	return value
}

// Ensure the Default Media Receiver is running before custom media commands.
func (c *CastClient) ensureDefaultReceiverReadyContext(ctx context.Context) error {
	if c.defaultReceiverReady() {
		return nil
	}

	if err := c.app.ProbeContext(ctx); err == nil && c.defaultReceiverReady() {
		return nil
	}

	var lastErr error
	for attempt := range 5 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.IsConnected() {
			return ErrCastDisconnected
		}

		c.Log().Debug("launching default receiver", "Method", "ensureDefaultReceiverReady", "Attempt", attempt+1)
		if err := LaunchDefaultReceiver(c.conn); err != nil {
			lastErr = err
			if isTimeoutError(err) && attempt < 4 {
				c.Log().Debug("timeout, TV may be waking up, retrying...", "Method", "ensureDefaultReceiverReady", "Attempt", attempt+1, "error", err)
				if !c.IsConnected() {
					return ErrCastDisconnected
				}
				if err := waitForContext(ctx, 4*time.Second); err != nil {
					return err
				}
				continue
			}
			c.Log().Error("launch receiver failed", "Method", "ensureDefaultReceiverReady", "error", err)
			return fmt.Errorf("launch receiver: %w", err)
		}

		for i := range 8 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !c.IsConnected() {
				return ErrCastDisconnected
			}

			if err := c.app.UpdateContext(ctx); err != nil {
				lastErr = err
				c.Log().Debug("app.Update retry", "Method", "ensureDefaultReceiverReady", "Attempt", i+1, "error", err)
				if err := waitForContext(ctx, time.Duration(i+1)*500*time.Millisecond); err != nil {
					return err
				}
				continue
			}

			if c.defaultReceiverReady() {
				c.Log().Debug("default receiver ready", "Method", "ensureDefaultReceiverReady", "TransportId", c.app.App().TransportId)
				return nil
			}

			lastErr = fmt.Errorf("failed to get default receiver transport ID after retries")
			if err := waitForContext(ctx, time.Duration(i+1)*500*time.Millisecond); err != nil {
				return err
			}
		}

		if attempt < 4 {
			c.Log().Debug("receiver not ready, retrying...", "Method", "ensureDefaultReceiverReady", "Attempt", attempt+1)
			if !c.IsConnected() {
				return ErrCastDisconnected
			}
			if err := waitForContext(ctx, 4*time.Second); err != nil {
				return err
			}
			continue
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("failed to get default receiver transport ID after retries")
	}

	c.Log().Error("failed to launch default receiver", "Method", "ensureDefaultReceiverReady", "error", lastErr)
	return lastErr
}

// Load loads media from URL onto the Chromecast.
// startTime is the position in seconds to start playback from.
// duration is the total media duration in seconds (0 to let Chromecast detect).
// If subtitleURL is provided, uses custom load command with subtitle tracks.
// If live is true, uses StreamType "LIVE" to identify as live stream.
func (c *CastClient) Load(mediaURL string, contentType string, title string, startTime int, duration float64, subtitleURL string, live bool) error {
	return c.LoadMedia(LoadRequest{
		MediaURL:    mediaURL,
		ContentType: contentType,
		Metadata:    metadata.Media{Title: title},
		StartTime:   startTime,
		Duration:    duration,
		SubtitleURL: subtitleURL,
		Live:        live,
	})
}

// LoadMedia loads media and protocol-neutral metadata onto the Chromecast.
func (c *CastClient) LoadMedia(req LoadRequest) error {
	return c.LoadMediaContext(context.Background(), req)
}

func (c *CastClient) LoadMediaContext(ctx context.Context, req LoadRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkContentType(req.ContentType); err != nil {
		return fmt.Errorf("LoadMedia: %w", err)
	}
	// Give the GUI's STOP callback a brief chance to reach the renderer before
	// forcing the transport closed. This still interrupts blocked I/O promptly.
	stopClose := context.AfterFunc(ctx, func() {
		time.AfterFunc(75*time.Millisecond, func() { _ = c.ForceClose() })
	})
	defer stopClose()
	req.Metadata.Title = normalizeMediaTitle(req.Metadata.Title, req.MediaURL)
	c.Log().Debug("loading media", "Method", "LoadMedia", "URL", req.MediaURL, "ContentType", req.ContentType, "Title", req.Metadata.Title, "StartTime", req.StartTime, "Duration", req.Duration, "HasSubs", req.SubtitleURL != "", "HasArtwork", req.Metadata.Artwork != nil, "Live", req.Live)

	// Check if connection is still active, reconnect if needed
	// This handles cases where Close() was called but the client is being reused
	if !c.IsConnected() {
		c.Log().Debug("connection closed, reconnecting", "Method", "Load")
		if err := c.ConnectContext(ctx); err != nil {
			return fmt.Errorf("reconnect before load: %w", err)
		}
	}

	// Metadata, subtitles, duration, and live streams require a custom LOAD.
	// (go-chromecast library hardcodes StreamType "BUFFERED" so we need custom path for LIVE)
	if !requiresCustomLoad(req) {
		// Retry loop for TV wake-up scenarios (timeout errors)
		var lastErr error
		for attempt := range 5 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !c.IsConnected() {
				return ErrCastDisconnected
			}
			if err := c.app.Load(req.MediaURL, req.StartTime, req.ContentType, false, false, false); err != nil {
				lastErr = err
				if isTimeoutError(err) && attempt < 5 {
					c.Log().Debug("timeout, TV may be waking up, retrying...", "Method", "Load", "Attempt", attempt, "error", err)
					if !c.IsConnected() {
						return ErrCastDisconnected
					}
					if err := waitForContext(ctx, 4*time.Second); err != nil {
						return err
					}
					continue
				}
				c.Log().Error("standard load failed", "Method", "Load", "error", err)
				return err
			}
			c.Log().Debug("standard load success", "Method", "Load")
			return nil
		}
		return lastErr
	}

	// With subtitles or custom duration: launch the app first WITHOUT loading media, then send custom load
	// This prevents double playback (first without subs, then with subs queued)
	// Retry loop for TV wake-up scenarios
	if err := c.ensureDefaultReceiverReadyContext(ctx); err != nil {
		return err
	}

	var lastErr error
	for attempt := range 5 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.IsConnected() {
			return ErrCastDisconnected
		}

		app := c.app.App()
		transportId := ""
		if app != nil {
			transportId = app.TransportId
		}

		if transportId == "" {
			lastErr = fmt.Errorf("failed to get transport ID after receiver launch")
			if attempt < 4 {
				c.Log().Debug("no transport ID, retrying...", "Method", "Load", "Attempt", attempt+1)
				if !c.IsConnected() {
					return ErrCastDisconnected
				}
				if err := waitForContext(ctx, 4*time.Second); err != nil {
					return err
				}
				continue
			}
			c.Log().Error("failed to get transport ID", "Method", "Load", "error", lastErr)
			return lastErr
		}

		// A reused receiver still reports the media being replaced; PLAY must
		// target the session this LOAD creates.
		previousSession := 0
		if _, media, _ := c.app.Status(); media != nil {
			previousSession = media.MediaSessionId
		}

		// For live streams: load PAUSED then immediately send PLAY command
		// This simulates a "fast click" which avoids the 20-30s buffer that autoplay=true triggers
		autoplay := !req.Live // Only autoplay if NOT a live stream
		err := loadMedia(c.conn, transportId, req, autoplay)
		if err != nil {
			lastErr = err
			if isTimeoutError(err) && attempt < 5 {
				c.Log().Debug("timeout, TV may be waking up, retrying...", "Method", "Load", "Attempt", attempt, "error", err)
				if !c.IsConnected() {
					return ErrCastDisconnected
				}
				if err := waitForContext(ctx, 4*time.Second); err != nil {
					return err
				}
				continue
			}
			c.Log().Error("custom LOAD failed", "Method", "LoadMedia", "error", err)
			return err
		}

		// For live streams: immediately send PLAY command after loading paused
		// This "fast play" behavior avoids the aggressive buffering that autoplay=true causes
		if req.Live {
			c.Log().Debug("live stream loaded paused, sending immediate PLAY to simulate fast click", "Method", "Load")
			if previousSession != 0 {
				if err := c.awaitReplacementSession(ctx, previousSession); err != nil {
					c.Log().Error("replacement media session missing", "Method", "LoadMedia", "error", err)
					return err
				}
			}
			var playErr error
			for i := range 3 {
				if err := ctx.Err(); err != nil {
					return err
				}
				// Refresh app state to get the mediaSessionId from LOAD response.
				// app.Unpause() needs this.
				if err := c.app.UpdateContext(ctx); err != nil {
					playErr = err
					if err := waitForContext(ctx, time.Duration(i+1)*200*time.Millisecond); err != nil {
						return err
					}
					continue
				}

				// Use app.Unpause() instead of standalone Play() because:
				// 1. PLAY requires mediaSessionId from LOAD response.
				// 2. app.Unpause() uses that stored session id.
				playErr = c.app.Unpause()
				if playErr == nil {
					c.Log().Debug("play command sent successfully", "Method", "Load", "Attempt", i+1)
					break
				}
				if err := waitForContext(ctx, time.Duration(i+1)*200*time.Millisecond); err != nil {
					return err
				}
			}
			if playErr != nil {
				c.Log().Warn("play command failed after retries", "Method", "Load", "error", playErr)
			}
		}

		c.Log().Debug("custom LOAD success", "Method", "LoadMedia")
		return nil
	}
	return lastErr
}

// awaitReplacementSession waits for the session a LOAD over playing media
// creates; PLAY sent to the old session would leave the new media paused.
func (c *CastClient) awaitReplacementSession(ctx context.Context, previous int) error {
	waitCtx, cancel := context.WithTimeout(ctx, replacementSessionTimeout)
	defer cancel()
	for {
		if err := c.app.UpdateContext(waitCtx); err == nil {
			if _, media, _ := c.app.Status(); media != nil && media.MediaSessionId != previous {
				return nil
			}
		}
		if !c.IsConnected() {
			return ErrCastDisconnected
		}
		if err := waitForContext(waitCtx, 250*time.Millisecond); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrMediaNotReplaced
		}
	}
}

func requiresCustomLoad(req LoadRequest) bool {
	return req.SubtitleURL != "" || req.TorrentSubtitleURL != "" || req.Duration != 0 || hasMediaMetadata(req.Metadata) || req.Live ||
		req.HLSSegmentFormat != "" || req.HLSVideoSegmentFormat != ""
}

// LoadOnExisting loads media on an already-running receiver (for seek operations).
// Unlike Load, this skips launching the receiver.
// Use this when the receiver is already playing media and you want to load new content.
// If live is true, uses StreamType "LIVE" to identify as live stream.
func (c *CastClient) LoadOnExisting(mediaURL string, contentType string, title string, startTime int, duration float64, subtitleURL string, live bool) error {
	return c.LoadMediaOnExisting(LoadRequest{
		MediaURL:    mediaURL,
		ContentType: contentType,
		Metadata:    metadata.Media{Title: title},
		StartTime:   startTime,
		Duration:    duration,
		SubtitleURL: subtitleURL,
		Live:        live,
	})
}

// LoadMediaOnExisting loads media and metadata on an already-running receiver.
func (c *CastClient) LoadMediaOnExisting(req LoadRequest) error {
	if err := checkContentType(req.ContentType); err != nil {
		return fmt.Errorf("LoadMediaOnExisting: %w", err)
	}
	req.Metadata.Title = normalizeMediaTitle(req.Metadata.Title, req.MediaURL)
	c.Log().Debug("loading media on existing receiver", "Method", "LoadMediaOnExisting", "URL", req.MediaURL, "ContentType", req.ContentType, "Title", req.Metadata.Title, "StartTime", req.StartTime, "Duration", req.Duration, "HasSubs", req.SubtitleURL != "", "HasArtwork", req.Metadata.Artwork != nil, "Live", req.Live)

	// LoadOnExisting requires an active connection (it's designed for already-running receivers)
	// Unlike Load(), we don't auto-reconnect because that would defeat the optimization purpose
	if !c.IsConnected() {
		return fmt.Errorf("not connected (LoadOnExisting requires active connection)")
	}

	// Retry getting app state with backoff (handles transient errors during seek)
	var transportId string
	for i := range 5 {
		if !c.IsConnected() {
			return ErrCastDisconnected
		}

		if err := c.app.Update(); err != nil {
			c.Log().Debug("app.Update retry", "Method", "LoadOnExisting", "Attempt", i+1, "error", err)
			time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
			continue
		}
		app := c.app.App()
		if app != nil && app.TransportId != "" {
			transportId = app.TransportId
			c.Log().Debug("got transport ID", "Method", "LoadOnExisting", "TransportId", transportId)
			break
		}
		time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
	}
	if transportId == "" {
		return fmt.Errorf("media receiver unavailable: missing transport ID")
	}

	// For LoadOnExisting, always autoplay since it's for seek operations on active content
	err := loadMedia(c.conn, transportId, req, true)
	if err != nil {
		c.Log().Error("failed", "Method", "LoadOnExisting", "error", err)
	} else {
		c.Log().Debug("success", "Method", "LoadOnExisting")
	}
	return err
}

// SetTrackTitle shows a live stream's current track without reloading it.
// An empty title restores the loaded title. Requires go2tv's receiver.
func (c *CastClient) SetTrackTitle(title string) error {
	app := c.app.App()
	if !c.IsConnected() || app == nil || app.TransportId == "" {
		return errors.New("set track title: media receiver unavailable")
	}
	payload := &TrackPayload{Type: "TRACK", Title: metadata.StripBidiControls(title)}
	requestID := nextRequestID()
	payload.SetRequestId(requestID)
	if err := c.conn.Send(requestID, payload, "sender-0", app.TransportId, TrackNamespace); err != nil {
		return fmt.Errorf("set track title: %w", err)
	}
	return nil
}

// Play resumes playback.
func (c *CastClient) Play() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("resuming playback", "Method", "Play")
	err := c.app.Unpause()
	if err != nil {
		c.Log().Error("failed", "Method", "Play", "error", err)
	}
	return err
}

// Pause pauses playback.
func (c *CastClient) Pause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("pausing playback", "Method", "Pause")
	err := c.app.Pause()
	if err != nil {
		c.Log().Error("failed", "Method", "Pause", "error", err)
	}
	return err
}

// Stop stops playback and closes the media session.
func (c *CastClient) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("stopping playback", "Method", "Stop")
	err := c.app.Stop()
	if err != nil {
		c.Log().Error("failed", "Method", "Stop", "error", err)
	}
	return err
}

// Seek seeks to position in seconds from start.
func (c *CastClient) Seek(seconds int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("seeking", "Method", "Seek", "Seconds", seconds)
	err := c.app.SeekFromStart(seconds)
	if err != nil {
		c.Log().Error("failed", "Method", "Seek", "error", err)
	}
	return err
}

// SetVolume sets volume (0.0 to 1.0).
func (c *CastClient) SetVolume(level float32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("setting volume", "Method", "SetVolume", "Level", level)
	err := c.app.SetVolume(level)
	if err != nil {
		c.Log().Error("failed", "Method", "SetVolume", "error", err)
	}
	return err
}

// SetMuted sets mute state.
func (c *CastClient) SetMuted(muted bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Log().Debug("setting mute", "Method", "SetMuted", "Muted", muted)
	err := c.app.SetMuted(muted)
	if err != nil {
		c.Log().Error("failed", "Method", "SetMuted", "error", err)
	}
	return err
}

// GetStatus returns current playback status.
// No mutex needed - only reads from underlying library which has its own sync.
func (c *CastClient) GetStatus() (*CastStatus, error) {
	// Single attempt on purpose: status callers poll frequently and tolerate
	// misses, so a fast error beats blocking ~35s in the wake-up retry loop
	// (that loop stays on the Load/Connect paths via app.Update).
	if err := c.app.UpdateOnce(); err != nil {
		c.Log().Error("app.Update failed", "Method", "GetStatus", "error", err)
		return nil, err
	}
	_, media, vol := c.app.Status()
	status := &CastStatus{}
	if vol != nil {
		status.Volume = float32(vol.Level)
		status.Muted = vol.Muted
	}
	if media != nil {
		status.PlayerState = media.PlayerState
		status.CurrentTime = media.CurrentTime
		if media.Media.Duration > 0 {
			status.Duration = media.Media.Duration
		}
		status.ContentType = media.Media.ContentType
		status.StreamType = media.Media.StreamType
		status.MediaTitle = media.Media.Metadata.Title
		status.MediaSessionID = media.MediaSessionId
		status.IdleReason = media.IdleReason
	} else {
		status.PlayerState = "IDLE"
	}
	return status, nil
}

// Close disconnects from the Chromecast device.
func (c *CastClient) Close(stopMedia bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.Log().Debug("closing connection", "Method", "Close", "StopMedia", stopMedia)
	c.connected = false
	err := c.app.Close(stopMedia)
	if err != nil {
		c.Log().Error("failed", "Method", "Close", "error", err)
	}
	return err
}

// ForceClose interrupts transport I/O without waiting on the client mutex.
func (c *CastClient) ForceClose() error {
	c.forcedClosed.Store(true)
	if c.app == nil {
		return nil
	}
	err := c.app.ForceClose()
	if c.conn != nil {
		_ = c.conn.Close()
	}
	return err
}

// StopAndClose gives STOP a short chance to reach the renderer, then closes
// the socket even if STOP or another client operation is blocked.
func (c *CastClient) StopAndClose(grace time.Duration) {
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Stop() }()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	_ = c.ForceClose()
}

// IsConnected returns whether client is connected.
// Uses RLock for read-only access to avoid blocking on mutex contention.
func (c *CastClient) IsConnected() bool {
	if c.forcedClosed.Load() {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.connected {
		return false
	}
	if conn, ok := c.conn.(interface{ IsConnected() bool }); ok {
		return conn.IsConnected()
	}
	return true
}

func waitForContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Host returns the hostname of the connected Chromecast device.
func (c *CastClient) Host() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.host
}

// Addr returns the host:port of the Chromecast device. One host can have
// several: a speaker and the groups it leads differ by port.
func (c *CastClient) Addr() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return net.JoinHostPort(c.host, strconv.Itoa(c.port))
}
