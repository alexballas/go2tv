//go:build !(android || ios)

package gui

import (
	"context"

	"path/filepath"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/metadata"
)

func torrentCacheDir() (string, error) { return "", nil }

func syncTorrentBackgroundSession(_ *FyneScreen) {}

// Desktop Play may run on the UI goroutine; cancellation needs that goroutine
// for its final cleanup, so queue one continuation instead of blocking it.
func (s *FyneScreen) deferTorrentPlayback(target playbackTarget, seek *castSeek) bool {
	done := s.torrentCancellationDone()
	s.mu.Lock()
	if s.torrentPlayPending != nil {
		s.torrentPlaySeek = seek // the last request counts
		s.mu.Unlock()
		return true
	}
	if done == nil {
		s.mu.Unlock()
		return false
	}
	abort := make(chan struct{})
	s.torrentPlayPending, s.torrentPlaySeek = abort, seek
	s.mu.Unlock()
	fyne.Do(func() { s.PlayPause.Disable() })
	go func() {
		select {
		case <-abort:
			return
		case <-done:
		}
		fyne.Do(func() {
			s.mu.Lock()
			current, seek := s.torrentPlayPending == abort, s.torrentPlaySeek
			if current {
				s.torrentPlayPending = nil
			}
			s.mu.Unlock()
			if current {
				// Recheck cancellation in case another teardown was queued.
				go func() {
					s.playAfterCompatibilityCheck(context.Background(), target, seek)
					s.settleDLNARestart()
				}()
			}
		})
	}()
	return true
}

func (s *FyneScreen) torrentPlaybackPending() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.torrentPlayPending != nil
}

func (s *FyneScreen) cancelPendingTorrentPlayback() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.torrentPlayPending != nil {
		close(s.torrentPlayPending)
		s.torrentPlayPending = nil
	}
}

func selectTorrentMedia(s *FyneScreen, path string) {
	s.replaceSessionQueue(nil, -1)
	if s.ExternalMediaURL != nil && s.ExternalMediaURL.Checked {
		fyne.DoAndWait(func() { s.ExternalMediaURL.SetChecked(false) })
	}
	s.mediafile = path
	s.subsfile = ""
	s.setCurrentArtwork(nil)
	fyne.Do(func() {
		s.selectArtwork("")
		s.checkChromecastCompatibility()
		if s.NextMediaCheck != nil {
			s.NextMediaCheck.SetChecked(false)
		}
		s.MediaText.SetText(metadata.StripBidiControls(filepath.Base(path)))
		setInternalSubsDropdownNoSubs(s, false)
		s.refreshQueueStateUI()
		setPlayPauseView("", s)
	})
}

func torrentMediaSelected(s *FyneScreen) bool {
	_, ok := mediasource.Lookup(s.mediafile)
	return ok
}

func clearTorrentSelection(s *FyneScreen, path string) {
	if s.mediafile == path {
		clearCurrentMediaSelection(s)
	}
}
