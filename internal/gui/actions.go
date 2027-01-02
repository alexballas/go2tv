//go:build !(android || ios)

package gui

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/canvas"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/storage"
	xfilepicker "github.com/alexballas/xfilepicker/dialog"
	"github.com/pkg/errors"
	"github.com/skratchdot/open-golang/open"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/rtmp"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
	"go2tv.app/screencast/hls"
)

const (
	imagePreviewMinWidth    = 160
	imagePreviewMinHeight   = 120
	imagePreviewStartWidth  = 800
	imagePreviewStartHeight = 600
	// screencastStopGrace bounds the wait for screencast ffmpeg to be reaped.
	screencastStopGrace = 3 * time.Second
)

func armChromecastImageAutoSkipAfterReady(screen *FyneScreen, client *castprotocol.CastClient, actionID uint64, mediaType, mediaPath string) {
	if !strings.HasPrefix(mediaType, "image/") {
		return
	}

	go func() {
		deadline := time.Now().Add(8 * time.Second)
		var readySince time.Time

		for {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			if client == nil || !client.IsConnected() {
				return
			}

			status, err := client.GetStatus()
			if err == nil {
				if chromecastImageStatusReady(status) && status.PlayerState != "BUFFERING" {
					screen.configureImageAutoSkipTimer(mediaType, mediaPath)
					return
				}

				// Some Chromecast devices keep reporting BUFFERING for static images.
				// If metadata is ready for a bit, arm anyway.
				if chromecastImageStatusReady(status) && status.PlayerState == "BUFFERING" {
					if readySince.IsZero() {
						readySince = time.Now()
					}
					if time.Since(readySince) >= 2*time.Second {
						screen.configureImageAutoSkipTimer(mediaType, mediaPath)
						return
					}
				} else {
					readySince = time.Time{}
				}
			}

			if time.Now().After(deadline) {
				// Fallback: keep feature working even if device doesn't expose ContentType reliably.
				screen.configureImageAutoSkipTimer(mediaType, mediaPath)
				return
			}

			time.Sleep(250 * time.Millisecond)
		}
	}()
}

func chromecastImageStatusReady(status *castprotocol.CastStatus) bool {
	if status == nil {
		return false
	}
	if strings.HasPrefix(status.ContentType, "image/") {
		return true
	}
	if status.MediaTitle != "" {
		return true
	}

	return status.PlayerState == "PLAYING" || status.PlayerState == "PAUSED"
}

// chromecastMediaTitle names mediaPath, a file or URL, on the receiver.
func chromecastMediaTitle(screen *FyneScreen, mediaPath string) string {
	if title := screen.radioTitle(mediaPath); title != "" {
		return title
	}
	if screen.Screencast {
		return "Screencast"
	}
	return strings.TrimSpace(mediaPath)
}

func selectedChromecastControlClient(screen *FyneScreen) (*castprotocol.CastClient, func(), error) {
	if screen.selectedDeviceType != devices.DeviceTypeChromecast || screen.selectedDevice.addr == "" {
		return nil, nil, errors.New(lang.L("chromecast not connected"))
	}

	if client := screen.reusableChromecastClientForSelectedDevice(); client != nil {
		return client, func() {}, nil
	}

	client, err := castprotocol.NewCastClient(screen.selectedDevice.addr)
	if err != nil {
		return nil, nil, fmt.Errorf("chromecast init: %w", err)
	}
	client.LogOutput = screen.Debug

	if err := client.Connect(); err != nil {
		_ = client.Close(false)
		return nil, nil, fmt.Errorf("chromecast connect: %w", err)
	}

	return client, func() { _ = client.Close(false) }, nil
}

// selectedRenderingPayload targets volume and mute at the selected DLNA device.
// screen.tvdata belongs to the playing session, which may be on another device.
func selectedRenderingPayload(screen *FyneScreen) *soapcalls.TVPayload {
	return &soapcalls.TVPayload{
		RenderingControlURL: screen.renderingControlURL,
		PinnedIP:            screen.pinnedIP,
		LogOutput:           screen.Debug,
	}
}

func muteAction(screen *FyneScreen) {
	if screen.isMuted() {
		unmuteAction(screen)
		return
	}

	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}

	// AirPlay mutes the playing session only: a second session would seize
	// the receiver.
	if screen.selectedDeviceType == devices.DeviceTypeAirPlay {
		go func() {
			defer releasePermit()
			airplayMuteAction(screen, true)
		}()
		return
	}

	// Handle Chromecast mute for selected device.
	if screen.selectedDeviceType == devices.DeviceTypeChromecast {
		go func() {
			defer releasePermit()
			client, cleanup, err := selectedChromecastControlClient(screen)
			if err != nil {
				check(screen, errors.New(lang.L("chromecast not connected")))
				return
			}
			defer cleanup()

			if err := client.SetMuted(true); err != nil {
				check(screen, errors.New(lang.L("could not send mute action")))
				return
			}
			setMuteUnmuteView(true, screen)
		}()
		return
	}

	// Handle DLNA mute
	if screen.renderingControlURL == "" {
		releasePermit()
		check(screen, errors.New(lang.L("please select a device")))
		return
	}

	payload := selectedRenderingPayload(screen)
	go func() {
		defer releasePermit()
		if err := payload.SetMuteSoapCall("1"); err != nil {
			check(screen, errors.New(lang.L("could not send mute action")))
			return
		}

		setMuteUnmuteView(true, screen)
	}()
}

func unmuteAction(screen *FyneScreen) {
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}

	if screen.selectedDeviceType == devices.DeviceTypeAirPlay {
		go func() {
			defer releasePermit()
			airplayMuteAction(screen, false)
		}()
		return
	}

	// Handle Chromecast unmute for selected device.
	if screen.selectedDeviceType == devices.DeviceTypeChromecast {
		go func() {
			defer releasePermit()
			client, cleanup, err := selectedChromecastControlClient(screen)
			if err != nil {
				check(screen, errors.New(lang.L("chromecast not connected")))
				return
			}
			defer cleanup()

			if err := client.SetMuted(false); err != nil {
				check(screen, errors.New(lang.L("could not send mute action")))
				return
			}
			setMuteUnmuteView(false, screen)
		}()
		return
	}

	// Handle DLNA unmute
	if screen.renderingControlURL == "" {
		releasePermit()
		check(screen, errors.New(lang.L("please select a device")))
		return
	}

	payload := selectedRenderingPayload(screen)
	go func() {
		defer releasePermit()
		if err := payload.SetMuteSoapCall("0"); err != nil {
			check(screen, errors.New(lang.L("could not send mute action")))
			return
		}

		setMuteUnmuteView(false, screen)
	}()
}

func selectMediaPaths(screen *FyneScreen, paths []string) error {
	if len(paths) == 1 && strings.EqualFold(filepath.Ext(paths[0]), ".torrent") {
		fyne.Do(func() { showTorrentDialog(screen, paths[0]) })
		return nil
	}
	items := screen.buildQueueItems(paths)
	if len(items) == 0 {
		return errors.New(lang.L("please select a media file"))
	}

	screen.replaceSessionQueue(items, 0)

	return setCurrentMediaPath(screen, items[0].Path())
}

func appendMediaPaths(screen *FyneScreen, paths []string) error {
	itemsToAdd := screen.buildQueueItems(paths)
	if len(itemsToAdd) == 0 {
		return errors.New(lang.L("please select a media file"))
	}

	queue, _ := screen.queueSnapshot()
	combined := make([]QueueItem, 0, len(itemsToAdd)+1)
	seen := make(map[string]struct{}, len(itemsToAdd)+1)
	addItem := func(item QueueItem) {
		if _, ok := seen[item.Path()]; ok {
			return
		}
		seen[item.Path()] = struct{}{}
		combined = append(combined, item)
	}

	currentIndex := 0
	if screen.nowPlayingPath() != "" {
		currentIndex = -1
	}
	if queue != nil && queue.Len() > 0 {
		for _, item := range queue.Items() {
			addItem(item)
		}
		currentIndex = queue.CurrentIndex()
	} else if screen.nowPlayingPath() == "" && screen.mediafile != "" && (screen.ExternalMediaURL == nil || !screen.ExternalMediaURL.Checked) {
		if currentItem, ok := screen.newQueueItem(screen.mediafile); ok {
			addItem(currentItem)
		}
	}

	for _, item := range itemsToAdd {
		addItem(item)
	}

	if len(combined) == 0 {
		return errors.New(lang.L("please select a media file"))
	}

	screen.replaceSessionQueue(combined, currentIndex)
	if screen.mediafile == "" {
		if err := setCurrentMediaPath(screen, combined[0].Path()); err != nil {
			return err
		}
		screen.scrollQueueListToBottom()
		return nil
	}

	screen.scrollQueueListToBottom()
	return nil
}

// setCurrentMediaPath selects the media and looks up its embedded subtitles in
// the background: a slow share or sleeping disk must not freeze the UI.
// Playback that picks among them waits in waitSubtitleProbe. UI thread only.
func setCurrentMediaPath(screen *FyneScreen, mediaPath string) error {
	if err := setCurrentMediaPathNoProbe(screen, mediaPath); err != nil {
		return err
	}
	updateInternalSubsDropdownAsync(screen, screen.mediafile)
	return nil
}

// setCurrentMediaPathNoProbe leaves the embedded subtitles to the caller.
// UI thread only.
func setCurrentMediaPathNoProbe(screen *FyneScreen, mediaPath string) error {
	absMediaFile, err := filepath.Abs(mediaPath)
	if err != nil {
		return err
	}
	if torrentMediaSelected(screen) && screen.mediafile != absMediaFile {
		cancelTorrent(screen)
	}

	if screen.ExternalMediaURL != nil && screen.ExternalMediaURL.Checked {
		screen.ExternalMediaURL.SetChecked(false)
	}

	if screen.mediafile != "" && screen.mediafile != absMediaFile {
		// Explicit files and extracted tracks belong to the previous media.
		screen.subsfile = ""
	}
	screen.mediafile = absMediaFile
	screen.embeddedSubtitle = nil
	if screen.mpris != nil {
		screen.mpris.refresh()
	}
	screen.currentmfolder = filepath.Dir(absMediaFile)
	screen.syncQueueCurrentWithMedia(absMediaFile)
	screen.setCurrentArtworkTarget(guiArtworkIdentity(absMediaFile))
	if screen.mediaKindForPath(absMediaFile) == "audio" {
		go screen.resolveCurrentGUIArtwork(absMediaFile, "audio/unknown", true)
	}

	fyne.Do(func() {
		screen.selectArtwork(absMediaFile)
		if screen.SelectInternalSubs != nil {
			screen.SelectInternalSubs.ClearSelected()
		}
		if screen.MediaText != nil {
			screen.MediaText.SetText(metadata.StripBidiControls(filepath.Base(absMediaFile)))
		}
	})

	if !screen.CustomSubsCheck.Checked {
		autoSelectNextSubs(absMediaFile, screen)
	}

	screen.checkChromecastCompatibility()

	screen.refreshQueueStateUI()
	setPlayPauseView("", screen)
	return nil
}

func clearCurrentMediaSelection(screen *FyneScreen) {
	replaceCurrentMediaSelection(screen, "")
}

// replaceCurrentMediaSelection drops the selected media and shows text. URL
// mode passes its saved input so a radio station never sees an empty entry.
func replaceCurrentMediaSelection(screen *FyneScreen, text string) {
	screen.selectArtwork("")
	screen.setCurrentArtwork(nil)
	screen.mediafile = ""
	if screen.MediaText != nil {
		screen.MediaText.SetText(text)
	}
	screen.embeddedSubtitle = nil
	screen.subsfile = ""
	screen.checkChromecastCompatibility()
	if screen.mpris != nil {
		screen.mpris.refresh()
	}
	screen.clearQueueCurrent()
	setInternalSubsDropdownNoSubs(screen, false)
	screen.refreshQueueStateUI()
	setPlayPauseView("", screen)
}

func restoreMediaInputState(screen *FyneScreen, mediaPath, mediaText string) {
	if screen.ExternalMediaURL != nil && screen.ExternalMediaURL.Checked {
		if screen.MediaText != nil {
			screen.MediaText.SetText(mediaText)
		}
		screen.mediafile = mediaPath
		setInternalSubsDropdownNoSubs(screen, false)
		screen.refreshQueueStateUI()
		setPlayPauseView("", screen)
		return
	}

	if mediaPath == "" {
		clearCurrentMediaSelection(screen)
		return
	}

	if err := setCurrentMediaPath(screen, mediaPath); err != nil {
		check(screen, err)
	}
}

func openMediaPicker(screen *FyneScreen, onPaths func(*FyneScreen, []string) error) {
	openMediaPickerForWindow(screen, screen.Current, onPaths, nil)
}

func openMediaPickerForWindow(screen *FyneScreen, w fyne.Window, onPaths func(*FyneScreen, []string) error, onDone func()) {
	xfilepicker.SetFFmpegPath(screen.ffmpegPath)
	var resumeHotkeys func()
	fd := xfilepicker.NewFileOpen(func(readers []fyne.URIReadCloser, err error) {
		if resumeHotkeys != nil {
			defer resumeHotkeys()
		}
		if onDone != nil {
			defer onDone()
		}
		checkInWindow(screen, err, w)

		if readers == nil {
			return
		}
		defer func() {
			for _, i := range readers {
				i.Close()
			}
		}()

		paths := make([]string, 0, len(readers))
		for _, reader := range readers {
			paths = append(paths, storage.LocalPath(reader.URI()))
		}

		checkInWindow(screen, onPaths(screen, paths), w)
	}, w, true)

	if f, ok := fd.(xfilepicker.FilePicker); ok {
		f.SetFilter(storage.NewExtensionFileFilter(append(append([]string(nil), screen.mediaFormats...), ".torrent")))
	}

	if screen.currentmfolder != "" {
		mfileURI := storage.NewFileURI(screen.currentmfolder)
		mfileLister, err := storage.ListerForURI(mfileURI)

		if err != nil || mfileLister == nil {
			checkInWindow(screen, err, w)
			screen.currentmfolder = ""
		} else if f, ok := fd.(xfilepicker.FilePicker); ok {
			f.SetLocation(mfileLister)
		}
	}

	resumeHotkeys = suspendHotkeys(screen)
	showFilePicker(fd, w)
}

// setInternalSubsDropdownNoSubs empties the embedded subtitles dropdown.
// ffmpegMissing means tracks are unknown, not absent, so say why.
func setInternalSubsDropdownNoSubs(screen *FyneScreen, ffmpegMissing bool) {
	screen.SelectInternalSubs.Options = []string{}
	screen.SelectInternalSubs.PlaceHolder = lang.L("No Embedded Subs")
	toolTip := ""
	if ffmpegMissing {
		screen.SelectInternalSubs.PlaceHolder = lang.L("Requires ffmpeg")
		toolTip = lang.L("ffmpeg is required. install it or update ffmpeg path in Settings")
	}
	if screen.internalSubsToolTip != nil {
		screen.internalSubsToolTip.SetToolTip(toolTip)
	}
	screen.SelectInternalSubs.ClearSelected()
	screen.SelectInternalSubs.Disable()
}

func setInternalSubsDropdownWithSubs(screen *FyneScreen, subs []string) {
	screen.SelectInternalSubs.Options = subs
	screen.SelectInternalSubs.PlaceHolder = lang.L("Embedded Subs")
	if screen.internalSubsToolTip != nil {
		screen.internalSubsToolTip.SetToolTip("")
	}
	screen.SelectInternalSubs.ClearSelected()
	screen.SelectInternalSubs.Enable()
}

func showInternalSubsProbe(screen *FyneScreen, subs []string, err error) {
	if err != nil {
		setInternalSubsDropdownNoSubs(screen, errors.Is(err, utils.ErrFFmpegUnavailable))
		return
	}
	setInternalSubsDropdownWithSubs(screen, subs)
}

// updateInternalSubsDropdownAsync refreshes the embedded subtitles dropdown
// for the given media file.
func updateInternalSubsDropdownAsync(screen *FyneScreen, mediaFile string) {
	ctx, cancel, done, ok := screen.workers.begin(screen.torrent.ctx)
	if !ok {
		return
	}
	screen.mu.Lock()
	if screen.subtitleProbeCancel != nil {
		screen.subtitleProbeCancel()
	}
	screen.subtitleProbeCancel = cancel
	probed := make(chan struct{})
	screen.subtitleProbeDone = probed
	ffmpeg := screen.ffmpegPath
	screen.mu.Unlock()
	go func() {
		defer done()
		// After the dropdown update is queued.
		defer close(probed)
		subs, err := utils.GetSubsContext(ctx, ffmpeg, mediaFile)
		fyne.Do(func() {
			defer cancel()
			if ctx.Err() != nil || screen.mediafile != mediaFile || screen.SelectInternalSubs == nil {
				return
			}
			showInternalSubsProbe(screen, subs, err)
		})
	}()
}

// waitSubtitleProbe waits for the embedded subtitle lookup of the selected
// media. The dropdown then shows its result to later UI thread calls. Call it
// off the UI thread.
func (s *FyneScreen) waitSubtitleProbe(ctx context.Context) {
	s.mu.RLock()
	probed := s.subtitleProbeDone
	s.mu.RUnlock()
	if probed == nil {
		return
	}
	select {
	case <-probed:
	case <-ctx.Done():
	}
}

func selectSubsFile(screen *FyneScreen, f fyne.URI) {
	sfile := storage.LocalPath(f)
	absSubtitlesFile, err := filepath.Abs(sfile)
	check(screen, err)
	if err != nil {
		return
	}

	if screen.mediaSelection != nil {
		screen.mediaSelection.subtitles.SetSelected(lang.L(subtitleExternal))
	}
	screen.SelectInternalSubs.ClearSelected()
	screen.subsfile = absSubtitlesFile
	if screen.mediaSelection != nil {
		screen.mediaSelection.refresh()
	}
}

func mediaAction(screen *FyneScreen) {
	openMediaPicker(screen, selectMediaPaths)
}

func subsAction(screen *FyneScreen) {
	w := screen.Current
	var resumeHotkeys func()
	fd := xfilepicker.NewFileOpen(func(readers []fyne.URIReadCloser, err error) {
		if resumeHotkeys != nil {
			defer resumeHotkeys()
		}
		check(screen, err)

		if readers == nil {
			return
		}

		defer func() {
			for _, i := range readers {
				i.Close()
			}
		}()

		selectSubsFile(screen, readers[0].URI())
	}, w, false)

	if f, ok := fd.(xfilepicker.FilePicker); ok {
		f.SetFilter(storage.NewExtensionFileFilter(mediamodel.SubtitleExtensions()))
	}

	if screen.currentmfolder != "" {
		mfileURI := storage.NewFileURI(screen.currentmfolder)
		mfileLister, err := storage.ListerForURI(mfileURI)
		if err != nil || mfileLister == nil {
			check(screen, err)
			screen.currentmfolder = ""
		} else if f, ok := fd.(xfilepicker.FilePicker); ok {
			f.SetLocation(mfileLister)
		}
	}
	resumeHotkeys = suspendHotkeys(screen)
	showFilePicker(fd, w)
}

func selectedPlaybackTarget(screen *FyneScreen) playbackTarget {
	return playbackTarget{
		device:               screen.selectedDevice,
		controlURL:           screen.controlURL,
		eventURL:             screen.eventURL,
		renderingControlURL:  screen.renderingControlURL,
		connectionManagerURL: screen.connectionManagerURL,
		pinnedIP:             screen.pinnedIP,
	}
}

func traversalPlaybackTarget(screen *FyneScreen) playbackTarget {
	// A cast a seek starts over is not Playing until the renderer says so, and
	// has no active device at first.
	if target := screen.seekRestartTarget.Load(); target != nil &&
		(screen.dlnaSeekRestart.Load() || screen.playbackStartupPending() || screen.getActiveDevice().addr == target.device.addr) {
		return *target
	}
	switch screen.getScreenState() {
	case "Playing", "Paused":
		if target, ok := activeSessionPlaybackTarget(screen); ok {
			return target
		}
	}

	return selectedPlaybackTarget(screen)
}

func playAction(screen *FyneScreen) {
	if screen.dlnaSeekRestart.Load() {
		screen.endSeeks() // the user's cast replaces the one starting over
	}
	playActionOnTarget(screen, selectedPlaybackTarget(screen))
}

func playActionOnTarget(screen *FyneScreen, target playbackTarget) {
	screen.cancelDLNAFollowup()
	playActionOnTargetContext(screen, target, context.Background(), false, nil)
}

// replace loads over a playing Chromecast session instead of toggling pause.
// A seek that starts its DLNA cast over passes itself as seek.
func playActionOnTargetContext(screen *FyneScreen, target playbackTarget, parentCtx context.Context, replace bool, seek *castSeek) {
	if parentCtx.Err() != nil {
		return
	}
	if screen.dlnaPlaybackPending() {
		return
	}
	state := screen.getScreenState()
	if screen.chromecastProbePending.Load() && state != "Playing" && state != "Paused" {
		return
	}
	// AirPlay never waits for its compatibility probe: Prepare decides the
	// format itself.
	if screen.deferTorrentPlayback(target, seek) {
		return
	}
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}
	permitHandedOff := false
	defer func() {
		if !permitHandedOff {
			releasePermit()
		}
	}()

	var mediaFile any

	fyne.Do(func() {
		screen.PlayPause.Disable()
	})

	// Check if there's an active playback session (DLNA or Chromecast) that should be
	// controlled even when browsing other devices. This takes priority over starting
	// new playback on the currently selected device.
	currentState := screen.getScreenState()
	isActivePlayback := currentState == "Playing" || currentState == "Paused"

	// Active DLNA session: tvdata exists and has control URL
	if screen.tvdata != nil && screen.tvdata.ControlURL != "" && isActivePlayback {
		payload := screen.tvdata
		finishMonitorControl := screen.beginDLNASeek(payload)
		controlCtx, finishControl, starting := screen.beginPlaybackStartup("")
		if !starting {
			finishMonitorControl()
			return
		}
		permitHandedOff = true
		go func() {
			defer finishMonitorControl()
			defer finishControl()
			defer releasePermit()
			if controlCtx.Err() != nil {
				return
			}
			action := "Pause"
			if currentState == "Paused" {
				action = "Play"
			}
			check(screen, payload.SendtoTV(action))
		}()
		return
	}

	// Active AirPlay cast: toggle on the receiver's live state. A dead session
	// is dropped and the UI reset by airplayTogglePause.
	if screen.activeAirPlayClient() != nil && isActivePlayback && !replace {
		permitHandedOff = true
		go func() {
			defer releasePermit()
			if !airplayTogglePause(screen) {
				// The cast ended meanwhile; restore the Cast button.
				setPlayPauseView("", screen)
			}
		}()
		return
	}

	// Active Chromecast session: control the session owner, not a warm reusable client.
	castAction := screen.castActionID()
	if client := screen.activeChromecastPlaybackClient(); client != nil && isActivePlayback && !replace {
		// Network round trips, so off the tap thread; hand the permit over.
		permitHandedOff = true
		go func() {
			defer releasePermit()
			// The screen state can be stale (a session that died or finished
			// while unobserved), so toggle on the device's live state instead
			// of writing a command into a possibly dead socket.
			status, err := client.GetStatus()
			if err != nil {
				// Dead session: drop the client so follow-up actions reconnect.
				screen.dropChromecastClient(client)
				go client.Close(false)
				startAfreshPlayButton(screen)
				return
			}
			switch status.PlayerState {
			case "PLAYING", "BUFFERING":
				if err := client.Pause(); err != nil {
					check(screen, err)
					return
				}
				screen.showToggledCast(castAction, "Paused", "Play")
			case "PAUSED":
				if err := client.Play(); err != nil {
					check(screen, err)
					return
				}
				screen.showToggledCast(castAction, "Playing", "Pause")
			default:
				// IDLE: playback ended while the UI still showed a session.
				screen.dropChromecastClient(client)
				go client.Close(false)
				startAfreshPlayButton(screen)
			}
		}()
		return
	}
	if !screen.Screencast && screen.mediafile == "" && screen.MediaText.Text == "" {
		check(screen, errors.New(lang.L("please select a media file or enter a media URL")))
		startAfreshPlayButton(screen)
		return
	}

	if target.device.addr == "" {
		check(screen, errors.New(lang.L("please select a device")))
		startAfreshPlayButton(screen)
		return
	}

	if target.device.deviceType == devices.DeviceTypeAirPlay &&
		screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
		check(screen, errors.New(lang.L("RTMP to AirPlay is not supported yet")))
		startAfreshPlayButton(screen)
		return
	}

	// Branch based on device type - MUST be first, before any DLNA-specific logic
	// Chromecast has its own status watcher, doesn't need the DLNA timeout mechanism
	mediaPath := screen.mediafile
	startupPath := mediaPath
	if screen.Screencast || screen.ExternalMediaURL.Checked {
		startupPath = ""
	}
	startupCtx, finishStartup, starting := screen.beginPlaybackStartupContext(parentCtx, startupPath)
	if !starting {
		screen.deferTorrentPlayback(target, seek)
		return
	}
	seekRestart := screen.seekWanted(seek)
	if seekRestart {
		screen.dlnaSeekRestart.Store(false)
	} else {
		screen.endSeeks()
	}
	setPlayPauseView("", screen)
	if target.device.deviceType == devices.DeviceTypeChromecast {
		actionID := screen.nextChromecastActionID()
		permitHandedOff = true
		go func() {
			defer finishStartup()
			defer releasePermit()
			if err := screen.waitDLNATeardown(startupCtx); err != nil {
				return
			}
			chromecastPlayAction(screen, actionID, target.device, startupCtx, replace)
		}()
		return
	}
	if target.device.deviceType == devices.DeviceTypeAirPlay {
		// Shares the cast-action generation with Chromecast.
		actionID := screen.nextChromecastActionID()
		endAirPlayStartup := airplayBeginStartup(screen, actionID)
		if screen.Screencast {
			airplayBeginScreencast(screen, actionID)
		}
		permitHandedOff = true
		go func() {
			defer finishStartup()
			defer releasePermit()
			defer endAirPlayStartup()
			if err := screen.waitDLNATeardown(startupCtx); err != nil {
				return
			}
			in, err := desktopAirPlayInput(startupCtx, screen)
			if err != nil {
				if startupCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
					return
				}
				check(screen, err)
				startAfreshPlayButton(screen)
				return
			}
			airplayPlayAction(screen, actionID, target.device, startupCtx, in)
		}()
		return
	}

	permitHandedOff = true
	go func() {
		defer finishStartup()
		defer releasePermit()
		streamCtx, detachStream := playbackStreamContext(startupCtx)
		defer detachStream()
		if startupCtx.Err() != nil {
			return
		}
		// DLNA desktop mirroring (Cast Desktop) uses its own pipeline.
		if screen.Screencast {
			dlnaScreencastPlayAction(streamCtx, screen, target)
			return
		}
		// RTMP wait mechanism
		if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
			if err := waitForRTMPStream(startupCtx, screen); err != nil {
				if startupCtx.Err() != nil {
					return
				}
				check(screen, err)
				startAfreshPlayButton(screen)
				return
			}
		}

		if err := screen.waitDLNATeardown(startupCtx); err != nil {
			return
		}

		// DLNA pause/resume handling for new playback sessions
		// (active sessions are handled above before device type check)
		if currentState == "Paused" {
			err := screen.tvdata.SendtoTV("Play")
			check(screen, err)
			return
		}

		if target.controlURL == "" {
			check(screen, errors.New(lang.L("please select a device")))
			startAfreshPlayButton(screen)
			return
		}

		whereToListen, releaseListen, err := soapcalls.ReservePinnedListenAddress(target.pinnedIP)
		check(screen, err)
		if err != nil {
			startAfreshPlayButton(screen)
			return
		}
		defer releaseListen()

		var mediaType string
		var isSeek bool
		var directResumeSeek int
		var artworkAsset *metadata.ArtworkAsset
		// A chosen audio track is transcoded through FFmpeg.
		audioMedia, _ := screen.audioTrackMedia()
		audioTrack, transcodeEnabled := screen.audioCast(audioMedia, screen.Transcode)
		ffmpegSeek := 0
		if seekRestart {
			ffmpegSeek, audioTrack, transcodeEnabled = seek.seconds, seek.audioTrack, true
		}
		screen.clearResumeSession()

		if !screen.ExternalMediaURL.Checked {
			if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
				screen.setCurrentArtwork(nil)
				mediaType = "application/vnd.apple.mpegurl"
				screen.SetMediaType(mediaType)
			} else {
				mediaType, err = utils.GetMimeDetailsFromPath(mediaPath)
				check(screen, err)
				if err != nil {
					startAfreshPlayButton(screen)
					return
				}
				if !torrentMediaSelected(screen) {
					artworkAsset = screen.resolveCurrentGUIArtwork(mediaPath, mediaType, true)
				}

				// Set casting media type
				screen.SetMediaType(mediaType)

				if !transcodeEnabled {
					isSeek = true
				}

				storedResume := screen.prepareResumeSession(mediaPath, mediaType)
				if !seekRestart {
					ffmpegSeek, directResumeSeek = computeResumeStart(0, storedResume, transcodeEnabled)
				}
			}
		}

		callbackPath, err := utils.RandomString()
		if err != nil {
			startAfreshPlayButton(screen)
			return
		}

		mediaFile = mediaPath

		if screen.ExternalMediaURL.Checked {
			artworkAsset = screen.resolveCurrentRadioArtwork(startupCtx, screen.MediaText.Text)
			// We need to define the mediaPath
			// as this is the core item in our structure
			// that defines that something is being streamed.
			// We use its value for many checks in our code.
			mediaPath = screen.MediaText.Text
			fyne.DoAndWait(func() { screen.mediafile = mediaPath })

			if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
				mediaType = "application/vnd.apple.mpegurl"
				screen.SetMediaType(mediaType)
				mediaFile = mediaPath
			} else {
				mediaURL, inferredMediaType, err := utils.StreamURLWithMime(streamCtx, screen.MediaText.Text)
				if startupCtx.Err() != nil {
					if mediaURL != nil {
						_ = mediaURL.Close()
					}
					return
				}
				check(screen, screen.radioStartError(screen.MediaText.Text, err))
				if err != nil {
					startAfreshPlayButton(screen)
					return
				}

				mediaType = screen.radioMediaType(screen.MediaText.Text, inferredMediaType, transcodeEnabled)

				// Set casting media type
				screen.SetMediaType(mediaType)
				_, radioSelected := screen.radioStationForURL(screen.MediaText.Text)
				if utils.IsHLSStream(screen.MediaText.Text, mediaType) && !radioSelected {
					transcodeEnabled = false
					fyne.Do(func() {
						if screen.TranscodeCheckBox != nil && screen.TranscodeCheckBox.Checked {
							screen.TranscodeCheckBox.SetChecked(false)
						}
					})
				}

				mediaFile = mediaURL
				if radioSelected {
					_ = mediaURL.Close()
					mediaFile = httphandlers.RemoteMediaURL{URL: mediaPath, OnTitle: screen.radioRelayTitles(mediaPath), Country: screen.radioCountry(mediaPath)}
				}
				if strings.Contains(mediaType, "image") {
					readerToBytes, err := io.ReadAll(mediaURL)
					mediaURL.Close()
					if startupCtx.Err() != nil {
						return
					}
					if err != nil {
						startAfreshPlayButton(screen)
						return
					}
					mediaFile = readerToBytes
				}
			}
		}

		if err := prepareDesktopSubtitles(screen, mediaPath, transcodeEnabled, transcodeEnabled); err != nil {
			if startupCtx.Err() != nil {
				return
			}
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}
		mediaDuration := 0.0
		// Live stations never end; probing them only delays startup.
		if _, radio := screen.radioStationForURL(mediaPath); transcodeEnabled && !radio {
			if duration, probeErr := utils.DurationForMediaSecondsContext(startupCtx, screen.ffmpegPath, mediaPath); probeErr == nil && duration > 0 {
				mediaDuration = duration
			}
		}
		if startupCtx.Err() != nil {
			return
		}
		screen.mediaDuration = mediaDuration
		screen.ffmpegSeek.Store(int64(ffmpegSeek))
		screen.dlnaQueueMu.Lock()
		screen.dlnaCastDevice = target.device
		if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
			// The playlist route is exact, so it shadows the /rtmp/ directory
			// handler: serve the live on-disk playlist, not the display label.
			mediaFile = filepath.Join(screen.rtmpHLSURL, "playlist.m3u8")
			screen.tvdata = &soapcalls.TVPayload{
				ControlURL:                  target.controlURL,
				EventURL:                    target.eventURL,
				RenderingControlURL:         target.renderingControlURL,
				ConnectionManagerURL:        target.connectionManagerURL,
				PinnedIP:                    target.pinnedIP,
				MediaURL:                    utils.ListenBaseURL(whereToListen) + "/rtmp/playlist.m3u8",
				SubtitlesURL:                utils.ListenBaseURL(whereToListen) + "/rtmp/subs.srt",
				CallbackURL:                 utils.ListenBaseURL(whereToListen) + "/" + callbackPath,
				MediaType:                   mediaType,
				MediaPath:                   mediaPath,
				CurrentTimers:               make(map[string]*time.Timer),
				MediaRenderersStates:        make(map[string]*soapcalls.States),
				InitialMediaRenderersStates: make(map[string]bool),
				Transcode:                   false,
				Seekable:                    false,
				LogOutput:                   screen.Debug,
				FFmpegPath:                  screen.ffmpegPath,
			}
		} else {
			screen.tvdata = &soapcalls.TVPayload{
				ControlURL:                  target.controlURL,
				EventURL:                    target.eventURL,
				RenderingControlURL:         target.renderingControlURL,
				ConnectionManagerURL:        target.connectionManagerURL,
				PinnedIP:                    target.pinnedIP,
				MediaURL:                    utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(mediaPath),
				SubtitlesURL:                utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(screen.subsfile),
				CallbackURL:                 utils.ListenBaseURL(whereToListen) + "/" + callbackPath,
				MediaType:                   mediaType,
				MediaPath:                   mediaPath,
				CurrentTimers:               make(map[string]*time.Timer),
				MediaRenderersStates:        make(map[string]*soapcalls.States),
				InitialMediaRenderersStates: make(map[string]bool),
				Transcode:                   transcodeEnabled,
				Seekable:                    isSeek,
				MediaDuration:               mediaDuration,
				LogOutput:                   screen.Debug,
				FFmpegPath:                  screen.ffmpegPath,
				FFmpegSeek:                  ffmpegSeek,
				FFmpegSubsPath:              screen.subsfile,
				FFmpegEmbeddedSubtitle:      screen.embeddedSubtitle,
				TorrentSource:               torrentSubtitleSource(mediaPath, transcodeEnabled && !screen.CustomSubsCheck.Checked),
				FFmpegAudioTrack:            audioTrack,
				HideEmbeddedSubtitles:       screen.subtitlesOff,
			}
		}
		if directURL := screen.radioDirectHLSURL(mediaPath, mediaType, transcodeEnabled); directURL != "" {
			screen.tvdata.MediaURL = directURL
		}
		screen.tvdata.SetContext(streamCtx)
		screen.dlnaQueueMu.Unlock()
		session, ok := launchDLNACast(screen, startupCtx, target, whereToListen, mediaFile, screen.subsfile, artworkAsset)
		if !ok {
			return
		}
		screen.reportRadioPlayback(mediaPath)
		if seekRestart {
			screen.notifyMPRISSeek(ffmpegSeek)
		}
		if directResumeSeek > 0 && !screen.tvdata.Transcode {
			screen.applyInitialDLNAResume(screen.tvdata, directResumeSeek)
		}
		if strings.HasPrefix(mediaType, "image/") {
			screen.updateScreenState("Playing")
			setPlayPauseView("Pause", screen)
		}
		screen.configureImageAutoSkipTimer(mediaType, mediaPath)

		queueNextAfterStart(screen, session)
	}()
}

// launchDLNACast serves screen.tvdata and plays it on target.
func launchDLNACast(screen *FyneScreen, startupCtx context.Context, target playbackTarget, whereToListen string, mediaFile any, subsfile string, artworkAsset *metadata.ArtworkAsset) (*dlnaPlaybackSession, bool) {
	showDLNATranscodeTimeline(screen, screen.tvdata)
	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}
	screen.resetQueuedArtworkState()

	screen.dlnaQueueMu.Lock()
	screen.httpserver = httphandlers.NewServer(whereToListen)
	screen.dlnaQueueMu.Unlock()
	registerGUIArtwork(screen.httpserver, artworkAsset)
	screen.tvdata.Metadata = screen.radioMediaMetadata(screen.tvdata.MediaPath, "", whereToListen, artworkAsset)
	if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
		screen.httpserver.AddDirectoryHandler("/rtmp/", screen.rtmpHLSURL)
	}

	serverStarted := make(chan error)
	serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
	screen.dlnaQueueMu.Lock()
	screen.serverStopCTX, screen.cancelServerStop = serverStoppedCTX, serverCTXStop
	screen.dlnaQueueMu.Unlock()

	session := screen.prepareDLNAMonitor(serverStoppedCTX, screen.tvdata)
	callbackScreen := httphandlers.Screen(screen)
	if session != nil {
		callbackScreen = session
	}
	server, payload := screen.httpserver, screen.tvdata
	go func() {
		server.StartServer(serverStarted, mediaFile, subsfile, payload, callbackScreen)
		serverCTXStop()
	}()

	// Wait for the HTTP server to properly initialize.
	err := <-serverStarted
	if startupCtx.Err() != nil {
		return nil, false
	}
	check(screen, err)
	if err != nil {
		stopAction(screen)
		return nil, false
	}

	err = payload.SendtoTV("Play1")
	if startupCtx.Err() != nil {
		return nil, false
	}
	check(screen, err)
	if err != nil {
		// Something failed when sent Play1 to the TV.
		// Just force the user to re-select a device.
		fyne.Do(func() {
			if screen.selectedDevice.addr != target.device.addr {
				return
			}
			lsize := screen.DeviceList.Length()
			for i := 0; i <= lsize; i++ {
				screen.DeviceList.Unselect(lsize - 1)
			}
			screen.controlURL = ""
		})
		stopAction(screen)
		return nil, false
	}
	screen.setActiveDevice(target.device)
	screen.setPlayingMediaPath(payload.MediaPath)
	if session != nil {
		// Marks startup pending until the monitor confirms playback.
		screen.cancelPlayTimer()
		screen.mu.Lock()
		screen.cancelEnablePlay = func() {}
		screen.mu.Unlock()
		go session.run()
	} else if !strings.HasPrefix(payload.MediaType, "image/") {
		screen.waitForDLNAPlayback(payload)
	}
	return session, true
}

// queueNextAfterStart stages the next item of a gapless playlist.
func queueNextAfterStart(screen *FyneScreen, session *dlnaPlaybackSession) {
	gaplessOption := fyne.CurrentApp().Preferences().StringWithFallback("Gapless", "Disabled")
	if !screen.NextMediaCheck.Checked || gaplessOption != "Enabled" || session != nil && !session.claimQueue(session.subscriptionPayload) {
		return
	}
	payload := screen.tvdata // a stop clears it
	if _, err := queueNext(screen, false); err != nil && !errors.Is(err, context.Canceled) && payload != nil {
		payload.Log().Debug("gapless unavailable; ordinary autoplay remains enabled", "error", err)
	}
}

func startChromecastScreencast(screen *FyneScreen, device devType) (string, string, context.Context, error) {
	if err := screen.validateFFmpeg(); err != nil {
		return "", "", nil, errors.New(lang.L("ffmpeg is required for screencast"))
	}

	if device.isAudioOnly {
		return "", "", nil, errors.New(lang.L("screencast is not supported by audio-only device"))
	}

	stopScreencastSession(screen)

	whereToListen, releaseListen, err := utils.ReserveListenAddress(device.addr)
	if err != nil {
		return "", "", nil, err
	}
	defer releaseListen()

	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}

	session, err := hls.Start(&hls.Options{
		FFmpegPath:         screen.ffmpegPath,
		IncludeAudio:       hls.BoolEnv("GO2TV_SCREENCAST_AUDIO", true),
		HLSDeleteThreshold: hls.IntEnvClamped("GO2TV_SCREENCAST_HLS_DELETE_THRESHOLD", 24, 1, 120),
		TempDirPrefix:      "go2tv-screencast-",
		LogOutput:          screen.Debug,
		DebugCommand:       hls.BoolEnv("GO2TV_FFMPEG_DEBUG", false),
	})
	if err != nil {
		return "", "", nil, screencastStartError(err)
	}

	playlist, err := utils.WriteChromecastScreencastMaster(context.Background(), screen.ffmpegPath, session.Dir(), "playlist.m3u8")
	if err != nil {
		// Still plays on outputs as large as the capture.
		_, _ = fmt.Fprintln(screen.Debug, err)
		playlist = "playlist.m3u8"
	}

	screen.screencastMu.Lock()
	screen.screencastSession = session
	screen.screencastMu.Unlock()

	screen.httpserver = httphandlers.NewServer(whereToListen)
	serverStarted := make(chan error)
	serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
	screen.serverStopCTX = serverStoppedCTX
	screen.cancelServerStop = serverCTXStop
	screen.httpserver.AddHLSHandler("/live/", session.Dir())

	go func() {
		screen.httpserver.StartServing(serverStarted)
		serverCTXStop()
	}()

	if err := <-serverStarted; err != nil {
		stopScreencastSession(screen)
		return "", "", nil, err
	}

	go monitorScreencastFFmpeg(screen, session)

	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.SetMediaType("application/vnd.apple.mpegurl")

	return utils.ListenBaseURL(whereToListen) + "/live/" + playlist, "application/vnd.apple.mpegurl", serverStoppedCTX, nil
}

// dlnaScreencastPlayAction starts desktop mirroring on DLNA devices. It
// captures the screen, transcodes it to a live MPEG-TS stream with ffmpeg and
// streams it to the renderer through the DLNA SetAVTransportURI/Play flow.
func dlnaScreencastPlayAction(ctx context.Context, screen *FyneScreen, target playbackTarget) {
	if err := screen.validateFFmpeg(); err != nil {
		check(screen, errors.New(lang.L("ffmpeg is required for screencast")))
		startAfreshPlayButton(screen)
		return
	}

	if target.device.isAudioOnly {
		check(screen, errors.New(lang.L("screencast is not supported by audio-only device")))
		startAfreshPlayButton(screen)
		return
	}

	if target.controlURL == "" {
		check(screen, errors.New(lang.L("please select a device")))
		startAfreshPlayButton(screen)
		return
	}

	stopScreencastSession(screen)

	whereToListen, releaseListen, err := soapcalls.ReservePinnedListenAddress(target.pinnedIP)
	if err != nil {
		check(screen, err)
		startAfreshPlayButton(screen)
		return
	}
	defer releaseListen()

	session, err := startDLNAScreencast(screen.ffmpegPath, screen.Debug)
	if err != nil {
		check(screen, fmt.Errorf("failed to start dlna screencast: %w", screencastStartError(err)))
		startAfreshPlayButton(screen)
		return
	}

	screen.screencastMu.Lock()
	screen.screencastSession = session
	screen.screencastMu.Unlock()

	go monitorScreencastFFmpeg(screen, session)

	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}

	callbackPath, err := utils.RandomString()
	if err != nil {
		stopScreencastSession(screen)
		check(screen, err)
		startAfreshPlayButton(screen)
		return
	}

	tvdata := &soapcalls.TVPayload{
		ControlURL:                  target.controlURL,
		EventURL:                    target.eventURL,
		RenderingControlURL:         target.renderingControlURL,
		ConnectionManagerURL:        target.connectionManagerURL,
		PinnedIP:                    target.pinnedIP,
		MediaURL:                    utils.ListenBaseURL(whereToListen) + "/screencast",
		SubtitlesURL:                utils.ListenBaseURL(whereToListen) + "/.",
		CallbackURL:                 utils.ListenBaseURL(whereToListen) + "/" + callbackPath,
		MediaType:                   dlnaScreencastMediaType,
		MediaPath:                   "screencast",
		Metadata:                    metadata.Media{Title: lang.L("Cast Desktop Live Stream")},
		CurrentTimers:               make(map[string]*time.Timer),
		MediaRenderersStates:        make(map[string]*soapcalls.States),
		InitialMediaRenderersStates: make(map[string]bool),
		Transcode:                   false,
		Seekable:                    false,
		LogOutput:                   screen.Debug,
		FFmpegPath:                  screen.ffmpegPath,
	}
	tvdata.SetContext(ctx)
	screen.dlnaQueueMu.Lock()
	screen.tvdata = tvdata

	screen.httpserver = httphandlers.NewServer(whereToListen)
	serverStarted := make(chan error)
	serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
	screen.serverStopCTX = serverStoppedCTX
	screen.cancelServerStop = serverCTXStop
	screen.dlnaQueueMu.Unlock()
	liveStream := &screencastStream{stream: session.Stream()}
	go func() {
		screen.httpserver.StartServer(serverStarted, httphandlers.LiveStream(liveStream.acquire), nil, tvdata, screen)
		serverCTXStop()
	}()

	if err := <-serverStarted; err != nil {
		stopScreencastSession(screen)
		check(screen, err)
		startAfreshPlayButton(screen)
		return
	}

	if err := tvdata.SendtoTV("Play1"); err != nil {
		if ctx.Err() != nil {
			return
		}
		check(screen, err)
		fyne.Do(func() {
			lsize := screen.DeviceList.Length()
			for i := 0; i <= lsize; i++ {
				screen.DeviceList.Unselect(lsize - 1)
			}
			screen.controlURL = ""
		})
		stopAction(screen)
		return
	}
	if ctx.Err() != nil {
		return
	}

	screen.setActiveDevice(target.device)
	screen.setPlayingMediaPath(tvdata.Metadata.Title)
	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.SetMediaType(dlnaScreencastMediaType)
	screen.waitForDLNAPlayback(tvdata)
}

func monitorScreencastFFmpeg(screen *FyneScreen, session screencastSession) {
	err, ok := <-session.Done()
	if !ok {
		return
	}

	screen.screencastMu.Lock()
	stillActive := screen.screencastSession == session
	screen.screencastMu.Unlock()
	if !stillActive {
		return
	}

	if err != nil {
		check(screen, fmt.Errorf("screencast ffmpeg stopped: %w: %s", err, session.StderrTail(300)))
	} else {
		check(screen, errors.New(lang.L("screencast stream stopped unexpectedly")))
	}

	fyne.Do(func() {
		if screen.ScreencastCheckBox != nil && screen.ScreencastCheckBox.Checked {
			screen.ScreencastCheckBox.SetChecked(false)
		}
	})
}

// endScreencast stops the screencast once Cast Desktop is unticked.
func endScreencast(screen *FyneScreen) {
	// AirPlay first: Stop fences its cast, so closing the capture below
	// reports no error.
	stopAirPlayScreencast(screen)
	stopScreencastSession(screen)
}

func stopScreencastSession(screen *FyneScreen) {
	screen.screencastMu.Lock()
	session := screen.screencastSession
	screen.screencastSession = nil
	screen.screencastMu.Unlock()

	if session != nil {
		_ = session.Close()
		// Close killed ffmpeg; a capture source that never delivered a frame
		// can still pin its stdin copier, so never wait on it indefinitely.
		if done := session.Done(); done != nil {
			select {
			case <-done:
			case <-time.After(screencastStopGrace):
			}
		}
	}
}

// desktopAirPlayInput builds the AirPlay item of the media widgets: file,
// torrent or URL, subtitle, audio track and resume point. airplaymedia
// decides the format. Call it off the UI thread.
func desktopAirPlayInput(ctx context.Context, screen *FyneScreen) (airplayPlayInput, error) {
	screen.ffmpegSeek.Store(0)
	screen.clearResumeSession()
	screen.captureChromecastSubtitleSettings()
	audioMedia, _ := screen.audioTrackMedia()
	audioTrack, transcode := screen.airplayAudioCast(audioMedia, screen.Transcode)
	in := airplayPlayInput{Burn: screen.castBurnSubtitles, Transcode: transcode, AudioTrack: audioTrack}
	if screen.Screencast {
		if err := screen.validateFFmpeg(); err != nil {
			return in, errors.New(lang.L("ffmpeg is required for screencast"))
		}
		return airplayPlayInput{Screencast: true, Live: true, MediaType: "application/vnd.apple.mpegurl"}, nil
	}
	if screen.ExternalMediaURL.Checked {
		return desktopAirPlayURLInput(ctx, screen, in)
	}

	mediaPath := screen.mediafile
	mediaType, err := utils.GetMimeDetailsFromPath(mediaPath)
	if err != nil {
		return in, err
	}
	in.MediaPath, in.MediaType = mediaPath, mediaType
	in.Image = strings.HasPrefix(mediaType, "image/")
	in.Start = time.Duration(computeChromecastResumeStart(0, screen.prepareResumeSession(mediaPath, mediaType))) * time.Second
	if in.Image {
		if screen.NextMediaCheck != nil && screen.NextMediaCheck.Checked {
			in.ImageDuration = time.Duration(getImageAutoSkipSecondsPref()) * time.Second
		}
		return in, nil
	}
	in.AutoSubtitles = torrentMediaSelected(screen) && !screen.CustomSubsCheck.Checked
	in.SubtitlePath, in.EmbeddedSubtitle, err = prepareAirPlaySubtitles(screen, mediaPath)
	return in, err
}

// desktopAirPlayURLInput fills in from the media URL. The receiver fetches
// URLs itself; their Content-Type only steers the format decision.
func desktopAirPlayURLInput(ctx context.Context, screen *FyneScreen, in airplayPlayInput) (airplayPlayInput, error) {
	mediaURL := strings.TrimSpace(screen.MediaText.Text)
	// Off the UI goroutine; the UI reads mediafile (canTraverse).
	fyne.DoAndWait(func() { screen.mediafile = mediaURL })
	screen.resolveCurrentRadioArtwork(ctx, mediaURL)
	body, inferred, err := utils.StreamURLWithMime(ctx, mediaURL)
	if body != nil {
		_ = body.Close()
	}
	if ctx.Err() != nil {
		return in, ctx.Err()
	}
	if err != nil {
		return in, screen.radioStartError(mediaURL, err)
	}
	in.External, in.MediaURL = true, mediaURL
	in.MediaType = screen.radioMediaType(mediaURL, inferred, false)
	in.Image = strings.HasPrefix(in.MediaType, "image/")
	if _, radio := screen.radioStationForURL(mediaURL); radio {
		in.Radio, in.Live = true, true
		in.OnTitle = airplayRadioTitles(screen, mediaURL, in.MediaType)
		in.Country = screen.radioCountry(mediaURL)
	} else {
		// A pasted Icecast URL is live too: no seek, no bogus duration.
		in.Live = utils.IsEndlessStream(ctx, mediaURL, in.MediaType)
	}
	if screen.CustomSubsCheck.Checked {
		in.SubtitlePath = screen.subsfile
	}
	return in, nil
}

// chromecastPlayAction handles playback on Chromecast devices.
// Supports both local files (via internal HTTP server) and external URLs (direct).
func chromecastPlayAction(screen *FyneScreen, actionID uint64, sessionDevice devType, startupCtx context.Context, replace bool) {
	streamCtx, detachStream := playbackStreamContext(startupCtx)
	defer detachStream()
	if startupCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return
	}

	// Handle pause/resume if already playing on the active Chromecast session.
	if client := screen.activeChromecastPlaybackClient(); client != nil && !replace {
		currentState := screen.getScreenState()
		if currentState == "Paused" {
			if err := client.Play(); err != nil {
				check(screen, err)
				startAfreshPlayButton(screen)
				return
			}
			// Update UI to show Pause button (resume succeeded)
			setPlayPauseView("Pause", screen)
			screen.updateScreenState("Playing")
			return
		}
		if screen.getScreenState() == "Playing" {
			if err := client.Pause(); err != nil {
				check(screen, err)
				return
			}
			// Update UI to show Play button (pause succeeded)
			setPlayPauseView("Play", screen)
			screen.updateScreenState("Paused")
			return
		}
	}
	var artworkAsset *metadata.ArtworkAsset
	var hlsURL string
	var seekSource *chromecastSource
	stopHLS := func() {}
	loaded := false
	defer func() {
		// A cast that never loaded must not leave its encoder running.
		if !loaded {
			stopHLS()
		}
	}()
	if replace {
		defer func() {
			if !loaded && startupCtx.Err() == nil {
				screen.endReplacedChromecastSession(sessionDevice)
			}
		}()
	}

	screen.setActiveDevice(sessionDevice)

	// RTMP wait mechanism
	if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
		if err := waitForRTMPStream(startupCtx, screen); err != nil {
			if startupCtx.Err() != nil {
				return
			}
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}
	}

	// Reset seek position for fresh playback (auto-play next file needs this)
	screen.ffmpegSeek.Store(0)
	screen.clearResumeSession()

	screen.captureChromecastSubtitleSettings()
	audioMedia, _ := screen.audioTrackMedia()
	_, transcode := screen.audioCast(audioMedia, screen.Transcode)
	ffmpegSeek := 0

	if err := extractChromecastSubtitles(screen, transcode); err != nil {
		if startupCtx.Err() != nil {
			return
		}
		check(screen, err)
		startAfreshPlayButton(screen)
		return
	}

	// Reuse an existing client only for the target Chromecast device.
	client := screen.reusableChromecastClientForDevice(sessionDevice)
	if client == nil {
		staleClient := screen.installedChromecastClient()
		if staleClient != nil && staleClient.IsConnected() && !chromecastClientOwnsDevice(staleClient, sessionDevice) &&
			screen.dropChromecastClient(staleClient) {
			go staleClient.Close(false)
		}

		var err error
		client, err = connectChromecastForAction(screen, actionID, sessionDevice)
		if err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}
		if !screen.installChromecastClientForAction(actionID, client) {
			_ = client.Close(false)
			return
		}
	}

	if screen.Screencast {
		screen.setCurrentArtwork(nil)
		mediaURL, mediaType, serverStoppedCTX, err := startChromecastScreencast(screen, sessionDevice)
		if err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			fyne.Do(func() {
				if screen.ScreencastCheckBox != nil && screen.ScreencastCheckBox.Checked {
					screen.ScreencastCheckBox.SetChecked(false)
				}
			})
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}

		func() {
			_, err := loadChromecastForAction(screen, actionID, sessionDevice, client, castprotocol.LoadRequest{
				MediaURL:    mediaURL,
				ContentType: mediaType,
				Metadata:    metadata.Media{Title: chromecastMediaTitle(screen, mediaURL)},
				Live:        true,
			})
			if err != nil {
				if !screen.isChromecastActionCurrent(actionID) {
					return
				}
				if screen.httpserver != nil {
					screen.httpserver.StopServer()
				}
				check(screen, fmt.Errorf("chromecast load: %w", err))
				startAfreshPlayButton(screen)
				return
			}
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			// For live screencast, set UI state immediately on successful load.
			// Relying only on status polling can leave button text at "Cast" for a while.
			if !screen.castPlaying(actionID, sessionDevice, lang.L("Cast Desktop Live Stream")) {
				return
			}
			setPlayPauseView("Pause", screen)
			screen.configureImageAutoSkipTimer(mediaType, screen.mediafile)
			go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
		}()

		return
	}

	// mediaPath is what this cast plays: another file can be selected for later
	// while it loads.
	mediaPath := screen.mediafile
	external := screen.ExternalMediaURL.Checked
	var mediaURL string
	var mediaType string
	serverStoppedCTX := context.Background()
	subtitleHost := ""

	if external {
		mediaPath = screen.MediaText.Text
		artworkAsset = screen.resolveCurrentRadioArtwork(startupCtx, mediaPath)
		mediaURL = mediaPath
		// Runs off the UI goroutine; the UI reads mediafile (canTraverse).
		fyne.DoAndWait(func() { screen.mediafile = mediaURL })

		if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
			mediaType = "application/vnd.apple.mpegurl"
			screen.SetMediaType(mediaType)
			transcode = true
		} else {
			mediaURLinfo, inferredMediaType, err := utils.StreamURLWithMime(streamCtx, mediaURL)
			if startupCtx.Err() != nil {
				if mediaURLinfo != nil {
					_ = mediaURLinfo.Close()
				}
				return
			}
			if err != nil {
				check(screen, screen.radioStartError(mediaURL, err))
				startAfreshPlayButton(screen)
				return
			}
			mediaType = screen.radioMediaType(mediaURL, inferredMediaType, transcode)
			mediaURLinfo.Close()

			wasTranscode := transcode
			transcode = playback.ChromecastExternalURLPolicy(mediaURL, mediaType, transcode, screen.subsfile).Transcode
			if wasTranscode && !transcode {
				screen.Transcode = false
				fyne.Do(func() {
					if screen.TranscodeCheckBox != nil && screen.TranscodeCheckBox.Checked {
						screen.TranscodeCheckBox.SetChecked(false)
					}
				})
			}

			// Set casting media type
			screen.SetMediaType(mediaType)

			if sessionDevice.isAudioOnly && (strings.Contains(mediaType, "video") || strings.Contains(mediaType, "image")) {
				check(screen, errors.New(lang.L("Video/Image file not supported by audio-only device")))
				startAfreshPlayButton(screen)
				return
			}
		}

		if transcode {
			whereToListen, releaseListen, err := utils.ReserveListenAddress(sessionDevice.addr)
			if err != nil {
				check(screen, err)
				startAfreshPlayButton(screen)
				return
			}
			defer releaseListen()

			if screen.httpserver != nil {
				screen.httpserver.StopServer()
			}

			screen.httpserver = httphandlers.NewServer(whereToListen)
			registerGUIArtwork(screen.httpserver, artworkAsset)
			serverStarted := make(chan error)
			var serverCTXStop context.CancelFunc
			serverStoppedCTX, serverCTXStop = context.WithCancel(context.Background())
			screen.serverStopCTX = serverStoppedCTX
			screen.cancelServerStop = serverCTXStop

			var stream io.ReadCloser
			if (screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked) || strings.HasPrefix(mediaType, "audio/") {
				// FFmpeg opens audio URLs itself, including HLS.
				// No need to stream URL for RTMP, we serve HLS from temp dir
			} else {
				stream, err = utils.StreamURL(streamCtx, mediaURL)
				if startupCtx.Err() != nil {
					if stream != nil {
						_ = stream.Close()
					}
					return
				}
				if err != nil {
					check(screen, screen.radioStartError(mediaURL, err))
					startAfreshPlayButton(screen)
					return
				}
			}

			tcOpts := desktopChromecastTranscodeOptions(screen, 0)
			tcOpts.AudioOnly = strings.HasPrefix(mediaType, "audio/")

			screen.mediaDuration = 0
			mediaFilename := "/" + utils.ConvertFilename(mediaURL)
			if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
				screen.httpserver.AddHLSHandler("/live/", screen.rtmpServer.TempDir())
				mediaURL = utils.ListenBaseURL(whereToListen) + "/live/playlist.m3u8"
				mediaType = "application/vnd.apple.mpegurl"
			} else {
				var input any = stream
				if tcOpts.AudioOnly {
					input = httphandlers.RemoteMediaURL{URL: mediaURL, OnTitle: screen.radioRelayTitles(mediaURL), Country: screen.radioCountry(mediaURL)}
				}
				handlerPath, err := url.PathUnescape(mediaFilename)
				if err != nil {
					check(screen, err)
					startAfreshPlayButton(screen)
					return
				}
				screen.httpserver.AddHandler(handlerPath, nil, tcOpts, input)
				mediaURL = utils.ListenBaseURL(whereToListen) + mediaFilename
			}

			go func() {
				screen.httpserver.StartServing(serverStarted)
				serverCTXStop()
			}()

			if err := <-serverStarted; err != nil {
				check(screen, err)
				startAfreshPlayButton(screen)
				return
			}

			// mediaURL is already set correctly above
			if screen.rtmpServerCheck == nil || !screen.rtmpServerCheck.Checked {
				mediaType = "video/mp4"
				if tcOpts.AudioOnly {
					mediaType = utils.AudioTranscodeMediaType
				}
			}
		} else {
			_, hasSubtitles := playback.ChromecastSubtitlePath(screen.subsfile)
			if hasSubtitles || artworkAsset != nil {
				whereToListen, releaseListen, err := utils.ReserveListenAddress(sessionDevice.addr)
				if err != nil {
					check(screen, err)
					startAfreshPlayButton(screen)
					return
				}
				defer releaseListen()

				if screen.httpserver != nil {
					screen.httpserver.StopServer()
				}

				screen.httpserver = httphandlers.NewServer(whereToListen)
				registerGUIArtwork(screen.httpserver, artworkAsset)
				serverStarted := make(chan error)
				var serverCTXStop context.CancelFunc
				serverStoppedCTX, serverCTXStop = context.WithCancel(context.Background())
				screen.serverStopCTX = serverStoppedCTX
				screen.cancelServerStop = serverCTXStop
				subtitleHost = whereToListen

				go func() {
					screen.httpserver.StartServing(serverStarted)
					serverCTXStop()
				}()

				if err := <-serverStarted; err != nil {
					check(screen, err)
					startAfreshPlayButton(screen)
					return
				}
			} else {
				if screen.httpserver != nil {
					screen.httpserver.StopServer()
					screen.httpserver = nil
				}

				var cancel context.CancelFunc
				serverStoppedCTX, cancel = context.WithCancel(context.Background())
				screen.serverStopCTX = serverStoppedCTX
				screen.cancelServerStop = cancel
			}
		}

	} else if screen.rtmpServerCheck != nil && screen.rtmpServerCheck.Checked {
		// RTMP Mode: No need for local file checks
		mediaType = "application/vnd.apple.mpegurl"
		screen.SetMediaType(mediaType)
	} else {
		// LOCAL FILE: Serve via internal HTTP server
		detectedMediaType, err := utils.GetMimeDetailsFromPath(mediaPath)
		if err != nil {
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}
		mediaType = detectedMediaType
		if !torrentMediaSelected(screen) {
			artworkAsset = screen.resolveCurrentGUIArtwork(mediaPath, mediaType, true)
		}

		// Chromecast handles images and audio natively - never transcode these
		mediaTypeSlice := strings.Split(mediaType, "/")
		if len(mediaTypeSlice) > 0 && (mediaTypeSlice[0] == "image" || mediaTypeSlice[0] == "audio") {
			transcode = false
		}

		storedResume := screen.prepareResumeSession(mediaPath, mediaType)
		ffmpegSeek = computeChromecastResumeStart(ffmpegSeek, storedResume)
		screen.ffmpegSeek.Store(0)
		if transcode {
			screen.ffmpegSeek.Store(int64(ffmpegSeek))
		}

		// Set casting media type
		screen.SetMediaType(mediaType)

		if sessionDevice.isAudioOnly && (strings.Contains(mediaType, "video") || strings.Contains(mediaType, "image")) {
			check(screen, errors.New(lang.L("Video/Image file not supported by audio-only device")))
			startAfreshPlayButton(screen)
			return
		}

		whereToListen, releaseListen, err := utils.ReserveListenAddress(sessionDevice.addr)
		if err != nil {
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}
		defer releaseListen()

		if screen.httpserver != nil {
			screen.httpserver.StopServer()
		}

		screen.httpserver = httphandlers.NewServer(whereToListen)
		registerGUIArtwork(screen.httpserver, artworkAsset)
		serverStarted := make(chan error)
		var serverCTXStop context.CancelFunc
		serverStoppedCTX, serverCTXStop = context.WithCancel(context.Background())
		screen.serverStopCTX = serverStoppedCTX
		screen.cancelServerStop = serverCTXStop

		// Create TranscodeOptions if transcoding enabled
		var tcOpts *utils.TranscodeOptions
		if transcode {
			// Get actual media duration from ffprobe (Chromecast can't report it for transcoded streams)
			screen.mediaDuration = 0
			if duration, err := utils.DurationForMediaSecondsContext(startupCtx, screen.ffmpegPath, mediaPath); err == nil {
				screen.mediaDuration = duration
			}
			if startupCtx.Err() != nil {
				return
			}

			tcOpts, hlsURL, stopHLS = desktopChromecastTranscode(screen, screen.httpserver, mediaPath, mediaType, ffmpegSeek)
			if hlsURL == "" {
				seekSource = selectedChromecastSource(screen, mediaPath)
			}
			// Update content type for transcoded output
			mediaType = "video/mp4"
		} else {
			// Clear stored duration for non-transcoded streams (Chromecast reports it correctly)
			screen.mediaDuration = 0
		}

		go func() {
			screen.httpserver.StartSimpleServerWithTranscode(serverStarted, mediaPath, tcOpts)
			serverCTXStop()
		}()

		if err := <-serverStarted; err != nil {
			check(screen, err)
			startAfreshPlayButton(screen)
			return
		}

		mediaURL = utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(mediaPath)
	}

	// Keep the receiver's subtitle styling identical during transcoding.
	if subtitleHost == "" {
		if parsed, err := url.Parse(mediaURL); err == nil {
			subtitleHost = parsed.Host
		}
	}
	// Only a progressive transcode starts at the resume position.
	restarted := transcode && hlsURL == ""
	subtitleOffset := 0
	if restarted {
		subtitleOffset = ffmpegSeek
	}
	subtitleURL, err := registerDesktopChromecastSubtitles(screen, screen.httpserver, subtitleHost, subtitleOffset, transcode)
	if startupCtx.Err() != nil {
		return
	}
	if err != nil {
		check(screen, err)
		startAfreshPlayButton(screen)
		return
	}
	torrentSubtitleURL := registerTorrentSubtitles(screen.httpserver, subtitleHost, mediaPath,
		!screen.CustomSubsCheck.Checked && subtitleURL == "" && screen.chromecastSubtitleBurnPath(transcode) == "" && screen.chromecastTorrentBurnSource(transcode) == nil && !screen.Screencast &&
			!external && (screen.rtmpServerCheck == nil || !screen.rtmpServerCheck.Checked), subtitleOffset, transcode)
	playbackStart := chromecastReceiverStartTime(ffmpegSeek, restarted)

	// Load media and update UI on success
	if startupCtx.Err() != nil {
		return
	}
	func() {
		// Use LIVE stream type for URL streams (DMR shows LIVE badge, but buffer unchanged)
		live := external
		listenAddress := ""
		if parsedMediaURL, err := url.Parse(mediaURL); err == nil {
			listenAddress = parsedMediaURL.Host
		}
		req := castprotocol.LoadRequest{
			MediaURL:           mediaURL,
			ContentType:        mediaType,
			Metadata:           screen.radioMediaMetadata(mediaPath, chromecastMediaTitle(screen, mediaPath), chromecastRadioArtworkAddress(listenAddress, subtitleHost, artworkAsset), artworkAsset),
			StartTime:          playbackStart,
			Duration:           screen.mediaDuration,
			SubtitleURL:        subtitleURL,
			TorrentSubtitleURL: torrentSubtitleURL,
			Live:               live,
		}
		req = req.WithHLS(hlsURL)
		loadedClient, err := loadChromecastForAction(screen, actionID, sessionDevice, client, req)
		if err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			check(screen, fmt.Errorf("chromecast load: %w", err))
			startAfreshPlayButton(screen)
			return
		}
		client, loaded = loadedClient, true
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		screen.chromecastTranscode = seekSource
		if external {
			screen.reportRadioPlayback(mediaPath)
		}
		if !screen.castPlaying(actionID, sessionDevice, mediaPath) {
			return
		}
		setPlayPauseView("Pause", screen)
		armChromecastImageAutoSkipAfterReady(screen, client, actionID, mediaType, mediaPath)
		go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
	}()
}

// desktopChromecastTranscode returns the options of a transcode of media and
// its HLS playlist URL when eligible. The receiver seeks HLS to seekSeconds
// itself; a progressive stream ("") starts there.
func desktopChromecastTranscode(screen *FyneScreen, server *httphandlers.HTTPserver, media any, sourceType string, seekSeconds int) (tcOpts *utils.TranscodeOptions, hlsURL string, stop func()) {
	tcOpts = desktopChromecastTranscodeOptions(screen, 0)
	hlsURL, stop = startChromecastHLS(screen, server, media, sourceType, tcOpts, seekSeconds)
	if hlsURL == "" {
		tcOpts.SeekSeconds = seekSeconds
	}
	return tcOpts, hlsURL, stop
}

// chromecastTranscodedSeek performs a seek on transcoded Chromecast streams
// by restarting the HTTP server with new seek position while keeping the connection open.
// This is much faster than stopAction+playAction which closes/reopens the connection.
// Runs fully async to prevent UI freeze during buffering.
func chromecastTranscodedSeek(screen *FyneScreen, seekPos int) {
	if screen.chromecastSkips.Load() > 0 {
		return // it would load the old item again, in place of the next
	}
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}

	actionID := screen.nextChromecastActionID()

	// Capture client reference before async operation
	client := screen.activeChromecastPlaybackClient()
	if client == nil || !client.IsConnected() {
		releasePermit()
		return
	}
	// Update seek position immediately (used by status watcher)
	screen.ffmpegSeek.Store(int64(seekPos))
	// Shutdown joins the restart so it cannot publish a server afterwards.
	workCtx, finishWork, ok := screen.beginWork()
	if !ok {
		releasePermit()
		return
	}
	// Taken now: by the time it stops, Next may have published its own.
	oldServer := screen.httpserver
	// Run entire seek operation in background to prevent UI freeze
	go func() {
		defer releasePermit()
		defer finishWork()
		// Stop HTTP server (kills FFmpeg) but keep Chromecast client connected
		if oldServer != nil {
			oldServer.StopServer()
		}
		// Transcoded streams always output video/mp4
		mediaType := "video/mp4"
		sessionDevice := screen.getActiveDevice()
		if sessionDevice.addr == "" {
			sessionDevice = screen.selectedDevice
		}
		whereToListen, releaseListen, err := utils.ReserveListenAddress(sessionDevice.addr)
		if err != nil {
			check(screen, err)
			return
		}
		defer releaseListen()
		source := screen.chromecastSeekSource()
		// Next, Stop or a newer seek took over: its server must stay.
		if workCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
			return
		}
		// Create new HTTP server with new seek position
		server := httphandlers.NewServer(whereToListen)
		screen.httpserver = server
		registerGUIArtwork(server, source.artwork)
		serverStarted := make(chan error)
		serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
		screen.serverStopCTX = serverStoppedCTX
		screen.cancelServerStop = serverCTXStop
		tcOpts := transcodeOptionsAt(source.opts, seekPos)
		go func() {
			server.StartSimpleServerWithTranscode(serverStarted, source.path, tcOpts)
			serverCTXStop()
		}()

		if err := <-serverStarted; err != nil {
			check(screen, err)
			return
		}
		mediaURL := utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(source.path)
		// Load media on existing connection (skips 2-second receiver launch delay)
		subtitleURL, err := registerChromecastSubtitlesContext(workCtx, server, whereToListen, source.captions, seekPos, screen.ffmpegPath)
		if err != nil {
			check(screen, err)
			return
		}
		torrentSubtitleURL := registerTorrentSubtitles(server, whereToListen, source.path, source.torrentCaptions && subtitleURL == "", seekPos, true)
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		// live=false because this is local file playback (seeking)
		if err := client.LoadMediaOnExisting(castprotocol.LoadRequest{
			MediaURL:           mediaURL,
			SubtitleURL:        subtitleURL,
			TorrentSubtitleURL: torrentSubtitleURL,
			ContentType:        mediaType,
			Metadata:           guiMediaMetadata(source.title, whereToListen, source.artwork),
			Duration:           screen.mediaDuration,
		}); err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			check(screen, fmt.Errorf("chromecast seek load: %w", err))
			return
		}
		// Restart status watcher
		screen.notifyMPRISSeek(seekPos)
		go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
	}()
}

const (
	// chromecastStallWindowSeconds scopes the stall safety net to the tail
	// of the media, where a wedged session is indistinguishable from a
	// finished one.
	chromecastStallWindowSeconds = 5.0
	// chromecastStallTicksPlaying is the poll count before a frozen PLAYING
	// position near the end is treated as finished. A genuinely playing
	// video advances on every poll, so this can act fast.
	chromecastStallTicksPlaying = 3
	// chromecastStallTicksWedged is the poll count before any other
	// non-advancing near-end state (e.g. a BUFFERING that never receives
	// more data, or a session that stopped reporting a duration) is treated
	// as finished. Higher than the PLAYING threshold so a slow network
	// cannot cut a video short.
	chromecastStallTicksWedged = 10
	// chromecastLostConnPolls is the consecutive GetStatus failure count
	// before the connection to the device is considered dead. Each failure
	// already went through the library's internal retries, so this
	// represents an extended period without any response.
	chromecastLostConnPolls = 3
	// chromecastStartupIdleTicks is the poll count before a new Chromecast
	// action that never leaves pre-playback IDLE is considered wedged.
	chromecastStartupIdleTicks = 20
)

// chromecastStatusWatcher polls Chromecast status and updates UI.
// Triggers auto-play next via Fini() when media ends, consistent with DLNA.
func chromecastStatusWatcher(ctx context.Context, screen *FyneScreen, actionID uint64) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	// Track actual playback start. BUFFERING alone is not enough for live streams
	// (screencast may briefly report IDLE after initial buffering before PLAYING).
	var mediaStarted bool

	// Stall detection state for the near-end safety net below.
	stallLastTime := -1.0
	stallDuration := 0.0
	stallTicks := 0

	// Consecutive GetStatus failures, see the dead-connection handling.
	statusErrs := 0
	startupIdleTicks := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			// Capture client once to avoid race with stopAction nilling it
			client := screen.installedChromecastClient()
			if client == nil || !client.IsConnected() {
				return
			}
			server := screen.httpserver
			if stopFailedTranscode(screen, server, nil, actionID) {
				// A receiver retry may clear the error before the UI callback.
				// Keep watching until playback actually stops or is replaced.
				continue
			}
			screen.mu.RLock()
			isScreencast := screen.Screencast
			screen.mu.RUnlock()

			status, err := client.GetStatus()
			if err != nil {
				fyne.Do(func() { screen.SlideBar.setChromecastDuration(client, actionID, 0, false) })
				statusErrs++
				if statusErrs < chromecastLostConnPolls {
					continue
				}
				if !screen.isChromecastActionCurrent(actionID) {
					return
				}
				nearEnd := mediaStarted && !isScreencast &&
					stallLastTime >= 0 && stallDuration > 0 &&
					stallLastTime >= stallDuration-chromecastStallWindowSeconds

				// Drop the dead client so follow-up actions reconnect
				// from scratch instead of reusing it.
				screen.dropChromecastClient(client)
				go client.Close(false)

				if nearEnd {
					// Last good sample was already at EOF, so a dead status
					// channel is equivalent to the receiver never sending IDLE.
					finishChromecastMedia(screen)
					return
				}

				if isScreencast {
					server := screen.httpserver
					screen.httpserver = nil
					if screen.cancelServerStop != nil {
						screen.cancelServerStop()
						screen.cancelServerStop = nil
					}
					go func() {
						// A request reading the live screencast returns only once it stops.
						stopScreencastSession(screen)
						if server != nil {
							server.StopServer()
						}
					}()
					startAfreshPlayButton(screen)
					return
				}

				// Mid-media status loss is not completion.
				startAfreshPlayButton(screen)
				return
			}
			statusErrs = 0
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}

			screen.mu.RLock()
			currentCastingType := screen.castingMediaType
			screen.mu.RUnlock()
			if strings.HasPrefix(currentCastingType, "image/") && chromecastImageStatusReady(status) {
				screen.refreshImageAutoSkipTimer()
			}

			// Update state based on player state
			switch status.PlayerState {
			case "BUFFERING":
				// Media is loading - don't mark as started yet.
				// Some live sessions can bounce BUFFERING->IDLE before first PLAYING.
				startupIdleTicks = 0
			case "PLAYING":
				mediaStarted = true
				startupIdleTicks = 0
				if screen.getScreenState() != "Playing" && screen.updateCastState(actionID, "Playing") {
					setPlayPauseView("Pause", screen)
				}
				screen.refreshImageAutoSkipTimer()
			case "PAUSED":
				mediaStarted = true
				startupIdleTicks = 0
				if screen.getScreenState() != "Paused" && screen.updateCastState(actionID, "Paused") {
					setPlayPauseView("Play", screen)
				}
			case "IDLE":
				// Only treat IDLE as "finished" if media had actually started playing
				// Ignore initial IDLE states while media is loading
				if mediaStarted {
					if !screen.isChromecastActionCurrent(actionID) {
						return
					}

					// Screencast is a live session with no natural "end".
					// Ignore transient IDLE reports to avoid accidental replay loops.
					if isScreencast {
						continue
					}
					// The receiver goes idle on a transcode failure too:
					// that is an error to show, not media to follow.
					if stopFailedTranscode(screen, server, nil, actionID) {
						continue
					}

					finishChromecastMedia(screen)
					return
				}
				// If we haven't started yet, just ignore IDLE
				startupIdleTicks = chromecastStartupIdleCount(startupIdleTicks, server.TranscodeStatus(""))
				if startupIdleTicks >= chromecastStartupIdleTicks {
					if !screen.isChromecastActionCurrent(actionID) {
						return
					}
					screen.dropChromecastClient(client)
					go client.Close(false)
					if isScreencast {
						server := screen.httpserver
						screen.httpserver = nil
						if screen.cancelServerStop != nil {
							screen.cancelServerStop()
							screen.cancelServerStop = nil
						}
						go func() {
							// A request reading the live screencast returns only once it stops.
							stopScreencastSession(screen)
							if server != nil {
								server.StopServer()
							}
						}()
						startAfreshPlayButton(screen)
						return
					}
					if screen.httpserver != nil {
						server := screen.httpserver
						screen.httpserver = nil
						go server.StopServer()
					}
					if screen.cancelServerStop != nil {
						screen.cancelServerStop()
						screen.cancelServerStop = nil
					}
					if screen.NextMediaCheck.Checked || screen.Medialoop {
						screen.Fini()
						return
					}
					startAfreshPlayButton(screen)
					return
				}
			}

			// For transcoded streams, use stored duration from ffprobe (Chromecast only knows buffered duration).
			currentTime, duration := chromecastProgressTimeline(
				screen.mediaDuration,
				int(screen.ffmpegSeek.Load()),
				status.Duration,
				status.CurrentTime,
			)

			// Chromecast reports 0 duration/time during buffering, so only
			// non-buffering reports with a duration carry a usable position.
			sampleValid := status.PlayerState != "BUFFERING" && duration > 0
			fyne.Do(func() {
				seekDuration := duration
				if !sampleValid {
					seekDuration = 0
				}
				screen.SlideBar.setChromecastDuration(client, actionID, seekDuration, status.StreamType != "LIVE" || screen.mediaDuration > 0)
			})

			if sampleValid && mediaStarted && !screen.sliderActive {
				// Display only: ffprobe durations can undershoot, letting the
				// position pass the reported end. The stall net keeps the raw
				// values so real progress past the end never reads as a wedge.
				shownTime := min(currentTime, duration)
				progress := (shownTime / duration) * screen.SlideBar.Max
				fyne.Do(func() {
					screen.SlideBar.SetValue(progress)
					// Update time labels
					current := utils.SecondsToClockTime(int(shownTime))
					total := utils.SecondsToClockTime(int(duration))
					screen.CurrentPos.Set(current)
					screen.EndPos.Set(total)
					if screen.mpris != nil {
						screen.mpris.refresh()
					}
				})
				screen.persistResumeProgress(int(shownTime), duration, false)
			}

			// Near-end stall safety net: natural completion is detected via
			// the IDLE state above once the receiver tears the session down.
			// This catches sessions that wedge close to the end of the
			// stream instead: a frozen PLAYING position, a BUFFERING state
			// that never receives more data, or a session that stops
			// reporting a duration. A healthy video advances on every poll.
			if !mediaStarted || isScreencast {
				continue
			}
			if status.PlayerState == "PAUSED" {
				// A paused video legitimately holds its position.
				stallTicks = 0
				continue
			}
			if sampleValid && currentTime != stallLastTime {
				// Progress (or a seek): remember the latest good sample.
				stallLastTime = currentTime
				stallDuration = duration
				stallTicks = 0
				continue
			}
			if stallLastTime < 0 || stallDuration <= 0 || stallLastTime < stallDuration-chromecastStallWindowSeconds {
				continue
			}
			stallTicks++
			// A frozen PLAYING report is unambiguous, so act fast. Anything
			// else can also be a slow network, so give it more time before
			// treating it as finished.
			threshold := chromecastStallTicksWedged
			if sampleValid && status.PlayerState == "PLAYING" {
				threshold = chromecastStallTicksPlaying
			}
			if stallTicks < threshold {
				continue
			}
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			finishChromecastMedia(screen)
			return
		}
	}
}

// finishChromecastMedia hands finished media to loop or auto-play; with
// neither, the session ends and its media server is freed.
func finishChromecastMedia(screen *FyneScreen) {
	screen.Fini()
	if screen.Medialoop || screen.NextMediaCheck.Checked {
		return
	}
	screen.releaseChromecastServer()
	startAfreshPlayButton(screen)
}

func startAfreshPlayButton(screen *FyneScreen) {
	// Prevent late Chromecast goroutines from restoring playback UI after reset.
	screen.nextChromecastActionID()
	screen.dlnaSeekRestart.Store(false) // a failed restart is over

	screen.cancelPlayTimer()
	screen.cancelImageAutoSkipTimer()
	screen.clearActiveDevice()
	// A start that failed or was cancelled (e.g. AirPlay pairing) already
	// set the media type; an image type would keep Play stuck on "Image Casting".
	screen.SetMediaType("")

	screen.updateScreenState("Stopped")
	setPlayPauseView("Play", screen)

	// Reset slider and times (needed for Chromecast which doesn't use sliderUpdate loop)
	fyne.Do(func() {
		screen.SlideBar.SetValue(0)
		screen.CurrentPos.Set("00:00:00")
		screen.EndPos.Set("00:00:00")
	})

	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.refreshTraversalControls()
	screen.syncTranscodeAfterCast()
}

func clearmediaAction(screen *FyneScreen) {
	if torrentMediaSelected(screen) {
		cancelTorrent(screen)
		return
	}
	clearCurrentMediaSelection(screen)
}

func clearsubsAction(screen *FyneScreen) {
	screen.embeddedSubtitle = nil
	screen.SelectInternalSubs.ClearSelected()
	screen.subsfile = ""
	if screen.mediaSelection != nil {
		screen.mediaSelection.refresh()
	}
}

func skipPreviousAction(screen *FyneScreen) {
	skipTraversalAction(screen, -1)
}

func skipNextAction(screen *FyneScreen) {
	skipTraversalAction(screen, 1)
}

func skipTraversalAction(screen *FyneScreen, delta int) {
	if screen.mediafile == "" {
		check(screen, errors.New(lang.L("please select a media file")))
		return
	}

	target := traversalPlaybackTarget(screen)
	if target.device.addr == "" || (target.device.deviceType == devices.DeviceTypeDLNA && target.controlURL == "") {
		check(screen, errors.New(lang.L("please select a device")))
		return
	}

	_, nextMediaPath, err := getAdjacentMedia(screen, delta)
	if err != nil {
		if isTraversalBoundaryError(err) {
			screen.refreshTraversalControls()
			return
		}
		check(screen, err)
		return
	}

	skipToMediaPathOnTargetAction(screen, nextMediaPath, target)
}

// skipOrigin is the selection a skip replaces, restored if the skip is superseded.
type skipOrigin struct {
	mediaPath string
	subsfile  string
	embedded  *utils.EmbeddedSubtitle
}

func captureSkipOrigin(screen *FyneScreen) skipOrigin {
	return skipOrigin{mediaPath: screen.mediafile, subsfile: screen.subsfile, embedded: screen.embeddedSubtitle}
}

// restore runs on the UI thread. The old item keeps playing with its captions,
// which the media change cleared.
func (o skipOrigin) restore(screen *FyneScreen) error {
	if err := setCurrentMediaPathNoProbe(screen, o.mediaPath); err != nil {
		return fmt.Errorf("restore skip origin: %w", err)
	}
	screen.subsfile, screen.embeddedSubtitle = o.subsfile, o.embedded
	if screen.mediaSelection != nil {
		screen.mediaSelection.refresh()
	}
	return nil
}

func skipToMediaPathAction(screen *FyneScreen, mediaPath string) {
	skipToMediaPathOnTargetAction(screen, mediaPath, traversalPlaybackTarget(screen))
}

// skipToMediaPathOnTargetAction runs on the UI thread, as it changes the
// selection. It returns the error it showed for media it could not read, which
// leaves a Chromecast's item alone: when that has ended, so has the session.
func skipToMediaPathOnTargetAction(screen *FyneScreen, mediaPath string, target playbackTarget) error {
	actionID := screen.cancelDLNAFollowup()
	screen.dlnaQueueMu.Lock()
	expectedSession := screen.dlnaMonitor
	screen.dlnaQueueMu.Unlock()
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return nil
	}
	permitHandedOff := false
	defer func() {
		if !permitHandedOff {
			releasePermit()
		}
	}()

	// For Chromecast: reuse existing connection for faster skip on the same device.
	client := screen.reusableChromecastClientForDevice(target.device)
	var chromecastMediaType string
	if client != nil {
		// Checked before the skip takes anything from the item that plays, such
		// as its resume position.
		var err error
		if chromecastMediaType, err = utils.GetMimeDetailsFromPath(mediaPath); err != nil {
			check(screen, err)
			// Selected all the same: the next press goes on from there, not to
			// the same file again.
			check(screen, setCurrentMediaPath(screen, mediaPath))
			return err
		}
	}

	screen.endSeeks()
	origin := captureSkipOrigin(screen)
	oldArtwork := screen.getCurrentArtwork()
	resume := screen.currentResumeSession()
	if !resume.Eligible && screen.chromecastSkips.Load() > 0 {
		resume = screen.skippedResume // cleared by a skip that has not loaded its item
	}
	screen.skippedResume = resume
	screen.persistDisplayedResumeProgress(true)
	screen.clearResumeSession()

	fyne.Do(func() {
		screen.PlayPause.Disable()
		if screen.SkipPreviousButton != nil {
			screen.SkipPreviousButton.Disable()
		}
		screen.SkipNextButton.Disable()
	})

	if err := setCurrentMediaPath(screen, mediaPath); err != nil {
		check(screen, err)
		return err
	}
	screen.checkCastCompatibility(target)
	if screen.deferTorrentPlayback(target, nil) {
		return nil
	}
	targetMediaPath := screen.mediafile

	// AirPlay loads the next item over the playing one on the same client.
	if target.device.deviceType == devices.DeviceTypeAirPlay && screen.reusableAirPlayClientForDevice(target.device) != nil {
		// Taken before the (slow) input preparation: the old item's watcher
		// must not end it meanwhile and auto-skip again from the new item.
		actionID := screen.nextChromecastActionID()
		workCtx, finishWork, ok := screen.beginWork()
		if !ok {
			return nil
		}
		permitHandedOff = true
		go func() {
			defer releasePermit()
			// Audio choices belong to the media they were made for.
			screen.clearCastAudio()
			in, err := desktopAirPlayInput(workCtx, screen)
			cancelled := workCtx.Err() != nil
			finishWork()
			switch {
			case cancelled, !screen.isChromecastActionCurrent(actionID):
				return
			case err != nil:
				check(screen, err)
				setPlayPauseView("", screen)
				// The old item plays on: watch it again.
				if state := screen.getScreenState(); state == "Playing" || state == "Paused" {
					screen.keepResumeSession(resume)
				}
				airplayResumeWatching(screen, target.device)
				return
			}
			if !airplayReplaceForSkip(screen, actionID, in) && screen.isChromecastActionCurrent(actionID) {
				// The session ended meanwhile: cast afresh.
				playActionOnTarget(screen, target)
			}
		}()
		return nil
	}

	if client != nil {
		mediaType := chromecastMediaType
		actionID := screen.nextChromecastActionID()
		// Shutdown joins the skip so it cannot publish a server afterwards.
		workCtx, finishWork, ok := screen.beginWork()
		if !ok {
			return nil
		}

		permitHandedOff = true
		screen.chromecastSkips.Add(1)
		go func() {
			defer releasePermit()
			defer finishWork()
			defer screen.chromecastSkips.Add(-1)
			artworkAsset := screen.resolveCurrentGUIArtwork(targetMediaPath, mediaType, true)
			// The check decides on Transcode.
			screen.waitChromecastCompatibility(workCtx)
			if workCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
				return
			}
			// Selecting other media cancels the check, and captions and
			// Transcode are the new selection's: they do not fit this item.
			if !screen.castMediaSelected(targetMediaPath) {
				screen.abandonChromecastSkip(client, actionID, resume)
				return
			}
			// Determine if transcoding is enabled. Audio choices belong to the
			// media they were made for, not the item skipped to.
			screen.captureChromecastSubtitleSettings()
			screen.clearCastAudio()
			transcode := screen.Transcode
			ffmpegSeek := 0
			var serverStoppedCTX context.Context

			// Chromecast handles images and audio natively - never transcode these
			mediaTypeSlice := strings.Split(mediaType, "/")
			if len(mediaTypeSlice) > 0 && (mediaTypeSlice[0] == "image" || mediaTypeSlice[0] == "audio") {
				transcode = false
			}

			storedResume := screen.prepareResumeSession(targetMediaPath, mediaType)
			ffmpegSeek = computeChromecastResumeStart(0, storedResume)
			screen.ffmpegSeek.Store(0)
			if transcode {
				screen.ffmpegSeek.Store(int64(ffmpegSeek))
			}

			// Set casting media type
			screen.SetMediaType(mediaType)

			// Get server address. A concurrent stop action may have already
			// cleared the field, in which case there is nothing to skip to.
			server := screen.httpserver
			if server == nil {
				return
			}
			whereToListen := server.GetAddr()

			var mediaURL string
			var hlsURL string
			var seekSource *chromecastSource
			stopHLS := func() {}
			loaded := false
			defer func() {
				// A skip that never loaded must not leave its encoder running.
				if !loaded {
					stopHLS()
				}
			}()

			// The server of a progressive transcode is not reused either: a seek
			// this skip overtook may have stopped it.
			if transcode || screen.chromecastTranscode != nil {
				// Stop server and restart with new file and transcode options
				server.StopServer()

				// Get actual media duration from ffprobe (Chromecast can't report it for transcoded streams)
				screen.mediaDuration = 0
				if transcode {
					if duration, err := utils.DurationForMediaSecondsContext(workCtx, screen.ffmpegPath, targetMediaPath); err == nil {
						screen.mediaDuration = duration
					}
				}
				if workCtx.Err() != nil {
					return
				}

				// Create new HTTP server
				server = httphandlers.NewServer(whereToListen)
				screen.httpserver = server
				var tcOpts *utils.TranscodeOptions
				if transcode {
					tcOpts, hlsURL, stopHLS = desktopChromecastTranscode(screen, server, targetMediaPath, mediaType, ffmpegSeek)
					if hlsURL == "" {
						seekSource = selectedChromecastSource(screen, targetMediaPath)
					}
					// Transcoded output is always video/mp4
					mediaType = "video/mp4"
				}
				serverStarted := make(chan error)
				var serverCTXStop context.CancelFunc
				serverStoppedCTX, serverCTXStop = context.WithCancel(context.Background())
				screen.serverStopCTX = serverStoppedCTX
				screen.cancelServerStop = serverCTXStop

				go func() {
					server.StartSimpleServerWithTranscode(serverStarted, targetMediaPath, tcOpts)
					serverCTXStop()
				}()

				if err := <-serverStarted; err != nil {
					check(screen, err)
					startAfreshPlayButton(screen)
					return
				}

				mediaURL = utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(targetMediaPath)

			} else {
				// NON-TRANSCODING PATH: Just update handlers on existing server
				// Clear stored duration for non-transcoded streams (Chromecast reports it correctly)
				screen.mediaDuration = 0
				// The server stays: end the previous item's HLS encoder.
				server.StopChromecastHLS()

				// Remove old media handler and add new one
				// Handler paths use filepath.Base (decoded) because r.URL.Path is decoded by Go's HTTP server
				// URL uses ConvertFilename (encoded) for valid HTTP URL with special characters
				oldHandlerPath := "/" + filepath.Base(origin.mediaPath)
				newHandlerPath := "/" + filepath.Base(targetMediaPath)
				server.RemoveHandler(oldHandlerPath)
				server.AddHandler(newHandlerPath, nil, nil, targetMediaPath)

				// Build media URL using URL-encoded filename (for special chars like brackets)
				mediaURL = utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(targetMediaPath)

				// Use existing server context
				serverStoppedCTX = screen.serverStopCTX
			}

			// Only a progressive transcode starts at the resume position.
			restarted := transcode && hlsURL == ""
			subtitleOffset := 0
			if restarted {
				subtitleOffset = ffmpegSeek
			}
			subtitleURL, err := registerDesktopChromecastSubtitles(screen, server, whereToListen, subtitleOffset, transcode)
			if err != nil {
				check(screen, err)
				return
			}

			// Set state to Waiting to ensure status watcher triggers UI update when playing starts
			if !screen.updateCastState(actionID, "Waiting") {
				return
			}
			registerGUIArtwork(server, artworkAsset)

			if client == nil || !client.IsConnected() {
				return
			}
			req := castprotocol.LoadRequest{
				MediaURL:    mediaURL,
				ContentType: mediaType,
				Metadata:    guiMediaMetadata(chromecastMediaTitle(screen, targetMediaPath), whereToListen, artworkAsset),
				StartTime:   chromecastReceiverStartTime(ffmpegSeek, restarted),
				Duration:    screen.mediaDuration,
				SubtitleURL: subtitleURL,
			}
			req = req.WithHLS(hlsURL)
			if err := client.LoadMediaOnExisting(req); err != nil {
				removeGUIArtworkHandler(server, artworkAsset, oldArtwork)
				if !screen.isChromecastActionCurrent(actionID) {
					return
				}
				check(screen, fmt.Errorf("chromecast load: %w", err))
				startAfreshPlayButton(screen)
				return
			}
			loaded = true
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			removeGUIArtworkHandler(server, oldArtwork, artworkAsset)
			screen.setPlayingMediaPath(targetMediaPath)
			screen.chromecastTranscode = seekSource
			if !screen.updateCastState(actionID, "Playing") {
				return
			}
			setPlayPauseView("Pause", screen)
			armChromecastImageAutoSkipAfterReady(screen, client, actionID, mediaType, targetMediaPath)
			go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
		}()
		return nil
	}

	// Natural completion and manual skips share one ordered teardown path.
	fyne.Do(func() {
		screen.dlnaQueueMu.Lock()
		current := screen.dlnaMonitor == expectedSession
		screen.dlnaQueueMu.Unlock()
		if screen.dlnaActionID.Load() != actionID || !current {
			// A newer control superseded the skip; the old item keeps playing.
			if err := origin.restore(screen); err != nil {
				check(screen, err)
			}
			screen.PlayPause.Enable()
			screen.refreshTraversalControls()
			return
		}
		screen.beginDLNAFollowup(target, targetMediaPath, expectedSession, false)
	})
	return nil
}

// abandonChromecastSkip goes back to the item that plays, as if there had been
// no skip. When it has ended (auto-play), or a seek the skip overtook has stopped
// its server, the session ends.
func (s *FyneScreen) abandonChromecastSkip(client *castprotocol.CastClient, actionID uint64, resume resumePlaybackSession) {
	state, server := s.getScreenState(), s.serverStopCTX
	if state != "Playing" && state != "Paused" || server == nil || server.Err() != nil {
		s.releaseChromecastServer()
		startAfreshPlayButton(s)
		return
	}
	s.keepResumeSession(resume)
	setPlayPauseView("", s)
	if client.IsConnected() {
		go chromecastStatusWatcher(server, s, actionID)
	}
}

func previewmedia(screen *FyneScreen) {
	if screen.mediafile == "" {
		check(screen, errors.New(lang.L("please select a media file")))
		return
	}

	mediaType, err := utils.GetMimeDetailsFromPath(screen.mediafile)
	check(screen, err)
	if err != nil {
		return
	}

	mediaTypeSlice := strings.Split(mediaType, "/")
	switch mediaTypeSlice[0] {
	case "image":
		fyne.Do(func() {
			img := canvas.NewImageFromFile(screen.mediafile)
			img.FillMode = canvas.ImageFillContain
			img.ScaleMode = canvas.ImageScaleFastest
			img.SetMinSize(fyne.NewSize(imagePreviewMinWidth, imagePreviewMinHeight))
			imgw := fyne.CurrentApp().NewWindow(metadata.StripBidiControls(filepath.Base(screen.mediafile)))
			imgw.SetContent(img)
			imgw.Resize(fyne.NewSize(imagePreviewStartWidth, imagePreviewStartHeight))
			imgw.CenterOnScreen()
			imgw.Show()
		})
	default:
		go func() {
			err := open.Run(mediasource.Input(screen.mediafile))
			check(screen, err)
		}()
	}
}

func stopAction(screen *FyneScreen) {
	screen.endSeeks()
	screen.cancelDLNAFollowup()
	screen.cancelPendingTorrentPlayback()
	if screen.stopPlaybackStartup() {
		screen.syncTranscodeAfterCast()
		return
	}
	stopActionInternal(screen, false)
	screen.syncTranscodeAfterCast()
}

func stopActionInternal(screen *FyneScreen, wait bool) {
	// Silent when the remote session holds the renderer: no GUI session can
	// exist then, so there is nothing to stop.
	releasePermit, permitted := screen.rendererPermit(false)
	if !permitted {
		return
	}
	permitHandedOff := false
	defer func() {
		if !permitHandedOff {
			releasePermit()
		}
	}()

	screen.dlnaQueueMu.Lock()
	if screen.tvdata != nil && screen.cancelServerStop != nil {
		screen.cancelServerStop()
	}
	screen.dlnaQueueMu.Unlock()

	screen.persistDisplayedResumeProgress(true)
	screen.clearResumeSession()
	screen.nextChromecastActionID()
	// Before clearActiveDevice: the AirPlay client counts only while it owns
	// the active device.
	airplayStop := airplayTeardownFunc(screen)
	chromecastClient := screen.chromecastClientForStop()
	screen.cancelImageAutoSkipTimer()
	screen.clearActiveDevice()
	screen.resetQueuedArtworkState()

	screen.updateScreenState("Stopped")
	setPlayPauseView("Play", screen)

	// Clear casting media type immediately
	screen.SetMediaType("")

	if airplayStop != nil {
		// airplayTeardownFunc published the teardown barrier.
		if wait {
			airplayStop()
			return
		}
		permitHandedOff = true
		go func() {
			defer releasePermit()
			airplayStop()
		}()
		return
	}

	if chromecastClient != nil {
		chromecastClient.Log().Debug("stopping Chromecast session", "Method", "StopAction")
		// Capture references before clearing
		server := screen.httpserver

		if screen.cancelServerStop != nil {
			screen.cancelServerStop()
			screen.cancelServerStop = nil
		}
		screen.serverStopCTX = nil

		// Clear references immediately to prevent status watcher from continuing
		screen.dropChromecastClient(chromecastClient)
		screen.httpserver = nil

		// Reset progress bar and time labels immediately (UI update)
		fyne.Do(func() {
			screen.SlideBar.SetValue(0)
			screen.CurrentPos.Set("00:00:00")
			screen.EndPos.Set("00:00:00")
		})
		// Reset transcoding seek state
		screen.ffmpegSeek.Store(0)
		screen.mediaDuration = 0

		screen.dlnaQueueMu.Lock()
		previousTeardown := screen.dlnaTeardownDone
		teardownDone := make(chan struct{})
		screen.dlnaTeardownDone = teardownDone
		screen.dlnaQueueMu.Unlock()
		teardown := func() {
			defer close(teardownDone)
			if previousTeardown != nil {
				<-previousTeardown
			}
			if chromecastClient.IsConnected() {
				_ = chromecastClient.Stop()
			}
			_ = chromecastClient.Close(false)
			// A request reading the live screencast returns only once it stops.
			stopScreencastSession(screen)
			if server != nil {
				server.StopServer()
			}
		}
		if wait {
			teardown()
		} else {
			permitHandedOff = true
			go func() {
				defer releasePermit()
				teardown()
			}()
		}
		return
	}

	// A transcode seek restart keeps its timeline; any other stop or finish
	// clears it. sliderUpdate skips the reset while ffmpegSeek is set.
	if !screen.dlnaSeekRestart.Load() {
		screen.ffmpegSeek.Store(0)
		screen.seekRestartTarget.Store(nil) // Next must not go back to its TV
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
	}

	screen.dlnaQueueMu.Lock()
	tvdata, server := screen.tvdata, screen.httpserver
	rendererStopped := false
	clearQueued := false
	if session := screen.dlnaMonitor; session != nil && session.current.Load() == tvdata {
		tvdata = session.subscriptionPayload
		rendererStopped = session.finished.Load() && session.rendererStopped.Load()
		clearQueued = session.queued.Load() != nil || session.queueing.Load()
	}
	if tvdata == nil || tvdata.ControlURL == "" {
		screen.dlnaQueueMu.Unlock()
		stopScreencastSession(screen)
		return
	}
	// The canceled server context remains visible until references are cleared.
	screen.tvdata, screen.httpserver = nil, nil
	screen.serverStopCTX, screen.cancelServerStop = nil, nil
	previousTeardown := screen.dlnaTeardownDone
	teardownDone := make(chan struct{})
	screen.dlnaTeardownDone = teardownDone
	screen.dlnaQueueMu.Unlock()

	teardown := func() {
		defer close(teardownDone)
		if previousTeardown != nil {
			<-previousTeardown
		}
		if tvdata != nil && tvdata.ControlURL != "" {
			tvdata.SetContext(context.Background())
			if rendererStopped {
				if clearQueued {
					if err := tvdata.SetNextAVTransportURIContext(context.Background(), true); err != nil {
						tvdata.Log().Debug("clear queued next failed", "error", err)
					}
				}
				_ = tvdata.CleanupSubscriptionsContext(context.Background())
			} else {
				_ = tvdata.SendtoTV("Stop")
			}
		}
		// A request reading the live screencast returns only once it stops.
		stopScreencastSession(screen)
		if server != nil {
			server.StopServer()
		}
	}

	if wait {
		teardown()
		return
	}

	// Run blocking network operations in background
	permitHandedOff = true
	go func() {
		defer releasePermit()
		teardown()
	}()
}

func volumeAction(screen *FyneScreen, up bool) {
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}
	go func() {
		defer releasePermit()
		if screen.selectedDeviceType == devices.DeviceTypeAirPlay {
			airplayVolumeAction(screen, up)
			return
		}
		// Handle Chromecast volume for selected device.
		if screen.selectedDeviceType == devices.DeviceTypeChromecast {
			client, cleanup, err := selectedChromecastControlClient(screen)
			if err != nil {
				check(screen, errors.New(lang.L("chromecast not connected")))
				return
			}
			defer cleanup()

			// Get current volume from status
			status, err := client.GetStatus()
			if err != nil {
				check(screen, errors.New(lang.L("could not get the volume levels")))
				return
			}

			// Volume is 0.0 to 1.0, step by 0.05 (5%)
			newVolume := status.Volume - 0.05
			if up {
				newVolume = status.Volume + 0.05
			}

			// Clamp to valid range
			if newVolume < 0 {
				newVolume = 0
			}
			if newVolume > 1 {
				newVolume = 1
			}

			if err := client.SetVolume(newVolume); err != nil {
				check(screen, errors.New(lang.L("could not send volume action")))
			} else if screen.mpris != nil {
				screen.mpris.volume(float64(newVolume))
			}
			return
		}

		// Handle DLNA volume
		if screen.renderingControlURL == "" {
			check(screen, errors.New(lang.L("please select a device")))
			return
		}

		payload := selectedRenderingPayload(screen)
		currentVolume, err := payload.GetVolumeSoapCall()
		if err != nil {
			check(screen, errors.New(lang.L("could not get the volume levels")))
			return
		}

		setVolume := currentVolume - 1

		if up {
			setVolume = currentVolume + 1
		}

		if setVolume < 0 {
			setVolume = 0
		}

		stringVolume := strconv.Itoa(setVolume)

		if err := payload.SetVolumeSoapCall(stringVolume); err != nil {
			check(screen, errors.New(lang.L("could not send volume action")))
		} else if screen.mpris != nil && screen.getActiveDevice().addr == screen.selectedDevice.addr {
			screen.mpris.volume(float64(setVolume) / 100)
		}
	}()
}

// airplayVolumeAction steps the playing AirPlay cast's volume; while one
// starts, its item applies the step. Call it off the UI thread.
func airplayVolumeAction(screen *FyneScreen, up bool) {
	if airplayDeferVolume(screen, airplayVolumeDelta(up)) {
		return
	}
	level, err := airplayAdjustVolume(screen, airplayVolumeDelta(up))
	if err != nil {
		airplayControlFailed(screen, err, "could not send volume action")
		return
	}
	if screen.mpris != nil {
		screen.mpris.volume(float64(level) / 100)
	}
}

// airplayMuteAction mutes or restores the playing AirPlay cast; while one
// starts, its item applies the choice. Call it off the UI thread.
func airplayMuteAction(screen *FyneScreen, muted bool) {
	if airplayDeferMute(screen, muted) {
		return
	}
	if err := airplaySetMuted(screen, muted); err != nil {
		airplayControlFailed(screen, err, "could not send mute action")
		return
	}
	setMuteUnmuteView(muted, screen)
}

// airplayControlFailed reports a failed AirPlay volume call; fallback is the
// lang key of other failures. A receiver without volume control has its
// volume buttons disabled as well (refreshPlaybackReadiness).
func airplayControlFailed(screen *FyneScreen, err error, fallback string) {
	switch {
	case errors.Is(err, errAirPlayNoSession):
		check(screen, errors.New(lang.L("No active AirPlay cast")))
	case errors.Is(err, airplaycast.ErrVolumeUnsupported):
		check(screen, errors.New(airplayErrorMessage(err)))
	default:
		check(screen, errors.New(lang.L(fallback)))
	}
}

func queueNext(screen *FyneScreen, clear bool) (*soapcalls.TVPayload, error) {
	releasePermit, permitted := screen.rendererPermit(false)
	if !permitted {
		return nil, errRemoteLeaseHeld
	}
	defer releasePermit()
	screen.dlnaQueueOperationMu.Lock()
	defer screen.dlnaQueueOperationMu.Unlock()

	// Stop can clear or replace the session while preparation performs I/O.
	// Snapshot references and keep all publication checks under the same lock.
	screen.dlnaQueueMu.Lock()
	tvdata, server := screen.tvdata, screen.httpserver
	if !clear && tvdata != nil && screen.dlnaGaplessUnavailable[tvdata.ControlURL] {
		screen.dlnaQueueMu.Unlock()
		return nil, errDLNAGaplessUnavailable
	}
	if tvdata == nil || server == nil {
		screen.dlnaQueueMu.Unlock()
		return nil, errors.New("queueNext, no active DLNA session")
	}
	if screen.serverStopCTX == nil {
		screen.serverStopCTX, screen.cancelServerStop = context.WithCancel(context.Background())
	}
	sessionCtx := screen.serverStopCTX
	if session := screen.dlnaMonitor; session != nil && session.ctx == sessionCtx {
		session.queueing.Store(true)
		defer session.queueing.Store(false)
	}
	ctx, cancel := context.WithCancel(sessionCtx)
	startupCtx := tvdata.Context()
	stopCancelling := context.AfterFunc(startupCtx, cancel)
	if startupCtx.Err() != nil {
		cancel()
	}
	screen.dlnaQueueMu.Unlock()
	defer cancel()
	defer stopCancelling()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if clear {
		clearPayload := &soapcalls.TVPayload{ControlURL: tvdata.ControlURL, PinnedIP: tvdata.PinnedIP}
		clearPayload.SetContext(ctx)
		if err := clearPayload.SendtoTV("ClearQueue"); err != nil {
			return nil, err
		}
		screen.dlnaQueueMu.Lock()
		defer screen.dlnaQueueMu.Unlock()
		if ctx.Err() != nil || screen.tvdata != tvdata || screen.httpserver != server {
			return nil, context.Canceled
		}
		if session := screen.dlnaMonitor; session != nil {
			session.queued.Store(nil)
		}
		screen.clearQueuedArtwork(server)
		return nil, nil
	}

	// After the playing item: another one may be selected by now.
	fname, fpath, err := getAdjacentQueuedMediaFromPath(screen, tvdata.MediaPath, 1, true)
	if err != nil {
		return nil, err
	}
	automaticSubs := screen.CustomSubsCheck == nil || !screen.CustomSubsCheck.Checked
	spath := ""
	if automaticSubs {
		spath = getNextPossibleSubs(fpath)
	}

	var mediaType string
	var isSeek bool

	mediaType, err = utils.GetMimeDetailsFromPath(fpath)
	if err != nil {
		return nil, err
	}
	var embeddedSubtitle *utils.EmbeddedSubtitle
	// Remove an extracted file unless the queued session accepts ownership.
	ownedSubtitle := ""
	defer func() {
		if ownedSubtitle != "" {
			_ = os.Remove(ownedSubtitle)
		}
	}()
	_, progressive := mediasource.Lookup(fpath)
	if automaticSubs && screen.Transcode && spath == "" && strings.HasPrefix(mediaType, "video/") && !progressive {
		subs, probeErr := utils.GetSubsContext(ctx, screen.ffmpegPath, fpath)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if probeErr == nil {
			tracks := make([]int, len(subs))
			for track := range tracks {
				tracks[track] = track
			}
			spath, embeddedSubtitle, err = prepareEmbeddedSubtitles(ctx, screen.ffmpegPath, fpath, tracks, screen.Transcode, true)
			if err != nil {
				return nil, err
			}
			ownedSubtitle = spath
		}
	}

	if !screen.Transcode {
		isSeek = true
	}
	artworkIdentity, artworkAsset := screen.resolveCachedGUIArtwork(fpath, mediaType, true)

	var mediaFile any = fpath
	mediaDuration := 0.0
	if screen.Transcode {
		if duration, probeErr := utils.DurationForMediaSecondsContext(ctx, screen.ffmpegPath, fpath); probeErr == nil && duration > 0 {
			mediaDuration = duration
		}
	}
	oldMediaURL, err := url.Parse(tvdata.MediaURL)
	if err != nil {
		return nil, err
	}

	oldSubsURL, err := url.Parse(tvdata.SubtitlesURL)
	if err != nil {
		return nil, err
	}

	queueID, err := utils.RandomString()
	if err != nil {
		return nil, err
	}
	queuePrefix := "/dlna/" + queueID + "/"
	nextTvData := &soapcalls.TVPayload{
		ControlURL:                  tvdata.ControlURL,
		EventURL:                    tvdata.EventURL,
		RenderingControlURL:         tvdata.RenderingControlURL,
		ConnectionManagerURL:        tvdata.ConnectionManagerURL,
		PinnedIP:                    tvdata.PinnedIP,
		MediaURL:                    "http://" + oldMediaURL.Host + queuePrefix + utils.ConvertFilename(fname),
		SubtitlesURL:                "http://" + oldSubsURL.Host + queuePrefix + utils.ConvertFilename(spath),
		CallbackURL:                 tvdata.CallbackURL,
		MediaType:                   mediaType,
		MediaPath:                   fpath,
		CurrentTimers:               make(map[string]*time.Timer),
		MediaRenderersStates:        make(map[string]*soapcalls.States),
		InitialMediaRenderersStates: make(map[string]bool),
		Transcode:                   screen.Transcode,
		Seekable:                    isSeek,
		MediaDuration:               mediaDuration,
		LogOutput:                   screen.Debug,
		FFmpegPath:                  screen.ffmpegPath,
		FFmpegSubsPath:              spath,
		FFmpegEmbeddedSubtitle:      embeddedSubtitle,
		TorrentSource:               torrentSubtitleSource(fpath, automaticSubs && screen.Transcode),
		Metadata:                    guiMediaMetadata("", oldMediaURL.Host, artworkAsset),
	}
	if spath == "" {
		nextTvData.SubtitlesURL = "http://" + oldSubsURL.Host + "/."
	}
	nextTvData.SetContext(ctx)
	var subtitles any = spath
	if !screen.Transcode && spath != "" {
		subtitleURL, prepared, err := httphandlers.PrepareDLNASubtitles(nextTvData.Context(), nextTvData.SubtitlesURL, spath, screen.ffmpegPath)
		if err != nil {
			return nil, err
		}
		nextTvData.SubtitlesURL, subtitles = subtitleURL, prepared
	}
	if !screen.Transcode && screen.subtitlesOff {
		if noSubsURL, noSubs, ok := httphandlers.DLNANoSubtitles(nextTvData.MediaURL, nextTvData.SubtitlesURL, nextTvData.MediaType); ok {
			nextTvData.SubtitlesURL, subtitles = noSubsURL, noSubs
		}
	}

	mURL, err := url.Parse(nextTvData.MediaURL)
	if err != nil {
		return nil, err
	}

	sURL, err := url.Parse(nextTvData.SubtitlesURL)
	if err != nil {
		return nil, err
	}

	screen.dlnaQueueMu.Lock()
	if ctx.Err() != nil || screen.tvdata != tvdata || screen.httpserver != server {
		screen.dlnaQueueMu.Unlock()
		return nil, context.Canceled
	}
	server.AddHandler(mURL.Path, nextTvData, nil, mediaFile)
	if !screen.Transcode && sURL.Path != "" && sURL.Path != "/." {
		server.AddHandler(sURL.Path, nil, nil, subtitles)
	}
	registerGUIArtwork(server, artworkAsset)
	_, oldQueuedArtwork := screen.queuedArtworkSnapshot()
	screen.dlnaQueueMu.Unlock()

	if err := nextTvData.SendtoTV("Queue"); err != nil {
		if mURL.Path != oldMediaURL.Path {
			server.RemoveHandler(mURL.Path)
		}
		if sURL.Path != "" && sURL.Path != "/." && sURL.Path != oldSubsURL.Path {
			server.RemoveHandler(sURL.Path)
		}
		removeGUIArtworkHandler(server, artworkAsset, screen.getCurrentArtwork(), oldQueuedArtwork)
		return nil, err
	}
	screen.dlnaQueueMu.Lock()
	defer screen.dlnaQueueMu.Unlock()
	if ctx.Err() != nil || screen.tvdata != tvdata || screen.httpserver != server {
		if mURL.Path != oldMediaURL.Path {
			server.RemoveHandler(mURL.Path)
		}
		if sURL.Path != "" && sURL.Path != "/." && sURL.Path != oldSubsURL.Path {
			server.RemoveHandler(sURL.Path)
		}
		removeGUIArtworkHandler(server, artworkAsset, screen.getCurrentArtwork(), oldQueuedArtwork)
		return nil, context.Canceled
	}
	// The payload outlives this preparation operation.
	nextTvData.SetContext(sessionCtx)
	if ownedSubtitle != "" {
		screen.tempFiles = append(screen.tempFiles, ownedSubtitle)
		ownedSubtitle = ""
	}
	if session := screen.dlnaMonitor; session != nil && session.ctx == sessionCtx {
		session.queued.Store(nextTvData)
	}
	oldQueuedArtwork, currentArtwork := screen.commitQueuedArtwork(artworkIdentity, artworkAsset)
	removeGUIArtworkHandler(server, oldQueuedArtwork, currentArtwork, artworkAsset)

	return nextTvData, nil
}

func startRTMPServer(screen *FyneScreen) {
	// RTMP can end in a cast; it is renderer-mutating for exclusivity purposes.
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		fyne.Do(func() { clearRTMPCheck(screen) })
		return
	}
	permitHandedOff := false
	defer func() {
		if !permitHandedOff {
			releasePermit()
		}
	}()

	screen.rtmpMu.Lock()
	defer screen.rtmpMu.Unlock()

	if screen.rtmpServer != nil {
		return
	}

	screen.rtmpServerCheck.Disable()
	ctx, cancel, done, ok := screen.workers.begin(screen.torrent.ctx)
	if !ok {
		return
	}

	permitHandedOff = true
	go func() {
		defer releasePermit()
		defer done()
		defer cancel()
		screen.rtmpMu.Lock()
		if screen.rtmpStopDone != nil {
			<-screen.rtmpStopDone
		}
		if ctx.Err() != nil {
			screen.rtmpMu.Unlock()
			return
		}
		screen.rtmpServer = rtmp.NewServer()
		streamKey := fyne.CurrentApp().Preferences().String("RTMPStreamKey")
		port := fyne.CurrentApp().Preferences().StringWithFallback("RTMPPort", "1935")

		// Async start
		hlsDir, err := screen.rtmpServer.Start(screen.ffmpegPath, streamKey, port)
		if err != nil {
			check(screen, fmt.Errorf("RTMP server error: %w", err))
			// Restore UI on failure
			screen.rtmpServer = nil
			screen.rtmpMu.Unlock()
			fyne.Do(func() {
				clearRTMPCheck(screen)
				if screen.ffmpegStatus() == nil && !screen.Screencast {
					screen.rtmpServerCheck.Enable()
				} else {
					screen.rtmpServerCheck.Disable()
				}
				screen.updateFFmpegDependentCheckTooltips()
			})
			return
		}

		// Monitor process health in background
		server := screen.rtmpServer
		go func() {
			err := server.Wait()
			// Only react if we didn't intentionally stop it
			if stopRTMPServerIfCurrent(screen, server) {
				if err != nil {
					check(screen, formatRTMPServerWaitError(err))
				}
				stopAction(screen)
			}
		}()

		// Successful start - Update UI
		fyne.Do(func() {
			screen.rtmpServerCheck.Enable()
			screen.rtmpPrevExternalMediaURL = screen.ExternalMediaURL.Checked
			if screen.LoopSelectedCheck != nil {
				screen.rtmpPrevLoop = screen.LoopSelectedCheck.Checked
				screen.LoopSelectedCheck.SetChecked(false)
				screen.LoopSelectedCheck.Disable()
			}
			screen.rtmpPrevMediaText = screen.MediaText.Text
			screen.rtmpPrevMediaFile = screen.mediafile

			// Disable other media inputs
			screen.ExternalMediaURL.SetChecked(true)
			screen.ExternalMediaURL.Disable()
			screen.MediaBrowse.Disable()
			screen.MediaText.Disable()
			screen.ClearMedia.Disable()
			screen.TranscodeCheckBox.SetChecked(false)
			screen.TranscodeCheckBox.Disable()
			if screen.ScreencastCheckBox != nil {
				screen.ScreencastCheckBox.SetChecked(false)
				screen.ScreencastCheckBox.Disable()
			}
			screen.SlideBar.Disable()

			// Show RTMP URL
			ip := utils.GetOutboundIP()
			if ip == "" {
				ip = "127.0.0.1"
			}
			screen.rtmpURLEntry.SetText(fmt.Sprintf("rtmp://%s:%s/live/", ip, port))
			screen.rtmpKeyEntry.SetText(streamKey)
			screen.rtmpURLCard.Show()

			screen.rtmpHLSURL = hlsDir
			// Set text to indicate streaming mode, but keep disabled
			screen.MediaText.SetText(lang.L("RTMP Live Stream"))
			screen.selectArtwork("")
			screen.mediafile = lang.L("RTMP Live Stream")
			setPlayPauseView("", screen)
		})
		screen.rtmpMu.Unlock()
	}()
}

// clearRTMPCheck unchecks RTMP without its stop callback, which would
// restore a previous source that RTMP never took over.
func clearRTMPCheck(screen *FyneScreen) {
	screen.rtmpServerCheck.Checked = false
	screen.rtmpServerCheck.Refresh()
}

func formatRTMPServerWaitError(err error) error {
	if rtmp.IsListenTimeoutError(err) {
		timeoutMinutes := rtmp.ListenTimeoutSeconds / 60
		return errors.New(fmt.Sprintf(
			"%s\n\n%s",
			lang.L("RTMP server timed out waiting for an incoming stream."),
			fmt.Sprintf(
				lang.L("No stream was received within %d minutes. Start streaming from OBS or another RTMP client, then enable the RTMP server again."),
				timeoutMinutes,
			),
		))
	}

	return withUserMessage(lang.L("RTMP server stopped unexpectedly"), err)
}

func stopRTMPServer(screen *FyneScreen) {
	stopRTMPServerIfCurrent(screen, nil)
}

func stopRTMPServerIfCurrent(screen *FyneScreen, expected *rtmp.Server) bool {
	screen.rtmpMu.Lock()
	defer screen.rtmpMu.Unlock()
	if expected != nil && screen.rtmpServer != expected {
		return false
	}

	if screen.rtmpServer == nil {
		fyne.Do(func() {
			resetRTMPUI(screen)
		})
		return false
	}
	srv := screen.rtmpServer
	screen.rtmpServer = nil
	previous := screen.rtmpStopDone
	done := make(chan struct{})
	screen.rtmpStopDone = done

	fyne.Do(func() {
		screen.rtmpServerCheck.Disable()
	})

	go func() {
		if previous != nil {
			<-previous
		}
		srv.Stop()
		close(done)
		screen.rtmpMu.Lock()
		defer screen.rtmpMu.Unlock()
		if screen.rtmpServer != nil {
			return
		}

		// Remove HLS handler if any
		if screen.httpserver != nil {
			screen.httpserver.RemoveDirectoryHandler("/rtmp/")
		}

		fyne.Do(func() {
			resetRTMPUI(screen)
		})
	}()
	return true
}

func resetRTMPUI(screen *FyneScreen) {
	screen.rtmpServerCheck.SetChecked(false)
	screen.ExternalMediaURL.SetChecked(screen.rtmpPrevExternalMediaURL)
	screen.ExternalMediaURL.Enable()

	if screen.ExternalMediaURL.Checked {
		screen.MediaBrowse.Disable()
		screen.MediaText.Enable()
	} else {
		screen.MediaBrowse.Enable()
		screen.MediaText.Disable()
	}

	screen.ClearMedia.Enable()
	if err := screen.ffmpegStatus(); err == nil {
		if !screen.Screencast {
			screen.TranscodeCheckBox.Enable()
			screen.rtmpServerCheck.Enable()
		} else {
			screen.rtmpServerCheck.Disable()
		}
		if screen.ScreencastCheckBox != nil {
			screen.ScreencastCheckBox.Enable()
		}
	} else {
		screen.TranscodeCheckBox.Disable()
		screen.rtmpServerCheck.Disable()
		if screen.ScreencastCheckBox != nil {
			screen.ScreencastCheckBox.Disable()
		}
	}
	screen.SlideBar.Enable()
	screen.rtmpURLCard.Hide()
	screen.rtmpURLEntry.SetText("")
	screen.rtmpKeyEntry.SetText("")

	if screen.rtmpPrevExternalMediaURL {
		restoreMediaInputState(screen, screen.rtmpPrevMediaFile, screen.rtmpPrevMediaText)
	}
	if screen.LoopSelectedCheck != nil {
		screen.LoopSelectedCheck.SetChecked(screen.rtmpPrevLoop)
		refreshLoopAutoplay(screen)
	}

	screen.updateFFmpegDependentCheckTooltips()
}

// refreshLoopAutoplay unlocks Loop and Auto-play after RTMP or desktop
// casting. Loop also works for URLs; Auto-play needs a local file. The two
// exclude each other.
func refreshLoopAutoplay(screen *FyneScreen) {
	loop, next := screen.LoopSelectedCheck, screen.NextMediaCheck
	if loop == nil {
		return
	}
	if next == nil || !next.Checked {
		loop.Enable()
	} else {
		loop.Disable()
	}
	local := screen.ExternalMediaURL != nil && !screen.ExternalMediaURL.Checked
	if next != nil && local && !loop.Checked {
		next.Enable()
	}
}

func waitForRTMPStream(startupCtx context.Context, screen *FyneScreen) error {
	screen.rtmpMu.Lock()
	if screen.rtmpServer == nil {
		screen.rtmpMu.Unlock()
		return errors.New(lang.L("RTMP server not started"))
	}
	playlistPath := filepath.Join(screen.rtmpServer.TempDir(), "playlist.m3u8")
	screen.rtmpMu.Unlock()

	fyne.Do(func() {
		screen.PlayPause.SetText(lang.L("Waiting for Stream..."))
		screen.PlayPause.Disable()
	})

	ctx, cancel := context.WithTimeout(startupCtx, 60*time.Second)
	defer cancel()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errors.New(lang.L("RTMP stream not found. Please start streaming from OBS first."))
		case <-ticker.C:
			if _, err := os.Stat(playlistPath); err == nil {
				return nil
			}
		}
	}
}
