package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/logging"
)

// airplayDefaultPort is the port airplaycast uses when an address has none.
const airplayDefaultPort = "7000"

// Test seams; nil means the airplay package defaults.
var (
	airplayDial  airplaycast.Dialer
	airplayProbe airplaycast.ProbeFunc
	// airplayPairing runs the interactive pairing, asking for the receiver's
	// password when password is set; runAirPlayPairing outside tests.
	airplayPairing = runAirPlayPairing
)

// airplaySession is FyneScreen's AirPlay state; airplayMu guards these
// fields. Lock order: airplayMu before mu. Actions are fenced by
// chromecastActionID, the cast-action generation for both Chromecast and
// AirPlay.
type airplaySession struct {
	airplayMu                sync.Mutex
	airplayClient            *airplaycast.Client
	airplayMedia             *airplaymedia.Prepared
	airplayItemImage         bool
	airplayVolumeUnsupported bool
	airplayStore             airplaycreds.Store
	airplayStatus            string // connect/approval hint for the status label
	airplayStatusAction      uint64
	// airplayState is the rest of the AirPlay state, under its own mu.
	airplayState airplayRuntime
}

// airplayCredentialStore returns the pairing store, opened on first use. It
// may be nil (no app); the facade then treats every receiver as unpaired.
func airplayCredentialStore(screen *FyneScreen) airplaycreds.Store {
	screen.airplayMu.Lock()
	defer screen.airplayMu.Unlock()
	if screen.airplayStore == nil {
		screen.airplayStore = newAirPlayCredentialStore()
	}
	return screen.airplayStore
}

// airplayDeviceAddr is device's host:port as airplaycast.Client.Addr gives it,
// or "" for a device of another type.
func airplayDeviceAddr(device devType) string {
	if device.deviceType != devices.DeviceTypeAirPlay || device.addr == "" {
		return ""
	}
	u, err := url.Parse(device.addr)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), airplayDefaultPort))
}

// airplayClientOwnsDevice reports whether client talks to device. The port
// counts: one machine can run several receivers.
func airplayClientOwnsDevice(client *airplaycast.Client, device devType) bool {
	if client == nil {
		return false
	}
	addr := airplayDeviceAddr(device)
	return addr != "" && strings.EqualFold(client.Addr(), addr)
}

// activeAirPlayClient is the client of the playing or paused AirPlay cast.
func (p *FyneScreen) activeAirPlayClient() *airplaycast.Client {
	switch p.getScreenState() {
	case "Playing", "Paused":
	default:
		return nil
	}
	return p.reusableAirPlayClientForDevice(p.getActiveDevice())
}

// airplayClientForStop takes the client for teardown; later calls get nil.
func (p *FyneScreen) airplayClientForStop() *airplaycast.Client {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	client := p.airplayClient
	p.airplayClient = nil
	p.airplayVolumeUnsupported = false
	return client
}

// installAirPlayClientForAction installs client unless a newer action began.
// A different client it replaces is force-closed.
func (p *FyneScreen) installAirPlayClientForAction(actionID uint64, client *airplaycast.Client) bool {
	p.airplayMu.Lock()
	if !p.isChromecastActionCurrent(actionID) {
		p.airplayMu.Unlock()
		return false
	}
	old := p.airplayClient
	p.airplayClient = client
	if old != client {
		p.airplayVolumeUnsupported = false
	}
	p.airplayMu.Unlock()
	if old != nil && old != client {
		go old.ForceClose()
	}
	return true
}

// reusableAirPlayClientForDevice returns the connected client of device, if any.
func (p *FyneScreen) reusableAirPlayClientForDevice(device devType) *airplaycast.Client {
	p.airplayMu.Lock()
	client := p.airplayClient
	p.airplayMu.Unlock()
	if client == nil || !client.IsConnected() || !airplayClientOwnsDevice(client, device) {
		return nil
	}
	return client
}

// shouldCloseAirPlayClientOnSelectionChange reports an idle client that a
// device switch should close. A cast in progress or starting on the active
// device keeps it.
func (p *FyneScreen) shouldCloseAirPlayClientOnSelectionChange(state string) bool {
	switch state {
	case "Playing", "Paused":
		return false
	}
	active := p.getActiveDevice()
	p.airplayMu.Lock()
	client := p.airplayClient
	p.airplayMu.Unlock()
	return client != nil && !airplayClientOwnsDevice(client, active)
}

// closeIdleAirPlayClient closes the AirPlay connection kept between casts
// when no cast uses it, so the receiver is not held while another device is
// chosen. A cast playing or starting on its receiver keeps it.
func (s *FyneScreen) closeIdleAirPlayClient(state string) {
	if !s.shouldCloseAirPlayClientOnSelectionChange(state) {
		return
	}
	active := s.getActiveDevice()
	s.airplayMu.Lock()
	client := s.airplayClient
	if client == nil || airplayClientOwnsDevice(client, active) {
		s.airplayMu.Unlock()
		return
	}
	s.airplayClient = nil
	s.airplayVolumeUnsupported = false
	s.airplayMu.Unlock()
	// Close waits for running calls; keep it off the UI thread.
	go func() { _ = client.Close() }()
}

// airplaySelectionResetsMute reports a device switch while nothing plays
// that involves an AirPlay receiver: its mute button showed a session that
// is gone (the next session reports its own state).
func airplaySelectionResetsMute(prev, next devType, state string) bool {
	switch state {
	case "Playing", "Paused":
		return false
	}
	return prev.addr != next.addr &&
		(prev.deviceType == devices.DeviceTypeAirPlay || next.deviceType == devices.DeviceTypeAirPlay)
}

// swapAirPlayMedia installs media and returns the previous one for Cleanup.
func (p *FyneScreen) swapAirPlayMedia(media *airplaymedia.Prepared, image bool) *airplaymedia.Prepared {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	old := p.airplayMedia
	p.airplayMedia, p.airplayItemImage = media, image
	return old
}

// currentAirPlayMedia is the media of the current AirPlay item, if any.
func (p *FyneScreen) currentAirPlayMedia() (*airplaymedia.Prepared, bool) {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	return p.airplayMedia, p.airplayItemImage
}

func (p *FyneScreen) setAirPlayVolumeUnsupported(unsupported bool) {
	p.airplayMu.Lock()
	p.airplayVolumeUnsupported = unsupported
	p.airplayMu.Unlock()
}

func (p *FyneScreen) airplayVolumeIsUnsupported() bool {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	return p.airplayVolumeUnsupported
}

// airplayStatusText is the connect or approval hint the status label shows
// while an AirPlay cast starts, or "".
func (p *FyneScreen) airplayStatusText() string {
	p.airplayMu.Lock()
	defer p.airplayMu.Unlock()
	return p.airplayStatus
}

// setAirPlayStatus shows text for actionID; clearAirPlayStatus removes it
// unless another still-current action owns the hint.
func (p *FyneScreen) setAirPlayStatus(actionID uint64, text string) {
	p.airplayMu.Lock()
	p.airplayStatus, p.airplayStatusAction = text, actionID
	p.airplayMu.Unlock()
	fyne.Do(p.refreshPlaybackReadiness)
}

func (p *FyneScreen) clearAirPlayStatus(actionID uint64) {
	p.airplayMu.Lock()
	owner, text := p.airplayStatusAction, p.airplayStatus
	p.airplayMu.Unlock()
	if text == "" {
		return
	}
	// The action check takes p.mu: never nest it inside airplayMu.
	if owner != actionID && p.isChromecastActionCurrent(owner) {
		return
	}
	p.airplayMu.Lock()
	if p.airplayStatusAction != owner || p.airplayStatus == "" {
		p.airplayMu.Unlock()
		return
	}
	p.airplayStatus = ""
	p.airplayMu.Unlock()
	fyne.Do(p.refreshPlaybackReadiness)
}

// newAirPlayClient builds a facade client for device; it does no I/O.
func newAirPlayClient(screen *FyneScreen, device devType, onAcceptPrompt func()) *airplaycast.Client {
	mode := airplay.PairingUnknown
	info, ok := devices.AirPlayReceiverFor(device.id, device.addr)
	if ok {
		mode = info.PairingMode()
	}
	return airplaycast.New(airplaycast.Config{
		Addr:           device.addr,
		PairingID:      device.id,
		DeviceID:       info.DeviceID,
		Model:          info.Model,
		Features:       info.Features,
		Name:           device.name,
		Mode:           mode,
		Store:          airplayCredentialStore(screen),
		Logger:         logging.NewJSON(screen.Debug),
		Dial:           airplayDial,
		Probe:          airplayProbe,
		OnAcceptPrompt: onAcceptPrompt,
		AudioOnly:      device.isAudioOnly,
		FFmpegPath:     screen.ffmpegPath,
	})
}

// airplayNeedsPassword reports whether pairing with device asks for its
// AirPlay password rather than a PIN: it announces a password, or connectErr
// says it wants one. A rejected stored password only carries
// airplay.ErrWrongPIN, so the announced mode decides that case.
func airplayNeedsPassword(device devType, connectErr error) bool {
	if errors.Is(connectErr, airplay.ErrPasswordRequired) {
		return true
	}
	info, ok := devices.AirPlayReceiverFor(device.id, device.addr)
	return ok && info.PairingMode() == airplay.PairingPassword
}

// connectAirPlayForAction connects to device, pairing first when needed.
// Connect is tried once: a retry would raise macOS's accept prompt again.
// A client of a stale action is force-closed and context.Canceled returned.
func connectAirPlayForAction(ctx context.Context, screen *FyneScreen, actionID uint64, device devType) (*airplaycast.Client, error) {
	stale := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !screen.isChromecastActionCurrent(actionID) {
			return context.Canceled
		}
		return nil
	}
	if err := stale(); err != nil {
		return nil, err
	}
	screen.setAirPlayStatus(actionID, fmt.Sprintf(lang.L("Connecting to %s…"), device.name))
	defer screen.clearAirPlayStatus(actionID)
	var client *airplaycast.Client
	client = newAirPlayClient(screen, device, func() {
		// A reused client prompts again on a later action's Load: show the
		// hint for that action so its own clear removes it.
		id := actionID
		rt := airplayRT(screen)
		rt.mu.Lock()
		if rt.userClient == client && rt.userAction != 0 {
			id = rt.userAction
		}
		rt.mu.Unlock()
		if !screen.isChromecastActionCurrent(id) {
			return
		}
		screen.setAirPlayStatus(id, fmt.Sprintf(lang.L("Accept the AirPlay request on %s"), device.name))
	})
	fail := func(err error) (*airplaycast.Client, error) {
		_ = client.ForceClose()
		return nil, err
	}

	err := client.Connect(ctx)
	if serr := stale(); serr != nil {
		return fail(serr)
	}
	if errors.Is(err, airplaycast.ErrPairingRequired) || errors.Is(err, airplay.ErrPasswordRequired) {
		screen.setAirPlayStatus(actionID, fmt.Sprintf(lang.L("Pairing with %s…"), device.name))
		if perr := airplayPairing(ctx, screen, device, airplayNeedsPassword(device, err)); perr != nil {
			if serr := stale(); serr != nil {
				return fail(serr)
			}
			return fail(fmt.Errorf("connectAirPlayForAction: %w", perr))
		}
		if serr := stale(); serr != nil {
			return fail(serr)
		}
		screen.setAirPlayStatus(actionID, fmt.Sprintf(lang.L("Connecting to %s…"), device.name))
		err = client.Connect(ctx)
		if serr := stale(); serr != nil {
			return fail(serr)
		}
	}
	if err != nil {
		return fail(fmt.Errorf("connectAirPlayForAction: %w", err))
	}
	return client, nil
}
