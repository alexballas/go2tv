package gui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/dialog"
	"github.com/alexballas/refyne/v2/driver/mobile"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/logging"
)

var (
	errNoPairingWindow = errors.New("no window to show the AirPlay pairing dialog")
	// errWrongAirPlayPassword marks a password pairing out of attempts.
	errWrongAirPlayPassword = errors.New("wrong AirPlay password")
)

// pairingView is what the pairing dialog shows for one stage.
type pairingView struct {
	text      string
	pinWanted bool // PIN entry and Pair button usable
	clearPIN  bool
}

// pairingFlow bridges airplaycast.Pair's Stage and PIN callbacks to a UI:
// stages become views, and a PIN typed in the UI reaches the waiting PIN call.
// With password set, the receiver's AirPlay password takes the PIN's place.
type pairingFlow struct {
	name     string
	password bool
	show     func(pairingView) // called from Pair's goroutine
	pins     chan string
	waiting  atomic.Bool // a PIN call waits for submit
	wrong    bool        // last PIN was rejected; Pair's goroutine only
}

func newPairingFlow(name string, password bool, show func(pairingView)) *pairingFlow {
	return &pairingFlow{name: name, password: password, show: show, pins: make(chan string, 1)}
}

// submit hands pin to the waiting PIN call. It reports false when no PIN is
// wanted yet or pin cannot be submitted (see valid).
func (f *pairingFlow) submit(pin string) bool {
	if !f.valid(pin) || !f.waiting.CompareAndSwap(true, false) {
		return false
	}
	f.pins <- pin
	return true
}

// valid reports whether s can be submitted: a full PIN, or any non-empty
// password.
func (f *pairingFlow) valid(s string) bool {
	if f.password {
		return s != ""
	}
	return airplaycast.ValidPIN(s)
}

// startText is what the dialog shows before the first stage.
func (f *pairingFlow) startText() string {
	if f.password {
		return fmt.Sprintf(lang.L("Enter the AirPlay password of %s."), f.name)
	}
	return fmt.Sprintf(lang.L("Requesting a PIN from %s… If asked, accept the AirPlay request there."), f.name)
}

func (f *pairingFlow) stage(s airplaycast.PairStage) {
	if f.password {
		f.passwordStage(s)
		return
	}
	v := pairingView{}
	switch s {
	case airplaycast.WaitingAccept:
		v.text = fmt.Sprintf(lang.L("Requesting a PIN from %s… If asked, accept the AirPlay request there."), f.name)
		if f.wrong {
			v.text = fmt.Sprintf(lang.L("Wrong PIN. Requesting a new PIN from %s…"), f.name)
		}
	case airplaycast.EnterPIN:
		v.text = fmt.Sprintf(lang.L("Enter the PIN shown on %s."), f.name)
		if f.wrong {
			v.text = fmt.Sprintf(lang.L("Wrong PIN. Enter the new PIN shown on %s."), f.name)
		}
		v.pinWanted, v.clearPIN = true, true
		f.waiting.Store(true)
	case airplaycast.Verifying:
		v.text = lang.L("Verifying PIN…")
		f.wrong = false
	case airplaycast.WrongPIN:
		f.wrong = true
		v.text = fmt.Sprintf(lang.L("Wrong PIN. Requesting a new PIN from %s…"), f.name)
	default:
		return
	}
	if f.show != nil {
		f.show(v)
	}
}

// passwordStage is stage for a password receiver: nothing shows a PIN, and
// WaitingAccept only comes when the receiver holds the check behind its
// accept prompt.
func (f *pairingFlow) passwordStage(s airplaycast.PairStage) {
	v := pairingView{}
	switch s {
	case airplaycast.WaitingAccept:
		v.text = fmt.Sprintf(lang.L("Accept the AirPlay request on %s"), f.name)
	case airplaycast.EnterPIN:
		v.text = fmt.Sprintf(lang.L("Enter the AirPlay password of %s."), f.name)
		if f.wrong {
			v.text = lang.L("Wrong password. Try again.")
		}
		v.pinWanted, v.clearPIN = true, true
		f.waiting.Store(true)
	case airplaycast.Verifying:
		v.text = lang.L("Verifying password…")
		f.wrong = false
	case airplaycast.WrongPIN:
		f.wrong = true
		v.text = lang.L("Wrong password. Try again.")
	default:
		return
	}
	if f.show != nil {
		f.show(v)
	}
}

func (f *pairingFlow) pin(ctx context.Context) (string, error) {
	defer f.waiting.Store(false)
	select {
	case p := <-f.pins:
		return p, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// run calls pair with cfg wired to this flow.
func (f *pairingFlow) run(ctx context.Context, cfg airplaycast.PairConfig,
	pair func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error)) (airplaycreds.Record, error) {
	cfg.Stage, cfg.PIN, cfg.Password = f.stage, f.pin, f.password
	return pair(ctx, cfg)
}

// pinEntry accepts up to airplaycast.PINLength digits and asks mobile platforms
// for the number keyboard.
type pinEntry struct {
	widget.Entry
}

func newPINEntry() *pinEntry {
	e := &pinEntry{}
	e.PlaceHolder = "0000"
	e.ExtendBaseWidget(e)
	return e
}

func (e *pinEntry) TypedRune(r rune) {
	if r < '0' || r > '9' || utf8.RuneCountInString(e.Text) >= airplaycast.PINLength {
		return
	}
	e.Entry.TypedRune(r)
}

func (e *pinEntry) TypedShortcut(s fyne.Shortcut) {
	if paste, ok := s.(*fyne.ShortcutPaste); ok {
		if paste.Clipboard != nil {
			for _, r := range paste.Clipboard.Content() {
				e.TypedRune(r)
			}
		}
		return
	}
	e.Entry.TypedShortcut(s)
}

// Keyboard implements mobile.Keyboardable.
func (e *pinEntry) Keyboard() mobile.KeyboardType {
	return mobile.NumberKeyboard
}

// pairingDialog is the PIN or password dialog; every method runs on the UI
// thread.
type pairingDialog struct {
	d         *dialog.CustomDialog
	status    *widget.Label
	field     pairingField // the entry widget in the dialog, for focus
	entry     *widget.Entry
	valid     func(string) bool
	pair      *widget.Button
	pinWanted bool
	closed    bool
}

type pairingField interface {
	fyne.CanvasObject
	fyne.Focusable
}

func (p *pairingDialog) open(screen *FyneScreen, device devType, flow *pairingFlow, cancel context.CancelFunc) {
	p.status = widget.NewLabel(flow.startText())
	p.status.Wrapping = fyne.TextWrapWord
	p.valid = flow.valid
	switch {
	case flow.password:
		p.entry = widget.NewPasswordEntry()
		p.field = p.entry
	default:
		pin := newPINEntry()
		p.entry, p.field = &pin.Entry, pin
	}
	p.entry.Disable()
	p.pair = widget.NewButton(lang.L("Pair"), nil)
	p.pair.Importance = widget.HighImportance
	p.pair.Disable()
	submit := func() {
		if flow.submit(p.entry.Text) {
			p.pinWanted = false
			p.entry.Disable()
			p.pair.Disable()
		}
	}
	p.pair.OnTapped = submit
	p.entry.OnSubmitted = func(string) { submit() }
	p.entry.OnChanged = func(string) { p.refreshPair() }
	cancelButton := widget.NewButton(lang.L("Cancel"), nil)

	content := container.NewVBox(p.status, p.field)
	p.d = dialog.NewCustomWithoutButtons(fmt.Sprintf(lang.L("Pair with %s"), device.name), content, screen.Current)
	p.d.SetButtons([]fyne.CanvasObject{cancelButton, p.pair})
	cancelButton.OnTapped = p.d.Hide
	resumeHotkeys := suspendHotkeys(screen)
	var once sync.Once
	p.d.SetOnClosed(func() {
		once.Do(func() {
			p.closed = true
			cancel()
			resumeHotkeys()
		})
	})
	width := float32(380)
	if size := screen.Current.Canvas().Size(); size.Width > 0 && size.Width-32 < width {
		width = size.Width - 32
	}
	p.d.Resize(fyne.NewSize(width, p.d.MinSize().Height))
	p.d.Show()
}

func (p *pairingDialog) refreshPair() {
	if p.pair == nil {
		return
	}
	if p.pinWanted && p.valid(p.entry.Text) {
		p.pair.Enable()
		return
	}
	p.pair.Disable()
}

func (p *pairingDialog) show(v pairingView, canvas fyne.Canvas) {
	if p.d == nil || p.closed {
		return
	}
	p.status.SetText(v.text)
	p.pinWanted = v.pinWanted
	if v.clearPIN {
		p.entry.SetText("")
	}
	if v.pinWanted {
		p.entry.Enable()
		if canvas != nil {
			canvas.Focus(p.field)
		}
	} else {
		p.entry.Disable()
	}
	p.refreshPair()
}

func (p *pairingDialog) close() {
	if p.d != nil && !p.closed {
		p.d.Hide()
	}
}

// runAirPlayPairing pairs with device through a PIN dialog, or a password
// dialog when password is set, and saves the credentials or password.
// Closing the dialog or cancelling ctx returns context.Canceled. Call it from
// a goroutine, never the UI thread.
func runAirPlayPairing(ctx context.Context, screen *FyneScreen, device devType, password bool) error {
	if screen == nil || screen.Current == nil {
		return fmt.Errorf("runAirPlayPairing: %w", errNoPairingWindow)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ui := &pairingDialog{}
	canvas := screen.Current.Canvas()
	flow := newPairingFlow(device.name, password, func(v pairingView) {
		fyne.Do(func() { ui.show(v, canvas) })
	})
	fyne.Do(func() { ui.open(screen, device, flow, cancel) })
	stop := context.AfterFunc(ctx, func() { fyne.Do(ui.close) })
	defer stop()

	info, _ := devices.AirPlayReceiverFor(device.id, device.addr)
	_, err := flow.run(ctx, airplaycast.PairConfig{
		Addr:      device.addr,
		Name:      device.name,
		PairingID: device.id,
		DeviceID:  info.DeviceID,
		Store:     airplayCredentialStore(screen),
		Logger:    logging.NewJSON(screen.Debug),
		Probe:     airplayProbe,
	}, airplaycast.Pair)
	fyne.Do(ui.close)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("runAirPlayPairing: %w", context.Canceled)
	case password && errors.Is(err, airplay.ErrWrongPIN):
		return fmt.Errorf("runAirPlayPairing: %w: %w", errWrongAirPlayPassword, err)
	}
	return fmt.Errorf("runAirPlayPairing: %w", err)
}

// airplayPairingRow is one row of the pairings list: rec's name and a Forget
// button that calls forget once the user confirms. Called on the UI thread.
func airplayPairingRow(w fyne.Window, rec airplaycreds.Record, forget func()) fyne.CanvasObject {
	name := airplayPairingName(rec)
	label := widget.NewLabel(name)
	label.Truncation = fyne.TextTruncateEllipsis
	button := widget.NewButtonWithIcon(lang.L("Forget"), theme.DeleteIcon(), func() {
		dialog.ShowConfirm(lang.L("Forget AirPlay pairing"), airplayForgetPrompt(rec, name), func(ok bool) {
			if ok {
				forget()
			}
		}, w)
	})
	button.Importance = widget.LowImportance
	if rec.ReceiverID == "" {
		// Forget works by pairing id only.
		button.Disable()
	}
	return container.NewBorder(nil, nil, nil, button, label)
}
