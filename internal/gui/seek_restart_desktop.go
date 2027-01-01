//go:build !(android || ios)

package gui

import (
	"context"
	"net/url"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// castMediaSelected reports that the selection still is the media at path (a
// file or a URL).
func (s *FyneScreen) castMediaSelected(path string) (selected bool) {
	fyne.DoAndWait(func() { selected = s.mediaSelected(path) })
	return selected
}

// mediaSelected is castMediaSelected for the UI thread.
func (s *FyneScreen) mediaSelected(path string) bool {
	switch {
	case s.Screencast, s.rtmpServerCheck != nil && s.rtmpServerCheck.Checked:
		return false
	case s.ExternalMediaURL != nil && s.ExternalMediaURL.Checked:
		return s.MediaText.Text == path
	}
	return s.mediafile == path
}

func (s *FyneScreen) dlnaMediaSelected(tv *soapcalls.TVPayload) bool {
	return s.castMediaSelected(tv.MediaPath)
}

// replayDLNACast plays the stopped cast of old on target from seconds on, leaving
// the selection alone. It reports whether that began.
func replayDLNACast(ctx context.Context, screen *FyneScreen, target playbackTarget, old *soapcalls.TVPayload, resume resumePlaybackSession, seconds int) bool {
	screen.cancelDLNAFollowup()
	if screen.dlnaPlaybackPending() {
		return false
	}
	releasePermit, permitted := screen.rendererPermit(true)
	if !permitted {
		return false
	}
	startupCtx, finishStartup, starting := screen.beginPlaybackStartupContext(ctx, old.MediaPath)
	if !starting {
		releasePermit()
		return false
	}
	screen.dlnaSeekRestart.Store(false)
	setPlayPauseView("", screen)
	go func() {
		defer finishStartup()
		defer releasePermit()
		streamCtx, detachStream := playbackStreamContext(startupCtx)
		defer detachStream()
		if err := screen.waitDLNATeardown(startupCtx); err != nil {
			return
		}
		fail := func(err error) {
			if startupCtx.Err() != nil {
				return
			}
			check(screen, err)
			startAfreshPlayButton(screen)
		}
		listenAddress, releaseListen, err := soapcalls.ReservePinnedListenAddress(target.pinnedIP)
		if err != nil {
			fail(err)
			return
		}
		defer releaseListen()
		callbackPath, err := utils.RandomString()
		if err != nil {
			fail(err)
			return
		}
		var mediaFile any = old.MediaPath
		var artwork *metadata.ArtworkAsset
		if u, err := url.Parse(old.MediaPath); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			stream, _, err := utils.StreamURLWithMime(streamCtx, old.MediaPath)
			if err != nil {
				fail(err)
				return
			}
			mediaFile = stream
		} else {
			_, artwork = screen.resolveCachedGUIArtwork(old.MediaPath, old.MediaType, true)
		}
		if startupCtx.Err() != nil {
			return
		}
		screen.SetMediaType(old.MediaType)
		screen.mediaDuration = old.MediaDuration
		payload := replayPayload(screen, old, target, listenAddress, callbackPath, seconds)
		payload.SetContext(streamCtx)
		screen.dlnaQueueMu.Lock()
		screen.dlnaCastDevice = target.device
		screen.tvdata = payload
		screen.dlnaQueueMu.Unlock()
		session, ok := launchDLNACast(screen, startupCtx, target, listenAddress, mediaFile, old.FFmpegSubsPath, artwork)
		if !ok {
			return
		}
		screen.keepResumeSession(resume)
		screen.notifyMPRISSeek(seconds)
		queueNextAfterStart(screen, session)
	}()
	return true
}

// chromecastSource is what a progressive Chromecast transcode was started
// from, to start it again at another position.
type chromecastSource struct {
	path  string
	title string
	opts  *utils.TranscodeOptions
	// captions is the file shown as a separate WebVTT track, "" for none.
	captions        string
	torrentCaptions bool
	artwork         *metadata.ArtworkAsset
}

// selectedChromecastSource describes a transcode of the selected media at path.
func selectedChromecastSource(screen *FyneScreen, path string) *chromecastSource {
	source := &chromecastSource{
		path:    path,
		title:   chromecastMediaTitle(screen, path),
		opts:    desktopChromecastTranscodeOptions(screen, 0),
		artwork: screen.getCurrentArtwork(),
	}
	burned := screen.chromecastSubtitleBurnPath(true) != "" || screen.castBurnSubtitles && screen.embeddedSubtitle != nil
	if !burned {
		source.captions = screen.subsfile
	}
	source.torrentCaptions = !burned && !screen.CustomSubsCheck.Checked && source.opts.TorrentSource == nil
	return source
}

// chromecastSeekSource is the source of the running transcode. While its file
// stays selected, new choices such as subtitles apply.
func (s *FyneScreen) chromecastSeekSource() *chromecastSource {
	if source := s.chromecastTranscode; source != nil && !s.castMediaSelected(source.path) {
		return source
	}
	s.chromecastTranscode = selectedChromecastSource(s, s.mediafile)
	return s.chromecastTranscode
}
