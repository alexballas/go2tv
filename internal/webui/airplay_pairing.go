package webui

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/controller"
	"go2tv.app/go2tv/v2/internal/playback"
)

// airplayPairTimeout bounds one pairing, including the macOS accept prompt and
// the time the user needs to read and type the PIN.
const airplayPairTimeout = 3 * time.Minute

// Pairing states sent to browsers.
const (
	pairIdle          = "idle"
	pairWaitingAccept = "waiting_accept"
	pairEnterPIN      = "enter_pin"
	pairVerifying     = "verifying"
	pairPaired        = "paired"
	pairFailed        = "failed"
)

// Capability flags in deviceDTO.Capabilities.
const (
	capAudioOnly       = "audio_only"
	capPairingRequired = "pairing_required"
)

// maxPasswordLen bounds an AirPlay password sent by a browser, in bytes.
const maxPasswordLen = 256

var pinPattern = regexp.MustCompile(`^[0-9]{4}$`)

// airplayPairDTO is the shared pairing state. It never carries the receiver
// endpoint, credentials or password.
type airplayPairDTO struct {
	DeviceID   string `json:"device_id,omitempty"`
	DeviceName string `json:"device_name,omitempty"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	// Password: the receiver wants its AirPlay password, sent as the PIN.
	Password bool `json:"password,omitempty"`
}

// airplayPairRun is one running pairing worker.
type airplayPairRun struct {
	cancel context.CancelFunc
	pins   chan string
}

// airplayPairState runs at most one pairing at a time. Workers outlive the
// WebSocket command that started them and end on cancel or Handler.Close.
type airplayPairState struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup
	run     *airplayPairRun
	dto     airplayPairDTO
}

func (h *Handler) initAirPlayPairing() {
	h.pairing.ctx, h.pairing.cancel = context.WithCancel(context.Background())
	h.pairing.dto = airplayPairDTO{Status: pairIdle}
}

func (h *Handler) closeAirPlayPairing() {
	h.pairing.mu.Lock()
	h.pairing.cancel()
	h.pairing.run = nil
	h.pairing.mu.Unlock()
	h.pairing.workers.Wait()
}

func (h *Handler) airplayPairSnapshot() airplayPairDTO {
	h.pairing.mu.Lock()
	defer h.pairing.mu.Unlock()
	return h.pairing.dto
}

// airplayPairGreeting replays a pairing in progress to a newly connected client.
func (h *Handler) airplayPairGreeting() []outbound {
	dto := h.airplayPairSnapshot()
	if dto.Status == pairIdle {
		return nil
	}
	return []outbound{{kind: "state.airplay_pairing", data: mustEnvelope("state.airplay_pairing", "", dto)}}
}

// setPairLocked publishes dto when it changed. Callers hold h.pairing.mu, which
// keeps broadcasts in transition order.
func (h *Handler) setPairLocked(dto airplayPairDTO) {
	if dto == h.pairing.dto {
		return
	}
	h.pairing.dto = dto
	h.hub.broadcast("state.airplay_pairing", dto)
}

func (h *Handler) airplayCommand(ctx context.Context, message envelope) controller.Result {
	switch message.Type {
	case "airplay.pair_start":
		var p struct {
			DeviceID         string  `json:"device_id"`
			ExpectedRevision *uint64 `json:"expected_revision"`
		}
		if readStrict(message.Payload, &p) != nil || p.DeviceID == "" {
			return h.pairResult(ctx, message.ID, controller.CodeInvalid, "invalid request")
		}
		return h.startAirPlayPairing(ctx, message.ID, p.DeviceID)
	case "airplay.pair_pin":
		var p struct {
			PIN              string  `json:"pin"`
			ExpectedRevision *uint64 `json:"expected_revision"`
		}
		if readStrict(message.Payload, &p) != nil {
			return h.pairResult(ctx, message.ID, controller.CodeInvalid, "invalid request")
		}
		return h.airplayPIN(ctx, message.ID, p.PIN)
	case "airplay.pair_cancel":
		var p struct {
			ExpectedRevision *uint64 `json:"expected_revision"`
		}
		if len(message.Payload) == 0 {
			message.Payload = []byte("{}")
		}
		if readStrict(message.Payload, &p) != nil {
			return h.pairResult(ctx, message.ID, controller.CodeInvalid, "invalid request")
		}
		h.cancelAirPlayPairing()
		return h.pairResult(ctx, message.ID, "", "")
	default:
		return h.pairResult(ctx, message.ID, controller.CodeInvalid, "invalid request")
	}
}

// pairResult acknowledges with the current controller revision, so clients
// keep a valid expected_revision.
func (h *Handler) pairResult(ctx context.Context, id string, code controller.ErrorCode, message string) controller.Result {
	result := controller.Result{RequestID: id, Code: code, Message: message}
	if snapshot, err := h.cfg.Controller.Snapshot(ctx); err == nil {
		result.Revision = snapshot.Revision
	}
	return result
}

func (h *Handler) startAirPlayPairing(ctx context.Context, id, deviceID string) controller.Result {
	store := h.cfg.AirPlayStore
	if store == nil {
		return h.pairResult(ctx, id, controller.CodeUnsupported, "AirPlay pairing is unavailable")
	}
	snapshot, err := h.cfg.Controller.Snapshot(ctx)
	if err != nil {
		return controller.Result{RequestID: id, Code: controller.CodeInternal, Message: "snapshot failed"}
	}
	index := slices.IndexFunc(snapshot.Devices, func(d playback.Device) bool { return d.ID == deviceID })
	if index < 0 || snapshot.Devices[index].Protocol != devices.DeviceTypeAirPlay || snapshot.Devices[index].Endpoint == "" {
		return controller.Result{RequestID: id, Code: controller.CodeInvalid, Message: "not an AirPlay device", Revision: snapshot.Revision}
	}
	device := snapshot.Devices[index]
	info, mode := h.airplayMode(device)
	pairingID := cmp.Or(device.PairingID, info.PairingID)
	password := mode == airplay.PairingPassword

	h.pairing.mu.Lock()
	defer h.pairing.mu.Unlock()
	if h.pairing.ctx.Err() != nil {
		return controller.Result{RequestID: id, Code: controller.CodeClosed, Message: "server closing", Revision: snapshot.Revision}
	}
	if h.pairing.run != nil {
		return controller.Result{RequestID: id, Code: controller.CodeBusy, Message: "another AirPlay pairing is running", Revision: snapshot.Revision}
	}
	runCtx, cancel := context.WithTimeout(h.pairing.ctx, airplayPairTimeout)
	run := &airplayPairRun{cancel: cancel, pins: make(chan string, 1)}
	h.pairing.run = run
	h.setPairLocked(airplayPairDTO{DeviceID: device.ID, DeviceName: device.Name, Status: pairWaitingAccept, Password: password})
	h.logInfo("AirPlay pairing started: " + device.Name)
	h.pairing.workers.Go(func() {
		defer cancel()
		pair := h.cfg.AirPlayPair
		if pair == nil {
			pair = airplaycast.Pair
		}
		rec, err := pair(runCtx, airplaycast.PairConfig{
			Addr:      device.Endpoint,
			Name:      device.Name,
			PairingID: pairingID,
			Password:  password,
			Store:     store,
			Stage:     func(stage airplaycast.PairStage) { h.pairStage(run, stage) },
			PIN: func(ctx context.Context) (string, error) {
				select {
				case pin := <-run.pins:
					return pin, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		})
		h.finishPairing(run, rec, err)
	})
	return controller.Result{RequestID: id, Revision: snapshot.Revision}
}

func (h *Handler) pairStage(run *airplayPairRun, stage airplaycast.PairStage) {
	h.pairing.mu.Lock()
	defer h.pairing.mu.Unlock()
	if h.pairing.run != run {
		return
	}
	dto := h.pairing.dto
	switch stage {
	case airplaycast.WaitingAccept:
		dto.Status = pairWaitingAccept
	case airplaycast.EnterPIN:
		dto.Status = pairEnterPIN
	case airplaycast.Verifying:
		dto.Status, dto.Error = pairVerifying, ""
	case airplaycast.WrongPIN:
		switch {
		case dto.Password:
			// EnterPIN follows; keep the hint until the next try.
			dto.Error = "Wrong password, try again."
		default:
			// The receiver shows a new PIN next; keep the hint until it is typed.
			dto.Status, dto.Error = pairWaitingAccept, "Wrong PIN. Enter the new PIN shown on "+dto.DeviceName+"."
		}
	}
	h.setPairLocked(dto)
}

func (h *Handler) finishPairing(run *airplayPairRun, rec airplaycreds.Record, err error) {
	h.pairing.mu.Lock()
	if h.pairing.run != run {
		// Cancelled or closed: the state was already reset.
		h.pairing.mu.Unlock()
		return
	}
	h.pairing.run = nil
	dto := h.pairing.dto
	dto.Status, dto.Error = pairPaired, ""
	if err != nil {
		dto.Status, dto.Error = pairFailed, pairFailure(err, dto, rec)
	}
	h.setPairLocked(dto)
	h.pairing.mu.Unlock()
	if err != nil {
		h.logWarning("AirPlay pairing failed: " + dto.DeviceName + " (" + dto.Error + ")")
		return
	}
	h.logInfo("AirPlay paired: " + dto.DeviceName)
	// Capabilities come from the store, not the controller revision.
	h.hub.refreshDevices()
}

// pairFailure turns a Pair error into text for the user.
func pairFailure(err error, dto airplayPairDTO, rec airplaycreds.Record) string {
	name := dto.DeviceName
	switch {
	case rec.Credentials != "", rec.Password != "":
		return "Paired, but the pairing could not be saved. Check go2tv's config folder."
	case errors.Is(err, context.DeadlineExceeded):
		return "Pairing timed out. Try again."
	case dto.Password && errors.Is(err, airplay.ErrWrongPIN):
		return "Wrong password. Start pairing again to retry."
	case errors.Is(err, airplay.ErrWrongPIN):
		return "Wrong PIN. Start pairing again for a new PIN."
	case errors.Is(err, airplay.ErrPairingDeclined), errors.Is(err, airplay.ErrNotAccepted):
		return name + " did not accept the pairing request."
	case errors.Is(err, airplay.ErrPairingBackoff):
		return name + " refuses new pairings for a while. Try again later."
	case errors.Is(err, airplay.ErrMaxPeers):
		return name + " has too many paired devices. Remove one in its AirPlay settings."
	case errors.Is(err, airplay.ErrPairingBusy):
		return name + " is busy. Try again in a moment."
	default:
		return "Could not pair with " + name + "."
	}
}

func (h *Handler) airplayPIN(ctx context.Context, id, pin string) controller.Result {
	h.pairing.mu.Lock()
	run, dto := h.pairing.run, h.pairing.dto
	if run == nil || dto.Status != pairEnterPIN {
		h.pairing.mu.Unlock()
		return h.pairResult(ctx, id, controller.CodeInvalid, "no PIN requested")
	}
	valid := pinPattern.MatchString(pin)
	if dto.Password {
		valid = validPassword(pin)
	}
	if !valid {
		h.pairing.mu.Unlock()
		return h.pairResult(ctx, id, controller.CodeInvalid, "invalid request")
	}
	select {
	case run.pins <- pin:
	default:
		h.pairing.mu.Unlock()
		return h.pairResult(ctx, id, controller.CodeBusy, "PIN already sent")
	}
	// Verifying now, so a second PIN is refused until a new one is asked for.
	dto.Status, dto.Error = pairVerifying, ""
	h.setPairLocked(dto)
	h.pairing.mu.Unlock()
	return h.pairResult(ctx, id, "", "")
}

// validPassword accepts any printable text: AirPlay passwords are free-form.
func validPassword(s string) bool {
	return s != "" && len(s) <= maxPasswordLen && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func (h *Handler) cancelAirPlayPairing() {
	h.pairing.mu.Lock()
	defer h.pairing.mu.Unlock()
	if run := h.pairing.run; run != nil {
		run.cancel()
		h.pairing.run = nil
	}
	h.setPairLocked(airplayPairDTO{Status: pairIdle})
}

func (h *Handler) airplayReceiver(d playback.Device) (airplay.ReceiverInfo, bool) {
	lookup := h.cfg.AirPlayReceiver
	if lookup == nil {
		lookup = devices.AirPlayReceiver
	}
	if d.PairingID != "" {
		if info, ok := lookup(d.PairingID); ok {
			return info, true
		}
	}
	return lookup(d.Endpoint)
}

// deviceCapabilities lists what the browser needs to know about d.
func (h *Handler) deviceCapabilities(d playback.Device) []string {
	caps := baseCapabilities(d)
	if h.airplayNeedsPairing(d) {
		caps = append(caps, capPairingRequired)
	}
	return caps
}

func baseCapabilities(d playback.Device) []string {
	caps := []string{}
	if d.AudioOnly {
		caps = append(caps, capAudioOnly)
	}
	return caps
}

// airplayMode returns what discovery announced for d and its pairing mode.
// A GUI-managed child runs no discovery; the parent sends the mode.
func (h *Handler) airplayMode(d playback.Device) (airplay.ReceiverInfo, airplay.PairingMode) {
	if info, ok := h.airplayReceiver(d); ok {
		return info, info.PairingMode()
	}
	switch d.PairingMode {
	case playback.AirPlayPairingPIN:
		return airplay.ReceiverInfo{}, airplay.PairingPIN
	case playback.AirPlayPairingTransient:
		return airplay.ReceiverInfo{}, airplay.PairingTransient
	case playback.AirPlayPairingPassword:
		return airplay.ReceiverInfo{}, airplay.PairingPassword
	case playback.AirPlayPairingUnsupported:
		return airplay.ReceiverInfo{}, airplay.PairingUnsupported
	}
	return airplay.ReceiverInfo{}, airplay.PairingUnknown
}

// airplayNeedsPairing reports an AirPlay device that has no stored pairing or
// password and cannot use a PIN-less transient pairing. Restricted receivers
// are left out: pairing cannot help them.
func (h *Handler) airplayNeedsPairing(d playback.Device) bool {
	store := h.cfg.AirPlayStore
	if d.Protocol != devices.DeviceTypeAirPlay || store == nil {
		return false
	}
	info, mode := h.airplayMode(d)
	switch mode {
	case airplay.PairingTransient, airplay.PairingUnsupported:
		return false
	}
	pairingID := cmp.Or(d.PairingID, info.PairingID)
	keys := []airplaycreds.Key{{ReceiverID: pairingID, Addr: endpointHost(d.Endpoint)}}
	if pairingID != "" {
		keys = append(keys, airplaycreds.Key{DeviceID: pairingID})
	}
	if info.DeviceID != "" {
		keys = append(keys, airplaycreds.Key{DeviceID: info.DeviceID})
	}
	for _, key := range keys {
		if _, ok, err := store.Lookup(key); err == nil && ok {
			return false
		}
	}
	return true
}

// endpointHost returns host:port of an http://host:port endpoint, the form
// the store keeps in Record.Addr.
func endpointHost(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.Host
}

func (h *Handler) logInfo(message string) {
	if h.cfg.Logger != nil {
		h.cfg.Logger.Info(message)
	}
}

func (h *Handler) logWarning(message string) {
	if h.cfg.Logger != nil {
		h.cfg.Logger.Warning(message)
	}
}
