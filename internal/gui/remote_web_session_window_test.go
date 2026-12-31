//go:build !(android || ios)

package gui

import (
	"reflect"
	"slices"
	"testing"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/canvas"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
)

func TestRemoteFailureLabelExplainsPortConflict(t *testing.T) {
	t.Parallel()
	if got := remoteFailureLabel(remoteFailureAddressInUse); got != "the selected port is already in use" {
		t.Fatalf("label = %q", got)
	}
}

func TestRemoteWebSessionDialogCloseKeepsSessionRunning(t *testing.T) {
	app := test.NewApp()
	defer app.Quit()

	mainWindow := app.NewWindow("main")
	manager := newRemoteSessionManager()
	manager.mu.Lock()
	manager.state = remoteSessionRunning
	manager.mu.Unlock()
	screen := &FyneScreen{Current: mainWindow, remoteSession: manager}

	fyne.DoAndWait(screen.openRemoteWebSessionDialog)
	if screen.remoteDialog == nil {
		t.Fatal("remote dialog is nil")
	}
	if got := len(mainWindow.Canvas().Overlays().List()); got != 1 {
		t.Fatalf("main window overlays = %d, want 1", got)
	}

	closeButton := findRemoteDialogButton(mainWindow.Canvas().Overlays().Top(), "Close")
	if closeButton == nil {
		t.Fatal("Close button not found")
	}
	test.Tap(closeButton)
	fyne.DoAndWait(func() {})

	if screen.remoteDialog != nil {
		t.Fatal("remote dialog retained after Close")
	}
	if got := len(mainWindow.Canvas().Overlays().List()); got != 0 {
		t.Fatalf("main window overlays after Close = %d, want 0", got)
	}
	if got := manager.Snapshot().State; got != remoteSessionRunning {
		t.Fatalf("session state after Close = %q, want %q", got, remoteSessionRunning)
	}
}

func TestRemoteWebSessionDialogCloseClearsFailure(t *testing.T) {
	app := test.NewApp()
	defer app.Quit()

	mainWindow := app.NewWindow("main")
	manager := newRemoteSessionManager()
	manager.mu.Lock()
	manager.state = remoteSessionFailed
	manager.lastError = remoteFailureAddressInUse
	manager.mu.Unlock()
	screen := &FyneScreen{Current: mainWindow, remoteSession: manager}

	fyne.DoAndWait(screen.openRemoteWebSessionDialog)
	closeButton := findRemoteDialogButton(mainWindow.Canvas().Overlays().Top(), "Close")
	if closeButton == nil {
		t.Fatal("Close button not found")
	}
	test.Tap(closeButton)
	fyne.DoAndWait(func() {})

	snapshot := manager.Snapshot()
	if snapshot.State != remoteSessionStopped {
		t.Fatalf("state after Close = %q, want %q", snapshot.State, remoteSessionStopped)
	}
	if snapshot.LastError != "" {
		t.Fatalf("last error after Close = %q", snapshot.LastError)
	}
}

func TestRemoteWebSessionDialogStateLayoutDoesNotShift(t *testing.T) {
	app := test.NewApp()
	defer app.Quit()

	mainWindow := app.NewWindow("main")
	measure := func(state remoteSessionState, url, lastError, buttonText string) (fyne.Size, fyne.Position) {
		manager := newRemoteSessionManager()
		manager.mu.Lock()
		manager.state = state
		manager.url = url
		manager.lastError = lastError
		manager.mu.Unlock()
		screen := &FyneScreen{Current: mainWindow, remoteSession: manager}

		var size fyne.Size
		var position fyne.Position
		fyne.DoAndWait(func() {
			screen.openRemoteWebSessionDialog()
			size = screen.remoteDialog.MinSize()
			button := findRemoteDialogButton(mainWindow.Canvas().Overlays().Top(), buttonText)
			if button == nil {
				t.Fatalf("%s button not found; buttons: %v", buttonText, remoteDialogButtonTexts(mainWindow.Canvas().Overlays().Top()))
			}
			position = button.Position()
			screen.remoteDialog.Dismiss()
		})
		return size, position
	}

	runningSize, runningButton := measure(remoteSessionRunning, "http://127.0.0.1:9666/", "", "Stop Session")
	failedSize, failedButton := measure(remoteSessionFailed, "", remoteFailureAddressInUse, "Start Session")
	if failedSize.Height != runningSize.Height {
		t.Fatalf("failed dialog height = %v, running = %v", failedSize.Height, runningSize.Height)
	}
	if failedButton.Y != runningButton.Y {
		t.Fatalf("failed action Y = %v, running = %v", failedButton.Y, runningButton.Y)
	}
}

func TestRemoteLANURL(t *testing.T) {
	t.Parallel()
	tt := []struct {
		name, address, port, want string
	}{
		{"address and port", "192.168.1.20", "9666", "http://192.168.1.20:9666/"},
		{"empty port uses default", "192.168.1.20", " ", "http://192.168.1.20:9666/"},
		{"no address", "", "9666", ""},
		{"unavailable address", "192.168.1.20 (unavailable)", "9666", ""},
		{"port zero", "192.168.1.20", "0", ""},
		{"port out of range", "192.168.1.20", "65536", ""},
		{"pasted text", "192.168.1.20", "96a", ""},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteLANURL(tc.address, tc.port); got != tc.want {
				t.Fatalf("URL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRemoteWebSessionDialogQRCodeFollowsNetworkSettings(t *testing.T) {
	addresses := currentLANAddresses()
	if len(addresses) == 0 {
		t.Skip("no LAN address")
	}
	app := test.NewApp()
	defer app.Quit()
	app.Preferences().SetString(remoteAddressPref, addresses[0])

	mainWindow := app.NewWindow("main")
	manager := newRemoteSessionManager()
	screen := &FyneScreen{Current: mainWindow, remoteSession: manager}
	fyne.DoAndWait(screen.openRemoteWebSessionDialog)

	overlay := mainWindow.Canvas().Overlays().Top()
	exposure := findRemoteDialogObject(overlay, func(s *widget.Select) bool { return slices.Contains(s.Options, "Local network") })
	port := findRemoteDialogObject(overlay, func(*numericalEntry) bool { return true })
	code := findRemoteDialogObject(overlay, func(*canvas.Image) bool { return true })
	codeArea := findRemoteDialogObject(overlay, func(c *fyne.Container) bool { return slices.Contains(c.Objects, fyne.CanvasObject(code)) })
	if exposure == nil || port == nil || code == nil || codeArea == nil {
		t.Fatal("network controls not found")
	}
	size := screen.remoteDialog.MinSize()

	steps := []struct {
		name    string
		do      func()
		wantURL string
	}{
		{"this computer", func() {}, ""},
		{"local network", func() { exposure.SetSelected("Local network") }, remoteLANURL(addresses[0], remoteDefaultPort)},
		{"port changed", func() { port.SetText("8080") }, remoteLANURL(addresses[0], "8080")},
		{"invalid port", func() { port.SetText("99999") }, ""},
		{"port fixed", func() { port.SetText("8081") }, remoteLANURL(addresses[0], "8081")},
		{"back to this computer", func() { exposure.SetSelected("This computer") }, ""},
	}
	for _, step := range steps {
		fyne.DoAndWait(step.do)
		if got := codeArea.Visible(); got != (step.wantURL != "") {
			t.Fatalf("%s: QR code visible = %v", step.name, got)
		}
		if got := screen.remoteDialog.MinSize().Height; got != size.Height {
			t.Fatalf("%s: dialog height = %v, want %v", step.name, got, size.Height)
		}
		if step.wantURL == "" {
			continue
		}
		want, err := newRemoteSessionQRCode(step.wantURL)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(code.Image, blurRemoteSessionQRCode(want.image)) {
			t.Fatalf("%s: QR code is not a blurred %s", step.name, step.wantURL)
		}
	}
}

func TestRemoteWebSessionDialogQRCodeScansOnlyWhileRunning(t *testing.T) {
	const url = "http://192.168.1.20:9666/"
	want, err := newRemoteSessionQRCode(url)
	if err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		state           remoteSessionState
		url             string
		wantSharp, hint bool
	}{
		{remoteSessionStopped, "", false, true},
		{remoteSessionStarting, "", false, false},
		{remoteSessionRunning, url, true, false},
		{remoteSessionStopping, url, false, false},
	}
	for _, tc := range tt {
		t.Run(string(tc.state), func(t *testing.T) {
			app := test.NewApp()
			defer app.Quit()
			app.Preferences().SetString(remoteExposurePref, remoteExposureLAN)

			mainWindow := app.NewWindow("main")
			manager := newRemoteSessionManager()
			manager.mu.Lock()
			manager.state = tc.state
			manager.url = tc.url
			manager.mu.Unlock()
			screen := &FyneScreen{Current: mainWindow, remoteSession: manager}
			fyne.DoAndWait(screen.openRemoteWebSessionDialog)

			overlay := mainWindow.Canvas().Overlays().Top()
			code := findRemoteDialogObject(overlay, func(*canvas.Image) bool { return true })
			hint := findRemoteDialogObject(overlay, func(text *canvas.Text) bool { return text.Text == "Start session first" })
			if code == nil || hint == nil {
				t.Fatal("QR code or hint not found")
			}
			if got := reflect.DeepEqual(code.Image, want.image); got != tc.wantSharp {
				t.Fatalf("scannable = %v, want %v", got, tc.wantSharp)
			}
			if got := hint.Visible(); got != tc.hint {
				t.Fatalf("hint visible = %v, want %v", got, tc.hint)
			}
		})
	}
}

func findRemoteDialogObject[T fyne.CanvasObject](object fyne.CanvasObject, match func(T) bool) T {
	var none T
	if typed, ok := object.(T); ok && match(typed) {
		return typed
	}
	var children []fyne.CanvasObject
	switch typed := object.(type) {
	case *widget.PopUp:
		children = []fyne.CanvasObject{typed.Content}
	case *sectionCard:
		children = []fyne.CanvasObject{typed.content}
	case *fyne.Container:
		children = typed.Objects
	}
	for _, child := range children {
		if found := findRemoteDialogObject(child, match); any(found) != any(none) {
			return found
		}
	}
	return none
}

func remoteDialogButtonTexts(object fyne.CanvasObject) []string {
	var texts []string
	switch typed := object.(type) {
	case *widget.Button:
		return []string{typed.Text}
	case *widget.PopUp:
		return remoteDialogButtonTexts(typed.Content)
	case *widget.Card:
		return remoteDialogButtonTexts(typed.Content)
	case *sectionCard:
		return remoteDialogButtonTexts(typed.content)
	case *fyne.Container:
		for _, child := range typed.Objects {
			texts = append(texts, remoteDialogButtonTexts(child)...)
		}
	}
	return texts
}

func findRemoteDialogButton(object fyne.CanvasObject, text string) *widget.Button {
	switch typed := object.(type) {
	case *widget.Button:
		if typed.Text == text {
			return typed
		}
	case *widget.PopUp:
		return findRemoteDialogButton(typed.Content, text)
	case *widget.Card:
		return findRemoteDialogButton(typed.Content, text)
	case *sectionCard:
		return findRemoteDialogButton(typed.content, text)
	case *fyne.Container:
		for _, child := range typed.Objects {
			if button := findRemoteDialogButton(child, text); button != nil {
				return button
			}
		}
	}
	return nil
}

func TestRemoteLeaseReleaseKeepsModesExclusive(t *testing.T) {
	tt := []struct {
		name       string
		screencast bool
		wantRTMP   bool
	}{
		{"idle restores RTMP", false, true},
		{"desktop cast keeps RTMP disabled", true, false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewApp()
			defer app.Quit()
			screen := &FyneScreen{
				Current:            app.NewWindow("main"),
				remoteSession:      newRemoteSessionManager(),
				PlayPause:          widget.NewButton("", nil),
				Stop:               widget.NewButton("", nil),
				VolumeUp:           widget.NewButton("", nil),
				VolumeDown:         widget.NewButton("", nil),
				MuteUnmute:         widget.NewButton("", nil),
				SlideBar:           &tappedSlider{Slider: widget.NewSlider(0, 100)},
				ScreencastCheckBox: widget.NewCheck("", nil),
				rtmpServerCheck:    widget.NewCheck("", nil),
				Screencast:         tc.screencast,
				ffmpegPath:         "ffmpeg",
				ffmpegCheckPath:    "ffmpeg",
				ffmpegCheckValid:   true,
			}
			screen.rtmpServerCheck.Disable()

			screen.recomputeRendererControls()
			fyne.DoAndWait(func() {})

			if got := !screen.rtmpServerCheck.Disabled(); got != tc.wantRTMP {
				t.Fatalf("RTMP enabled = %v, want %v", got, tc.wantRTMP)
			}
		})
	}
}
