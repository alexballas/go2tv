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

func newMobileCastSource(screen *FyneScreen, media any, opts *utils.TranscodeOptions) *mobileCastSource {
	if screen.mediafile == nil || media == nil {
		return nil
	}
	source := &mobileCastSource{
		uri:     screen.mediafile.String(),
		media:   media,
		name:    screen.MediaText.Text,
		title:   chromecastMediaTitle(screen, screen.MediaText.Text),
		opts:    opts,
		artwork: screen.getCurrentArtwork(),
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

// mobileDLNASource is nil for casts that never restart to seek.
func mobileDLNASource(screen *FyneScreen, media any, transcode bool) *mobileCastSource {
	if !transcode || screen.ExternalMediaURL.Checked {
		return nil
	}
	return newMobileCastSource(screen, media, nil)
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
	source := newMobileCastSource(screen, media, opts)
	if source == nil {
		return nil, errors.New("mobile media unavailable")
	}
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
	if host == "" || len(c.subs) == 0 || screen.castBurnSubtitles {
		return "", nil
	}
	return serveMobileCaptions(screen, ctx, host, bytes.NewReader(c.subs), c.subsExt, offset)
}

// replayDLNACast stops the cast of old and plays it on target from seconds on,
// leaving the selection alone.
func replayDLNACast(screen *FyneScreen, target playbackTarget, old *soapcalls.TVPayload, seconds int) {
	source, resume := screen.castSource, screen.takeResumeSession()
	// Stopping deletes the served copy of media that cannot be read in place.
	tempMedia := screen.tempMediaFile
	screen.tempMediaFile = ""
	stopActionSync(screen)
	screen.dlnaSeekRestart = false
	screen.tempMediaFile = tempMedia

	var claimed bool
	fyne.DoAndWait(func() { claimed = claimMobilePlayback(screen) })
	if !claimed {
		removeTempFile(&screen.tempMediaFile)
		return
	}
	finishStartup := func() {}
	defer func() {
		finishMobilePlayback(screen)
		finishStartup()
	}()
	startupCtx, finish, starting := screen.beginPlaybackStartupContext(screen.mobilePlaybackContext(), old.MediaPath)
	if !starting {
		return
	}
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
	listenAddress, err := soapcalls.PinnedListenAddress(target.pinnedIP)
	if err != nil {
		fail(err)
		return
	}
	callbackPath, err := utils.RandomString()
	if err != nil {
		fail(err)
		return
	}
	payload := replayPayload(screen, old, target, listenAddress, callbackPath, seconds)
	if payload.FFmpegSubsPath, err = source.subsTempFile(screen, startupCtx); err != nil {
		fail(err)
		return
	}
	payload.SetContext(streamCtx)
	screen.SetMediaType(old.MediaType)
	screen.mediaDuration = old.MediaDuration
	screen.ffmpegSeek = seconds
	screen.tvdata = payload
	if !launchDLNACast(screen, startupCtx, target, listenAddress, source.name, source.media, nil, source.artwork) {
		return
	}
	screen.keepResumeSession(resume)
}
