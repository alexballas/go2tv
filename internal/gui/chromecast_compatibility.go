//go:build !(android || ios)

package gui

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	fyne "github.com/alexballas/refyne/v2"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/utils"
)

type chromecastCompatibilityProbe struct {
	path, ffmpeg string
	cancel       context.CancelFunc
	done         chan struct{} // closed once the result is applied
}

// waitChromecastCompatibility waits for the compatibility check of the selected
// media, and reports whether that media is still selected. Call it off the UI
// thread.
func (s *FyneScreen) waitChromecastCompatibility(ctx context.Context) bool {
	var path string
	var done <-chan struct{}
	fyne.DoAndWait(func() {
		path = s.mediafile
		if s.chromecastProbe != nil {
			done = s.chromecastProbe.done
		}
	})
	if done == nil {
		return ctx.Err() == nil
	}
	select {
	case <-done:
	case <-ctx.Done():
		return false
	}
	selected := false
	fyne.DoAndWait(func() { selected = s.mediafile == path })
	return selected && ctx.Err() == nil
}

// playAfterCompatibilityCheck starts selected media without a press on Play,
// which stays disabled during the check: playback would drop the request.
// Another selection cancels it, and so do Stop, Play and Next, which it reports
// as superseded. Call it off the UI thread.
func (s *FyneScreen) playAfterCompatibilityCheck(target playbackTarget) (started, superseded bool) {
	actionID := s.cancelDLNAFollowup()
	selected := s.waitChromecastCompatibility(context.Background())
	if s.dlnaActionID.Load() != actionID {
		return false, true
	}
	if selected {
		playActionOnTarget(s, target)
	}
	return selected, false
}

// Called on the UI thread. Only Cast waits; device selection stays available.
func (s *FyneScreen) chromecastCompatibilityPending() bool {
	probe := s.chromecastProbe
	return probe != nil && s.selectedDeviceType == devices.DeviceTypeChromecast &&
		probe.path == s.mediafile && probe.ffmpeg == s.ffmpegPath
}

// cancelAirPlayCompatibility stops an AirPlay probe nobody waits for any
// more (another device type is selected).
func cancelAirPlayCompatibility(s *FyneScreen) {
	rt := airplayRT(s)
	rt.mu.Lock()
	probe := rt.compatProbe
	rt.compatProbe = nil
	rt.mu.Unlock()
	if probe != nil {
		probe.cancel()
	}
}

// checkChromecastCompatibility checks the selected media for the selected
// cast protocol; AirPlay has its own probe and decision.
func (s *FyneScreen) checkChromecastCompatibility() {
	fyne.Do(func() {
		path, ffmpeg := s.mediafile, s.ffmpegPath
		if s.chromecastCompatibilityPending() {
			return
		}
		if s.chromecastProbe != nil {
			s.chromecastProbe.cancel()
			s.chromecastProbe = nil
			s.chromecastProbePending.Store(false)
			setPlayPauseView("", s)
		}
		if s.selectedDeviceType == devices.DeviceTypeAirPlay {
			checkAirPlayCompatibility(s, airplayCompatMediaKey(s))
			return
		}
		cancelAirPlayCompatibility(s)
		// Remember successful checks so a user's manual override stays intact.
		if s.selectedDeviceType != devices.DeviceTypeChromecast || path == "" ||
			s.chromecastCheckedFile == path ||
			!slices.Contains(s.videoFormats, strings.ToLower(filepath.Ext(path))) {
			return
		}
		ctx, cancel, done, ok := s.workers.begin(s.torrent.ctx)
		if !ok {
			return
		}
		probe := &chromecastCompatibilityProbe{path: path, ffmpeg: ffmpeg, cancel: cancel, done: make(chan struct{})}
		s.chromecastProbe = probe
		s.chromecastProbePending.Store(true)
		transcode := s.Transcode
		setPlayPauseView("", s)
		go func() {
			defer done()
			// FFmpeg validation and reading missing torrent pieces both stay
			// outside the event thread, including when there are no peers.
			info, err := utils.GetMediaCodecInfoContext(ctx, ffmpeg, path)
			fyne.Do(func() {
				defer cancel()
				defer close(probe.done)
				if s.chromecastProbe != probe {
					return
				}
				s.chromecastProbe = nil
				s.chromecastProbePending.Store(false)
				defer setPlayPauseView("", s)
				if err != nil || ctx.Err() != nil || s.mediafile != path ||
					s.ffmpegPath != ffmpeg || s.selectedDeviceType != devices.DeviceTypeChromecast {
					return
				}
				s.chromecastCheckedFile = path
				if !utils.IsChromecastCompatible(info) && s.Transcode == transcode {
					if s.toggleTranscode(true) {
						s.audio.mu.Lock()
						s.audio.compatTranscode = true
						s.audio.mu.Unlock()
					}
					s.Transcode = true
				}
			})
		}()
	})
}
