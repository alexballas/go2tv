package gui

import (
	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
)

// chromecastBurnSubtitlesPref keeps its historic name; it covers AirPlay too.
const chromecastBurnSubtitlesPref = "BurnChromecastSubtitles"

func newChromecastSubtitleSettings(screen *FyneScreen) *wrappingCheck {
	prefs := fyne.CurrentApp().Preferences()
	burn := newWrappingCheck(lang.L("Burn Subtitles (Chromecast/AirPlay)"), nil)
	burn.SetChecked(prefs.BoolWithFallback(chromecastBurnSubtitlesPref, false))
	screen.burnSubtitlesCheck = burn
	screen.updateChromecastSubtitleAvailability(screen.ffmpegStatus())
	// Last: mobile builds Settings before the main window.
	burn.OnChanged = func(enabled bool) {
		prefs.SetBool(chromecastBurnSubtitlesPref, enabled)
		screen.refreshPlaybackReadiness() // the AirPlay note follows the choice
	}
	return burn
}

// Called on the UI thread, alongside the other FFmpeg-dependent controls.
func (screen *FyneScreen) updateChromecastSubtitleAvailability(ffmpegErr error) {
	burn := screen.burnSubtitlesCheck
	if burn == nil {
		return
	}
	if ffmpegErr != nil {
		burn.SetChecked(false)
		fyne.CurrentApp().Preferences().SetBool(chromecastBurnSubtitlesPref, false)
		burn.Disable()
		burn.SetToolTip(lang.L("ffmpeg is required. install it or update ffmpeg path in Settings"))
		return
	}
	burn.Enable()
	burn.SetToolTip(lang.L("Requires transcoding. Preserves ASS/SSA styling and embedded fonts, including torrent subtitles."))
}

// Capture once per load; changing settings must not change a running seek's mode.
func (screen *FyneScreen) captureChromecastSubtitleSettings() {
	prefs := fyne.CurrentApp().Preferences()
	screen.castBurnSubtitles = prefs.BoolWithFallback(chromecastBurnSubtitlesPref, false)
	if screen.castBurnSubtitles && screen.ffmpegStatus() != nil {
		if screen.playbackStartupContext().Err() != nil {
			return
		}
		screen.castBurnSubtitles = false
		prefs.SetBool(chromecastBurnSubtitlesPref, false)
	}
}
