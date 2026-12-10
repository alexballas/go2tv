//go:build android || ios

package gui

import (
	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

func newMobileSettingsSection(title string, content fyne.CanvasObject) fyne.CanvasObject {
	return container.NewVBox(
		widget.NewLabelWithStyle(title, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		content,
	)
}

func mobileSettingsWindow(s *FyneScreen) (fyne.CanvasObject, func()) {
	app := fyne.CurrentApp()
	prefs := app.Preferences()

	themeSelect := widget.NewSelect(
		[]string{lang.L("System Default"), lang.L("Light"), lang.L("Dark")},
		func(selected string) {
			var themeName string
			switch selected {
			case lang.L("Light"):
				themeName = "Light"
			case lang.L("Dark"):
				themeName = "Dark"
			default:
				themeName = "System Default"
			}
			prefs.SetString("Theme", themeName)
			app.Settings().SetTheme(go2tvTheme{themeName})
		},
	)
	themeName := prefs.StringWithFallback("Theme", "System Default")
	themeSelect.SetSelected(lang.L(themeName))

	rememberPlayback := newWrappingCheck(lang.L("Remember Playback Position"), func(enabled bool) {
		prefs.SetBool(rememberPlaybackPositionPref, enabled)
	})
	rememberPlayback.SetChecked(prefs.BoolWithFallback(rememberPlaybackPositionPref, false))
	clearPlaybackHistory := widget.NewButtonWithIcon(lang.L("Clear Playback History"), theme.DeleteIcon(), func() {
		store := currentResumeStore()
		if store == nil {
			return
		}

		dialog.ShowConfirm(lang.L("Clear Playback History"), lang.L("Forget saved playback positions for all media?"), func(confirmed bool) {
			if !confirmed {
				return
			}
			if err := store.clear(); err != nil {
				dialog.ShowError(err, s.Current)
				return
			}

			s.clearResumeSession()
			dialog.ShowInformation(lang.L("Playback History"), lang.L("Playback history cleared"), s.Current)
		}, s.Current)
	})

	disableUpdates := newWrappingCheck(lang.L("Disable Future Version Notifications"), func(disabled bool) {
		prefs.SetBool(disableVersionNotificationsPref, disabled)
	})
	disableUpdates.SetChecked(prefs.BoolWithFallback(disableVersionNotificationsPref, false))

	relaxedDiscovery, refreshRelaxedDiscovery := newRelaxedDiscoverySetting(s)
	s.refreshDiscoverySetting = refreshRelaxedDiscovery

	generalSettings := container.NewVBox(
		widget.NewForm(widget.NewFormItem(lang.L("Theme"), themeSelect)),
		disableUpdates,
		relaxedDiscovery,
	)
	playbackSettings := container.NewVBox(
		newChromecastSubtitleSettings(s),
		rememberPlayback,
		container.NewHBox(clearPlaybackHistory),
	)
	airplayPairings, refreshAirPlayPairings := newMobileAirPlayPairings(s)
	settings := []fyne.CanvasObject{
		newMobileSettingsSection(lang.L("General"), generalSettings),
		widget.NewSeparator(),
		newMobileSettingsSection(lang.L("Playback"), playbackSettings),
		widget.NewSeparator(),
		newMobileSettingsSection(lang.L("AirPlay Pairings"), airplayPairings),
	}

	batterySettings, refreshBatterySettings := newBatteryOptimizationSettings()
	if batterySettings != nil {
		settings = append(settings, batterySettings)
	}

	return container.NewVBox(settings...), func() {
		refreshBatterySettings()
		refreshRelaxedDiscovery()
		refreshAirPlayPairings()
	}
}

// newMobileAirPlayPairings lists the paired AirPlay receivers, each with a
// confirmed Forget. The returned func reloads the list (pairing happens on
// the main tab). Both run on the UI thread.
func newMobileAirPlayPairings(s *FyneScreen) (fyne.CanvasObject, func()) {
	list := container.NewVBox()
	var reload func()
	reload = func() {
		list.RemoveAll()
		store := airplayCredentialStore(s)
		if store == nil {
			list.Add(widget.NewLabel(lang.L("No paired AirPlay receivers")))
			return
		}
		records, err := store.List()
		switch {
		case err != nil:
			msg := widget.NewLabel(err.Error())
			msg.Wrapping = fyne.TextWrapWord
			list.Add(msg)
			return
		case len(records) == 0:
			list.Add(widget.NewLabel(lang.L("No paired AirPlay receivers")))
			return
		}
		for _, record := range records {
			name := airplayPairingName(record)
			label := widget.NewLabel(name)
			label.Truncation = fyne.TextTruncateEllipsis
			forget := widget.NewButtonWithIcon(lang.L("Forget"), theme.DeleteIcon(), func() {
				dialog.ShowConfirm(lang.L("Forget AirPlay pairing"),
					airplayForgetPrompt(record, name),
					func(confirmed bool) {
						if !confirmed {
							return
						}
						if err := store.Forget(record.ReceiverID); err != nil {
							dialog.ShowError(err, s.Current)
						}
						reload()
					}, s.Current)
			})
			forget.Importance = widget.LowImportance
			if record.ReceiverID == "" {
				// Forget is keyed by the pairing identity.
				forget.Disable()
			}
			list.Add(container.NewBorder(nil, nil, nil, forget, label))
		}
	}
	reload()
	return list, reload
}

// airplayPairingName is how a pairing is listed: the receiver name, else
// its address, else its pairing id.
func airplayPairingName(record airplaycreds.Record) string {
	switch {
	case record.Name != "":
		return record.Name
	case record.Addr != "":
		return record.Addr
	}
	return record.ReceiverID
}
