package gui

import (
	"cmp"
	"context"
	"net/url"
	"strings"
	"time"

	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// Transcoded casts without native seeking seek by starting over. By then the
// user may have selected another device or another file for later, so a restart
// must not take either from the selection.

// castSeek asks a transcoded DLNA cast to start over at seconds. It is void once
// the cast of epoch has been stopped or replaced. The cast stays transcoded and
// keeps its audio track, as on Chromecast and AirPlay: changes to those are for
// the next cast.
type castSeek struct {
	seconds    int
	epoch      uint64
	audioTrack int
}

// seekWanted reports that the cast about to start does so for seek, not from
// its beginning or saved position.
func (s *FyneScreen) seekWanted(seek *castSeek) bool {
	return seek != nil && s.seekEpoch.Load() == seek.epoch
}

// restartDLNATranscode seeks a transcoded DLNA cast by restarting its stream at
// seconds, unless the cast of epoch has ended. Call it off the UI thread.
func restartDLNATranscode(s *FyneScreen, tv *soapcalls.TVPayload, seconds int, epoch uint64) {
	target, resume := s.dlnaCastTarget(tv), s.currentResumeSession()
	restart := s.seekRestarts.Add(1)
	// Cancelled by endSeeks and by a newer seek, up to and including the start
	// of the new cast: Stop must not miss a cast that is just about to begin.
	ctx, cancel := context.WithCancel(context.Background())
	if older := s.seekRestartCancel.Swap(&cancel); older != nil {
		(*older)()
	}
	s.seekRestartTarget.Store(&target)
	s.ffmpegSeek.Store(int64(seconds)) // keeps the timeline on screen
	s.dlnaSeekRestart.Store(true)
	if s.seekEpoch.Load() != epoch {
		cancel()
		s.abandonDLNARestart()
		return
	}
	tv.Log().Debug("", "Method", "DLNATranscodeSeek", "Action", "Restart", "Offset", seconds)
	stopCastSync(s)
	// Compared only now: the stop may take seconds, enough to pick another file.
	// While the same one is selected, a new choice of subtitles applies.
	selected := s.dlnaMediaSelected(tv)
	if ctx.Err() != nil {
		return // a newer seek takes over, or Stop or Next was pressed and another cast may run by now
	}
	started, superseded := false, false
	if selected {
		started, superseded = s.playAfterCompatibilityCheck(ctx, target, &castSeek{seconds, epoch, tv.FFmpegAudioTrack})
	}
	if !started && !superseded {
		replayDLNACast(ctx, s, target, tv, resume, seconds)
	}
	if s.seekRestarts.Load() == restart {
		s.settleDLNARestart()
	}
}

// settleDLNARestart ends a restart whose cast was refused. One that began has
// cleared dlnaSeekRestart, and one that waits for a torrent still needs it.
func (s *FyneScreen) settleDLNARestart() {
	if s.dlnaSeekRestart.Load() && !s.torrentPlaybackPending() {
		s.abandonDLNARestart()
	}
}

// abandonDLNARestart keeps the timeline and the controls from waiting for the
// restart.
func (s *FyneScreen) abandonDLNARestart() {
	s.ffmpegSeek.Store(0)
	s.seekRestartTarget.Store(nil)
	s.dlnaSeekRestart.Store(false)
	setPlayPauseView("", s)
	s.syncTranscodeAfterCast()
}

// replayPayload is old, served from listenAddress to target from seconds on.
func replayPayload(s *FyneScreen, old *soapcalls.TVPayload, target playbackTarget, listenAddress, callbackPath string, seconds int) *soapcalls.TVPayload {
	return &soapcalls.TVPayload{
		ControlURL:                  target.controlURL,
		EventURL:                    target.eventURL,
		RenderingControlURL:         target.renderingControlURL,
		ConnectionManagerURL:        target.connectionManagerURL,
		PinnedIP:                    target.pinnedIP,
		MediaURL:                    withHost(old.MediaURL, listenAddress),
		SubtitlesURL:                withHost(old.SubtitlesURL, listenAddress),
		CallbackURL:                 utils.ListenBaseURL(listenAddress) + "/" + callbackPath,
		MediaType:                   old.MediaType,
		MediaPath:                   old.MediaPath,
		CurrentTimers:               make(map[string]*time.Timer),
		MediaRenderersStates:        make(map[string]*soapcalls.States),
		InitialMediaRenderersStates: make(map[string]bool),
		Transcode:                   old.Transcode,
		Seekable:                    old.Seekable,
		MediaDuration:               old.MediaDuration,
		LogOutput:                   s.Debug,
		FFmpegPath:                  cmp.Or(old.FFmpegPath, s.ffmpegPath),
		FFmpegSeek:                  seconds,
		FFmpegSubsPath:              old.FFmpegSubsPath,
		FFmpegEmbeddedSubtitle:      old.FFmpegEmbeddedSubtitle,
		TorrentSource:               old.TorrentSource,
		FFmpegAudioTrack:            old.FFmpegAudioTrack,
		HideEmbeddedSubtitles:       old.HideEmbeddedSubtitles,
	}
}

// transcodeOptionsAt is opts for a transcode that starts at seconds.
func transcodeOptionsAt(opts *utils.TranscodeOptions, seconds int) *utils.TranscodeOptions {
	return &utils.TranscodeOptions{
		FFmpegPath:       opts.FFmpegPath,
		SubsPath:         opts.SubsPath,
		SeekSeconds:      seconds,
		SubtitleSize:     opts.SubtitleSize,
		LogOutput:        opts.LogOutput,
		TorrentSource:    opts.TorrentSource,
		EmbeddedSubtitle: opts.EmbeddedSubtitle,
		AudioTrack:       opts.AudioTrack,
	}
}

// withHost is rawURL served from listenAddress.
func withHost(rawURL, listenAddress string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Host = strings.TrimPrefix(utils.ListenBaseURL(listenAddress), "http://")
	return u.String()
}

// currentResumeSession is the saved-position tracking of the running cast,
// which a stop clears; keepResumeSession hands it to the restarted one.
func (s *FyneScreen) currentResumeSession() resumePlaybackSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resumeSession
}

func (s *FyneScreen) keepResumeSession(session resumePlaybackSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeSession = session
}
