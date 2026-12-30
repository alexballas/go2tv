//go:build android || ios

package gui

import (
	"cmp"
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
	"github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/storage"
	"github.com/alexballas/refyne/v2/storage/repository"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/pkg/errors"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

func chromecastMediaTitle(screen *FyneScreen, fallback string) string {
	if screen == nil {
		return fallback
	}
	if screen.MediaText != nil {
		if title := screen.radioTitle(screen.MediaText.Text); title != "" {
			return title
		}
		if title := strings.TrimSpace(screen.MediaText.Text); title != "" {
			return title
		}
	}
	if screen.mediafile != nil {
		if title := strings.TrimSpace(screen.mediafile.Name()); title != "" {
			return title
		}
	}
	return fallback
}

func selectedMobileChromecastControlClient(screen *FyneScreen, device devType) (*castprotocol.CastClient, func(), error) {
	if device.deviceType != devices.DeviceTypeChromecast || device.addr == "" {
		return nil, nil, errors.New("chromecast device not selected")
	}

	if client := screen.installedChromecastClient(); client != nil && client.IsConnected() && chromecastClientOwnsDevice(client, device) {
		return client, func() {}, nil
	}

	client, err := castprotocol.NewCastClient(device.addr)
	if err != nil {
		return nil, nil, err
	}
	client.LogOutput = screen.Debug
	if err := client.Connect(); err != nil {
		_ = client.Close(false)
		return nil, nil, err
	}

	return client, func() { _ = client.Close(false) }, nil
}

// renderingPayload snapshots the selected DLNA device's rendering control
// target on the UI thread, so background SOAP calls never touch shared screen
// fields. screen.tvdata belongs to the playing session, which may be on another
// device.
func renderingPayload(screen *FyneScreen) *soapcalls.TVPayload {
	return &soapcalls.TVPayload{
		RenderingControlURL: screen.renderingControlURL,
		PinnedIP:            screen.pinnedIP,
		LogOutput:           screen.Debug,
	}
}

func muteAction(screen *FyneScreen) {
	w := screen.Current
	selectedDevice := screen.selectedDevice

	if screen.airplayVolumeTarget() {
		// The icon follows the session's status (airplayStatusWatcher).
		muted := screen.MuteUnmute.Icon != theme.VolumeMuteIcon()
		go airplayMuteAction(screen, muted)
		return
	}

	// Query the selected Chromecast instead of trusting the icon: the icon may
	// still describe an active cast after the user selects another device.
	if selectedDevice.deviceType == devices.DeviceTypeChromecast {
		go func() {
			client, cleanup, err := selectedMobileChromecastControlClient(screen, selectedDevice)
			if err != nil {
				check(w, errors.New(lang.L("chromecast not connected")))
				return
			}
			defer cleanup()

			status, err := client.GetStatus()
			if err != nil {
				check(w, errors.New(lang.L("could not send mute action")))
				return
			}
			muted := !status.Muted
			if err := client.SetMuted(muted); err != nil {
				check(w, errors.New(lang.L("could not send mute action")))
				return
			}
			if muted {
				setMuteUnmuteView("Unmute", screen)
				return
			}
			setMuteUnmuteView("Mute", screen)
		}()
		return
	}

	// Handle icon toggle (mute -> unmute)
	if screen.MuteUnmute.Icon == theme.VolumeMuteIcon() {
		unmuteAction(screen)
		return
	}

	// Handle DLNA mute
	if screen.renderingControlURL == "" {
		check(w, errors.New(lang.L("please select a device")))
		return
	}

	payload := renderingPayload(screen)
	go func() {
		if err := payload.SetMuteSoapCall("1"); err != nil {
			check(w, errors.New(lang.L("could not send mute action")))
			return
		}

		setMuteUnmuteView("Unmute", screen)
	}()
}

func unmuteAction(screen *FyneScreen) {
	w := screen.Current

	if screen.airplayVolumeTarget() {
		go airplayMuteAction(screen, false)
		return
	}

	// Handle Chromecast unmute
	if screen.selectedDeviceType == devices.DeviceTypeChromecast {
		go func() {
			client := screen.installedChromecastClient()
			if client == nil || !client.IsConnected() {
				check(w, errors.New(lang.L("chromecast not connected")))
				return
			}
			if err := client.SetMuted(false); err != nil {
				check(w, errors.New(lang.L("could not send mute action")))
				return
			}
			setMuteUnmuteView("Mute", screen)
		}()
		return
	}

	// Handle DLNA unmute
	if screen.renderingControlURL == "" {
		check(w, errors.New(lang.L("please select a device")))
		return
	}

	payload := renderingPayload(screen)
	go func() {
		if err := payload.SetMuteSoapCall("0"); err != nil {
			check(w, errors.New(lang.L("could not send mute action")))
			return
		}

		setMuteUnmuteView("Mute", screen)
	}()
}

func mediaAction(screen *FyneScreen) {
	w := screen.Current
	var resumeHotkeys func()
	fd := dialog.NewFileOpen(func(reader fyne.URIReadCloser, err error) {
		if resumeHotkeys != nil {
			defer resumeHotkeys()
		}
		check(w, err)

		if reader == nil {
			return
		}

		if isTorrentDocument(reader.URI(), "") {
			// The torrent dialog's picker supports provider-backed documents.
			showTorrentDocument(screen, reader)
			return
		}
		defer reader.Close()
		setMobileMediaURI(screen, reader.URI())
	}, w)

	fd.SetFilter(storage.NewExtensionFileFilter(append(append([]string(nil), screen.mediaFormats...), ".torrent")))

	resumeHotkeys = suspendHotkeys(screen)
	fd.Show()
}

// setMobileMediaURI selects uri as the media file. Both ways of choosing one -
// the file picker above and a share from another app - go through here so they
// cannot drift apart. Must be called on the Fyne goroutine.
func setMobileMediaURI(screen *FyneScreen, uri fyne.URI) {
	if isTorrentDocument(uri, "") {
		openMobileTorrentDocument(screen, uri)
		return
	}
	// Choosing a file leaves URL mode, e.g. after a radio station. Untick before
	// assigning: OnChanged restores the previous file synchronously.
	if screen.ExternalMediaURL != nil && screen.ExternalMediaURL.Checked {
		screen.ExternalMediaURL.SetChecked(false)
	}
	if torrentMediaSelected(screen) {
		cancelTorrent(screen)
	}
	if screen.mediafile != nil && screen.mediafile.String() != uri.String() {
		clearsubsAction(screen)
	}
	screen.tracks.clearExtracted(screen)
	screen.mediafile = uri
	screen.MediaText.SetText(metadata.StripBidiControls(uri.Name()))
	resolveSelectedMobileArtwork(screen, uri)
	checkAirPlayCompatibility(screen, airplayCompatMediaKey(screen))
	screen.refreshPlaybackReadiness()
}

func resolveSelectedMobileArtwork(screen *FyneScreen, mediaURI fyne.URI) {
	identity := mobileGUIArtworkIdentity(mediaURI)
	screen.setCurrentArtworkTarget(identity)
	if identity == "" {
		return
	}
	go func() {
		mediaReader, err := storage.Reader(mediaURI)
		if err != nil {
			screen.setResolvedCurrentArtwork(identity, nil)
			return
		}
		mediaType, err := utils.GetMimeDetailsFromStream(mediaReader)
		mediaReader.Close()
		if err != nil {
			screen.setResolvedCurrentArtwork(identity, nil)
			return
		}
		asset := resolveMobileGUIArtwork(mediaURI, mediaType, nil)
		screen.setResolvedCurrentArtwork(identity, asset)
	}()
}

func subsAction(screen *FyneScreen) {
	w := screen.Current
	var resumeHotkeys func()
	fd := dialog.NewFileOpen(func(reader fyne.URIReadCloser, err error) {
		if resumeHotkeys != nil {
			defer resumeHotkeys()
		}
		check(w, err)

		if reader == nil {
			return
		}

		defer reader.Close()

		check(w, err)
		if err != nil {
			return
		}

		setMobileSubtitleURI(screen, reader.URI())
	}, w)

	fd.SetFilter(storage.NewExtensionFileFilter(mediamodel.SubtitleExtensions()))

	resumeHotkeys = suspendHotkeys(screen)
	fd.Show()
}

// Called by the picker after a manual subtitle selection succeeds.
func setMobileSubtitleURI(screen *FyneScreen, uri fyne.URI) {
	screen.tracks.clearExtracted(screen)
	screen.tracks.mode = mobileSubsExternal
	screen.subsfile = uri
	screen.SubsText.SetText(uri.Name())
	screen.tracks.refresh(screen)
}

func selectedPlaybackTarget(screen *FyneScreen) playbackTarget {
	return playbackTarget{
		device:               screen.selectedDevice,
		controlURL:           screen.controlURL,
		eventURL:             screen.eventlURL,
		renderingControlURL:  screen.renderingControlURL,
		connectionManagerURL: screen.connectionManagerURL,
		pinnedIP:             screen.pinnedIP,
	}
}

func playAction(screen *FyneScreen) {
	var claimed bool
	fyne.DoAndWait(func() { claimed = claimUserPlayback(screen) })
	if claimed {
		playMobileAction(screen, nil, nil, false)
	}
}

// playAfterCompatibilityCheck casts to target, which need not be the selected
// device. Android has no Chromecast check to wait for.
// The end of ctx supersedes it: checked on the UI thread like Stop, which
// cancels the claim from then on.
func (s *FyneScreen) playAfterCompatibilityCheck(ctx context.Context, target playbackTarget, seek *castSeek) (started, superseded bool) {
	fyne.DoAndWait(func() { started = ctx.Err() == nil && claimMobilePlayback(s) })
	if started {
		playMobileAction(s, &target, seek, false)
	}
	return started, !started
}

// replaceAction loads over a playing Chromecast session instead of toggling pause.
func replaceAction(screen *FyneScreen) {
	var claimed bool
	fyne.DoAndWait(func() { claimed = claimUserPlayback(screen) })
	if claimed {
		playMobileAction(screen, nil, nil, true)
	}
}

// playMobileAction toggles the running cast, or starts one on the selected
// device. A DLNA cast that starts over for seek goes to the device in restart.
func playMobileAction(screen *FyneScreen, restart *playbackTarget, seek *castSeek, replace bool) {
	claimCtx := screen.mobilePlaybackContext()
	finishStartup := func() {}
	defer func() {
		finishMobilePlayback(screen)
		finishStartup()
	}()
	// Selecting replacement media queues cancellation on the UI goroutine.
	// Finish that teardown before creating or controlling another cast.
	if done := screen.torrentCancellationDone(); done != nil {
		select {
		case <-done:
		case <-claimCtx.Done():
			return
		}
	}
	if claimCtx.Err() != nil {
		return
	}
	var mediaFile, subsFile any
	var source *mobileCastSource
	w := screen.Current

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
		controlCtx, finishControl, starting := screen.beginPlaybackStartupContext(claimCtx, "")
		if !starting {
			return
		}
		finishStartup = finishControl
		if controlCtx.Err() != nil {
			return
		}
		if currentState == "Paused" {
			err := payload.SendtoTV("Play")
			check(w, err)
			return
		}
		if currentState == "Playing" {
			err := payload.SendtoTV("Pause")
			check(w, err)
			return
		}
	}

	// Active AirPlay cast. A looped item that just finished has no media
	// left; it plays again below instead.
	if isActivePlayback && !replace && screen.airplayOwnsProgress() && screen.activeAirPlayClient() != nil &&
		airplayTogglePause(screen) {
		return
	}

	// Active Chromecast session: client connected and playing/paused
	castAction := screen.castActionID()
	if client := screen.installedChromecastClient(); client != nil && client.IsConnected() && isActivePlayback && !replace {
		// The screen state can be stale (a session that died or finished
		// while unobserved), so toggle on the device's live state instead
		// of writing a command into a possibly dead socket.
		status, err := client.GetStatus()
		if err != nil {
			dropDeadChromecastSession(screen, client)
			return
		}
		switch status.PlayerState {
		case "PLAYING", "BUFFERING":
			if err := client.Pause(); err != nil {
				check(w, err)
				return
			}
			screen.showToggledCast(castAction, "Paused", "Play")
		case "PAUSED":
			if err := client.Play(); err != nil {
				check(w, err)
				return
			}
			screen.showToggledCast(castAction, "Playing", "Pause")
		default:
			// IDLE: playback ended while the UI still showed a session.
			dropDeadChromecastSession(screen, client)
		}
		return
	}

	// Branch based on device type - MUST be first, before any DLNA-specific logic
	var startupCtx context.Context
	var mediaPath string
	for {
		if done := screen.torrentCancellationDone(); done != nil {
			select {
			case <-done:
			case <-claimCtx.Done():
				return
			}
		}
		if claimCtx.Err() != nil {
			return
		}
		mediaPath = ""
		if screen.mediafile != nil && !screen.ExternalMediaURL.Checked {
			mediaPath = screen.mediafile.Path()
		}
		var starting bool
		startupCtx, finishStartup, starting = screen.beginPlaybackStartupContext(claimCtx, mediaPath)
		if starting {
			break
		}
		// Cancellation may have been queued between waiting and registration.
		if screen.torrentCancellationDone() == nil {
			finishStartup = func() {}
			return
		}
	}
	if startupCtx.Err() != nil {
		return
	}
	seekRestart := screen.seekWanted(seek)
	if seekRestart {
		screen.dlnaSeekRestart.Store(false)
	} else {
		screen.endSeeks()
	}
	setPlayPauseView("", screen)
	deviceType := func() string {
		if restart != nil {
			return restart.device.deviceType
		}
		return screen.selectedDeviceType
	}
	castDevice := deviceType() == devices.DeviceTypeChromecast || deviceType() == devices.DeviceTypeAirPlay
	if err := prepareMobileSubtitles(screen, startupCtx, castDevice); err != nil {
		if !errors.Is(err, context.Canceled) {
			check(w, err)
		}
		startAfreshPlayButton(screen)
		return
	}
	streamCtx, detachStream := playbackStreamContext(startupCtx)
	defer detachStream()
	// Read again: another device may be selected while subtitles are extracted.
	if deviceType() == devices.DeviceTypeChromecast {
		actionID := screen.nextChromecastActionID()
		chromecastPlayAction(screen, actionID, startupCtx, replace)
		return
	}
	if deviceType() == devices.DeviceTypeAirPlay {
		airplayMobilePlay(screen, startupCtx)
		return
	}

	// One snapshot: another device may be selected while media is prepared.
	target := selectedPlaybackTarget(screen)
	if restart != nil {
		target = *restart
	}

	// DLNA pause/resume handling for new playback sessions
	// (active sessions are handled above before device type check)
	if currentState == "Paused" {
		err := screen.tvdata.SendtoTV("Play")
		check(w, err)
		return
	}
	// With this check we're covering the edge case
	// where we're able to click 'Play' while a media
	// is looping repeatedly and throws an error that
	// it's not supported by our media renderer.
	// Without this check we'd end up spinning more
	// webservers while keeping the old ones open.
	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}

	if screen.mediafile == nil && screen.MediaText.Text == "" {
		check(w, errors.New(lang.L("please select a media file or enter a media URL")))
		startAfreshPlayButton(screen)
		return
	}

	if target.controlURL == "" {
		check(w, errors.New(lang.L("please select a device")))
		startAfreshPlayButton(screen)
		return
	}

	whereToListen, releaseListen, err := soapcalls.ReservePinnedListenAddress(target.pinnedIP)
	check(w, err)
	if err != nil {
		startAfreshPlayButton(screen)
		return
	}
	defer releaseListen()

	// What this cast plays: another file can be picked for later while it loads.
	mediaURI, mediaName := screen.mediafile, screen.MediaText.Text
	var artwork *metadata.ArtworkAsset
	var mediaType string

	callbackPath, err := utils.RandomString()
	if err != nil {
		startAfreshPlayButton(screen)
		return
	}

	if mediaURI != nil {
		// http.ServeContent needs an io.ReadSeeker for range requests. We try
		// storage.ReaderSeeker first (a real seekable handle, no copy) and fall
		// back to a temp file copy when the platform can't provide one. See
		// seekableMediaForCasting.
		mediaType, err = mobileMediaMIMEContext(startupCtx, mediaURI)
		if startupCtx.Err() != nil {
			return
		}
		check(w, err)
		if err != nil {
			startAfreshPlayButton(screen)
			return
		}

		// Set casting media type
		screen.SetMediaType(mediaType)

		// Images: read to byte buffer (small, no seeking needed)
		if strings.Contains(mediaType, "image") {
			mediaReader, err := storage.Reader(mediaURI)
			if err != nil {
				check(w, err)
				startAfreshPlayButton(screen)
				return
			}
			readerToBytes, err := io.ReadAll(mediaReader)
			mediaReader.Close()
			if err != nil {
				startAfreshPlayButton(screen)
				return
			}
			mediaFile = readerToBytes
		} else {
			// Video/Audio: serve a seekable reader directly when possible,
			// falling back to a temp file copy otherwise.
			mediaFile, err = seekableMediaForCasting(screen)
			if err != nil {
				check(w, err)
				startAfreshPlayButton(screen)
				return
			}
			source = newMobileCastSource(screen, mediaFile)
			if !screen.ExternalMediaURL.Checked && !torrentMediaSelected(screen) {
				artwork = screen.resolveCurrentMobileGUIArtwork(mediaURI, mediaType, mediaFile)
			}
		}
	}

	if screen.ExternalMediaURL.Checked {
		artwork = screen.resolveCurrentRadioArtwork(startupCtx, mediaName)
		mediaURL, inferredMediaType, err := utils.StreamURLWithMime(streamCtx, mediaName)
		if startupCtx.Err() != nil {
			if mediaURL != nil {
				_ = mediaURL.Close()
			}
			return
		}
		check(screen.Current, screen.radioStartError(mediaName, err))
		if err != nil {
			startAfreshPlayButton(screen)
			return
		}

		mediaType = screen.radioMediaType(mediaName, inferredMediaType, screen.Transcode)

		mediaFile = mediaURL
		if _, radioSelected := screen.radioStationForURL(mediaName); radioSelected {
			_ = mediaURL.Close()
			mediaFile = httphandlers.RemoteMediaURL{URL: mediaName, OnTitle: screen.radioRelayTitles(mediaName), Country: screen.radioCountry(mediaName)}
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

	// A chosen audio track is transcoded through FFmpeg.
	audioMedia, _ := screen.audioTrackMedia()
	audioTrack, transcodeEnabled := screen.audioCast(audioMedia, mediaTranscodeEnabled(screen, mediaType))
	storedResume := screen.prepareResumeSession(mediaURI, mediaType)
	ffmpegSeek, directResumeSeek := computeResumeStart(0, storedResume, transcodeEnabled)
	if seekRestart {
		ffmpegSeek, directResumeSeek = seek.seconds, 0
		audioTrack, transcodeEnabled = seek.audioTrack, true
	}

	// Non-transcoded local media is served with HTTP range support (see
	// seekableMediaForCasting), so advertise it as seekable and let the renderer
	// seek via its own controls. External URLs and live transcoded streams lack
	// renderer-side range support.
	isSeek := !transcodeEnabled && !screen.ExternalMediaURL.Checked
	mediaDuration := 0.0
	if transcodeEnabled {
		switch media := mediaFile.(type) {
		case string:
			mediaDuration, _ = utils.DurationForMediaSecondsContext(startupCtx, screen.ffmpegPath, media)
		case httphandlers.MediaReaderSeeker:
			if reader, openErr := media(); openErr == nil {
				mediaDuration, _ = utils.DurationForMediaReaderSeconds(startupCtx, screen.ffmpegPath, reader)
				_ = reader.Close()
			}
		}
	}
	if startupCtx.Err() != nil {
		return
	}
	screen.mediaDuration = mediaDuration
	screen.ffmpegSeek.Store(int64(ffmpegSeek))
	ffmpegSubsPath := ""
	if screen.subsfile != nil {
		if transcodeEnabled {
			ffmpegSubsPath, err = copySubsToTempFile(screen)
			check(screen.Current, err)
			if err != nil {
				startAfreshPlayButton(screen)
				return
			}
		} else {
			subsFile, err = storage.Reader(screen.subsfile)
			check(screen.Current, err)
			if err != nil {
				startAfreshPlayButton(screen)
				return
			}
		}
	}

	screen.dlnaCastDevice = target.device
	screen.tvdata = &soapcalls.TVPayload{
		ControlURL:                  target.controlURL,
		EventURL:                    target.eventURL,
		RenderingControlURL:         target.renderingControlURL,
		ConnectionManagerURL:        target.connectionManagerURL,
		PinnedIP:                    target.pinnedIP,
		MediaURL:                    utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(mediaName),
		SubtitlesURL:                utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(screen.SubsText.Text),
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
		FFmpegSubsPath:              ffmpegSubsPath,
		TorrentSource:               mobileTorrentSubtitleSource(screen),
		FFmpegAudioTrack:            audioTrack,
	}
	if directURL := screen.radioDirectHLSURL(mediaName, mediaType, transcodeEnabled); directURL != "" {
		screen.tvdata.MediaURL = directURL
	}
	screen.tvdata.SetContext(streamCtx)
	switch {
	case source == nil:
	case !transcodeEnabled, screen.ExternalMediaURL.Checked:
		source = nil // never restarts to seek
	default:
		source.artwork = artwork
	}
	if !launchDLNACast(screen, startupCtx, target, whereToListen, mediaName, mediaFile, subsFile, artwork) {
		return
	}
	screen.castSource = source
	screen.reportRadioPlayback(mediaName)
	screen.applyInitialDLNAResume(screen.tvdata, directResumeSeek)
}

// launchDLNACast serves screen.tvdata and plays it on target.
func launchDLNACast(screen *FyneScreen, startupCtx context.Context, target playbackTarget, whereToListen, mediaName string, mediaFile, subsFile any, artworkAsset *metadata.ArtworkAsset) bool {
	showDLNATranscodeTimeline(screen, screen.tvdata)

	screen.httpserver = httphandlers.NewServer(whereToListen)
	registerGUIArtwork(screen.httpserver, artworkAsset)
	screen.tvdata.Metadata = screen.radioMediaMetadata(mediaName, "", whereToListen, artworkAsset)
	serverStarted := make(chan error)

	// We pass the tvdata here as we need the callback handlers to be able to react
	// to the different media renderer states.
	go func() {
		screen.httpserver.StartServer(serverStarted, mediaFile, subsFile, screen.tvdata, screen)
	}()
	// Wait for the HTTP server to properly initialize.
	err := <-serverStarted
	if startupCtx.Err() != nil {
		return false
	}
	check(screen.Current, err)
	if err != nil {
		stopAction(screen)
		return false
	}

	err = screen.tvdata.SendtoTV("Play1")
	if startupCtx.Err() != nil {
		return false
	}
	check(screen.Current, err)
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
		return false
	}
	screen.setActiveDevice(target.device)
	if strings.HasPrefix(screen.tvdata.MediaType, "image/") {
		screen.updateScreenState("Playing")
		setPlayPauseView("Pause", screen)
	} else {
		screen.waitForDLNAPlayback(screen.tvdata)
	}
	return true
}

func clearmediaAction(screen *FyneScreen) {
	if torrentMediaSelected(screen) {
		cancelTorrent(screen)
	}
	screen.tracks.clearExtracted(screen)
	screen.mediafile = nil
	screen.MediaText.SetText("")
	clearsubsAction(screen)
	screen.setCurrentArtwork(nil)
}

func clearsubsAction(screen *FyneScreen) {
	screen.subsfile = nil
	screen.SubsText.SetText("")
	removeTempFile(&screen.tempSubsFile)
	screen.tracks.refreshSummary(screen)
}

func isImageMediaType(mediaType string) bool {
	return strings.Contains(strings.ToLower(mediaType), "image")
}

func isAudioMediaType(mediaType string) bool {
	return strings.HasPrefix(strings.ToLower(mediaType), "audio/")
}

// mediaTranscodeEnabled reports whether the Transcode option applies to the
// selected media. Images are never transcoded; the checkbox is unchecked so
// the user can see the option was ignored.
func mediaTranscodeEnabled(screen *FyneScreen, mediaType string) bool {
	if !screen.Transcode {
		return false
	}

	if isImageMediaType(mediaType) {
		disableTranscodeForImage(screen)
		return false
	}

	return true
}

func disableTranscodeForImage(screen *FyneScreen) {
	screen.Transcode = false
	fyne.Do(func() {
		if screen.TranscodeCheckBox != nil && screen.TranscodeCheckBox.Checked {
			screen.TranscodeCheckBox.SetChecked(false)
		}
	})
}

func copySubsToTempFile(screen *FyneScreen) (string, error) {
	ctx := screen.playbackStartupContext()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	removeTempFile(&screen.tempSubsFile)

	subsReader, err := storage.Reader(screen.subsfile)
	if err != nil {
		return "", err
	}
	defer subsReader.Close()
	stopClosing := context.AfterFunc(ctx, func() { _ = subsReader.Close() })
	defer stopClosing()
	return writeSubsTempFile(screen, ctx, subsReader, filepath.Ext(screen.SubsText.Text))
}

// writeSubsTempFile gives FFmpeg a path to read subtitles from, replacing the
// previous one.
func writeSubsTempFile(screen *FyneScreen, ctx context.Context, subs io.Reader, ext string) (string, error) {
	removeTempFile(&screen.tempSubsFile)
	if ext == "" {
		ext = ".srt"
	}

	tempFile, err := createMobileCacheTemp("go2tv-sub-*" + ext)
	if err != nil {
		return "", fmt.Errorf("temp subtitle create: %w", err)
	}

	if _, err := io.Copy(tempFile, subs); err != nil {
		tempFile.Close()
		os.Remove(tempFile.Name())
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("temp subtitle copy: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		os.Remove(tempFile.Name())
		return "", fmt.Errorf("temp subtitle close: %w", err)
	}
	if err := ctx.Err(); err != nil {
		os.Remove(tempFile.Name())
		return "", err
	}

	screen.tempSubsFile = tempFile.Name()
	return screen.tempSubsFile, nil
}

func mobileTranscodeOptions(screen *FyneScreen) (*utils.TranscodeOptions, error) {
	subsPath := ""
	if screen.subsfile != nil && screen.castBurnSubtitles {
		var err error
		subsPath, err = copySubsToTempFile(screen)
		if err != nil {
			return nil, err
		}
	}

	opts := &utils.TranscodeOptions{
		FFmpegPath:   screen.ffmpegPath,
		SubsPath:     subsPath,
		SubtitleSize: utils.SubtitleSizeMedium,
		LogOutput:    screen.Debug,
		AudioTrack:   screen.castAudio(),
	}
	if screen.castBurnSubtitles {
		opts.TorrentSource = mobileTorrentSubtitleSource(screen)
	}
	return opts, nil
}

// startChromecastMediaServer (re)starts the local HTTP server that serves the
// media to the Chromecast. mediaName is the media's own name, escaped here for
// the URL. It returns the served media URL together with a context that is
// cancelled once the server stops.
func startChromecastMediaServer(screen *FyneScreen, deviceAddr, mediaName string, tcOpts *utils.TranscodeOptions, media any, artworkAsset *metadata.ArtworkAsset) (string, context.Context, error) {
	whereToListen, releaseListen, err := utils.ReserveListenAddress(deviceAddr)
	if err != nil {
		return "", nil, err
	}
	defer releaseListen()

	// The handler is keyed on the path as the request will present it, which Go
	// has already unescaped by the time we look it up. Registering the escaped
	// form instead makes every name containing a space - most music files -
	// unreachable, and the device gets a 404 instead of the media. Parsing back
	// what we hand out is what keeps the two in step, as the DLNA path does.
	mediaURL := utils.ListenBaseURL(whereToListen) + "/" + utils.ConvertFilename(mediaName)
	parsedMediaURL, err := url.Parse(mediaURL)
	if err != nil {
		return "", nil, fmt.Errorf("chromecast media url: %w", err)
	}

	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}

	screen.httpserver = httphandlers.NewServer(whereToListen)
	registerGUIArtwork(screen.httpserver, artworkAsset)
	serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
	screen.serverStopCTX = serverStoppedCTX
	screen.cancelServerStop = serverCTXStop

	screen.httpserver.AddHandler(parsedMediaURL.Path, nil, tcOpts, media)

	serverStarted := make(chan error)
	go func() {
		screen.httpserver.StartServing(serverStarted)
		serverCTXStop()
	}()

	if err := <-serverStarted; err != nil {
		return "", nil, err
	}

	return mediaURL, serverStoppedCTX, nil
}

func startChromecastSubtitleServer(screen *FyneScreen) (string, context.Context, error) {
	whereToListen, releaseListen, err := utils.ReserveListenAddress(screen.selectedDevice.addr)
	if err != nil {
		return "", nil, err
	}
	defer releaseListen()

	if screen.httpserver != nil {
		screen.httpserver.StopServer()
	}

	screen.httpserver = httphandlers.NewServer(whereToListen)
	registerGUIArtwork(screen.httpserver, screen.getCurrentArtwork())
	serverStoppedCTX, serverCTXStop := context.WithCancel(context.Background())
	screen.serverStopCTX = serverStoppedCTX
	screen.cancelServerStop = serverCTXStop

	serverStarted := make(chan error)
	go func() {
		screen.httpserver.StartServing(serverStarted)
		serverCTXStop()
	}()

	if err := <-serverStarted; err != nil {
		return "", nil, err
	}

	return whereToListen, serverStoppedCTX, nil
}

func hasChromecastMobileSubtitles(screen *FyneScreen) bool {
	if screen.subsfile == nil {
		return false
	}

	return chromecastSubtitleExt(filepath.Ext(screen.SubsText.Text))
}

// chromecastSubtitleExt reports a format that converts to WebVTT.
func chromecastSubtitleExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".srt", ".vtt", ".ass", ".ssa":
		return true
	default:
		return false
	}
}

func removeTempFile(path *string) {
	if *path == "" {
		return
	}

	os.Remove(*path)
	*path = ""
}

func stopAction(screen *FyneScreen) {
	screen.endSeeks()
	screen.cancelMobilePlayback()
	if screen.stopPlaybackStartup() {
		screen.syncTranscodeAfterCast()
		return
	}
	stopActionInternal(screen, false)
	screen.syncTranscodeAfterCast()
}

func stopActionInternal(screen *FyneScreen, wait bool) {
	preserveSeek := screen.dlnaSeekRestart.Load()
	screen.persistDisplayedResumeProgress(true)
	screen.clearResumeSession()
	screen.nextChromecastActionID()
	chromecastClient := screen.chromecastClientForStop()
	// Ownership is checked against the active device: take it before clearing.
	airplayStop := airplayTeardownFunc(screen)
	screen.clearActiveDevice()

	screen.updateScreenState("Stopped")
	setPlayPauseView("Play", screen)

	// Clear casting media type immediately
	screen.SetMediaType("")

	// Clean up temp files. A seek restart serves the same media copy again.
	if !preserveSeek {
		removeTempFile(&screen.tempMediaFile)
	}
	removeTempFile(&screen.tempSubsFile)

	// Keep the timeline on screen during a transcoded seek restart;
	// showDLNATranscodeTimeline repositions it once playback resumes.
	if !preserveSeek {
		fyne.Do(func() {
			screen.SlideBar.SetValue(0)
			screen.CurrentPos.Set("00:00:00")
			screen.EndPos.Set("00:00:00")
		})
		screen.dlnaSeekRestart.Store(false)
		screen.ffmpegSeek.Store(0)
		screen.mediaDuration = 0
	}

	if airplayStop != nil {
		if wait {
			airplayStop()
		} else {
			go airplayStop()
		}
	}

	// Handle Chromecast stop
	if chromecastClient != nil {
		client := chromecastClient
		server := screen.httpserver
		client.Log().Debug("stopping Chromecast session", "Method", "StopAction")

		if screen.cancelServerStop != nil {
			screen.cancelServerStop()
			screen.cancelServerStop = nil
		}
		screen.serverStopCTX = nil
		screen.dropChromecastClient(client)
		screen.httpserver = nil

		teardown := func() {
			if client.IsConnected() {
				_ = client.Stop()
			}
			_ = client.Close(false)
			if server != nil {
				server.StopServer()
			}
		}
		if wait {
			teardown()
		} else {
			go teardown()
		}
		return
	}

	// Handle DLNA stop
	if screen.tvdata == nil || screen.tvdata.ControlURL == "" {
		return
	}

	// Capture references before clearing.
	tvdata := screen.tvdata
	server := screen.httpserver
	screen.tvdata = nil
	screen.httpserver = nil
	teardown := func() {
		if tvdata != nil && tvdata.ControlURL != "" {
			tvdata.SetContext(context.Background())
			_ = tvdata.SendtoTV("Stop")
		}
		if server != nil {
			server.StopServer()
		}
	}

	if wait {
		teardown()
		return
	}

	go teardown()
}

func volumeAction(screen *FyneScreen, up bool) {
	w := screen.Current
	selectedDevice := screen.selectedDevice
	if screen.airplayVolumeTarget() {
		go func() {
			if airplayDeferVolume(screen, airplayVolumeDelta(up)) {
				return
			}
			if _, err := airplayAdjustVolume(screen, airplayVolumeDelta(up)); err != nil {
				airplayControlFailed(screen, err, "could not send volume action")
			}
		}()
		return
	}
	var payload *soapcalls.TVPayload
	if screen.renderingControlURL != "" {
		payload = renderingPayload(screen)
	}
	go func() {
		// Handle Chromecast volume
		if selectedDevice.deviceType == devices.DeviceTypeChromecast {
			client, cleanup, err := selectedMobileChromecastControlClient(screen, selectedDevice)
			if err != nil {
				check(w, errors.New(lang.L("chromecast not connected")))
				return
			}
			defer cleanup()

			status, err := client.GetStatus()
			if err != nil {
				check(w, errors.New(lang.L("could not get the volume levels")))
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
				check(w, errors.New(lang.L("could not send volume action")))
			}
			return
		}

		// Handle DLNA volume
		if payload == nil {
			check(w, errors.New(lang.L("please select a device")))
			return
		}

		currentVolume, err := payload.GetVolumeSoapCall()
		if err != nil {
			check(w, errors.New(lang.L("could not get the volume levels")))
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
			check(w, errors.New(lang.L("could not send volume action")))
		}
	}()
}

// seekableMediaForCasting returns a value for the HTTP server's media handler.
// When the platform can provide a real seekable handle (e.g. an Android
// content:// file descriptor via storage.ReaderSeeker), it returns a factory
// that opens a fresh seekable reader per request, so http.ServeContent can
// satisfy range requests without copying the file. Otherwise it falls back to
// copying the media to a temp file (recorded in screen.tempMediaFile for
// cleanup in stopAction) and returns that path.
func seekableMediaForCasting(screen *FyneScreen) (any, error) {
	ctx := screen.playbackStartupContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	uri := screen.mediafile
	if uri != nil {
		if _, ok := mediasource.Lookup(uri.Path()); ok {
			return uri.Path(), nil
		}
	}

	// Fast path: a real seekable handle is available. Probe once, then open a
	// fresh reader per request (each HTTP request needs its own read offset).
	if rs, err := storage.ReaderSeeker(uri); err == nil {
		rs.Close()
		return httphandlers.MediaReaderSeeker(func() (io.ReadSeekCloser, error) {
			return storage.ReaderSeeker(uri)
		}), nil
	} else if !errors.Is(err, repository.ErrOperationNotSupported) {
		return nil, err
	}

	// Fallback: copy to a temp file we can serve as a seekable os.File.
	mediaReader, err := storage.Reader(uri)
	if err != nil {
		return nil, err
	}
	defer mediaReader.Close()
	stopClosing := context.AfterFunc(ctx, func() { _ = mediaReader.Close() })
	defer stopClosing()

	ext := filepath.Ext(screen.MediaText.Text)
	tempFile, err := createMobileCacheTemp("go2tv-*" + ext)
	if err != nil {
		return nil, fmt.Errorf("temp file create: %w", err)
	}

	if _, err := io.Copy(tempFile, mediaReader); err != nil {
		tempFile.Close()
		os.Remove(tempFile.Name())
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("temp file copy: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		os.Remove(tempFile.Name())
		return nil, fmt.Errorf("temp file close: %w", err)
	}
	if err := ctx.Err(); err != nil {
		os.Remove(tempFile.Name())
		return nil, err
	}

	removeTempFile(&screen.tempMediaFile) // of a restarted cast
	screen.tempMediaFile = tempFile.Name()
	return screen.tempMediaFile, nil
}

// dropDeadChromecastSession tears down a Chromecast session whose device is
// unreachable or idle: same cleanup as the status watcher's dead-connection
// path, for when the user action discovers it first.
func dropDeadChromecastSession(screen *FyneScreen, client *castprotocol.CastClient) {
	screen.dropChromecastClient(client)
	go client.Close(false)

	if screen.httpserver != nil {
		server := screen.httpserver
		screen.httpserver = nil
		go server.StopServer()
	}
	if screen.cancelServerStop != nil {
		screen.cancelServerStop()
		screen.cancelServerStop = nil
	}
	startAfreshPlayButton(screen)
}

// finishChromecastMedia hands finished media to loop; without it, the
// session ends and its media server is freed.
func finishChromecastMedia(screen *FyneScreen) {
	screen.Fini()
	if screen.Medialoop {
		return
	}
	screen.releaseChromecastServer()
	startAfreshPlayButton(screen)
}

func startAfreshPlayButton(screen *FyneScreen) {
	screen.persistDisplayedResumeProgress(true)
	screen.clearResumeSession()
	screen.nextChromecastActionID()
	screen.dlnaSeekRestart.Store(false) // a failed restart is over

	screen.cancelPlayTimer()

	screen.clearActiveDevice()
	// A start that failed or was cancelled (e.g. AirPlay pairing) already
	// set the media type; an image type would keep Play stuck on "Image Casting".
	screen.SetMediaType("")
	screen.updateScreenState("Stopped")
	setPlayPauseView("Play", screen)

	fyne.Do(func() {
		screen.SlideBar.SetValue(0)
		screen.CurrentPos.Set("00:00:00")
		screen.EndPos.Set("00:00:00")
	})
	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.syncTranscodeAfterCast()
}

// airplayVolumeTarget reports that the volume buttons drive the AirPlay
// cast: an AirPlay device is selected, or one plays and the selection offers
// no other target. Called on the UI thread.
func (s *FyneScreen) airplayVolumeTarget() bool {
	switch {
	case s.selectedDeviceType == devices.DeviceTypeAirPlay:
		return true
	case s.selectedDeviceType == devices.DeviceTypeChromecast, s.renderingControlURL != "":
		return false
	}
	return s.getActiveDevice().deviceType == devices.DeviceTypeAirPlay
}

// airplayMuteAction mutes or unmutes the AirPlay cast; while one starts,
// its item applies the choice. Call it off the UI thread.
func airplayMuteAction(screen *FyneScreen, muted bool) {
	if airplayDeferMute(screen, muted) {
		return
	}
	if err := airplaySetMuted(screen, muted); err != nil {
		airplayControlFailed(screen, err, "could not send mute action")
		return
	}
	airplayShowMuted(screen, muted)
}

// airplayControlFailed reports a failed AirPlay volume call; fallback is the
// lang key shown for a command sent without a cast. An unsupported receiver
// also loses its volume controls (airplayNoteVolumeErr).
func airplayControlFailed(screen *FyneScreen, err error, fallback string) {
	if errors.Is(err, errAirPlayNoSession) {
		err = errors.New(lang.L(fallback))
	}
	check(screen.Current, airplayUserError(err))
}

// airplayMobilePlay casts the selection to the selected AirPlay receiver. It
// returns once the item plays or failed; ctx is the startup context.
func airplayMobilePlay(screen *FyneScreen, ctx context.Context) {
	actionID := screen.nextChromecastActionID()
	defer airplayBeginStartup(screen, actionID)()
	device := screen.selectedDevice
	if screen.mediafile == nil && screen.MediaText.Text == "" {
		check(screen.Current, errors.New(lang.L("please select a media file or enter a media URL")))
		startAfreshPlayButton(screen)
		return
	}
	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.captureChromecastSubtitleSettings()
	var in airplayPlayInput
	var err error
	if screen.ExternalMediaURL.Checked {
		in, err = airplayMobileURLInput(ctx, screen)
	} else {
		in, err = airplayMobileFileInput(ctx, screen)
	}
	if ctx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return
	}
	if err != nil {
		check(screen.Current, err)
		startAfreshPlayButton(screen)
		return
	}
	airplayPlayAction(screen, actionID, device, ctx, in)
}

// airplayMobileFileInput is the AirPlay item of a picked file or torrent.
// Seekable content:// media are read through Open, never copied.
func airplayMobileFileInput(ctx context.Context, screen *FyneScreen) (airplayPlayInput, error) {
	mediaURI := screen.mediafile // another file can be picked for later meanwhile
	mediaType, err := mobileMediaMIMEContext(ctx, mediaURI)
	if err != nil {
		return airplayPlayInput{}, err
	}
	screen.SetMediaType(mediaType)
	image := isImageMediaType(mediaType)
	if image && utils.CheckFFmpegContext(ctx, screen.ffmpegPath) != nil {
		// Fail before connecting: no accept prompt for a cast that cannot run.
		return airplayPlayInput{}, airplayUserError(airplaymedia.ErrImageNeedsFFmpeg)
	}
	media, err := seekableMediaForCasting(screen)
	if err != nil {
		return airplayPlayInput{}, err
	}
	torrent := torrentMediaSelected(screen)
	if !torrent {
		screen.resolveCurrentMobileGUIArtwork(mediaURI, mediaType, media)
	}
	audioMedia, _ := screen.audioTrackMedia()
	audioTrack, transcode := screen.airplayAudioCast(audioMedia, mediaTranscodeEnabled(screen, mediaType) && !isAudioMediaType(mediaType))
	start := computeChromecastResumeStart(0, screen.prepareResumeSession(mediaURI, mediaType))
	in := airplayPlayInput{
		MediaType:  mediaType,
		Image:      image,
		Burn:       screen.castBurnSubtitles,
		Transcode:  transcode,
		AudioTrack: audioTrack,
		Start:      time.Duration(start) * time.Second,
	}
	switch source := media.(type) {
	case string:
		in.MediaPath = source
	case httphandlers.MediaReaderSeeker:
		in.MediaPath, in.Open = mediaURI.Name(), source
	}
	switch {
	case screen.subsfile != nil:
		// Picked subtitles are content:// too; FFmpeg needs a path.
		if in.SubtitlePath, err = copySubsToTempFile(screen); err != nil {
			return airplayPlayInput{}, err
		}
	case torrent && mobileAutomaticSubtitles(screen):
		in.AutoSubtitles = true
	}
	return in, nil
}

// airplayMobileURLInput is the AirPlay item of a typed URL or radio station.
// Stations and endless streams are live: no seek, and the receiver's
// duration is ignored.
func airplayMobileURLInput(ctx context.Context, screen *FyneScreen) (airplayPlayInput, error) {
	mediaURL := strings.TrimSpace(screen.MediaText.Text)
	screen.clearCastAudio()
	screen.clearResumeSession()
	screen.resolveCurrentRadioArtwork(ctx, mediaURL)
	body, inferred, err := utils.StreamURLWithMime(ctx, mediaURL)
	if body != nil {
		_ = body.Close()
	}
	if err != nil {
		return airplayPlayInput{}, screen.radioStartError(mediaURL, err)
	}
	mediaType := screen.radioMediaType(mediaURL, inferred, screen.Transcode)
	screen.SetMediaType(mediaType)
	_, radio := screen.radioStationForURL(mediaURL)
	in := airplayPlayInput{
		MediaURL:  mediaURL,
		MediaType: mediaType,
		External:  true,
		Radio:     radio,
		Image:     isImageMediaType(mediaType),
		Transcode: mediaTranscodeEnabled(screen, mediaType),
	}
	if radio {
		in.OnTitle = airplayRadioTitles(screen, mediaURL, mediaType)
		in.Country = screen.radioCountry(mediaURL)
		return in, nil
	}
	// A pasted Icecast URL is live too: no seek, no bogus duration.
	in.Live = utils.IsEndlessStream(ctx, mediaURL, mediaType)
	if screen.subsfile != nil {
		if in.SubtitlePath, err = copySubsToTempFile(screen); err != nil {
			return airplayPlayInput{}, err
		}
		in.Burn = screen.castBurnSubtitles
	}
	return in, nil
}

// chromecastPlayAction handles playback on Chromecast devices.
// Supports both local files (via internal HTTP server) and external URLs (direct).
func chromecastPlayAction(screen *FyneScreen, actionID uint64, startupCtx context.Context, replace bool) {
	streamCtx, detachStream := playbackStreamContext(startupCtx)
	defer detachStream()
	if startupCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
		return
	}

	w := screen.Current
	sessionDevice := screen.selectedDevice

	// Handle pause/resume if already playing - query Chromecast status directly
	if client := screen.installedChromecastClient(); client != nil && client.IsConnected() && !replace {
		status, err := client.GetStatus()
		if err == nil {
			switch status.PlayerState {
			case "PLAYING":
				if err := client.Pause(); err != nil {
					check(w, err)
					return
				}
				screen.updateScreenState("Paused")
				setPlayPauseView("Play", screen)
				return
			case "PAUSED":
				if err := client.Play(); err != nil {
					check(w, err)
					startAfreshPlayButton(screen)
					return
				}
				screen.updateScreenState("Playing")
				setPlayPauseView("Pause", screen)
				return
			}
		}
	}
	var artworkAsset *metadata.ArtworkAsset

	// Validate media file or URL
	if screen.mediafile == nil && screen.MediaText.Text == "" {
		check(w, errors.New(lang.L("please select a media file or enter a media URL")))
		startAfreshPlayButton(screen)
		return
	}
	loaded := false
	if replace {
		defer func() {
			if !loaded && startupCtx.Err() == nil {
				screen.endReplacedChromecastSession(sessionDevice)
			}
		}()
	}
	screen.setActiveDevice(sessionDevice)

	// Reuse existing client if connected, otherwise create new one
	client := screen.installedChromecastClient()
	if client == nil || !client.IsConnected() || !chromecastClientOwnsDevice(client, sessionDevice) {
		var err error
		client, err = connectChromecastForAction(screen, actionID, sessionDevice)
		if err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			check(w, err)
			startAfreshPlayButton(screen)
			return
		}
		if !screen.installChromecastClientForAction(actionID, client) {
			_ = client.Close(false)
			return
		}
	}

	var mediaURL string
	var mediaType string
	var transcode bool
	// URL and live sources never carry an audio choice.
	screen.clearCastAudio()
	var playbackStart, ffmpegSeek int
	var hlsURL string
	var seekSource *mobileCastSource
	stopHLS := func() {}
	defer func() {
		// A cast that never loaded must not leave its encoder running.
		if !loaded {
			stopHLS()
		}
	}()
	var serverStoppedCTX context.Context
	subtitleHost := ""
	screen.clearResumeSession()
	screen.ffmpegSeek.Store(0)
	screen.mediaDuration = 0
	screen.captureChromecastSubtitleSettings()
	// What this cast plays: another file can be picked for later while it loads.
	mediaURI, mediaName, external := screen.mediafile, screen.MediaText.Text, screen.ExternalMediaURL.Checked
	mediaTitle := chromecastMediaTitle(screen, "")

	if external {
		artworkAsset = screen.resolveCurrentRadioArtwork(startupCtx, mediaName)
		mediaURL = mediaName

		mediaURLinfo, inferredMediaType, err := utils.StreamURLWithMime(streamCtx, mediaURL)
		if startupCtx.Err() != nil {
			if mediaURLinfo != nil {
				_ = mediaURLinfo.Close()
			}
			return
		}
		if err != nil {
			check(w, screen.radioStartError(mediaURL, err))
			startAfreshPlayButton(screen)
			return
		}
		mediaType = screen.radioMediaType(mediaURL, inferredMediaType, screen.Transcode)
		mediaURLinfo.Close()

		wasTranscode := screen.Transcode
		transcode = playback.ChromecastExternalURLPolicy(mediaURL, mediaType, mediaTranscodeEnabled(screen, mediaType), "").Transcode
		if wasTranscode && !transcode {
			screen.Transcode = false
			fyne.Do(func() {
				if screen.TranscodeCheckBox != nil && screen.TranscodeCheckBox.Checked {
					screen.TranscodeCheckBox.SetChecked(false)
				}
			})
		}

		screen.SetMediaType(mediaType)

		if screen.selectedDevice.isAudioOnly && (strings.Contains(mediaType, "video") || strings.Contains(mediaType, "image")) {
			check(w, errors.New(lang.L("Video/Image file not supported by audio-only device")))
			startAfreshPlayButton(screen)
			return
		}

		if transcode {
			tcOpts, err := mobileTranscodeOptions(screen)
			if err != nil {
				check(w, err)
				startAfreshPlayButton(screen)
				return
			}
			tcOpts.AudioOnly = strings.HasPrefix(mediaType, "audio/")
			var input any
			var stream io.ReadCloser
			if tcOpts.AudioOnly {
				input = httphandlers.RemoteMediaURL{URL: mediaURL, OnTitle: screen.radioRelayTitles(mediaURL), Country: screen.radioCountry(mediaURL)}
			} else {
				stream, err = utils.StreamURL(streamCtx, mediaURL)
				if err != nil {
					check(w, err)
					startAfreshPlayButton(screen)
					return
				}
				input = stream
			}
			servedURL, serverCTX, err := startChromecastMediaServer(screen, sessionDevice.addr, mediaURL, tcOpts, input, artworkAsset)
			if err != nil {
				if stream != nil {
					_ = stream.Close()
				}
				check(w, err)
				startAfreshPlayButton(screen)
				return
			}
			serverStoppedCTX = serverCTX
			mediaURL = servedURL
			mediaType = "video/mp4"
			if tcOpts.AudioOnly {
				mediaType = utils.AudioTranscodeMediaType
			}
		} else {
			if hasChromecastMobileSubtitles(screen) || artworkAsset != nil {
				host, serverCTX, err := startChromecastSubtitleServer(screen)
				if err != nil {
					check(w, err)
					startAfreshPlayButton(screen)
					return
				}

				subtitleHost = host
				serverStoppedCTX = serverCTX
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

	} else {
		// LOCAL FILE: Serve via internal HTTP server.
		// http.ServeContent needs an io.ReadSeeker for range requests; we serve
		// a seekable reader directly when available and fall back to a temp file
		// copy otherwise (see seekableMediaForCasting).
		var err error
		mediaType, err = mobileMediaMIMEContext(startupCtx, mediaURI)
		if startupCtx.Err() != nil {
			return
		}
		if err != nil {
			check(w, err)
			startAfreshPlayButton(screen)
			return
		}

		audioMedia, _ := screen.audioTrackMedia()
		_, transcode = screen.audioCast(audioMedia, mediaTranscodeEnabled(screen, mediaType) && !isAudioMediaType(mediaType))
		storedResume := screen.prepareResumeSession(mediaURI, mediaType)
		resumeStart := computeChromecastResumeStart(0, storedResume)
		sourceType := mediaType
		if transcode {
			ffmpegSeek = resumeStart
			screen.ffmpegSeek.Store(int64(ffmpegSeek))
		} else {
			playbackStart = resumeStart
		}

		screen.SetMediaType(mediaType)

		if screen.selectedDevice.isAudioOnly && (strings.Contains(mediaType, "video") || strings.Contains(mediaType, "image")) {
			check(w, errors.New(lang.L("Video/Image file not supported by audio-only device")))
			startAfreshPlayButton(screen)
			return
		}

		// Serve a seekable reader directly when possible, falling back to a
		// temp file copy otherwise (cleaned up via screen.tempMediaFile).
		media, err := seekableMediaForCasting(screen)
		if err != nil {
			check(w, err)
			startAfreshPlayButton(screen)
			return
		}
		source := newMobileCastSource(screen, media)
		if !torrentMediaSelected(screen) {
			artworkAsset = screen.resolveCurrentMobileGUIArtwork(mediaURI, mediaType, media)
		}

		var tcOpts *utils.TranscodeOptions
		if transcode {
			tcOpts, err = mobileTranscodeOptions(screen)
			if err != nil {
				check(w, err)
				startAfreshPlayButton(screen)
				return
			}
			tcOpts.SeekSeconds = ffmpegSeek
			screen.mediaDuration = 0
			switch source := media.(type) {
			case string:
				if duration, err := utils.DurationForMediaSecondsContext(startupCtx, screen.ffmpegPath, source); err == nil {
					screen.mediaDuration = duration
				}
			case httphandlers.MediaReaderSeeker:
				if reader, openErr := source(); openErr == nil {
					screen.mediaDuration, _ = utils.DurationForMediaReaderSeconds(startupCtx, screen.ffmpegPath, reader)
					_ = reader.Close()
				}
			}
			mediaType = "video/mp4"
		}
		if startupCtx.Err() != nil {
			return
		}

		servedURL, serverCTX, err := startChromecastMediaServer(screen, sessionDevice.addr, mediaName, tcOpts, media, artworkAsset)
		if err != nil {
			check(w, err)
			startAfreshPlayButton(screen)
			return
		}

		serverStoppedCTX = serverCTX
		mediaURL = servedURL

		// Paths (torrents, cached copies) are seekable by FFmpeg; content
		// readers keep the progressive stream.
		hlsURL, stopHLS = startChromecastHLS(screen, screen.httpserver, media, sourceType, tcOpts, resumeStart)
		if hlsURL != "" {
			// The receiver seeks to the resume position itself.
			playbackStart = resumeStart
		} else if source != nil && tcOpts != nil {
			source.opts, source.artwork, seekSource = tcOpts, artworkAsset, source
		}
	}

	if subtitleHost == "" {
		if parsed, parseErr := url.Parse(mediaURL); parseErr == nil {
			subtitleHost = parsed.Host
		}
	}
	offset := 0
	if transcode && hlsURL == "" {
		offset = ffmpegSeek
	}
	subtitleURL, err := registerMobileChromecastSubtitles(screen, subtitleHost, offset, transcode)
	if startupCtx.Err() != nil {
		return
	}
	if err != nil {
		check(w, err)
		startAfreshPlayButton(screen)
		return
	}

	// Use LIVE stream type for URL streams (DMR shows LIVE badge, but buffer unchanged)
	live := external
	listenAddress := ""
	if parsedMediaURL, err := url.Parse(mediaURL); err == nil {
		listenAddress = parsedMediaURL.Host
	}
	torrentSubtitleURL := ""
	if mediaURI != nil {
		offset := 0
		if transcode && hlsURL == "" {
			offset = ffmpegSeek
		}
		torrentSubtitleURL = registerMobileTorrentSubtitles(screen, listenAddress, offset, transcode)
	}
	if startupCtx.Err() != nil {
		return
	}
	req := castprotocol.LoadRequest{
		MediaURL:           mediaURL,
		ContentType:        mediaType,
		Metadata:           screen.radioMediaMetadata(mediaName, cmp.Or(mediaTitle, mediaURL), chromecastRadioArtworkAddress(listenAddress, subtitleHost, artworkAsset), artworkAsset),
		StartTime:          playbackStart,
		Duration:           screen.mediaDuration,
		SubtitleURL:        subtitleURL,
		TorrentSubtitleURL: torrentSubtitleURL,
		Live:               live,
	}
	req = req.WithHLS(hlsURL)
	_, err = loadChromecastForAction(screen, actionID, sessionDevice, client, req)
	if err != nil {
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		check(w, fmt.Errorf("chromecast load: %w", err))
		startAfreshPlayButton(screen)
		return
	}
	loaded = true
	if !screen.isChromecastActionCurrent(actionID) {
		return
	}
	screen.castSource = seekSource
	screen.setActiveDevice(sessionDevice)
	if external {
		screen.reportRadioPlayback(mediaName)
	}
	screen.updateScreenState("Playing")
	setPlayPauseView("Pause", screen)
	go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
}

// chromecastTranscodedSeek restarts mobile transcoding at seekPos while
// retaining the existing Chromecast connection.
func chromecastTranscodedSeek(screen *FyneScreen, seekPos int) {
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return
	}

	actionID := screen.nextChromecastActionID()
	client := screen.activeChromecastPlaybackClient()
	if client == nil || !client.IsConnected() {
		releasePermit()
		return
	}

	sessionDevice := screen.getActiveDevice()
	if sessionDevice.addr == "" {
		sessionDevice = screen.selectedDevice
	}
	screen.ffmpegSeek.Store(int64(seekPos))
	// Shutdown joins the restart so it cannot publish a server afterwards.
	workCtx, finishWork, ok := screen.beginWork()
	if !ok {
		releasePermit()
		return
	}

	// Taken now: by the time it stops, a new cast may have published its own.
	oldServer := screen.httpserver
	go func() {
		defer releasePermit()
		defer finishWork()

		if oldServer != nil {
			oldServer.StopServer()
		}

		source, err := mobileSeekSource(screen, workCtx)
		if err != nil {
			check(screen.Current, err)
			return
		}
		tcOpts := transcodeOptionsAt(source.opts, seekPos)
		// Stop, a new cast or a newer seek took over: its server must stay.
		if workCtx.Err() != nil || !screen.isChromecastActionCurrent(actionID) {
			return
		}

		mediaURL, serverStoppedCTX, err := startChromecastMediaServer(
			screen,
			sessionDevice.addr,
			source.name,
			tcOpts,
			source.media,
			source.artwork,
		)
		if err != nil {
			check(screen.Current, err)
			return
		}

		listenAddress := ""
		if parsedMediaURL, parseErr := url.Parse(mediaURL); parseErr == nil {
			listenAddress = parsedMediaURL.Host
		}
		subtitleURL, err := source.serveCaptions(screen, workCtx, listenAddress, seekPos)
		if err != nil {
			check(screen.Current, err)
			return
		}
		torrentSubtitleURL := ""
		if screen.mobileMediaSelected(source) {
			torrentSubtitleURL = registerMobileTorrentSubtitles(screen, listenAddress, seekPos, true)
		}
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		if err := client.LoadMediaOnExisting(castprotocol.LoadRequest{
			MediaURL:           mediaURL,
			ContentType:        "video/mp4",
			SubtitleURL:        subtitleURL,
			TorrentSubtitleURL: torrentSubtitleURL,
			Metadata:           guiMediaMetadata(source.title, listenAddress, source.artwork),
			Duration:           screen.mediaDuration,
		}); err != nil {
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}
			check(screen.Current, fmt.Errorf("chromecast seek load: %w", err))
			return
		}

		go chromecastStatusWatcher(serverStoppedCTX, screen, actionID)
	}()
}

func mobileMediaForTranscodedSeek(screen *FyneScreen) (any, error) {
	if screen.tempMediaFile != "" {
		if _, err := os.Stat(screen.tempMediaFile); err == nil {
			return screen.tempMediaFile, nil
		}
	}
	if screen.mediafile == nil {
		return nil, errors.New("mobile media unavailable")
	}
	return seekableMediaForCasting(screen)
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
func chromecastStatusWatcher(ctx context.Context, screen *FyneScreen, actionID uint64) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var mediaStarted bool

	// Stall detection state for the near-end safety net below.
	stallLastTime := -1.0
	stallDuration := 0.0
	stallTicks := 0

	// Consecutive GetStatus failures, see the dead-connection handling.
	statusErrs := 0
	startupIdleTicks := 0

	// Last mute state pushed to the UI, nil until the first sample.
	var lastMuted *bool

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
				nearEnd := mediaStarted &&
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

				// Mid-media status loss is not completion.
				if screen.httpserver != nil {
					server := screen.httpserver
					screen.httpserver = nil
					go server.StopServer()
				}
				if screen.cancelServerStop != nil {
					screen.cancelServerStop()
					screen.cancelServerStop = nil
				}
				startAfreshPlayButton(screen)
				return
			}
			statusErrs = 0
			if !screen.isChromecastActionCurrent(actionID) {
				return
			}

			// Mute state rides along with the status poll (checkMutefunc
			// skips Chromecast to avoid a second GetStatus loop).
			if muted := status.Muted; chromecastClientOwnsDevice(client, screen.selectedDevice) && (lastMuted == nil || *lastMuted != muted) {
				lastMuted = &muted
				if muted {
					setMuteUnmuteView("Unmute", screen)
				} else {
					setMuteUnmuteView("Mute", screen)
				}
			}

			switch status.PlayerState {
			case "BUFFERING":
				// Media is loading; wait for PLAYING/PAUSED before treating
				// later IDLE/status-loss as a finished playback.
				startupIdleTicks = 0
			case "PLAYING":
				mediaStarted = true
				startupIdleTicks = 0
				if screen.getScreenState() != "Playing" && screen.updateCastState(actionID, "Playing") {
					setPlayPauseView("Pause", screen)
				}
			case "PAUSED":
				mediaStarted = true
				startupIdleTicks = 0
				if screen.getScreenState() != "Paused" && screen.updateCastState(actionID, "Paused") {
					setPlayPauseView("Play", screen)
				}
			case "IDLE":
				if mediaStarted {
					if !screen.isChromecastActionCurrent(actionID) {
						return
					}
					// The receiver goes idle on a transcode failure too:
					// that is an error to show, not media to follow.
					if stopFailedTranscode(screen, server, nil, actionID) {
						continue
					}
					finishChromecastMedia(screen)
					return
				}
				startupIdleTicks = chromecastStartupIdleCount(startupIdleTicks, server.TranscodeStatus(""))
				if startupIdleTicks >= chromecastStartupIdleTicks {
					if !screen.isChromecastActionCurrent(actionID) {
						return
					}
					screen.dropChromecastClient(client)
					go client.Close(false)
					if screen.httpserver != nil {
						server := screen.httpserver
						screen.httpserver = nil
						go server.StopServer()
					}
					if screen.cancelServerStop != nil {
						screen.cancelServerStop()
						screen.cancelServerStop = nil
					}
					if screen.Medialoop {
						screen.Fini()
						return
					}
					startAfreshPlayButton(screen)
					return
				}
			}

			// For transcoded streams, use the source duration and seek offset.
			currentTime, duration := chromecastProgressTimeline(
				screen.mediaDuration,
				int(screen.ffmpegSeek.Load()),
				status.Duration,
				status.CurrentTime,
			)

			// Chromecast reports 0 duration/time during buffering.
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
					screen.CurrentPos.Set(utils.SecondsToClockTime(int(shownTime)))
					screen.EndPos.Set(utils.SecondsToClockTime(int(duration)))
				})
				screen.persistResumeProgress(int(shownTime), duration, false)
			}

			// Near-end stall safety net: natural completion is detected via
			// the IDLE state above once the receiver tears the session down.
			// This catches sessions that wedge close to the end of the
			// stream instead: a frozen PLAYING position, a BUFFERING state
			// that never receives more data, or a session that stops
			// reporting a duration. A healthy video advances on every poll.
			if !mediaStarted {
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
