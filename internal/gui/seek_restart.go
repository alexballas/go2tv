package gui

import (
	"cmp"
	"net/url"
	"time"

	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// Transcoded casts without native seeking seek by starting over. By then the
// user may have selected another device or another file for later, so a restart
// must not take either from the selection.

// restartDLNATranscode seeks a transcoded DLNA cast by restarting its stream at
// seconds. Call it off the UI thread.
func restartDLNATranscode(s *FyneScreen, tv *soapcalls.TVPayload, seconds int) {
	target, resume := s.dlnaCastTarget(tv), s.currentResumeSession()
	restart, stops := s.seekRestarts.Add(1), s.stopRequests.Load()
	s.ffmpegSeek = seconds
	s.dlnaSeekRestart = true
	tv.Log().Debug("", "Method", "DLNATranscodeSeek", "Action", "Restart", "Offset", seconds)
	stopActionSync(s)
	if s.seekRestarts.Load() != restart {
		return // a newer seek takes over
	}
	if s.stopRequests.Load() != stops {
		// The user pressed Stop while the renderer answered ours. Finish what
		// that left out for a restart, such as resetting the timeline.
		s.dlnaSeekRestart = false
		stopActionInternal(s, false)
		return
	}
	// Compared only now: the stop may take seconds, enough to pick another file.
	// While the same one is selected, a new choice of subtitles applies.
	started, superseded := false, false
	if s.dlnaMediaSelected(tv) {
		started, superseded = s.playAfterCompatibilityCheck(target)
	}
	if !started && !superseded {
		started = replayDLNACast(s, target, tv, resume, seconds)
	}
	if !started && s.seekRestarts.Load() == restart {
		// A later cast must not start here.
		s.ffmpegSeek, s.dlnaSeekRestart = 0, false
	}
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
		CallbackURL:                 "http://" + listenAddress + "/" + callbackPath,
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

func withHost(rawURL, host string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Host = host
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
