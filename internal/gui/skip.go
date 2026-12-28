package gui

import (
	"math"
	"time"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/utils"
)

// skipSettle groups rapid presses into one seek, so a transcoded stream
// restarts once instead of once per press.
const skipSettle = 450 * time.Millisecond

// airplaySeekTo seeks the AirPlay cast for the slider, skip buttons and
// MPRIS; a test seam.
var airplaySeekTo = airplaySeek

// skipState is owned by the UI thread.
type skipState struct {
	target  int
	pending bool
	epoch   uint64 // seekEpoch of the cast the press was made for
	timer   *time.Timer
	buttons []fyne.Disableable
}

// skipAction moves playback relative to its position: back 10s or forward
// 30s per press. The target shows at once; the seek follows when presses
// settle. Called on the UI thread.
func skipAction(s *FyneScreen, delta int) {
	slider := s.SlideBar
	if slider == nil || slider.Disabled() || !slider.canSeek() || slider.Max == 0 {
		return
	}
	duration, ok := slider.seekDuration()
	if !ok {
		return
	}
	epoch := s.seekEpoch.Load()
	base := s.skips.target
	if !s.skips.pending || s.skips.epoch != epoch {
		base = int(math.Round(duration * slider.Value / slider.Max))
	}
	target := playback.SkipTarget(base, delta, int(math.Round(duration)))
	s.skips.target, s.skips.pending, s.skips.epoch = target, true, epoch
	s.sliderActive = true
	slider.Slider.SetValue(float64(target) * slider.Max / duration)
	_ = s.CurrentPos.Set(utils.SecondsToClockTime(target))
	if s.skips.timer != nil {
		s.skips.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(skipSettle, func() {
		fyne.Do(func() {
			if s.skips.timer != timer || !s.skips.pending {
				return
			}
			s.skips.pending, s.skips.timer = false, nil
			s.sliderActive = true
			go seekCast(s, target, epoch)
		})
	})
	s.skips.timer = timer
}

// endSeeks drops the seek that waits for presses to settle or restarts its
// cast: Stop, Next and a new cast leave it nothing to move. Call it before
// replacing the cast's session.
func (s *FyneScreen) endSeeks() {
	s.seekEpoch.Add(1)
	if cancel := s.seekRestartCancel.Swap(nil); cancel != nil {
		(*cancel)()
	}
	s.seekRestartTarget.Store(nil)
	s.dlnaSeekRestart.Store(false)
	fyne.Do(func() {
		s.dropCastCompatibility()
		if s.skips.pending && s.skips.epoch != s.seekEpoch.Load() {
			s.dropSkip()
			s.sliderActive = false
		}
	})
}

// dropSkip forgets the seek that waits for presses to settle, also for a later
// seek by other means. Called on the UI thread.
func (s *FyneScreen) dropSkip() {
	if s.skips.timer != nil {
		s.skips.timer.Stop()
	}
	s.skips.pending, s.skips.timer = false, nil
}

// syncSkipButtons mirrors seek availability onto the skip buttons.
func (s *FyneScreen) syncSkipButtons(enabled bool) {
	for _, button := range s.skips.buttons {
		if enabled {
			button.Enable()
		} else {
			button.Disable()
		}
	}
}

// seekToPosition moves the running cast to an absolute source position.
// Transcoded streams restart at the target. Call it off the UI thread.
func seekToPosition(s *FyneScreen, seconds int) {
	fyne.Do(s.dropSkip)
	seekCast(s, seconds, s.seekEpoch.Load())
}

// seekCast is seekToPosition for the cast of epoch: once that has ended or gone
// on to another item, it does nothing.
func seekCast(s *FyneScreen, seconds int, epoch uint64) {
	if seconds < 0 {
		return
	}
	release, permitted := s.rendererPermit(false)
	if !permitted {
		return
	}
	defer release()
	var seek func()
	// Next runs on the UI thread too, so it cannot replace the session between
	// the check and the seek taking it.
	fyne.DoAndWait(func() {
		if s.seekEpoch.Load() == epoch {
			seek = s.prepareSeek(seconds, epoch)
		}
	})
	if seek != nil {
		seek()
	}
}

// prepareSeek picks how the running cast seeks and returns the part that talks
// to the renderer, nil for none. Called on the UI thread.
func (s *FyneScreen) prepareSeek(seconds int, epoch uint64) func() {
	if s.activeAirPlayClient() != nil {
		// Native seek, or an HLS restart beyond what is produced.
		return func() { _ = airplaySeekTo(s, seconds, epoch) }
	}
	if client := s.activeChromecastPlaybackClient(); client != nil {
		if s.mediaDuration > 0 {
			chromecastTranscodedSeek(s, seconds)
			return nil
		}
		return func() {
			if err := client.Seek(seconds); err == nil {
				s.notifyMPRISSeek(seconds)
			}
		}
	}
	tv := s.tvdata
	if tv == nil || tv.ControlURL == "" {
		return nil
	}
	finishSeek := s.beginDLNASeek(tv)
	return func() {
		defer finishSeek()
		if tv.Transcode {
			restartDLNATranscode(s, tv, seconds, epoch)
			return
		}
		if err := tv.SeekSoapCall(utils.SecondsToClockTime(seconds)); err != nil {
			return
		}
		s.noteDLNASeek(tv, seconds, 0)
		s.notifyMPRISSeek(seconds)
	}
}
