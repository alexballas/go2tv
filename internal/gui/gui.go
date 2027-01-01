//go:build !(android || ios)

package gui

import (
	"context"
	"embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fynetooltip "github.com/alexballas/fyne-tooltip"
	ttwidget "github.com/alexballas/fyne-tooltip/widget"
	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/app"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/crashlog"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/radiobrowser"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/rtmp"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// screencastSession abstracts a live screencast capture session.
// Both the Chromecast HLS pipeline (go2tv.app/screencast/hls.Session)
// and the DLNA MPEG-TS pipeline (go2tv.app/screencast/ts.Session) implement it.
type screencastSession interface {
	Close() error
	Done() <-chan error
	StderrTail(n int) string
}

type mprisBridge interface {
	refresh()
	volume(float64)
	seeked(int64)
	close()
}

func (p *FyneScreen) notifyMPRISSeek(seconds int) {
	if p.mpris != nil {
		p.mpris.seeked(int64(seconds) * 1_000_000)
	}
}

func (p *FyneScreen) refreshMPRISProgress() {
	if p.mpris != nil {
		p.mpris.refresh()
	}
}

// FyneScreen .
type FyneScreen struct {
	// refreshDiscoverySetting updates the hint as discovery results change.
	refreshDiscoverySetting func()
	workers                 backgroundWork
	radioSong               radioSongState
	radio                   *radioView
	radioArtworkCache       *radioArtworkCache
	radioIconDir            string
	radioArtworkResolved    bool
	radioArtwork            *metadata.ArtworkAsset
	radioSelected           radiobrowser.Station
	urlInput                string // last URL-mode input, restored when URL mode returns
	mpris                   mprisBridge
	mediaSelection          *mediaSelectionCard
	// subtitlesOff is the explicit "None" mode, unlike Automatic which
	// leaves embedded subtitles to the DLNA TV.
	subtitlesOff             bool
	playbackStatus           *playbackStatusLabel
	deviceSummary            *widget.Label
	tempFiles                []string
	SelectInternalSubs       *widget.Select
	CurrentPos               binding.String
	EndPos                   binding.String
	serverStopCTX            context.Context
	cancelServerStop         context.CancelFunc
	Current                  fyne.Window
	cancelEnablePlay         context.CancelFunc
	PlayPause                *widget.Button
	playPauseToolTip         *ttwidget.Button
	Debug                    *debugWriter
	DiscoveryDebug           *debugWriter
	VolumeUp                 *widget.Button
	SkipPreviousButton       *widget.Button
	SkipNextButton           *widget.Button
	tvdata                   *soapcalls.TVPayload
	dlnaQueueMu              sync.Mutex
	dlnaQueueOperationMu     sync.Mutex
	torrent                  torrentUIState
	torrentPlayPending       chan struct{}
	torrentPlaySeek          *castSeek // for the cast that waits for torrentPlayPending
	tabs                     *container.AppTabs
	CheckVersion             *widget.Button
	CustomSubsCheck          *widget.Check
	NextMediaCheck           *widget.Check
	LoopSelectedCheck        *widget.Check
	TranscodeCheckBox        *widget.Check
	ScreencastCheckBox       *widget.Check
	Stop                     *widget.Button
	DeviceList               *deviceList
	httpserver               *httphandlers.HTTPserver
	MediaText                *widget.Entry
	ExternalMediaURL         *widget.Check
	SkinNextOnlySameTypes    bool
	dlnaMonitor              *dlnaPlaybackSession
	dlnaTeardownDone         chan struct{}
	dlnaGaplessUnavailable   map[string]bool
	dlnaGaplessStrikes       map[string]int
	dlnaFollowupCancel       context.CancelFunc
	dlnaActionID             atomic.Uint64
	subtitleProbeCancel      context.CancelFunc
	subtitleProbeDone        chan struct{} // closed once the latest probe ends
	SlideBar                 *tappedSlider
	MuteUnmute               *widget.Button
	VolumeDown               *widget.Button
	selectedDevice           devType
	activeDevice             devType
	selectedDeviceType       string
	chromecastClient         *castprotocol.CastClient // Active Chromecast connection
	chromecastActionID       uint64                   // cast-action generation, Chromecast and AirPlay
	imageAutoSkipID          uint64
	State                    string
	mediafile                string
	playingMediaPath         string
	version                  string
	eventURL                 string
	subsfile                 string
	embeddedSubtitle         *utils.EmbeddedSubtitle
	controlURL               string
	renderingControlURL      string
	connectionManagerURL     string
	pinnedIP                 string // address the control URLs were checked against
	currentmfolder           string
	ffmpegPath               string
	ffmpegSeek               atomic.Int64 // where the running transcode started, not where the next one will
	castBurnSubtitles        bool
	castingMediaType         string  // MIME type of currently casting media (e.g., "image/jpeg", "video/mp4")
	mediaDuration            float64 // Actual media duration in seconds (from ffprobe, for transcoded streams)
	selectedArtwork          *selectedArtwork
	currentArtwork           *metadata.ArtworkAsset
	currentArtworkIdentity   string
	queuedArtwork            *metadata.ArtworkAsset
	queuedArtworkIdentity    string
	artworkCache             map[string]artworkCacheEntry
	chromecastCheckedFile    string                        // Tracks which file was already auto-checked for Chromecast compatibility
	chromecastProbe          *chromecastCompatibilityProbe // UI-thread owned
	chromecastProbePending   atomic.Bool
	mediaFormats             []string
	videoFormats             []string
	muError                  sync.RWMutex
	mu                       sync.RWMutex
	ffmpegPathChanged        bool
	ffmpegCheckPath          string
	ffmpegCheckErr           error
	ffmpegCheckValid         bool
	ffmpegCheckDirty         bool
	Medialoop                bool
	sliderActive             bool
	audio                    audioTrackState
	audioPicker              audioPicker
	skips                    skipState
	dlnaSeekRestart          atomic.Bool
	chromecastTranscode      *chromecastSource // the running progressive transcode
	dlnaCastDevice           devType           // the device tvdata is for
	seekEpoch                atomic.Uint64     // counts endSeeks: a seek belongs to one cast
	seekRestarts             atomic.Uint64
	seekRestartTarget        atomic.Pointer[playbackTarget]     // where the last seek restart casts again
	seekRestartCancel        atomic.Pointer[context.CancelFunc] // ends that restart
	chromecastSkips          atomic.Int32                       // skips loading their item
	skippedResume            resumePlaybackSession              // of the item they leave, UI-thread owned
	imageAutoSkipTimeout     int
	Transcode                bool
	Screencast               bool
	screencastPrevTranscode  transcodeChoice
	screencastPrevExternal   bool
	screencastPrevManualSubs bool
	screencastPrevLoop       bool
	screencastPrevNext       bool
	screencastPrevMediaText  string
	screencastPrevMediaFile  string
	screencastSession        screencastSession
	screencastMu             sync.Mutex
	ErrorVisible             bool
	Hotkeys                  bool
	hotkeysSuspendCount      int32
	MediaBrowse              *widget.Button
	QueueButton              *widget.Button
	ClearMedia               *widget.Button
	SubsBrowse               *widget.Button
	SessionQueue             *SessionQueue
	queueWindow              fyne.Window
	queueList                *widget.List
	queueHeader              *widget.Label
	queueDetails             *widget.Label
	queueAddButton           *widget.Button
	queuePlayNowButton       *widget.Button
	queueRemoveButton        *widget.Button
	queueMoveUpButton        *widget.Button
	queueMoveDownButton      *widget.Button
	queueClearButton         *widget.Button
	queueSelectedIndex       int
	queueRevision            uint64
	lastQueueUIState         queueUIState
	queueUIStateValid        bool
	lastQueueTapIndex        int
	lastQueueTapAt           time.Time
	muted                    bool
	ActiveDeviceLabel        *widget.Label
	ActiveDeviceIcon         *widget.Icon
	ActiveDeviceCard         *widget.Card
	streamDetails            *streamDetailsView
	rtmpServer               *rtmp.Server
	rtmpServerCheck          *widget.Check
	burnSubtitlesCheck       *wrappingCheck
	transcodeToolTipCheck    *ttwidget.Check
	screencastToolTipCheck   *ttwidget.Check
	rtmpServerToolTipCheck   *ttwidget.Check
	internalSubsToolTip      *hotkeySelect
	hotkeys                  func(*fyne.KeyEvent) // window hotkeys; desktop only
	rtmpURLCard              *widget.Card
	rtmpURLEntry             *widget.Entry
	rtmpKeyEntry             *widget.Entry
	rtmpHLSURL               string // The local HLS HLS URL
	rtmpPrevExternalMediaURL bool
	rtmpPrevLoop             bool
	rtmpPrevMediaText        string
	rtmpPrevMediaFile        string
	imageAutoSkipMediaPath   string
	imageAutoSkipCancel      context.CancelFunc
	rtmpMu                   sync.Mutex
	rtmpStopDone             <-chan struct{}
	resumeSession            resumePlaybackSession
	Crash                    *crashlog.Session
	PendingCrashPath         string
	renderGate               rendererControlGate
	remoteSession            *remoteSessionManager
	remoteSessionStatus      *remoteSessionStatusView
	remoteSessionUpdatesDone func()
	remoteDialog             dialog.Dialog
	shutdownOnce             sync.Once
	shutdownDone             chan struct{}
	shutdownWaitOnce         sync.Once
	shutdownWaitCh           chan struct{}

	airplaySession
}

type droppedMediaMode uint8

const (
	droppedMediaModeReplace droppedMediaMode = iota
	droppedMediaModeAppend
)

func (s *FyneScreen) updateFFmpegDependentCheckTooltips() {
	if s == nil {
		return
	}

	ffmpegMissing := s.ffmpegCheckValid && !s.ffmpegCheckDirty && s.ffmpegCheckPath == s.ffmpegPath && s.ffmpegCheckErr != nil
	toolTipMsg := lang.L("ffmpeg is required. install it or update ffmpeg path in Settings")

	setToolTip := func(ttCheck *ttwidget.Check, baseCheck *widget.Check) {
		if ttCheck == nil || baseCheck == nil {
			return
		}
		if ffmpegMissing && baseCheck.Disabled() {
			ttCheck.SetToolTip(toolTipMsg)
			return
		}
		ttCheck.SetToolTip("")
	}

	if s.ffmpegCheckValid && !s.ffmpegCheckDirty && s.ffmpegCheckPath == s.ffmpegPath {
		s.updateChromecastSubtitleAvailability(s.ffmpegCheckErr)
	}
	setToolTip(s.transcodeToolTipCheck, s.TranscodeCheckBox)
	setToolTip(s.screencastToolTipCheck, s.ScreencastCheckBox)
	setToolTip(s.rtmpServerToolTipCheck, s.rtmpServerCheck)
}

func (s *FyneScreen) markFFmpegPathChanged() {
	if s == nil {
		return
	}

	s.ffmpegPathChanged = true
	s.ffmpegCheckDirty = true
}

func (s *FyneScreen) ffmpegStatus() error {
	if s == nil {
		return nil
	}

	if !s.ffmpegCheckValid || s.ffmpegCheckDirty || s.ffmpegCheckPath != s.ffmpegPath {
		return s.validateFFmpeg()
	}

	return s.ffmpegCheckErr
}

func (s *FyneScreen) validateFFmpeg() error {
	if s == nil {
		return nil
	}

	ctx := s.playbackStartupContext()
	err := utils.CheckFFmpegContext(ctx, s.ffmpegPath)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.ffmpegCheckPath = s.ffmpegPath
	s.ffmpegCheckErr = err
	s.ffmpegCheckValid = true
	s.ffmpegCheckDirty = false
	return err
}

//go:embed translations
var translations embed.FS

// Start .
func Start(ctx context.Context, s *FyneScreen) {
	if s == nil {
		return
	}
	s.torrent.ctx = ctx

	if s.tempFiles == nil {
		s.tempFiles = make([]string, 0)
	}

	defer func() {
		for _, file := range s.tempFiles {
			os.Remove(file)
		}
	}()

	w := s.Current
	w.SetOnDropped(onDropFiles(s))

	mainContent := container.NewScroll(container.NewPadded(mainWindow(s)))
	// Before Settings is built, so the relaxed-discovery checkbox shows the
	// session's real mode.
	applyRelaxedDiscoveryPref()
	settingsContent := container.NewScroll(container.NewPadded(settingsWindow(s)))
	tabs := container.NewAppTabs(
		container.NewTabItem("Go2TV", mainContent),
		container.NewTabItem(lang.L("Settings"), settingsContent),
		container.NewTabItem(lang.L("About"), aboutWindow(s)),
	)

	s.Hotkeys = true
	tabs.OnSelected = func(t *container.TabItem) {
		if t.Text == lang.L("Settings") && s.refreshDiscoverySetting != nil {
			s.refreshDiscoverySetting()
		}
		if t.Text == "Go2TV" {
			if s.renderGate.remoteLeaseHeld() {
				// Remote session owns the renderer; availability is recomputed
				// when the lease is released.
				s.Hotkeys = false
				return
			}
			s.Hotkeys = true
			if s.rtmpServer == nil && !s.Screencast {
				s.TranscodeCheckBox.Enable()
				if s.ScreencastCheckBox != nil && !s.Screencast {
					s.ScreencastCheckBox.Enable()
				}
				s.SlideBar.Enable()
			} else if s.Screencast {
				s.TranscodeCheckBox.Disable()
			}

			ffmpegErr := s.ffmpegStatus()
			if ffmpegErr != nil {
				s.TranscodeCheckBox.SetChecked(false)
				s.TranscodeCheckBox.Disable()
				if s.ScreencastCheckBox != nil {
					s.ScreencastCheckBox.SetChecked(false)
					s.ScreencastCheckBox.Disable()
				}
				setInternalSubsDropdownNoSubs(s, true)
			}

			if ffmpegErr != nil {
				s.rtmpServerCheck.SetChecked(false)
				s.rtmpServerCheck.Disable()
			} else {
				if s.rtmpServer == nil && !s.Screencast {
					s.rtmpServerCheck.Enable()
				}
			}
			s.updateFFmpegDependentCheckTooltips()

			if s.ffmpegPathChanged {
				// Re-probe ffmpeg-derived state only (subs, compatibility,
				// video thumbnail); reselecting would rebuild the queue and
				// treat URLs as local paths.
				if ffmpegErr == nil && s.mediafile != "" && !s.ExternalMediaURL.Checked {
					updateInternalSubsDropdownAsync(s, s.mediafile)
					s.checkChromecastCompatibility()
					s.selectArtwork(s.mediafile)
				}
				s.ffmpegPathChanged = false
			}

			return
		}
		s.Hotkeys = false
	}

	s.ffmpegPathChanged = false

	if err := s.ffmpegStatus(); err != nil {
		s.TranscodeCheckBox.Disable()
		if s.ScreencastCheckBox != nil {
			s.ScreencastCheckBox.Disable()
		}
		s.rtmpServerCheck.Disable()
	}
	s.updateFFmpegDependentCheckTooltips()

	s.tabs = tabs
	s.mpris = startMPRIS(s)
	if s.mpris != nil {
		defer s.mpris.close()
		s.mpris.refresh()
	}

	w.SetContent(fynetooltip.AddWindowToolTipLayer(tabs, w.Canvas()))
	w.Resize(mainTabWindowSize(w, tabs, mainContent))
	w.CenterOnScreen()
	w.SetMaster()

	devices.StartDiscovery(ctx)

	if app := fyne.CurrentApp(); app != nil {
		app.Lifecycle().SetOnStopped(func() {
			// Non-blocking final safety trigger; never waits on the UI path.
			s.beginGUIShutdown()
			if s.Crash != nil {
				_ = s.Crash.CloseClean()
			}
		})
	}

	go func() {
		<-ctx.Done()
		<-s.shutdownWait()
		if s.Crash != nil {
			_ = s.Crash.CloseClean()
		}
		// os.Exit skips the deferred close; release MPRIS and its artwork dir.
		if s.mpris != nil {
			s.mpris.close()
		}
		os.Exit(0)
	}()

	// Main-window close starts cleanup off the UI goroutine and returns
	// immediately; the window closes once the managed child is reaped and
	// RTMP/screencast teardown finished.
	w.SetCloseIntercept(func() {
		done := s.shutdownWait()
		go func() {
			<-done
			fyne.Do(func() {
				w.SetCloseIntercept(nil)
				w.Close()
			})
		}()
	})

	go silentCheckVersion(s)
	showPendingCrashPopup(s)

	w.ShowAndRun()
	<-s.shutdownWait()
}

func (s *FyneScreen) currentHTTPServer() *httphandlers.HTTPserver {
	s.dlnaQueueMu.Lock()
	defer s.dlnaQueueMu.Unlock()
	return s.httpserver
}

// EmitMsg Method to implement the screen interface
func (p *FyneScreen) EmitMsg(a string) {
	fyne.Do(func() {
		switch a {
		case "Playing":
			p.updateScreenState("Playing")
			setPlayPauseView("Pause", p)
		case "Paused":
			p.updateScreenState("Paused")
			setPlayPauseView("Play", p)
		case "Stopped":
			stopAction(p)
		default:
			dialog.ShowInformation("?", "Unknown callback value", p.Current)
		}
	})
}

// Fini Method to implement the screen interface.
// Will only be executed when we receive a callback message,
// not when we explicitly click the Stop button.
func (p *FyneScreen) Fini() {
	fyne.Do(func() {
		if p.Screencast {
			return
		}

		target := autoPlayPlaybackTarget(p)

		// For Chromecast, ignore gapless setting (it's DLNA-specific)
		isChromecast := target.device.deviceType == devices.DeviceTypeChromecast
		isAirPlay := target.device.deviceType == devices.DeviceTypeAirPlay
		endSession := func() {
			switch {
			case isChromecast:
				p.releaseChromecastServer()
			case isAirPlay:
				// Before the reset clears the device that names the client.
				airplayEndSession(p)
			}
			startAfreshPlayButton(p)
		}

		// An item removed from the playlist has no successor.
		queue, _ := p.queueSnapshot()
		removed := (p.ExternalMediaURL == nil || !p.ExternalMediaURL.Checked) &&
			(queue == nil || queue.IndexByPath(p.mediafile) < 0)

		// Finished-media transitions should always restart from a stopped state.
		// Otherwise playAction may interpret the follow-up as pause/resume.
		p.updateScreenState("Stopped")
		if removed {
			endSession()
			return
		}

		if p.NextMediaCheck.Checked {
			_, nextMediaPath, err := getNextAutoPlayMediaOrError(p)
			if err != nil {
				if !isTraversalBoundaryError(err) {
					check(p, err)
				}
				endSession()
				return
			}

			// Receiver sessions load the next item on the same client.
			switch {
			case isChromecast && p.reusableChromecastClientForDevice(target.device) != nil,
				isAirPlay && p.reusableAirPlayClientForDevice(target.device) != nil:
				if err := skipToMediaPathOnTargetAction(p, nextMediaPath, target); err != nil {
					endSession()
				}
				return
			}

			if err := setCurrentMediaPath(p, nextMediaPath); err != nil {
				check(p, err)
				endSession()
				return
			}
			p.checkCastCompatibility(target)

			go func() {
				if !isChromecast && !isAirPlay {
					stopActionSync(p)
				}
				if started, superseded := p.playAfterCompatibilityCheck(context.Background(), target, nil); !started && !superseded {
					fyne.Do(endSession) // other media was selected
				}
			}()
			return
		}
		// Main media loop logic
		if p.Medialoop {
			go playActionOnTarget(p, target)
		}
	})
}

func check(s *FyneScreen, err error) {
	checkInWindow(s, err, s.Current)
}

func (s *FyneScreen) showPlaybackError(err error) { check(s, err) }

func checkInWindow(s *FyneScreen, err error, parent fyne.Window) {
	s.muError.Lock()
	defer s.muError.Unlock()

	fyne.Do(func() {
		if err != nil && !s.ErrorVisible {
			s.ErrorVisible = true
			logDialogError(s.Debug, err)
			e := dialog.NewError(errors.New(userErrorMessage(err)), parent)
			e.Show()
			e.SetOnClosed(func() {
				s.ErrorVisible = false
			})
		}
	})
}

var (
	errNoNextQueueMedia     = errors.New("no next queued media")
	errNoPreviousQueueMedia = errors.New("no previous queued media")
)

// Traversal is queue-only. Local file selection always creates or updates
// SessionQueue, so next/previous/autoplay operate on one clear source of truth.
func getAdjacentMedia(screen *FyneScreen, delta int) (string, string, error) {
	return getAdjacentQueuedMedia(screen, delta, false)
}

func getAdjacentQueuedMedia(screen *FyneScreen, delta int, wrap bool) (string, string, error) {
	return getAdjacentQueuedMediaFromPath(screen, screen.mediafile, delta, wrap)
}

func getAdjacentQueuedMediaFromPath(screen *FyneScreen, mediaPath string, delta int, wrap bool) (string, string, error) {
	queue, _ := screen.queueSnapshot()
	if queue == nil || queue.Len() == 0 {
		return "", "", errors.New(lang.L("queue is empty"))
	}

	currentIndex := queue.IndexByPath(mediaPath)
	if currentIndex == -1 {
		return "", "", errors.New(lang.L("current media file is not in the queue"))
	}
	queue.SetCurrentIndex(currentIndex)

	nextIndex := queue.AdjacentIndex(delta, screen.SkinNextOnlySameTypes, wrap)
	if nextIndex == -1 {
		if delta < 0 {
			return "", "", errNoPreviousQueueMedia
		}

		return "", "", errNoNextQueueMedia
	}

	item, _ := queue.Item(nextIndex)
	return item.BaseName(), item.Path(), nil
}

func isTraversalBoundaryError(err error) bool {
	return errors.Is(err, errNoNextQueueMedia) ||
		errors.Is(err, errNoPreviousQueueMedia)
}

func getNextAutoPlayMediaOrError(screen *FyneScreen) (string, string, error) {
	return getAdjacentQueuedMedia(screen, 1, true)
}

func autoSelectNextSubs(v string, screen *FyneScreen) {
	screen.subsfile = getNextPossibleSubs(v)
	fyne.Do(func() {
		if screen.mediaSelection != nil {
			screen.mediaSelection.refresh()
		}
	})
}

func getNextPossibleSubs(v string) string {
	for _, extension := range mediamodel.SubtitleExtensions() {
		possibleSub := strings.TrimSuffix(v, filepath.Ext(v)) + extension
		if _, err := os.Stat(possibleSub); err == nil {
			return possibleSub
		}
	}

	return ""
}

func setPlayPauseView(s string, screen *FyneScreen) {
	fyne.Do(func() {
		if screen.mediaSelection != nil {
			screen.mediaSelection.refresh()
		}
	})
	refreshPlaybackControls(s, screen)
}

func refreshPlaybackControls(s string, screen *FyneScreen) {
	if screen.renderGate.remoteLeaseHeld() {
		// Renderer controls stay locked while the remote session runs; the
		// lease release recomputes availability.
		return
	}

	fyne.Do(func() {
		// Check if we are casting an image
		isImage := false
		screen.mu.RLock()
		if strings.HasPrefix(screen.castingMediaType, "image/") {
			isImage = true
		}
		screen.mu.RUnlock()

		if isImage {
			screen.PlayPause.Disable()
			screen.PlayPause.SetIcon(theme.FileImageIcon())
			screen.PlayPause.SetText(lang.L("Image Casting") + "  ")
		} else {
			state := screen.getScreenState()
			if state == "Playing" || state == "Paused" {
				screen.PlayPause.Enable()
				switch s {
				case "Play":
					screen.PlayPause.SetText(lang.L("Play") + "  ")
					screen.PlayPause.SetIcon(theme.MediaPlayIcon())
				case "Pause":
					screen.PlayPause.SetText(lang.L("Pause") + "  ")
					screen.PlayPause.SetIcon(theme.MediaPauseIcon())
				}
			} else {
				// Stopped or initial state
				screen.PlayPause.Enable()

				if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked && screen.selectedDeviceType == devices.DeviceTypeChromecast {
					screen.PlayPause.SetText(lang.L("Start RTMP Session") + "  ")
				} else {
					screen.PlayPause.SetText(lang.L("Cast") + "  ")
					if screen.selectedDevice.addr == "" {
						screen.PlayPause.Disable()
					}
				}
				screen.PlayPause.SetIcon(theme.MediaPlayIcon())
			}
		}
		screen.refreshPlaybackReadiness()
		state := screen.getScreenState()
		if screen.torrentPlaybackPending() || screen.playbackStartupPending() || screen.dlnaPlaybackPending() || screen.dlnaSeekRestart.Load() || screen.chromecastCompatibilityPending() && state != "Playing" && state != "Paused" {
			screen.PlayPause.Disable()
		}
		screen.PlayPause.Refresh()
		screen.refreshTraversalControls()
	})
}

func setMuteUnmuteView(muted bool, screen *FyneScreen) {
	screen.mu.Lock()
	screen.muted = muted
	screen.mu.Unlock()

	fyne.Do(func() {
		screen.MuteUnmute.SetIcon(theme.VolumeMuteIcon())
		screen.MuteUnmute.SetText(lang.L("Mute"))
		if muted {
			screen.MuteUnmute.SetText(lang.L("Unmute"))
		}
		if muted {
			screen.MuteUnmute.Importance = widget.DangerImportance
		} else {
			screen.MuteUnmute.Importance = widget.LowImportance
		}
		screen.MuteUnmute.Refresh()
	})
}

func (p *FyneScreen) isMuted() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.muted
}

// updateScreenState updates the screen state based on
// the emitted messages. The State variable is used across
// the GUI interface to control certain flows.
func (p *FyneScreen) updateScreenState(a string) { p.changeScreenState(a, nil) }

// changeScreenState is updateScreenState unless allowed, called with mu held,
// reports false.
func (p *FyneScreen) changeScreenState(a string, allowed func() bool) bool {
	p.mu.Lock()
	if allowed != nil && !allowed() {
		p.mu.Unlock()
		return false
	}
	cancel := p.cancelEnablePlay
	p.cancelEnablePlay = nil
	p.State = a
	if a == "Stopped" {
		p.playingMediaPath = ""
	}
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a == "Stopped" {
		p.stopRadioSongMonitor()
	}
	if p.mpris != nil {
		p.mpris.refresh()
	}

	fyne.Do(func() {
		if p.DeviceList != nil {
			p.DeviceList.Refresh()
		}
		p.refreshAudioPicker()
		p.updateActiveDeviceView()
		p.clearHiddenDeviceSelection()
		p.refreshPlaybackReadiness()
		p.refreshQueueStateUI()
	})
	return true
}

// castPlaying shows the cast of actionID as playing mediaPath on device, like
// updateCastState.
func (p *FyneScreen) castPlaying(actionID uint64, device devType, mediaPath string) bool {
	return p.changeScreenState("Playing", func() bool {
		if p.chromecastActionID != actionID {
			return false
		}
		p.activeDevice, p.playingMediaPath = device, mediaPath
		return true
	})
}

func (p *FyneScreen) setActiveDevice(device devType) {
	p.mu.Lock()
	p.activeDevice = device
	p.mu.Unlock()

	fyne.Do(func() {
		if p.DeviceList != nil {
			p.DeviceList.Refresh()
		}
		p.updateActiveDeviceView()
	})
}

// Playback identity survives playlist edits and changes only with the session.
func (p *FyneScreen) nowPlayingPath() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.State != "Playing" && p.State != "Paused" {
		return ""
	}
	return p.playingMediaPath
}

// setPlayingMediaPath names what a cast plays, which each start has to do: by
// then another file may be selected for later.
func (p *FyneScreen) setPlayingMediaPath(path string) {
	p.mu.Lock()
	p.playingMediaPath = path
	p.mu.Unlock()
	if p.mpris != nil {
		p.mpris.refresh()
	}
	fyne.Do(func() {
		p.refreshPlaybackReadiness()
		p.refreshQueueStateUI()
	})
}

func (p *FyneScreen) getActiveDevice() devType {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return p.activeDevice
}

func (p *FyneScreen) updateActiveDeviceView() {
	p.refreshStreamDetails()
	if p.ActiveDeviceCard == nil || p.ActiveDeviceLabel == nil {
		return
	}

	if p.renderGate.remoteLeaseHeld() {
		p.ActiveDeviceCard.Hide()
		return
	}

	p.ActiveDeviceLabel.Importance = widget.MediumImportance
	p.ActiveDeviceLabel.Refresh()
	if p.ActiveDeviceIcon != nil {
		p.ActiveDeviceIcon.SetResource(theme.MediaPlayIcon())
	}

	state := p.getScreenState()
	isActivePlayback := state == "Playing" || state == "Paused"

	if !isActivePlayback {
		p.ActiveDeviceCard.Hide()
		return
	}

	activeDevice := p.getActiveDevice()
	if activeDevice.name != "" {
		p.ActiveDeviceLabel.SetText(activeDevice.name)
		p.ActiveDeviceCard.Show()
	} else {
		p.ActiveDeviceCard.Hide()
	}
}

func (p *FyneScreen) chromecastSessionClient() *castprotocol.CastClient {
	client := p.installedChromecastClient()
	if client == nil || !client.IsConnected() {
		return nil
	}

	if !chromecastClientOwnsDevice(client, p.getActiveDevice()) {
		return nil
	}

	return client
}

func (p *FyneScreen) activeChromecastPlaybackClient() *castprotocol.CastClient {
	switch p.getScreenState() {
	case "Playing", "Paused":
		return p.chromecastSessionClient()
	default:
		return nil
	}
}

func (p *FyneScreen) reusableChromecastClientForSelectedDevice() *castprotocol.CastClient {
	return p.reusableChromecastClientForDevice(p.selectedDevice)
}

func (p *FyneScreen) reusableChromecastClientForDevice(device devType) *castprotocol.CastClient {
	client := p.installedChromecastClient()
	if client == nil || !client.IsConnected() {
		return nil
	}

	if !chromecastClientOwnsDevice(client, device) {
		return nil
	}

	return client
}

// NewFyneScreen creates and initializes a new FyneScreen instance with the provided version string.
func NewFyneScreen(version string, crash *crashlog.Session) *FyneScreen {
	go2tv := app.NewWithID("app.go2tv.go2tv")
	// Resolve the saved theme before any window or widget caches its colors.
	go2tv.Settings().SetTheme(go2tvTheme{Theme: go2tv.Preferences().StringWithFallback("Theme", "System Default")})

	// Hack. Ongoing discussion in https://github.com/fyne-io/fyne/issues/5333
	var content []byte
	switch go2tv.Preferences().String("Language") {
	case "中文(简体)":
		content, _ = translations.ReadFile("translations/zh.json")
	case "Español":
		content, _ = translations.ReadFile("translations/es.json")
	case "English":
		content, _ = translations.ReadFile("translations/en.json")
	case "Polski":
		content, _ = translations.ReadFile("translations/pl.json")
	}

	if content != nil {
		name := lang.SystemLocale().LanguageString()
		_ = lang.AddTranslations(fyne.NewStaticResource(name+".json", content))
	} else {
		_ = lang.AddTranslationsFS(translations, "translations")
	}

	go2tv.SetIcon(fyne.NewStaticResource("icon", go2TVIcon512))

	w := go2tv.NewWindow("Go2TV")
	currentDir, err := os.Getwd()
	if err != nil {
		currentDir = ""
	}

	dw := newDebugWriter(runtimeDebugRingSize)
	discoveryDebug := newDebugWriter(discoveryDebugRingSize)
	devices.SetDiscoveryLogOutput(discoveryDebug)

	ffmpegPath := configuredFFmpegPath(go2tv.Preferences().String("ffmpeg"))

	return &FyneScreen{
		Current:            w,
		currentmfolder:     currentDir,
		ffmpegPath:         ffmpegPath,
		mediaFormats:       mediamodel.AllMediaExtensions(),
		videoFormats:       mediamodel.VideoExtensions(),
		version:            version,
		Debug:              dw,
		DiscoveryDebug:     discoveryDebug,
		Crash:              crash,
		PendingCrashPath:   crashPath(crash),
		queueSelectedIndex: -1,
		lastQueueTapIndex:  -1,
		remoteSession:      newRemoteSessionManager(),
		shutdownDone:       make(chan struct{}),
		radioIconDir:       radioIconStoreDir(go2tv),
	}
}

func configuredFFmpegPath(pref string) string {
	pref = strings.TrimSpace(pref)
	if pref != "" {
		path, err := utils.ResolveFFmpegPath(pref)
		if err == nil {
			return path
		}
		return pref
	}

	path, _ := utils.ResolveFFmpegPath("")
	return path
}

func onDropFiles(screen *FyneScreen) func(p fyne.Position, u []fyne.URI) {
	return func(p fyne.Position, u []fyne.URI) {
		handleDroppedFiles(screen, screen.Current, droppedMediaModeReplace, u)
	}
}

func handleDroppedFiles(screen *FyneScreen, parent fyne.Window, mode droppedMediaMode, uris []fyne.URI) {
	if screen.renderGate.remoteLeaseHeld() {
		return
	}

	mfiles, sfiles := splitDroppedFiles(screen, uris)

	// Selecting new media clears the previous media's subtitles, so a
	// subtitle dropped with media is applied after the media is set.
	applySubs := func() {
		if mode == droppedMediaModeReplace && len(sfiles) > 0 {
			screen.CustomSubsCheck.SetChecked(true)
			selectSubsFile(screen, sfiles[0])
		}
	}

	if len(mfiles) == 0 {
		applySubs()
		return
	}

	if err := screen.droppedMediaBlockedErrorForMode(mode); err != nil {
		applySubs()
		checkInWindow(screen, err, parent)
		return
	}

	paths := make([]string, 0, len(mfiles))
	for _, mediaURI := range mfiles {
		paths = append(paths, mediaURI.Path())
	}

	var err error
	switch mode {
	case droppedMediaModeAppend:
		err = appendMediaPaths(screen, paths)
	default:
		err = selectMediaPaths(screen, paths)
		if err == nil {
			applySubs()
		}
	}

	checkInWindow(screen, err, parent)
}

func splitDroppedFiles(screen *FyneScreen, uris []fyne.URI) ([]fyne.URI, []fyne.URI) {
	var mfiles, sfiles []fyne.URI

out:
	for _, f := range uris {
		if mediamodel.IsSubtitlePath(f.Name()) {
			sfiles = append(sfiles, f)
			continue
		}

		for _, s := range screen.mediaFormats {
			if strings.HasSuffix(strings.ToUpper(f.Name()), strings.ToUpper(s)) {
				mfiles = append(mfiles, f)
				continue out
			}
		}
	}

	return mfiles, sfiles
}

func (screen *FyneScreen) droppedMediaBlockedErrorForMode(mode droppedMediaMode) error {
	switch {
	case screen.Screencast:
		return errors.New(lang.L("disable Cast Desktop before dropping files"))
	case screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked:
		return errors.New(lang.L("disable RTMP server before dropping files"))
	case mode == droppedMediaModeAppend && screen.ExternalMediaURL != nil && screen.ExternalMediaURL.Checked:
		return errors.New(lang.L("disable Media from URL before adding queue files"))
	default:
		return nil
	}
}
