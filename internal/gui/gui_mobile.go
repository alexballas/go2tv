//go:build android || ios

package gui

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	fynetooltip "github.com/alexballas/fyne-tooltip"
	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/app"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	"github.com/pkg/errors"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/crashlog"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/radiobrowser"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

func (p *FyneScreen) refreshMPRISProgress() {}

func (p *FyneScreen) notifyMPRISSeek(int) {}

// FyneScreen .
type FyneScreen struct {
	workers                backgroundWork
	shutdownOnce           sync.Once
	shutdownDone           chan struct{}
	shutdownWaitOnce       sync.Once
	shutdownWaitCh         chan struct{}
	radioSong              radioSongState
	radio                  *radioView
	radioArtworkCache      *radioArtworkCache
	radioIconDir           string
	radioArtworkResolved   bool
	radioArtwork           *metadata.ArtworkAsset
	radioSelected          radiobrowser.Station
	urlInput               string // last URL-mode input, restored when URL mode returns
	mu                     sync.RWMutex
	Debug                  *debugWriter
	DiscoveryDebug         *debugWriter
	Current                fyne.Window
	CurrentPos             binding.String
	EndPos                 binding.String
	tvdata                 *soapcalls.TVPayload
	torrent                torrentUIState
	chromecastClient       *castprotocol.CastClient
	chromecastActionID     uint64 // cast-action generation, Chromecast and AirPlay
	playbackStarting       bool
	playbackStartCtx       context.Context
	playbackStartCancel    context.CancelFunc
	playbackStartDone      func()
	Stop                   *widget.Button
	MuteUnmute             *widget.Button
	CheckVersion           *widget.Button
	burnSubtitlesCheck     *wrappingCheck
	castBurnSubtitles      bool
	ExternalMediaURL       *widget.Check
	playbackStatus         *widget.Label
	timeline               fyne.CanvasObject
	volumeControls         []fyne.Disableable
	radioDetail            *widget.Label
	radioRow               fyne.CanvasObject
	connectingDevice       string // DLNA device whose control URLs are still loading
	cancelEnablePlay       context.CancelFunc
	serverStopCTX          context.Context
	cancelServerStop       context.CancelFunc
	MediaText              *widget.Entry
	SubsText               *widget.Entry
	DeviceList             *deviceList
	httpserver             *httphandlers.HTTPserver
	PlayPause              *widget.Button
	SlideBar               *tappedSlider
	TranscodeCheckBox      *widget.Check
	mediafile              fyne.URI
	subsfile               fyne.URI
	selectedDevice         devType
	activeDevice           devType
	selectedDeviceType     string
	NextMediaCheck         *widget.Check
	LoopSelectedCheck      *widget.Check
	State                  string
	controlURL             string
	eventlURL              string
	renderingControlURL    string
	connectionManagerURL   string
	pinnedIP               string // address the control URLs were checked against
	version                string
	mediaFormats           []string
	tempMediaFile          string // Temp file path for mobile media serving (cleanup on stop)
	tempSubsFile           string // Temp subtitle path for ffmpeg burn-in (cleanup on stop)
	ffmpegPath             string
	ffmpegSeek             atomic.Int64 // where the running transcode started, not where the next one will
	mediaDuration          float64
	currentArtwork         *metadata.ArtworkAsset
	currentArtworkIdentity string
	artworkCache           map[string]artworkCacheEntry
	Transcode              bool
	Medialoop              bool
	sliderActive           bool
	audio                  audioTrackState
	audioPicker            audioPicker
	tracks                 mobileTracks
	skips                  skipState
	dlnaSeekRestart        atomic.Bool
	castSource             *mobileCastSource // the running transcode, to restart it on seeks
	dlnaCastDevice         devType           // the device tvdata is for
	seekEpoch              atomic.Uint64     // counts endSeeks: a seek belongs to one cast
	seekRestarts           atomic.Uint64
	seekRestartTarget      atomic.Pointer[playbackTarget]     // where the last seek restart casts again
	seekRestartCancel      atomic.Pointer[context.CancelFunc] // ends that restart
	castingMediaType       string                             // MIME type of currently casting media
	resumeSession          resumePlaybackSession
	hotkeysSuspendCount    int32
	Crash                  *crashlog.Session
	PendingCrashPath       string

	refreshDiscoverySetting func()

	airplaySession
}

// Start .
func Start(ctx context.Context, s *FyneScreen) {
	s.torrent.ctx = ctx
	w := s.Current

	// Clean up orphaned temp files from previous crashes
	cleanupMobileCacheTempFiles()

	// Install the Android multicast hooks before the discovery goroutines run
	// their immediate first scans.
	prepareBackgroundSession(s)
	applyRelaxedDiscoveryPref()
	devices.StartDiscovery(ctx)

	settingsContent, refreshMobileSettings := mobileSettingsWindow(s)
	settingsTab := container.NewTabItem(lang.L("Settings"), container.NewVScroll(container.NewPadded(settingsContent)))

	tabs := container.NewAppTabs(
		container.NewTabItem("Go2TV", container.NewPadded(mainWindow(s))),
		settingsTab,
		container.NewTabItem(lang.L("About"), container.NewVScroll(aboutWindow(s))),
	)
	tabs.OnSelected = func(tab *container.TabItem) {
		if tab == settingsTab {
			s.updateChromecastSubtitleAvailability(s.ffmpegStatus())
			refreshMobileSettings()
		}
	}

	if app := fyne.CurrentApp(); app != nil {
		app.Lifecycle().SetOnEnteredForeground(func() {
			fyne.Do(refreshMobileSettings)
		})
		app.Lifecycle().SetOnStopped(func() {
			// Android also stops here when only the activity is destroyed
			// (Back, "Don't keep activities"); the process, its background
			// cast and this screen live on. Full teardown is for process exit.
			go s.shutdownTorrents()
			if s.Crash != nil {
				_ = s.Crash.CloseClean()
			}
		})
	}

	w.SetContent(fynetooltip.AddWindowToolTipLayer(tabs, w.Canvas()))
	w.CenterOnScreen()

	registerShareHandler(s)

	go func() {
		<-ctx.Done()
		<-s.shutdownWait()
		if s.Crash != nil {
			_ = s.Crash.CloseClean()
		}
		os.Exit(0)
	}()

	go silentCheckVersion(s)
	showPendingCrashPopup(s)

	w.ShowAndRun()
	<-s.shutdownWait()
}

// EmitMsg Method to implement the screen interface
func (p *FyneScreen) EmitMsg(a string) {
	switch a {
	case "Playing":
		p.updateScreenState("Playing")
		setPlayPauseView("Pause", p)
	case "Paused":
		p.updateScreenState("Paused")
		setPlayPauseView("Play", p)
	case "Stopped":
		p.updateScreenState("Stopped")
		setPlayPauseView("Play", p)
		// Clear casting media type
		p.SetMediaType("")
		stopAction(p)
	default:
		dialog.ShowInformation("?", "Unknown callback value", p.Current)
	}
}

// Fini Method to implement the screen interface.
// Will only be executed when we receive a callback message,
// not when we explicitly click the Stop button.
func (p *FyneScreen) Fini() {
	// Main media loop logic
	if p.Medialoop && !p.dlnaSeekRestart.Load() {
		go playAction(p)
	}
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
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a == "Stopped" {
		p.stopRadioSongMonitor()
	}

	// Confirmed playback backs up the eager Play-callback start, while every
	// terminal path stops the background service here. Called after the unlock:
	// it reaches into the platform and has no business doing that under a lock.
	syncBackgroundSession(p, a)
	fyne.Do(func() {
		if p.SlideBar != nil {
			p.SlideBar.Enable()
		}
		p.clearHiddenDeviceSelection()
		p.refreshPlaybackStatus()
		p.refreshAudioPicker()
		p.tracks.refresh(p)
	})
	return true
}

// castPlaying shows the cast of actionID as playing on device, like
// updateCastState. Nothing here names the playing media.
func (p *FyneScreen) castPlaying(actionID uint64, device devType, _ string) bool {
	return p.changeScreenState("Playing", func() bool {
		if p.chromecastActionID != actionID {
			return false
		}
		p.activeDevice = device
		return true
	})
}

func (p *FyneScreen) setActiveDevice(device devType) {
	p.mu.Lock()
	p.activeDevice = device
	p.mu.Unlock()
}

func (p *FyneScreen) getActiveDevice() devType {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.activeDevice
}

func setPlayPauseView(s string, screen *FyneScreen) {
	refreshPlaybackControls(s, screen)
}

func refreshPlaybackControls(s string, screen *FyneScreen) {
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
			screen.PlayPause.SetText(lang.L("Image Casting"))
		} else {
			if screen.mobilePlaybackBusy() || screen.dlnaSeekRestart.Load() || screen.playbackRequirement() != "" {
				screen.PlayPause.Disable()
			} else {
				screen.PlayPause.Enable()
			}
			if s == "Pause" && screen.getScreenState() == "Stopped" {
				s = "Play" // Stop came first
			}
			switch s {
			case "Play":
				screen.PlayPause.Text = lang.L("Play")
				screen.PlayPause.Icon = theme.MediaPlayIcon()
			case "Pause":
				screen.PlayPause.Text = lang.L("Pause")
				screen.PlayPause.Icon = theme.MediaPauseIcon()
			}
		}
		screen.PlayPause.Refresh()
		screen.refreshPlaybackStatus()
		screen.refreshAudioPicker()
		screen.tracks.refresh(screen)
	})
}

func setMuteUnmuteView(s string, screen *FyneScreen) {
	fyne.Do(func() {
		switch s {
		case "Mute":
			screen.MuteUnmute.Icon = theme.VolumeUpIcon()
		case "Unmute":
			screen.MuteUnmute.Icon = theme.VolumeMuteIcon()
		}
		screen.MuteUnmute.Refresh()
	})
}

// NewFyneScreen .
func NewFyneScreen(version string, crash *crashlog.Session) *FyneScreen {
	go2tv := app.NewWithID("app.go2tv.go2tv")
	themeName := go2tv.Preferences().StringWithFallback("Theme", "System Default")
	go2tv.Settings().SetTheme(go2tvTheme{themeName})

	w := go2tv.NewWindow("Go2TV")
	dw := newDebugWriter(runtimeDebugRingSize)
	mobileDebug = dw
	discoveryDebug := newDebugWriter(discoveryDebugRingSize)
	devices.SetDiscoveryLogOutput(discoveryDebug)
	ffmpegPath, _ := utils.ResolveFFmpegPath("")

	return &FyneScreen{
		Current:          w,
		Debug:            dw,
		DiscoveryDebug:   discoveryDebug,
		ffmpegPath:       ffmpegPath,
		mediaFormats:     mediamodel.AllMediaExtensions(),
		version:          version,
		Crash:            crash,
		PendingCrashPath: crashPath(crash),
		radioIconDir:     radioIconStoreDir(go2tv),
	}
}

func (s *FyneScreen) showPlaybackError(err error) { check(s.Current, err) }

// mobileDebug is the runtime debug log; check() only gets a window.
var mobileDebug *debugWriter

func check(win fyne.Window, err error) {
	if err != nil {
		logDialogError(mobileDebug, err)
		msg := userErrorMessage(err)
		fyne.Do(func() {
			dialog.ShowError(errors.New(msg), win)
		})
	}
}

func (s *FyneScreen) ffmpegStatus() error {
	return utils.CheckFFmpegContext(s.playbackStartupContext(), s.ffmpegPath)
}
