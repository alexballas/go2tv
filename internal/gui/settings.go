//go:build !(android || ios)

package gui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/container"
	fynedialog "github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/layout"
	"github.com/alexballas/refyne/v2/storage"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	xfilepicker "github.com/alexballas/xfilepicker/dialog"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/rtmp"
	"go2tv.app/go2tv/v2/utils"
)

type numericalEntry struct {
	widget.Entry
}

func newNumericalEntry() *numericalEntry {
	e := &numericalEntry{}
	e.ExtendBaseWidget(e)
	return e
}

func (e *numericalEntry) TypedRune(r rune) {
	if r >= '0' && r <= '9' {
		e.Entry.TypedRune(r)
	}
}

func ffmpegDirDisplayPath(pref string) string {
	pref = strings.TrimSpace(pref)
	if pref == "" {
		path, err := utils.ResolveFFmpegPath("")
		if err != nil {
			return ""
		}
		return filepath.ToSlash(filepath.Dir(path))
	}

	if info, err := os.Stat(pref); err == nil {
		if info.IsDir() {
			return filepath.ToSlash(pref)
		}

		return filepath.ToSlash(filepath.Dir(pref))
	}

	path, err := utils.ResolveFFmpegPath(pref)
	if err != nil {
		return filepath.ToSlash(pref)
	}

	return filepath.ToSlash(filepath.Dir(path))
}

func newSettingsField(label string, control fyne.CanvasObject) fyne.CanvasObject {
	return newSettingsRow(widget.NewLabel(label), control)
}

func newSettingsRow(label, control fyne.CanvasObject) fyne.CanvasObject {
	return container.New(
		&settingsRowLayout{stacked: true},
		label,
		control,
	)
}

func newSettingsSection(title string, content fyne.CanvasObject) fyne.CanvasObject {
	return container.NewVBox(
		widget.NewLabelWithStyle(title, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		content,
	)
}

func (s *FyneScreen) setAutoPlaySameTypes(enabled bool) {
	fyne.CurrentApp().Preferences().SetBool("AutoPlaySameTypes", enabled)
	s.SkinNextOnlySameTypes = enabled
	s.refreshTraversalControls()
}

func settingsWindow(s *FyneScreen) fyne.CanvasObject {
	w := s.Current

	dropdownTheme := widget.NewSelect([]string{lang.L("System Default"), lang.L("Light"), lang.L("Dark")}, parseTheme(s))

	dropdownLanguage := widget.NewSelect([]string{lang.L("System Default"), "English", "中文(简体)"}, parseLanguage(s))
	selectedLanguage := fyne.CurrentApp().Preferences().StringWithFallback("Language", "System Default")

	if selectedLanguage == "System Default" {
		selectedLanguage = lang.L("System Default")
	}

	dropdownLanguage.PlaceHolder = selectedLanguage

	themeName := lang.L(fyne.CurrentApp().Preferences().StringWithFallback("Theme", "System Default"))
	dropdownTheme.PlaceHolder = themeName

	ffmpegTextEntry := widget.NewEntry()
	var updatingFFmpegEntry bool

	rememberPlaybackPositionCheck := widget.NewCheck(lang.L("Remember Playback Position"), func(enabled bool) {
		fyne.CurrentApp().Preferences().SetBool(rememberPlaybackPositionPref, enabled)
	})
	rememberPlaybackPositionCheck.SetChecked(
		fyne.CurrentApp().Preferences().BoolWithFallback(rememberPlaybackPositionPref, false),
	)
	disableVersionNotificationsCheck := widget.NewCheck(lang.L("Disable Future Version Notifications"), func(disabled bool) {
		fyne.CurrentApp().Preferences().SetBool(disableVersionNotificationsPref, disabled)
	})
	disableVersionNotificationsCheck.SetChecked(
		fyne.CurrentApp().Preferences().BoolWithFallback(disableVersionNotificationsPref, false),
	)
	clearPlaybackHistoryButton := widget.NewButtonWithIcon(lang.L("Clear Playback History"), theme.DeleteIcon(), func() {
		store := currentResumeStore()
		if store == nil {
			return
		}

		if err := store.clear(); err != nil {
			fynedialog.ShowError(err, w)
			return
		}

		s.clearResumeSession()
		fynedialog.ShowInformation(lang.L("Playback History"), lang.L("Playback history cleared"), w)
	})
	ffmpegFolderReset := widget.NewButtonWithIcon("", theme.CancelIcon(), func() {
		fyne.CurrentApp().Preferences().SetString("ffmpeg", "")
		path := ffmpegDirDisplayPath("")
		updatingFFmpegEntry = true
		ffmpegTextEntry.SetText(path)
		updatingFFmpegEntry = false
		s.ffmpegPath, _ = utils.ResolveFFmpegPath("")
		s.markFFmpegPathChanged()
		s.updateChromecastSubtitleAvailability(s.ffmpegStatus())
		// Drop tracks found with the previous binary and re-probe.
		s.refreshAudioPicker()
	})

	ffmpegFolderSelect := widget.NewButtonWithIcon("", theme.FolderOpenIcon(), func() {
		var resumeHotkeys func()
		xfilepicker.SetFFmpegPath(s.ffmpegPath)
		fd := xfilepicker.NewFolderOpen(func(lu fyne.ListableURI, err error) {
			if resumeHotkeys != nil {
				defer resumeHotkeys()
			}
			if err != nil {
				fynedialog.ShowError(err, w)
				return
			}
			if lu == nil {
				return
			}

			p := filepath.ToSlash(storage.LocalPath(lu))
			ffmpegTextEntry.SetText(p)
		}, w)

		if f, ok := fd.(xfilepicker.FilePicker); ok {
			ffmpegDir := strings.TrimSpace(ffmpegTextEntry.Text)
			if ffmpegDir != "" {
				ffmpegURI := storage.NewFileURI(filepath.FromSlash(ffmpegDir))
				ffmpegLister, err := storage.ListerForURI(ffmpegURI)
				if err == nil {
					f.SetLocation(ffmpegLister)
				}
			}
		}

		resumeHotkeys = suspendHotkeys(s)
		showFilePicker(fd, w)
	})

	ffmpegRightButtons := container.NewHBox(ffmpegFolderSelect, ffmpegFolderReset)
	ffmpegPathControls := container.New(layout.NewBorderLayout(nil, nil, nil, ffmpegRightButtons), ffmpegRightButtons, ffmpegTextEntry)

	ffmpegTextEntry.Text = ffmpegDirDisplayPath(fyne.CurrentApp().Preferences().String("ffmpeg"))
	ffmpegTextEntry.Refresh()

	ffmpegTextEntry.OnChanged = func(update string) {
		if updatingFFmpegEntry {
			return
		}

		if strings.TrimSpace(update) == "" {
			s.ffmpegPath = ""
		} else if path, err := utils.ResolveFFmpegPath(update); err == nil {
			s.ffmpegPath = path
		} else {
			s.ffmpegPath = update
		}
		fyne.CurrentApp().Preferences().SetString("ffmpeg", update)
		s.markFFmpegPathChanged()
		s.updateChromecastSubtitleAvailability(s.ffmpegStatus())
		// Drop tracks found with the previous binary and re-probe.
		s.refreshAudioPicker()
	}

	debugExport := widget.NewButton(lang.L("Export Diagnostics"), func() {
		showDiagnosticsSaveDialog(s)
	})

	gaplessdropdown := widget.NewSelect([]string{lang.L("Enabled"), lang.L("Disabled")}, func(ss string) {
		var selection string
		if lang.L("Enabled") == ss {
			selection = "Enabled"
		}

		if lang.L("Disabled") == ss {
			selection = "Disabled"
		}

		if selection == "Enabled" && fyne.CurrentApp().Preferences().StringWithFallback("Gapless", "Disabled") == "Disabled" {
			fynedialog.ShowInformation(lang.L("DLNA Gapless Playback"), lang.L(`Some DLNA devices don't support gapless playback. If 'Auto-Play Next File' isn't working properly, try turning it off.`), w)
		}

		fyne.CurrentApp().Preferences().SetString("Gapless", selection)
		// Re-enabling is an explicit retry of renderers disabled after failures.
		s.dlnaQueueMu.Lock()
		s.dlnaGaplessUnavailable, s.dlnaGaplessStrikes = nil, nil
		s.dlnaQueueMu.Unlock()
		if s.NextMediaCheck.Checked {
			target := traversalPlaybackTarget(s)
			go func() {
				switch selection {
				case "Enabled":
					switch s.getScreenState() {
					case "Playing", "Paused":
						if target.device.deviceType == devices.DeviceTypeDLNA {
							_, _ = queueNext(s, false)
						}
					}
				case "Disabled":
					// We're disabling gapless playback. If for some reason
					// we fail to clear the NextURI it would be best to stop and
					// avoid inconsistencies where gapless playback appears disabled
					// but in reality it's not.
					if target.device.deviceType == devices.DeviceTypeDLNA {
						_, err := queueNext(s, true)
						if err != nil && !errors.Is(err, context.Canceled) {
							stopAction(s)
						}
					}
				}
			}()
		}
	})
	gaplessOption := fyne.CurrentApp().Preferences().StringWithFallback("Gapless", "Disabled")
	gaplessdropdown.SetSelected(lang.L(gaplessOption))

	dropdownTheme.Refresh()

	sameTypeAutoNextCheck := widget.NewCheck(lang.L("Only Auto-Play Same File Types"), func(b bool) {
		s.setAutoPlaySameTypes(b)
	})

	sameTypeAutoNextOption := fyne.CurrentApp().Preferences().BoolWithFallback("AutoPlaySameTypes", true)
	sameTypeAutoNextCheck.SetChecked(sameTypeAutoNextOption)

	imageAutoSkipCurrent := widget.NewLabel("")
	imageAutoSkipSlider := widget.NewSlider(0, imageAutoSkipSecondsMax)
	imageAutoSkipSlider.Step = 1

	setImageAutoSkipCurrent := func(seconds int) {
		if seconds == 0 {
			imageAutoSkipCurrent.SetText(lang.L("Disabled"))
			return
		}

		imageAutoSkipCurrent.SetText(fmt.Sprintf("%ds", seconds))
	}

	initialImageAutoSkip := getImageAutoSkipSecondsPref()
	imageAutoSkipSlider.SetValue(float64(initialImageAutoSkip))
	setImageAutoSkipCurrent(initialImageAutoSkip)

	imageAutoSkipSlider.OnChanged = func(v float64) {
		rawSeconds := int(v + 0.5)
		seconds := clampImageAutoSkipSeconds(rawSeconds)
		if seconds != rawSeconds {
			imageAutoSkipSlider.SetValue(float64(seconds))
			return
		}
		fyne.CurrentApp().Preferences().SetInt(imageAutoSkipSecondsPref, seconds)
		setImageAutoSkipCurrent(seconds)
		s.refreshImageAutoSkipTimer()
	}

	imageAutoSkipControls := container.NewBorder(nil, nil, nil, imageAutoSkipCurrent, imageAutoSkipSlider)

	rtmpPortEntry := newNumericalEntry()
	rtmpPortEntry.Text = fyne.CurrentApp().Preferences().StringWithFallback("RTMPPort", "1935")
	rtmpPortEntry.Validator = func(s string) error {
		port, err := strconv.Atoi(s)
		if err != nil {
			return errors.New("invalid port")
		}
		if port < 1024 || port > 65535 {
			return errors.New("port out of range (1024-65535)")
		}
		return nil
	}
	rtmpPortEntry.OnChanged = func(s string) {
		if err := rtmpPortEntry.Validate(); err == nil {
			fyne.CurrentApp().Preferences().SetString("RTMPPort", s)
		}
	}

	streamKeyEntry := widget.NewEntry()
	streamKeyEntry.Password = true
	streamKeyEntry.Text = fyne.CurrentApp().Preferences().StringWithFallback("RTMPStreamKey", "")
	if streamKeyEntry.Text == "" {
		streamKeyEntry.Text = rtmp.GenerateKey()
		fyne.CurrentApp().Preferences().SetString("RTMPStreamKey", streamKeyEntry.Text)
	}
	streamKeyEntry.OnChanged = func(s string) {
		fyne.CurrentApp().Preferences().SetString("RTMPStreamKey", s)
	}

	regenKeyBtn := widget.NewButton(lang.L("Regenerate"), func() {
		newKey := rtmp.GenerateKey()
		streamKeyEntry.SetText(newKey)
		fyne.CurrentApp().Preferences().SetString("RTMPStreamKey", newKey)
	})

	rtmpKeyContainer := container.NewBorder(nil, nil, nil, container.NewHBox(regenKeyBtn), streamKeyEntry)

	generalSettings := container.NewVBox(
		newSettingsField(lang.L("Theme"), dropdownTheme),
		newSettingsField(lang.L("Language"), dropdownLanguage),
		disableVersionNotificationsCheck,
	)

	playbackSettings := container.NewVBox(
		newChromecastSubtitleSettings(s),
		newSettingsRow(
			rememberPlaybackPositionCheck,
			container.NewHBox(clearPlaybackHistoryButton),
		),
		newSettingsField(lang.L("DLNA Gapless Playback"), gaplessdropdown),
		sameTypeAutoNextCheck,
		newSettingsField(lang.L("Image Auto-Skip Timeout"), imageAutoSkipControls),
	)

	rtmpSettings := container.NewVBox(
		newSettingsField(lang.L("RTMP Port"), rtmpPortEntry),
		newSettingsField(lang.L("RTMP Stream Key"), rtmpKeyContainer),
	)

	relaxedDiscovery, refreshRelaxedDiscovery := newRelaxedDiscoverySetting(s)
	s.refreshDiscoverySetting = refreshRelaxedDiscovery

	advancedSettings := container.NewVBox(
		newSettingsField("ffmpeg "+lang.L("Path"), ffmpegPathControls),
		relaxedDiscovery,
		newSettingsField(lang.L("Diagnostics"), container.NewHBox(debugExport)),
	)

	remoteSessionButton := widget.NewButton(lang.L("Open Session")+"…", func() {
		s.openRemoteWebSessionDialog()
	})
	airplayPairingsButton := widget.NewButton(lang.L("Manage…"), func() {
		showAirPlayPairingsDialog(s)
	})
	connectionSettings := container.NewVBox(
		newSettingsField(lang.L("Remote Web Session"), container.NewHBox(remoteSessionButton)),
		newSettingsField(lang.L("AirPlay Pairings"), container.NewHBox(airplayPairingsButton)),
		widget.NewAccordion(widget.NewAccordionItem(lang.L("RTMP Server"), rtmpSettings)),
	)

	settingsCategories := container.NewVBox(
		newSettingsSection(lang.L("General"), generalSettings),
		widget.NewSeparator(),
		newSettingsSection(lang.L("Playback"), playbackSettings),
		widget.NewSeparator(),
		newSettingsSection(lang.L("Connections"), connectionSettings),
		widget.NewSeparator(),
		widget.NewAccordion(widget.NewAccordionItem(lang.L("Advanced"), advancedSettings)),
	)

	return container.New(layout.NewCustomPaddedLayout(8, 8, 16, 16),
		container.New(settingsPanelLayout{}, settingsCategories))
}

// showAirPlayPairingsDialog lists the paired AirPlay receivers. Forget, after
// confirmation, drops a pairing: that receiver's next cast asks for a PIN
// (or its password).
func showAirPlayPairingsDialog(s *FyneScreen) {
	w := s.Current
	rows := container.NewVBox()
	var reload func()
	render := func(store airplaycreds.Store, recs []airplaycreds.Record, err error) {
		rows.RemoveAll()
		switch {
		case err != nil:
			rows.Add(widget.NewLabel(err.Error()))
		case len(recs) == 0:
			rows.Add(widget.NewLabel(lang.L("No paired AirPlay receivers")))
		}
		slices.SortFunc(recs, func(a, b airplaycreds.Record) int {
			return strings.Compare(strings.ToLower(airplayPairingName(a)), strings.ToLower(airplayPairingName(b)))
		})
		for _, rec := range recs {
			name := airplayPairingName(rec)
			forget := widget.NewButtonWithIcon(lang.L("Forget"), theme.DeleteIcon(), func() {
				fynedialog.ShowConfirm(lang.L("Forget AirPlay pairing"), airplayForgetPrompt(rec, name), func(ok bool) {
					if !ok {
						return
					}
					go func() {
						err := store.Forget(rec.ReceiverID)
						fyne.Do(func() {
							if err != nil {
								fynedialog.ShowError(err, w)
							}
							reload()
						})
					}()
				}, w)
			})
			forget.Importance = widget.LowImportance
			if rec.ReceiverID == "" {
				// Forget works by pairing id only.
				forget.Disable()
			}
			label := widget.NewLabel(name)
			label.Truncation = fyne.TextTruncateEllipsis
			rows.Add(container.NewBorder(nil, nil, nil, forget, label))
		}
		rows.Refresh()
	}
	reload = func() {
		go func() {
			// The store may read a file; keep it off the UI thread.
			store := airplayCredentialStore(s)
			var recs []airplaycreds.Record
			var err error
			if store != nil {
				recs, err = store.List()
			}
			fyne.Do(func() { render(store, recs, err) })
		}()
	}
	scroll := container.NewVScroll(rows)
	scroll.SetMinSize(fyne.NewSize(360, 180))
	fynedialog.NewCustom(lang.L("AirPlay Pairings"), lang.L("Done"), scroll, w).Show()
	reload()
}

// airplayPairingName is how the pairings list names a receiver.
func airplayPairingName(rec airplaycreds.Record) string {
	for _, name := range []string{rec.Name, rec.Addr, rec.ReceiverID, rec.DeviceID} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "AirPlay"
}

func showDiagnosticsSaveDialog(s *FyneScreen) {
	if !diagnosticsAvailable(s) {
		fynedialog.ShowInformation(lang.L("Diagnostics"), lang.L("No diagnostics available"), s.Current)
		return
	}

	var resumeHotkeys func()
	fd := xfilepicker.NewFileSave(func(writer fyne.URIWriteCloser, err error) {
		if resumeHotkeys != nil {
			defer resumeHotkeys()
		}
		if err != nil {
			fynedialog.ShowError(err, s.Current)
			return
		}
		if writer == nil {
			return
		}

		saveDiagnostics(writer, s)
	}, s.Current)

	if f, ok := fd.(interface{ SetFileName(string) }); ok {
		f.SetFileName(diagnosticsFileName())
	}

	if f, ok := fd.(xfilepicker.FilePicker); ok {
		cwd, err := os.Getwd()
		if err == nil {
			if lister, listerErr := storage.ListerForURI(storage.NewFileURI(cwd)); listerErr == nil {
				f.SetLocation(lister)
			}
		}
	}

	resumeHotkeys = suspendHotkeys(s)
	showFilePicker(fd, s.Current)
}

func saveDiagnostics(f fyne.URIWriteCloser, s *FyneScreen) {
	w := s.Current
	defer f.Close()

	if err := writeDiagnostics(f, s); err != nil {
		fynedialog.ShowError(err, w)
		return
	}

	fynedialog.ShowInformation(lang.L("Diagnostics"), lang.L("Saved to")+"... "+f.URI().String(), w)
}

func parseTheme(s *FyneScreen) func(string) {
	return func(t string) {
		switch t {
		case lang.L("Light"):
			fyne.CurrentApp().Settings().SetTheme(go2tvTheme{"Light"})
			fyne.CurrentApp().Preferences().SetString("Theme", "Light")
		case lang.L("Dark"):
			fyne.CurrentApp().Settings().SetTheme(go2tvTheme{"Dark"})
			fyne.CurrentApp().Preferences().SetString("Theme", "Dark")
		default:
			fyne.CurrentApp().Settings().SetTheme(go2tvTheme{"System Default"})
			fyne.CurrentApp().Preferences().SetString("Theme", "System Default")
		}
		if s != nil {
			if s.Current != nil {
				s.Current.Content().Refresh()
			}
			if s.NextMediaCheck != nil {
				s.NextMediaCheck.Refresh()
			}
			if s.LoopSelectedCheck != nil {
				s.LoopSelectedCheck.Refresh()
			}
			if s.TranscodeCheckBox != nil {
				s.TranscodeCheckBox.Refresh()
			}
			if s.ExternalMediaURL != nil {
				s.ExternalMediaURL.Refresh()
			}
			if s.CustomSubsCheck != nil {
				s.CustomSubsCheck.Refresh()
			}
		}
	}
}

func parseLanguage(s *FyneScreen) func(string) {
	w := s.Current
	return func(t string) {
		if t != fyne.CurrentApp().Preferences().StringWithFallback("Language", "System Default") {
			fynedialog.ShowInformation(lang.L("Update Language Preferences"), lang.L(`Please restart the application for the changes to take effect.`), w)
		}
		go func() {
			switch t {
			case "English":
				fyne.CurrentApp().Preferences().SetString("Language", "English")
			case "中文(简体)":
				fyne.CurrentApp().Preferences().SetString("Language", "中文(简体)")
			default:
				fyne.CurrentApp().Preferences().SetString("Language", "System Default")
			}
		}()
	}
}
