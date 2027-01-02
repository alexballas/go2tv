package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/utils"
)

// errAirPlayNoSession reports a control call without a playing AirPlay cast.
var errAirPlayNoSession = errors.New("airplay: no active session")

// errAirPlayStale reports an item whose action a newer one replaced before
// it loaded.
var errAirPlayStale = fmt.Errorf("airplay: action replaced: %w", context.Canceled)

const (
	// airplayControlTimeout bounds one control round trip (pause, seek, volume).
	airplayControlTimeout = 10 * time.Second
	// airplayVolumeStep is one volume button press, in percent.
	airplayVolumeStep = 5
	// airplayDefaultVolume is the assumed level when neither go2tv set one on
	// the client nor the receiver reports one (GET_PARAMETER is unverified).
	airplayDefaultVolume = 50
)

// airplayPlayInput is one item to cast, built from the desktop or mobile
// widgets (desktopAirPlayInput, airplayMobilePlay).
type airplayPlayInput struct {
	// MediaPath is a local file or torrent logical path. With Open it only
	// names the media (extension).
	MediaPath string
	// Open returns a fresh reader per call (Android content://).
	Open func() (io.ReadSeekCloser, error)
	// MediaURL is the remote URL of External media.
	MediaURL string
	// MediaType is the source MIME type, when known.
	MediaType string
	External  bool
	// Live marks an endless stream: no seek, receiver duration ignored.
	Live  bool
	Image bool
	// Radio is a radio-browser station (implies Live).
	Radio        bool
	SubtitlePath string
	// EmbeddedSubtitle is the ONE-based embedded subtitle track, 0 = none.
	EmbeddedSubtitle int
	// Burn renders the subtitle into the video.
	Burn      bool
	Transcode bool
	// SDR tone-maps HDR video to SDR: the receiver refused it as HDR.
	SDR bool
	// AudioTrack is the one-based audio track override, 0 = default.
	AudioTrack int
	// Start is the source position to start from (resume or seek restart).
	Start time.Duration
	// AutoSubtitles burns a torrent's embedded captions when no subtitle is
	// chosen (automatic subtitles).
	AutoSubtitles bool
	// ImageDuration is the image auto-skip interval, 0 when off.
	ImageDuration time.Duration
	// OnTitle receives ICY titles of relayed stations.
	OnTitle func(string)
	// Country is the station's ISO 3166 code, if known.
	Country string
	// Screencast casts the desktop capture as live HLS (desktop only).
	Screencast bool
}

// mediaName is what Prepare receives as Request.Media.
func (in airplayPlayInput) mediaName() string {
	if in.External {
		return in.MediaURL
	}
	return in.MediaPath
}

// playingName is what the UI shows as playing.
func (in airplayPlayInput) playingName() string {
	if in.Screencast {
		return lang.L("Cast Desktop Live Stream")
	}
	return in.mediaName()
}

// kind is the mediamodel kind of the source, "" when unknown.
func (in airplayPlayInput) kind() string {
	mt := strings.ToLower(in.MediaType)
	switch {
	case in.Image, strings.HasPrefix(mt, "image/"):
		return string(mediamodel.MediaKindImage)
	case strings.HasPrefix(mt, "audio/"):
		return string(mediamodel.MediaKindAudio)
	case strings.HasPrefix(mt, "video/"):
		return string(mediamodel.MediaKindVideo)
	case in.External:
		return ""
	}
	return string(mediamodel.KindForPath(in.MediaPath))
}

// image reports image media, which speakers refuse. Video is refused by
// Prepare: a sniffed video type may be audio in a video container.
func (in airplayPlayInput) image() bool {
	return in.kind() == string(mediamodel.MediaKindImage)
}

// airplayBaseRequest maps in onto a Prepare request; the platform hook
// airplayMediaRequest adds the mobile WorkDir.
func airplayBaseRequest(screen *FyneScreen, in airplayPlayInput) airplaymedia.Request {
	req := airplaymedia.Request{
		Media:            in.mediaName(),
		Open:             in.Open,
		MediaType:        in.MediaType,
		Kind:             in.kind(),
		External:         in.External,
		Live:             in.Live || in.Radio,
		SubtitlePath:     in.SubtitlePath,
		EmbeddedSubtitle: in.EmbeddedSubtitle - 1,
		BurnSubtitles:    in.Burn,
		ForceTranscode:   in.Transcode,
		ForceSDR:         in.SDR,
		SubtitleSize:     utils.SubtitleSizeMedium,
		AudioTrack:       in.AudioTrack,
		SeekSeconds:      max(int(in.Start/time.Second), 0),
		FFmpegPath:       screen.ffmpegPath,
		ImageDuration:    in.ImageDuration,
		OnTitle:          in.OnTitle,
		Country:          in.Country,
	}
	switch {
	case in.SubtitlePath != "":
		req.EmbeddedSubtitle = -1
	case in.EmbeddedSubtitle <= 0 && in.AutoSubtitles && in.Burn && !in.External:
		// Torrent captions burn only: extracting would download it all.
		req.TorrentSource = torrentSubtitleSource(in.MediaPath, true)
	}
	if screen.Debug != nil {
		req.LogOutput = screen.Debug
	}
	return req
}

// airplayRuntime is AirPlay state kept apart from airplayMu; mu guards it.
type airplayRuntime struct {
	mu sync.Mutex
	// loadMu makes the current-action check and client.Load one step, so a
	// stale action cannot replace a newer item on the receiver.
	loadMu sync.Mutex
	// item is the input of the playing item, for seek restarts.
	item    airplayPlayInput
	device  devType
	hasItem bool
	// server is the media server AirPlay started (also screen.httpserver).
	server *httphandlers.HTTPserver
	// userClient is loaded by userAction, the newest action using it.
	userClient *airplaycast.Client
	userAction uint64
	// Progress of the current item, read by the slider.
	progClient *airplaycast.Client
	progAction uint64
	duration   float64
	seekable   bool
	// Compatibility probe results and the running probe.
	compat      map[airplayCompatKey]utils.AirPlayDecisionInput
	compatProbe *airplayCompatProbe
	// startupAction is the action of a starting cast, loadAction the one
	// loading an item; 0 when none. Volume presses meanwhile wait in intent.
	startupAction uint64
	loadAction    uint64
	intent        airplayIntent
	// screencastAction is the action of the last screencast startup.
	screencastAction uint64
}

// airplayRT returns screen's AirPlay runtime state.
func airplayRT(screen *FyneScreen) *airplayRuntime {
	return &screen.airplayState
}

// Test seams.
var (
	airplayPrepare    = airplaymedia.Prepare
	airplayListenAddr = utils.ReserveListenAddress
	airplayStartServe = func(listen string) (*httphandlers.HTTPserver, error) {
		srv := httphandlers.NewServer(listen)
		started := make(chan error, 1)
		go srv.StartServing(started)
		if err := <-started; err != nil {
			return nil, err
		}
		return srv, nil
	}
	// airplayWatchHook replaces the status watcher; nil runs it.
	airplayWatchHook func(*FyneScreen, uint64, *airplaycast.Client)
)

// airplayStartWatcher starts the status watcher of actionID's item.
func airplayStartWatcher(screen *FyneScreen, actionID uint64, client *airplaycast.Client) {
	if hook := airplayWatchHook; hook != nil {
		hook(screen, actionID, client)
		return
	}
	go airplayStatusWatcher(screen, actionID, client)
}

// airplayPlayAction casts in to dev. Run it in a goroutine; everything it
// publishes is fenced by actionID.
func airplayPlayAction(screen *FyneScreen, actionID uint64, dev devType, ctx context.Context, in airplayPlayInput) {
	if ctx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return
	}
	screen.setActiveDevice(dev)
	switch {
	case dev.isAudioOnly && in.Screencast:
		airplayFailItem(ctx, screen, actionID, errors.New(lang.L("screencast is not supported by audio-only device")))
		return
	case dev.isAudioOnly && in.image():
		airplayFailItem(ctx, screen, actionID, errors.New(lang.L("Video/Image file not supported by audio-only device")))
		return
	}
	client := screen.reusableAirPlayClientForDevice(dev)
	if client == nil {
		c, err := connectAirPlayForAction(ctx, screen, actionID, dev)
		if err != nil {
			airplayFailItem(ctx, screen, actionID, err)
			return
		}
		if !screen.installAirPlayClientForAction(actionID, c) {
			_ = c.ForceClose()
			return
		}
		client = c
	}
	airplayRunItem(ctx, screen, actionID, dev, client, in)
}

// airplayRunItem prepares, serves and loads in on client, then publishes the
// item and starts its watcher. Shared by play, seek restarts and skips.
func airplayRunItem(ctx context.Context, screen *FyneScreen, actionID uint64, dev devType, client *airplaycast.Client, in airplayPlayInput) {
	if !airplayBeginLoad(screen, actionID, client) {
		airplayAbandonClient(screen, actionID, client)
		return
	}
	loading := lang.L("Loading media…")
	if dev.name != "" {
		loading += " · " + dev.name
	}
	screen.setAirPlayStatus(actionID, loading)
	p, req, err := airplayStartItem(ctx, screen, actionID, dev, client, in)
	screen.clearAirPlayStatus(actionID)
	// Seek restarts must not repeat a refused start.
	in.Transcode, in.SDR = req.ForceTranscode, req.ForceSDR
	if ctx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		// Stopped or replaced while loading: this item must not play on.
		airplayEndLoad(screen, actionID)
		airplayAbandonClient(screen, actionID, client)
		if p != nil {
			p.Cleanup()
		}
		return
	}
	if err != nil {
		airplayEndLoad(screen, actionID)
		airplayFailItem(ctx, screen, actionID, err)
		return
	}
	old, ok := screen.installAirPlayMediaForAction(actionID, p)
	if !ok {
		airplayEndLoad(screen, actionID)
		airplayAbandonClient(screen, actionID, client)
		p.Cleanup()
		return
	}
	if old != nil && old != p {
		go old.Cleanup()
	}

	rt := airplayRT(screen)
	rt.mu.Lock()
	rt.item, rt.device, rt.hasItem = in, dev, true
	rt.progClient, rt.progAction, rt.duration, rt.seekable = nil, 0, 0, false
	rt.mu.Unlock()
	screen.ffmpegSeek.Store(int64(math.Round(p.Offset)))
	screen.mediaDuration = p.Duration
	if in.MediaType != "" {
		screen.SetMediaType(in.MediaType)
	}
	if in.Radio {
		screen.reportRadioPlayback(in.MediaURL)
	}
	if !screen.castPlaying(actionID, dev, in.playingName()) {
		airplayEndLoad(screen, actionID)
		return
	}
	setPlayPauseView("Pause", screen)
	airplayItemStarted(screen, in)
	// Before the watcher: its first poll shows the applied mute state.
	airplayFinishStartup(screen, actionID)
	airplayStartWatcher(screen, actionID, client)
}

// airplayStartItem prepares in and loads it. A refused start is retried once
// (Prepared.Retry: HDR tone-mapped to SDR, else transcoded), since the
// receiver reports no error for media it cannot play, only a start timeout.
// req is the request that played.
func airplayStartItem(ctx context.Context, screen *FyneScreen, actionID uint64, dev devType, client *airplaycast.Client, in airplayPlayInput) (p *airplaymedia.Prepared, req airplaymedia.Request, err error) {
	req = airplayMediaRequest(screen, in)
	req.Speaker = dev.isAudioOnly
	prepare := airplayPrepare
	if in.Screencast {
		prepare = func(ctx context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
			return airplayScreencastPrepare(ctx, screen, req)
		}
	}
	p, err = prepare(ctx, req)
	if err != nil {
		return nil, req, fmt.Errorf("airplayStartItem: %w", err)
	}
	err = airplayLoadPrepared(ctx, screen, actionID, dev, client, p)
	if retry, ok := p.Retry(req); ok && err != nil && errors.Is(err, airplay.ErrCouldNotPlay) &&
		ctx.Err() == nil && screen.isChromecastActionCurrent(actionID) {
		p.Cleanup()
		req = retry
		if p, err = prepare(ctx, req); err != nil {
			return nil, req, fmt.Errorf("airplayStartItem: retry: %w", err)
		}
		err = airplayLoadPrepared(ctx, screen, actionID, dev, client, p)
	}
	if err != nil {
		p.Cleanup()
		return nil, req, fmt.Errorf("airplayStartItem: %w", airplayRefusedError(err, req.ForceTranscode || p.Transcoded()))
	}
	return p, req, nil
}

// airplayLoadPrepared serves p (unless it is a remote URL) and queues it.
// A replaced action fails with errAirPlayStale without touching the receiver:
// Prepare of an older action can finish after a newer item loaded.
func airplayLoadPrepared(ctx context.Context, screen *FyneScreen, actionID uint64, dev devType, client *airplaycast.Client, p *airplaymedia.Prepared) error {
	mediaURL := p.URL
	if p.Form != airplaymedia.FormDirectURL {
		srv, err := airplayEnsureServer(screen, actionID, dev)
		if err != nil {
			return err
		}
		if mediaURL, err = p.Register(srv, utils.ListenBaseURL(srv.GetAddr())); err != nil {
			return err
		}
	}
	rt := airplayRT(screen)
	rt.loadMu.Lock()
	defer rt.loadMu.Unlock()
	if ctx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return errAirPlayStale
	}
	return client.Load(ctx, p.LoadRequest(mediaURL))
}

// airplayEnsureServer returns the running AirPlay media server for dev's
// network, starting one when needed. Items share it: each registers its own
// random route.
func airplayEnsureServer(screen *FyneScreen, actionID uint64, dev devType) (*httphandlers.HTTPserver, error) {
	listen, releaseListen, err := airplayListenAddr(dev.addr)
	if err != nil {
		return nil, fmt.Errorf("airplayEnsureServer: %w", err)
	}
	defer releaseListen()
	ip, _, _ := net.SplitHostPort(listen)
	rt := airplayRT(screen)
	rt.mu.Lock()
	srv := rt.server
	rt.mu.Unlock()
	if srv != nil && airplayServerInstalled(screen, srv) {
		if host, _, err := net.SplitHostPort(srv.GetAddr()); err == nil && host == ip {
			return srv, nil
		}
	}

	srv, err = airplayStartServe(listen)
	if err != nil {
		return nil, fmt.Errorf("airplayEnsureServer: %w", err)
	}
	if !screen.isChromecastActionCurrent(actionID) {
		go srv.StopServer()
		return nil, context.Canceled
	}
	rt.mu.Lock()
	prevOwn := rt.server
	rt.server = srv
	rt.mu.Unlock()
	prev := airplayInstallServer(screen, srv)
	if prev != nil && prev != srv {
		go prev.StopServer()
	}
	if prevOwn != nil && prevOwn != srv && prevOwn != prev {
		go prevOwn.StopServer()
	}
	return srv, nil
}

// installAirPlayMediaForAction installs media unless a newer action began;
// it returns the replaced media for Cleanup.
func (p *FyneScreen) installAirPlayMediaForAction(actionID uint64, media *airplaymedia.Prepared) (*airplaymedia.Prepared, bool) {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	if !p.isChromecastActionCurrent(actionID) {
		return nil, false
	}
	old := p.airplayMedia
	p.airplayMedia, p.airplayItemImage = media, media.Image
	return old, true
}

// airplayAbandonClient closes the client of a stale action, unless a newer
// action (seek restart, skip) already loads on it.
func airplayAbandonClient(screen *FyneScreen, actionID uint64, client *airplaycast.Client) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	reused := rt.userClient == client && rt.userAction != actionID
	rt.mu.Unlock()
	screen.airplayMu.Lock()
	installed := screen.airplayClient == client
	screen.airplayMu.Unlock()
	if reused && installed {
		return
	}
	screen.dropAirPlayClient(client)
}

// dropAirPlayClient force-closes client and forgets it if installed.
func (p *FyneScreen) dropAirPlayClient(client *airplaycast.Client) {
	p.airplayMu.Lock()
	if p.airplayClient == client {
		p.airplayClient = nil
		p.airplayVolumeUnsupported = false
	}
	p.airplayMu.Unlock()
	_ = client.ForceClose()
}

// airplayReleaseItem frees the media and server of an ended item; the
// client stays for the next item. It blocks until both are released.
func airplayReleaseItem(screen *FyneScreen) {
	media := screen.swapAirPlayMedia(nil, false)
	srv := airplayTakeServer(screen)
	airplayClearProgress(screen)
	if media != nil {
		media.Cleanup()
	}
	if srv != nil {
		srv.StopServer()
	}
}

// airplayTakeServer detaches the server AirPlay started.
func airplayTakeServer(screen *FyneScreen) *httphandlers.HTTPserver {
	rt := airplayRT(screen)
	rt.mu.Lock()
	srv := rt.server
	rt.server = nil
	rt.mu.Unlock()
	if srv != nil {
		airplayClearServer(screen, srv)
	}
	return srv
}

func airplayClearProgress(screen *FyneScreen) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	rt.item, rt.hasItem = airplayPlayInput{}, false
	rt.progClient, rt.progAction, rt.duration, rt.seekable = nil, 0, 0, false
	// A load in progress keeps its presses; it settles them itself.
	dropped := rt.settleIntentLocked()
	rt.mu.Unlock()
	if dropped {
		airplayShowMuted(screen, false)
	}
}

// airplayFailItem reports err for a current action and resets the UI. A
// cancelled pairing resets silently. The receiver session stops too: the UI
// no longer controls whatever it still shows.
func airplayFailItem(ctx context.Context, screen *FyneScreen, actionID uint64, err error) {
	if ctx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return
	}
	screen.showPlaybackError(airplayUserError(err))
	airplayReleaseItem(screen)
	if client := screen.reusableAirPlayClientForDevice(screen.getActiveDevice()); client != nil {
		_ = client.Stop()
	}
	airplayShowMuted(screen, false)
	startAfreshPlayButton(screen)
}

// airplayTogglePause pauses or resumes the playing AirPlay cast. It returns
// false, doing nothing, without one. Call it off the UI thread.
func airplayTogglePause(screen *FyneScreen) bool {
	actionID := screen.castActionID()
	client := screen.activeAirPlayClient()
	if client == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), airplayControlTimeout)
	defer cancel()
	st, err := client.GetStatus(ctx)
	if err != nil {
		// Dead session: drop it so the next cast reconnects.
		screen.dropAirPlayClient(client)
		airplayReleaseItem(screen)
		startAfreshPlayButton(screen)
		return true
	}
	switch st.PlayerState {
	case airplaycast.StatePlaying, airplaycast.StateBuffering:
		if err := client.Pause(ctx); err != nil {
			screen.showPlaybackError(airplayUserError(err))
			return true
		}
		screen.showToggledCast(actionID, "Paused", "Play")
	case airplaycast.StatePaused:
		if err := client.Play(ctx); err != nil {
			screen.showPlaybackError(airplayUserError(err))
			return true
		}
		screen.showToggledCast(actionID, "Playing", "Pause")
	default:
		// The item ended while the UI still showed it.
		airplayReleaseItem(screen)
		startAfreshPlayButton(screen)
	}
	return true
}

type airplaySeekRoute int

const (
	airplaySeekRefused airplaySeekRoute = iota
	// airplaySeekNative seeks the receiver.
	airplaySeekNative
	// airplaySeekRestart re-prepares the item from the target.
	airplaySeekRestart
)

// airplaySeekTarget is what decides how a seek runs.
type airplaySeekTarget struct {
	Form     airplaymedia.Form
	Live     bool
	Seekable bool
	// Offset is the source second at receiver position 0.
	Offset float64
	// SeekableEnd is the receiver's seekable end in seconds, 0 if unknown.
	SeekableEnd float64
	// Complete: the HLS job produced the whole item.
	Complete bool
}

// airplaySeekPlan routes a seek to source second sec and returns the
// receiver position for a native seek. The receiver can still have a
// short playlist after FFmpeg finishes. Session.Seek clamps to that range.
func airplaySeekPlan(t airplaySeekTarget, sec int) (airplaySeekRoute, int) {
	if t.Live || !t.Seekable {
		return airplaySeekRefused, 0
	}
	if t.Form != airplaymedia.FormHLS {
		return airplaySeekNative, sec
	}
	rel := float64(sec) - t.Offset
	switch {
	case rel < 0:
		return airplaySeekRestart, 0
	case rel <= t.SeekableEnd, t.Complete && t.SeekableEnd == 0:
		return airplaySeekNative, int(math.Round(rel))
	}
	return airplaySeekRestart, 0
}

func airplayJobComplete(p *airplaymedia.Prepared) bool {
	return p.Job != nil && p.Job.Complete()
}

// airplaySeek moves the playing AirPlay cast to source second sec, unless the
// cast of epoch has ended. Call it off the UI thread.
func airplaySeek(screen *FyneScreen, sec int, epoch uint64) error {
	client := screen.activeAirPlayClient()
	media, _ := screen.currentAirPlayMedia()
	if client == nil || media == nil {
		return errAirPlayNoSession
	}
	target := airplaySeekTarget{
		Form:     media.Form,
		Live:     media.Live,
		Seekable: media.Seekable,
		Offset:   media.Offset,
		Complete: airplayJobComplete(media),
	}
	ctx, cancel := context.WithTimeout(context.Background(), airplayControlTimeout)
	defer cancel()
	if target.Form == airplaymedia.FormHLS && target.Seekable && !target.Live {
		if st, err := client.GetStatus(ctx); err == nil {
			target.SeekableEnd = st.SeekableEnd
		}
	}
	if screen.seekEpoch.Load() != epoch {
		return errAirPlayStale // the receiver was slow; Next loads another item
	}
	route, pos := airplaySeekPlan(target, sec)
	switch route {
	case airplaySeekNative:
		if err := client.Seek(ctx, pos); err != nil {
			return fmt.Errorf("airplaySeek: %w", err)
		}
		screen.notifyMPRISSeek(sec)
		return nil
	case airplaySeekRestart:
		return airplayRestartAt(screen, client, sec, epoch)
	}
	return fmt.Errorf("airplaySeek: %w", airplaycast.ErrNotSeekable)
}

// airplayRestartAt re-prepares the playing item from source second sec on
// the same client when the receiver cannot seek there.
func airplayRestartAt(screen *FyneScreen, client *airplaycast.Client, sec int, epoch uint64) error {
	rt := airplayRT(screen)
	rt.mu.Lock()
	in, dev, ok := rt.item, rt.device, rt.hasItem
	rt.mu.Unlock()
	if !ok {
		return errAirPlayNoSession
	}
	in.Start = time.Duration(sec) * time.Second
	ctx, finish, started := screen.beginWork()
	if !started {
		return context.Canceled
	}
	defer finish()
	var actionID uint64
	// On the UI thread like Next: a seek it ended must not take over its action.
	fyne.DoAndWait(func() {
		if screen.seekEpoch.Load() == epoch {
			actionID = screen.nextChromecastActionID()
		}
	})
	if actionID == 0 {
		return errAirPlayStale
	}
	screen.notifyMPRISSeek(sec)
	airplayRunItem(ctx, screen, actionID, dev, client, in)
	return nil
}

// airplayReplaceForSkip loads in over the playing AirPlay cast on the same
// client (skip, auto-play, station switch) as actionID, which the caller
// took before preparing in: that fences the old item's watcher. It returns
// false, doing nothing, without a reusable client; a replaced action counts
// as handled. Call it off the UI thread.
func airplayReplaceForSkip(screen *FyneScreen, actionID uint64, in airplayPlayInput) bool {
	if !screen.isChromecastActionCurrent(actionID) {
		return true
	}
	dev := screen.getActiveDevice()
	client := screen.reusableAirPlayClientForDevice(dev)
	if client == nil {
		return false
	}
	ctx, finish, started := screen.beginWork()
	if !started {
		return true
	}
	defer finish()
	airplayRunItem(ctx, screen, actionID, dev, client, in)
	return true
}

// airplayResumeWatching watches the playing item again under a fresh action
// after a skip that fenced its watcher failed. When the item already ended
// (auto-play) it stops the session and resets the UI. Call it off the UI
// thread.
func airplayResumeWatching(screen *FyneScreen, dev devType) {
	client := screen.reusableAirPlayClientForDevice(dev)
	media, _ := screen.currentAirPlayMedia()
	if client != nil && media != nil {
		airplayStartWatcher(screen, screen.nextChromecastActionID(), client)
		return
	}
	airplayReleaseItem(screen)
	if client != nil {
		_ = client.Stop()
	}
	startAfreshPlayButton(screen)
}

// airplayNoteVolumeErr remembers a receiver without volume control.
func airplayNoteVolumeErr(screen *FyneScreen, err error) {
	if errors.Is(err, airplaycast.ErrVolumeUnsupported) {
		screen.setAirPlayVolumeUnsupported(true)
		fyne.Do(screen.refreshPlaybackReadiness)
	}
}

// airplaySetVolume sets the playing cast's level, 0..100. Call it off the
// UI thread.
func airplaySetVolume(screen *FyneScreen, pct int) error {
	client := screen.activeAirPlayClient()
	if client == nil {
		return errAirPlayNoSession
	}
	pct = min(max(pct, 0), 100)
	ctx, cancel := context.WithTimeout(context.Background(), airplayControlTimeout)
	defer cancel()
	if err := client.SetVolume(ctx, pct); err != nil {
		airplayNoteVolumeErr(screen, err)
		return fmt.Errorf("airplaySetVolume: %w", err)
	}
	// SetVolume also unmutes: receivers have no mute flag.
	airplayShowMuted(screen, false)
	return nil
}

// airplayVolume is the playing cast's level: the one set through its
// client, else the receiver's. Call it off the UI thread.
func airplayVolume(screen *FyneScreen) (int, error) {
	client := screen.activeAirPlayClient()
	if client == nil {
		return 0, errAirPlayNoSession
	}
	ctx, cancel := context.WithTimeout(context.Background(), airplayControlTimeout)
	defer cancel()
	level, err := client.Volume(ctx)
	if err != nil {
		return 0, fmt.Errorf("airplayVolume: %w", err)
	}
	return level, nil
}

// airplayVolumeDelta is the level change of one volume up or down press.
func airplayVolumeDelta(up bool) int {
	if up {
		return airplayVolumeStep
	}
	return -airplayVolumeStep
}

// airplayAdjustVolume steps the level by delta and returns the new level.
// It starts from airplayDefaultVolume when the level is unknown; a failed
// read does not mark volume unsupported (GET may fail where SET works).
func airplayAdjustVolume(screen *FyneScreen, delta int) (int, error) {
	level, err := airplayVolume(screen)
	switch {
	case errors.Is(err, errAirPlayNoSession):
		return 0, err
	case err != nil:
		level = airplayDefaultVolume
	}
	level = min(max(level+delta, 0), 100)
	return level, airplaySetVolume(screen, level)
}

// airplaySetMuted mutes (lowest level) or restores the remembered level.
func airplaySetMuted(screen *FyneScreen, muted bool) error {
	client := screen.activeAirPlayClient()
	if client == nil {
		return errAirPlayNoSession
	}
	ctx, cancel := context.WithTimeout(context.Background(), airplayControlTimeout)
	defer cancel()
	if err := client.SetMuted(ctx, muted); err != nil {
		airplayNoteVolumeErr(screen, err)
		return fmt.Errorf("airplaySetMuted: %w", err)
	}
	return nil
}

// airplayTeardownFunc detaches the AirPlay cast and resets the progress UI;
// the returned func closes the client, cleans the media up and stops the
// server. It is nil without an AirPlay cast. Call it before clearing the
// active device: a client counts only when it owns that device.
func airplayTeardownFunc(screen *FyneScreen) func() {
	owns, hasMedia := airplayCastState(screen)
	if !owns && !hasMedia {
		return nil
	}
	var client *airplaycast.Client
	if owns {
		client = screen.airplayClientForStop()
	}
	return airplayDetachFunc(screen, client, (*airplaycast.Client).Close)
}

// airplayEndSession ends the AirPlay cast once auto-play found no next item:
// the media and server go and the receiver session stops, but the client
// stays installed for the next cast (a reconnect may raise macOS's accept
// prompt again). Call it before clearing the active device; the next cast
// waits for it (waitDLNATeardown).
func airplayEndSession(screen *FyneScreen) {
	owns, hasMedia := airplayCastState(screen)
	if !owns && !hasMedia {
		return
	}
	var client *airplaycast.Client
	if owns {
		screen.airplayMu.Lock()
		client = screen.airplayClient
		screen.airplayMu.Unlock()
	}
	end := airplayDetachFunc(screen, client, (*airplaycast.Client).Stop)
	go end()
}

// airplayCastState reports a client owning the active device and installed
// media.
func airplayCastState(screen *FyneScreen) (owns, hasMedia bool) {
	active := screen.getActiveDevice()
	screen.airplayMu.Lock()
	defer screen.airplayMu.Unlock()
	return airplayClientOwnsDevice(screen.airplayClient, active), screen.airplayMedia != nil
}

// airplayDetachFunc detaches the media and server and resets the progress
// UI; the returned func ends client (when not nil), cleans the media up and
// stops the server.
func airplayDetachFunc(screen *FyneScreen, client *airplaycast.Client, end func(*airplaycast.Client) error) func() {
	media := screen.swapAirPlayMedia(nil, false)
	srv := airplayTakeServer(screen)
	airplayClearProgress(screen)
	// Without a session the button controls nothing; the next session's
	// status shows a receiver still muted.
	airplayShowMuted(screen, false)
	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	fyne.Do(func() {
		if screen.SlideBar != nil {
			screen.SlideBar.SetValue(0)
		}
		if screen.CurrentPos != nil {
			screen.CurrentPos.Set("00:00:00")
		}
		if screen.EndPos != nil {
			screen.EndPos.Set("00:00:00")
		}
	})
	prev, done := airplayTeardownBarrier(screen)
	return func() {
		if done != nil {
			defer close(done)
		}
		if prev != nil {
			<-prev
		}
		if client != nil {
			_ = end(client)
		}
		if media != nil {
			media.Cleanup()
		}
		if srv != nil {
			srv.StopServer()
		}
	}
}

// airplayRadioTitles is the OnTitle hook of a station. Only a relayed
// station (live HLS through FFmpeg) has titles go2tv reads from the relay;
// a direct one keeps the GUI's own ICY monitor (startRadioSongMonitor skips
// stations marked relayed).
func airplayRadioTitles(screen *FyneScreen, mediaURL, mediaType string) func(string) {
	pol := airplaymedia.ExternalURLPolicy(mediaURL, mediaType, true, screen.ffmpegStatus() == nil)
	if pol.Form != airplaymedia.FormLiveHLS {
		return nil
	}
	return screen.radioRelayTitles(mediaURL)
}
