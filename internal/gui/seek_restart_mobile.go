//go:build android || ios

package gui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/storage"

	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// mobileCastSource is what a transcoded cast was started from, to start it
// again at another position.
type mobileCastSource struct {
	uri   string
	media any // as served: a path or a seekable reader
	name  string
	title string
	// subs is a copy: selecting other media deletes extracted subtitles.
	subs    []byte
	subsExt string
	// opts is set for Chromecast; DLNA keeps its options in the payload.
	opts    *utils.TranscodeOptions
	artwork *metadata.ArtworkAsset
}

// newMobileCastSource describes the selected media just opened as media. Later
// is too late: other media can be selected while the cast loads.
func newMobileCastSource(screen *FyneScreen, media any) *mobileCastSource {
	if screen.mediafile == nil || media == nil {
		return nil
	}
	source := &mobileCastSource{
		uri:   screen.mediafile.String(),
		media: media,
		name:  screen.MediaText.Text,
		title: chromecastMediaTitle(screen, screen.MediaText.Text),
	}
	if screen.subsfile != nil {
		if reader, err := storage.Reader(screen.subsfile); err == nil {
			source.subs, _ = io.ReadAll(reader)
			_ = reader.Close()
			source.subsExt = filepath.Ext(screen.SubsText.Text)
		}
	}
	return source
}

// mobileMediaSelected reports that the selection still is the source's media.
func (s *FyneScreen) mobileMediaSelected(source *mobileCastSource) (selected bool) {
	fyne.DoAndWait(func() {
		selected = !s.ExternalMediaURL.Checked && s.mediafile != nil && s.mediafile.String() == source.uri
	})
	return selected
}

func (s *FyneScreen) dlnaMediaSelected(*soapcalls.TVPayload) bool {
	return s.castSource == nil || s.mobileMediaSelected(s.castSource)
}

// subsTempFile writes the source's subtitles for FFmpeg, "" without any.
func (c *mobileCastSource) subsTempFile(screen *FyneScreen, ctx context.Context) (string, error) {
	if len(c.subs) == 0 {
		return "", nil
	}
	return writeSubsTempFile(screen, ctx, bytes.NewReader(c.subs), c.subsExt)
}

// mobileSeekSource is the source of the running Chromecast transcode. While its
// media stays selected, new choices such as subtitles apply.
func mobileSeekSource(screen *FyneScreen, ctx context.Context) (*mobileCastSource, error) {
	if source := screen.castSource; source != nil && !screen.mobileMediaSelected(source) {
		if source.opts.SubsPath != "" {
			path, err := source.subsTempFile(screen, ctx)
			if err != nil {
				return nil, err
			}
			source.opts.SubsPath = path
		}
		return source, nil
	}
	media, err := mobileMediaForTranscodedSeek(screen)
	if err != nil {
		return nil, err
	}
	opts, err := mobileTranscodeOptions(screen)
	if err != nil {
		return nil, err
	}
	source := newMobileCastSource(screen, media)
	if source == nil {
		return nil, errors.New("mobile media unavailable")
	}
	source.opts, source.artwork = opts, screen.getCurrentArtwork()
	screen.castSource = source
	return source, nil
}

// serveCaptions offers the source's subtitles as a WebVTT track, unless they
// are burned in.
func (c *mobileCastSource) serveCaptions(screen *FyneScreen, ctx context.Context, host string, offset int) (string, error) {
	if screen.httpserver == nil {
		return "", nil
	}
	screen.httpserver.RemoveHandler("/subtitles.vtt")
	if host == "" || len(c.subs) == 0 || !chromecastSubtitleExt(c.subsExt) || screen.castBurnSubtitles {
		return "", nil
	}
	return serveMobileCaptions(screen, ctx, host, bytes.NewReader(c.subs), c.subsExt, offset)
}

// replayDLNACast plays the stopped cast of old on target from seconds on, leaving
// the selection alone. It reports whether that began.
func replayDLNACast(ctx context.Context, screen *FyneScreen, target playbackTarget, old *soapcalls.TVPayload, resume resumePlaybackSession, seconds int) bool {
	source := screen.castSource
	var claimed bool
	// Stop cancels the claim from then on.
	fyne.DoAndWait(func() { claimed = ctx.Err() == nil && claimMobilePlayback(screen) })
	if !claimed {
		return false
	}
	finishStartup := func() {}
	defer func() {
		finishMobilePlayback(screen)
		finishStartup()
	}()
	startupCtx, finish, starting := screen.beginPlaybackStartupContext(screen.mobilePlaybackContext(), old.MediaPath)
	if !starting {
		return false
	}
	screen.dlnaSeekRestart.Store(false)
	finishStartup = finish
	setPlayPauseView("", screen)
	fail := func(err error) {
		if startupCtx.Err() != nil {
			return
		}
		check(screen.Current, err)
		startAfreshPlayButton(screen)
	}
	streamCtx, detachStream := playbackStreamContext(startupCtx)
	defer detachStream()
	listenAddress, releaseListen, err := soapcalls.ReservePinnedListenAddress(target.pinnedIP)
	if err != nil {
		fail(err)
		return true
	}
	defer releaseListen()
	callbackPath, err := utils.RandomString()
	if err != nil {
		fail(err)
		return true
	}
	payload := replayPayload(screen, old, target, listenAddress, callbackPath, seconds)
	if payload.FFmpegSubsPath, err = source.subsTempFile(screen, startupCtx); err != nil {
		fail(err)
		return true
	}
	payload.SetContext(streamCtx)
	screen.SetMediaType(old.MediaType)
	screen.mediaDuration = old.MediaDuration
	screen.ffmpegSeek.Store(int64(seconds))
	screen.dlnaCastDevice = target.device
	screen.tvdata = payload
	if !launchDLNACast(screen, startupCtx, target, listenAddress, source.name, source.media, nil, source.artwork) {
		return true
	}
	screen.keepResumeSession(resume)
	return true
}
