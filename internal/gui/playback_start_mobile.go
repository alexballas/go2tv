//go:build android || ios

package gui

import (
	"context"

	"github.com/alexballas/refyne/v2"
)

// Called on the UI goroutine, before launching playback work.
func claimMobilePlayback(s *FyneScreen) bool {
	s.mu.Lock()
	if s.playbackStarting || s.cancelEnablePlay != nil {
		s.mu.Unlock()
		return false
	}
	ctx, cancel, done, ok := s.workers.begin(s.torrent.ctx)
	if !ok {
		s.mu.Unlock()
		return false
	}
	s.playbackStarting = true
	s.playbackStartCtx, s.playbackStartCancel, s.playbackStartDone = ctx, cancel, done
	s.mu.Unlock()
	s.PlayPause.Disable()
	s.refreshPlaybackStatus()
	// Android requires the first service start while the app is visible.
	beginBackgroundSession(s)
	return true
}

// claimUserPlayback claims a cast the user asked for, which replaces one that
// starts over for a seek.
func claimUserPlayback(s *FyneScreen) bool {
	if s.dlnaSeekRestart.Load() {
		s.endSeeks()
	}
	return claimMobilePlayback(s)
}

func startMobilePlayback(s *FyneScreen) {
	if claimUserPlayback(s) {
		go playMobileAction(s, nil, nil, false)
	}
}

func (s *FyneScreen) mobilePlaybackStarting() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.playbackStarting
}

func (s *FyneScreen) mobilePlaybackContext() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.playbackStartCtx
}

func (s *FyneScreen) cancelMobilePlayback() {
	s.mu.RLock()
	cancel := s.playbackStartCancel
	s.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func finishMobilePlayback(s *FyneScreen) {
	// The startup work is over; shutdown must not wait on the UI queue.
	s.mu.Lock()
	done := s.playbackStartDone
	s.playbackStartDone = nil
	s.mu.Unlock()
	if done != nil {
		done()
	}
	fyne.DoAndWait(func() {
		s.mu.Lock()
		if s.playbackStartCancel != nil {
			s.playbackStartCancel()
		}
		s.playbackStartCtx, s.playbackStartCancel = nil, nil
		s.playbackStarting = false
		s.mu.Unlock()
		setPlayPauseView("", s)
		syncBackgroundSession(s, s.getScreenState())
	})
}

// Android has neither a Chromecast check nor a cast that waits for a torrent.
func (s *FyneScreen) dropCastCompatibility() {}

func (s *FyneScreen) torrentPlaybackPending() bool { return false }
