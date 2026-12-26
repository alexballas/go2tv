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
	// Stopping forgets the active device.
	target := autoPlayPlaybackTarget(s)
	s.ffmpegSeek = seconds
	s.dlnaSeekRestart = true
	tv.Log().Debug("", "Method", "DLNATranscodeSeek", "Action", "Restart", "Offset", seconds)
	if !s.dlnaMediaSelected(tv) {
		replayDLNACast(s, target, tv, seconds)
		return
	}
	// The same file: a new choice of subtitles applies.
	stopActionSync(s)
	s.playAfterCompatibilityCheck(target)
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

// takeResumeSession returns the saved-position tracking of the running cast,
// which a stop clears; keepResumeSession hands it to the restarted one.
func (s *FyneScreen) takeResumeSession() resumePlaybackSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resumeSession
}

func (s *FyneScreen) keepResumeSession(session resumePlaybackSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeSession = session
}
