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
	casting      bool   // a Chromecast plays it next, whatever is selected
	epoch        uint64 // seekEpoch of that cast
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
// as superseded, like the end of ctx. Call it off the UI thread.
func (s *FyneScreen) playAfterCompatibilityCheck(ctx context.Context, target playbackTarget, seek *castSeek) (started, superseded bool) {
	actionID := s.cancelDLNAFollowup()
	selected := s.waitChromecastCompatibility(ctx)
	if ctx.Err() != nil || s.dlnaActionID.Load() != actionID {
		return false, true
	}
	if selected {
		s.cancelDLNAFollowup()
		playActionOnTargetContext(s, target, ctx, false, seek)
	}
	return selected, false
}

// Called on the UI thread. Only Cast waits; device selection stays available.
func (s *FyneScreen) chromecastCompatibilityPending() bool {
	probe := s.chromecastProbe
	return probe != nil && s.compatibilityWanted(probe.casting, probe.epoch) &&
		probe.path == s.mediafile && probe.ffmpeg == s.ffmpegPath
}

// compatibilityWanted reports that a Chromecast is selected, or still casts
// since epoch.
func (s *FyneScreen) compatibilityWanted(casting bool, epoch uint64) bool {
	return s.selectedDeviceType == devices.DeviceTypeChromecast || casting && s.seekEpoch.Load() == epoch
}

// dropCastCompatibility ends a check made only for a cast that is over: its
// result is not for the selected device. Called on the UI thread.
func (s *FyneScreen) dropCastCompatibility() {
	if probe := s.chromecastProbe; probe != nil && !s.compatibilityWanted(probe.casting, probe.epoch) {
		s.cancelCompatibilityProbe()
	}
}

func (s *FyneScreen) cancelCompatibilityProbe() {
	s.chromecastProbe.cancel()
	s.chromecastProbe = nil
	s.chromecastProbePending.Store(false)
	setPlayPauseView("", s)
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
func (s *FyneScreen) checkChromecastCompatibility() { s.checkCompatibility(false) }

// checkCastCompatibility also checks it for target, which plays it next and
// need not be the selected device.
func (s *FyneScreen) checkCastCompatibility(target playbackTarget) {
	if target.device.deviceType == devices.DeviceTypeChromecast {
		s.checkCompatibility(true)
	}
}

// checkCompatibility checks the selected media for the selected device. With
// casting, a Chromecast plays it next even if another device is selected.
func (s *FyneScreen) checkCompatibility(casting bool) {
	epoch := s.seekEpoch.Load()
	fyne.Do(func() {
		path, ffmpeg := s.mediafile, s.ffmpegPath
		if s.selectedDeviceType == devices.DeviceTypeAirPlay {
			checkAirPlayCompatibility(s, airplayCompatMediaKey(s))
		} else {
			cancelAirPlayCompatibility(s)
		}
		if s.chromecastCompatibilityPending() {
			if casting {
				s.chromecastProbe.casting, s.chromecastProbe.epoch = true, epoch
			}
			return
		}
		if s.chromecastProbe != nil {
			s.cancelCompatibilityProbe()
		}
		// Remember successful checks so a user's manual override stays intact.
		if !s.compatibilityWanted(casting, epoch) || path == "" ||
			s.chromecastCheckedFile == path ||
			!slices.Contains(s.videoFormats, strings.ToLower(filepath.Ext(path))) {
			return
		}
		ctx, cancel, done, ok := s.workers.begin(s.torrent.ctx)
		if !ok {
			return
		}
		probe := &chromecastCompatibilityProbe{path: path, ffmpeg: ffmpeg, casting: casting, epoch: epoch, cancel: cancel, done: make(chan struct{})}
		s.chromecastProbe = probe
		s.chromecastProbePending.Store(true)
		toggles := s.transcodeToggles()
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
					s.ffmpegPath != ffmpeg || !s.compatibilityWanted(probe.casting, probe.epoch) {
					return
				}
				s.chromecastCheckedFile = path
				if !utils.IsChromecastCompatible(info) && s.transcodeToggles() == toggles {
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
