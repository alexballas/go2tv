package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/controller"
	"go2tv.app/go2tv/v2/internal/library"
	"go2tv.app/go2tv/v2/internal/playback"
)

const (
	testPairSecret   = "c0ffee00seed00private00c0ffee00seed00private"
	testAirPlayAddr  = "192.0.2.7:7000"
	testAirPlayID    = "psi-1"
	testAirPlayDevID = "ap"
)

var testAirPlayDevice = playback.Device{ID: testAirPlayDevID, Name: "Office Mac", Protocol: "AirPlay", Endpoint: "http://" + testAirPlayAddr, PairingID: testAirPlayID}

// pinReceiver announces a receiver that needs a PIN pairing.
func pinReceiver(string) (airplay.ReceiverInfo, bool) {
	return airplay.ReceiverInfo{PairingID: testAirPlayID, StatusFlags: airplay.FlagPINRequired}, true
}

func testStore(t *testing.T) *airplaycreds.FileStore {
	t.Helper()
	return airplaycreds.NewFileStore(filepath.Join(t.TempDir(), "airplay-pairings.json"))
}

// passwordReceiver announces a receiver that requires its AirPlay password.
func passwordReceiver(string) (airplay.ReceiverInfo, bool) {
	return airplay.ReceiverInfo{PairingID: testAirPlayID, PasswordRequired: true}, true
}

func airplayHandler(t *testing.T, store airplaycreds.Store, pair func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error)) (*Handler, *controller.Controller) {
	t.Helper()
	return airplayHandlerWith(t, store, pair, pinReceiver)
}

func airplayHandlerWith(t *testing.T, store airplaycreds.Store, pair func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error),
	receiver func(string) (airplay.ReceiverInfo, bool)) (*Handler, *controller.Controller) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mp4"), []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	lib, err := library.Open(library.Config{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	control := controller.New(controller.Config{Discovery: torrentDiscovery{testAirPlayDevice}})
	h, err := New(Config{Version: "test", Controller: control, Library: lib, AirPlayStore: store, AirPlayPair: pair, AirPlayReceiver: receiver})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(); control.Close(); _ = lib.Close() })
	deadline := time.Now().Add(3 * time.Second)
	for {
		snapshot, err := control.Snapshot(context.Background())
		if err == nil && len(snapshot.Devices) == 1 {
			return h, control
		}
		if time.Now().After(deadline) {
			t.Fatalf("device never discovered: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pinPair stands in for airplaycast.Pair: it accepts PIN 4821 and saves.
func pinPair(t *testing.T) func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error) {
	return func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		if cfg.Addr != testAirPlayDevice.Endpoint || cfg.PairingID != testAirPlayID {
			t.Errorf("pair config addr=%q id=%q", cfg.Addr, cfg.PairingID)
		}
		cfg.Stage(airplaycast.WaitingAccept)
		cfg.Stage(airplaycast.EnterPIN)
		pin, err := cfg.PIN(ctx)
		if err != nil {
			return airplaycreds.Record{}, err
		}
		cfg.Stage(airplaycast.Verifying)
		if pin != "4821" {
			return airplaycreds.Record{}, airplay.ErrWrongPIN
		}
		rec := airplaycreds.Record{ReceiverID: cfg.PairingID, Addr: testAirPlayAddr, Name: cfg.Name, Credentials: testPairSecret}
		return rec, cfg.Store.Save(rec)
	}
}

type wsMessage struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

// wsLog reads a socket and keeps every raw frame for leak checks.
type wsLog struct {
	t    *testing.T
	conn *websocket.Conn
	raw  []string
}

func (l *wsLog) send(kind, id string, payload any) {
	l.t.Helper()
	if err := l.conn.WriteJSON(map[string]any{"protocol_version": 1, "type": kind, "id": id, "payload": payload}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *wsLog) until(match func(wsMessage) bool) wsMessage {
	l.t.Helper()
	_ = l.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, data, err := l.conn.ReadMessage()
		if err != nil {
			l.t.Fatalf("read: %v (seen %v)", err, l.raw)
		}
		l.raw = append(l.raw, string(data))
		var message wsMessage
		if json.Unmarshal(data, &message) != nil {
			l.t.Fatal(string(data))
		}
		if match(message) {
			return message
		}
	}
}

func pairStatus(status string) func(wsMessage) bool {
	return func(m wsMessage) bool {
		var dto airplayPairDTO
		return m.Type == "state.airplay_pairing" && json.Unmarshal(m.Payload, &dto) == nil && dto.Status == status
	}
}

func devicesHave(capability string, want bool) func(wsMessage) bool {
	return func(m wsMessage) bool {
		var p struct {
			Devices []deviceDTO `json:"devices"`
		}
		if m.Type != "state.devices" && m.Type != "state.snapshot" || json.Unmarshal(m.Payload, &p) != nil || len(p.Devices) != 1 {
			return false
		}
		return slices.Contains(p.Devices[0].Capabilities, capability) == want
	}
}

func TestAirPlayPairingFlow(t *testing.T) {
	tt := []struct {
		name      string
		pin       string
		want      string
		wantError string
		paired    bool
	}{
		{name: "right PIN saves pairing", pin: "4821", want: pairPaired, paired: true},
		{name: "wrong PIN fails with message", pin: "0000", want: pairFailed, wantError: "Wrong PIN"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			h, _ := airplayHandler(t, store, pinPair(t))
			server := httptest.NewServer(h)
			defer server.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ws := &wsLog{t: t, conn: conn}
			ws.until(devicesHave(capPairingRequired, true))
			// The first tick's snapshot: later ticks send only changes.
			ws.until(func(m wsMessage) bool { return m.Type == "state.snapshot" })

			ws.send("airplay.pair_start", "start", map[string]any{"device_id": testAirPlayDevID})
			ws.until(pairStatus(pairEnterPIN))
			ws.send("airplay.pair_pin", "pin", map[string]any{"pin": tc.pin})
			final := ws.until(pairStatus(tc.want))
			var dto airplayPairDTO
			if err := json.Unmarshal(final.Payload, &dto); err != nil {
				t.Fatal(err)
			}
			if dto.DeviceID != testAirPlayDevID || !strings.Contains(dto.Error, tc.wantError) || (tc.wantError == "") != (dto.Error == "") {
				t.Fatalf("final state = %+v", dto)
			}
			_, found, err := store.Lookup(airplaycreds.Key{ReceiverID: testAirPlayID})
			if err != nil || found != tc.paired {
				t.Fatalf("stored = %v, err=%v, want %v", found, err, tc.paired)
			}
			if tc.paired {
				// The pairing changes capabilities without a controller revision.
				ws.until(devicesHave(capPairingRequired, false))
			}

			response, err := http.Get(server.URL + "/api/bootstrap")
			if err != nil {
				t.Fatal(err)
			}
			body := readBody(t, response)
			var bootstrap bootstrapDTO
			if err := json.Unmarshal([]byte(body), &bootstrap); err != nil {
				t.Fatal(err)
			}
			if !bootstrap.Features["airplay"] || bootstrap.AirPlayPairing.Status != tc.want {
				t.Fatalf("bootstrap airplay = %v, pairing = %+v", bootstrap.Features["airplay"], bootstrap.AirPlayPairing)
			}
			for _, frame := range append(ws.raw, body) {
				if strings.Contains(frame, testPairSecret) || strings.Contains(frame, testAirPlayAddr) {
					t.Fatalf("secret or endpoint leaked: %s", frame)
				}
			}
		})
	}
}

// blockingPair waits at the accept prompt until its ctx ends.
func blockingPair(ended chan<- error) func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error) {
	return func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		cfg.Stage(airplaycast.WaitingAccept)
		<-ctx.Done()
		ended <- ctx.Err()
		return airplaycreds.Record{}, ctx.Err()
	}
}

func command(t *testing.T, h *Handler, kind, payload string) controller.Result {
	t.Helper()
	result, _ := h.command(context.Background(), envelope{ProtocolVersion: 1, Type: kind, ID: kind, Payload: json.RawMessage(payload)})
	return result
}

func TestAirPlayPairingRejectsOutOfOrderCommands(t *testing.T) {
	tt := []struct {
		name    string
		start   bool
		kind    string
		payload string
		want    controller.ErrorCode
	}{
		{name: "PIN before the receiver asks", start: true, kind: "airplay.pair_pin", payload: `{"pin":"1234"}`, want: controller.CodeInvalid},
		{name: "PIN without a pairing", kind: "airplay.pair_pin", payload: `{"pin":"1234"}`, want: controller.CodeInvalid},
		{name: "second pairing while one runs", start: true, kind: "airplay.pair_start", payload: `{"device_id":"ap"}`, want: controller.CodeBusy},
		{name: "pairing a missing device", kind: "airplay.pair_start", payload: `{"device_id":"gone"}`, want: controller.CodeInvalid},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ended := make(chan error, 1)
			h, _ := airplayHandler(t, testStore(t), blockingPair(ended))
			if tc.start {
				if result := command(t, h, "airplay.pair_start", `{"device_id":"ap"}`); !result.OK() {
					t.Fatalf("start = %+v", result)
				}
			}
			if result := command(t, h, tc.kind, tc.payload); result.Code != tc.want || result.Revision == 0 {
				t.Fatalf("%s = %+v, want %s with a revision", tc.kind, result, tc.want)
			}
			want := pairIdle
			if tc.start {
				want = pairWaitingAccept
			}
			if got := h.airplayPairSnapshot().Status; got != want {
				t.Fatalf("status = %s, want %s", got, want)
			}
		})
	}
}

func TestAirPlayPairingInterruptCancelsWorker(t *testing.T) {
	tt := []struct {
		name      string
		interrupt func(*testing.T, *Handler)
	}{
		{name: "cancel command", interrupt: func(t *testing.T, h *Handler) {
			if result := command(t, h, "airplay.pair_cancel", `{}`); !result.OK() {
				t.Fatalf("cancel = %+v", result)
			}
			if got := h.airplayPairSnapshot(); got != (airplayPairDTO{Status: pairIdle}) {
				t.Fatalf("state after cancel = %+v", got)
			}
		}},
		{name: "handler close", interrupt: func(_ *testing.T, h *Handler) { h.Close() }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ended := make(chan error, 1)
			h, _ := airplayHandler(t, testStore(t), blockingPair(ended))
			if result := command(t, h, "airplay.pair_start", `{"device_id":"ap"}`); !result.OK() {
				t.Fatalf("start = %+v", result)
			}
			tc.interrupt(t, h)
			select {
			case err := <-ended:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("worker ctx = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("worker ctx not cancelled")
			}
		})
	}
}

func TestAirPlayDeviceCapabilities(t *testing.T) {
	transient := airplay.ReceiverInfo{PairingID: testAirPlayID, Features: airplay.Features{1 << airplay.FeatureSystemPairing}}
	password := airplay.ReceiverInfo{PairingID: testAirPlayID, PasswordRequired: true}
	pin, _ := pinReceiver("")
	withMAC := pin
	withMAC.DeviceID = "AA:BB:CC:DD:EE:FF"
	tt := []struct {
		name     string
		device   playback.Device
		info     *airplay.ReceiverInfo
		stored   *airplaycreds.Record
		noStore  bool
		wantCaps []string
	}{
		{name: "DLNA", device: playback.Device{ID: "tv", Protocol: "DLNA", Endpoint: "http://192.0.2.9:1400"}, info: &pin, wantCaps: []string{}},
		{name: "PIN receiver not paired", device: testAirPlayDevice, info: &pin, wantCaps: []string{capPairingRequired}},
		{name: "PIN receiver paired", device: testAirPlayDevice, info: &pin, stored: &airplaycreds.Record{ReceiverID: testAirPlayID, Addr: testAirPlayAddr, Credentials: testPairSecret}, wantCaps: []string{}},
		{name: "paired record of a receiver that had this address", device: testAirPlayDevice, info: &pin, stored: &airplaycreds.Record{ReceiverID: "psi-other", Addr: testAirPlayAddr, Credentials: testPairSecret}, wantCaps: []string{capPairingRequired}},
		{name: "reset receiver: same MAC, older pairing id", device: testAirPlayDevice, info: &withMAC, stored: &airplaycreds.Record{ReceiverID: "psi-old", DeviceID: withMAC.DeviceID, Addr: "192.0.2.8:7000", Credentials: testPairSecret}, wantCaps: []string{capPairingRequired}},
		{name: "transient receiver", device: testAirPlayDevice, info: &transient, wantCaps: []string{}},
		{name: "password receiver without password", device: testAirPlayDevice, info: &password, wantCaps: []string{capPairingRequired}},
		{name: "password receiver with stored password", device: testAirPlayDevice, info: &password, stored: &airplaycreds.Record{ReceiverID: testAirPlayID, Addr: testAirPlayAddr, Password: testPassword}, wantCaps: []string{}},
		{name: "receiver not announced here", device: testAirPlayDevice, wantCaps: []string{capPairingRequired}},
		{name: "managed child: parent announced transient", device: withPairingMode(playback.AirPlayPairingTransient), wantCaps: []string{}},
		{name: "managed child: parent announced password", device: withPairingMode(playback.AirPlayPairingPassword), wantCaps: []string{capPairingRequired}},
		{name: "managed child: parent announced PIN", device: withPairingMode(playback.AirPlayPairingPIN), wantCaps: []string{capPairingRequired}},
		{name: "pairing unavailable", device: testAirPlayDevice, info: &pin, noStore: true, wantCaps: []string{}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			if tc.stored != nil {
				if err := store.Save(*tc.stored); err != nil {
					t.Fatal(err)
				}
			}
			h := &Handler{cfg: Config{AirPlayStore: store, AirPlayReceiver: func(string) (airplay.ReceiverInfo, bool) {
				if tc.info == nil {
					return airplay.ReceiverInfo{}, false
				}
				return *tc.info, true
			}}}
			if tc.noStore {
				h.cfg.AirPlayStore = nil
			}
			got := h.snapshotDTO(controller.Snapshot{Devices: []playback.Device{tc.device}}).Devices[0].Capabilities
			if !slices.Equal(got, tc.wantCaps) {
				t.Fatalf("capabilities = %v, want %v", got, tc.wantCaps)
			}
		})
	}
}

// Pairings saved or forgotten by the GUI or CLI share the store file but bump
// no controller revision; connected browsers must still see the change.
func TestAirPlayCapabilityFollowsExternalStoreChanges(t *testing.T) {
	store := testStore(t)
	h, _ := airplayHandler(t, store, pinPair(t))
	server := httptest.NewServer(h)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ws := &wsLog{t: t, conn: conn}
	ws.until(devicesHave(capPairingRequired, true))
	ws.until(func(m wsMessage) bool { return m.Type == "state.snapshot" })
	// Another process writing the same file.
	other := airplaycreds.NewFileStore(store.Path())
	tt := []struct {
		name   string
		change func() error
		want   bool
	}{
		{name: "paired elsewhere", change: func() error {
			return other.Save(airplaycreds.Record{ReceiverID: testAirPlayID, Addr: testAirPlayAddr, Credentials: testPairSecret})
		}, want: false},
		{name: "forgotten elsewhere", change: func() error { return other.Forget(testAirPlayID) }, want: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.change(); err != nil {
				t.Fatal(err)
			}
			ws.t = t
			ws.until(devicesHave(capPairingRequired, tc.want))
		})
	}
}

// withPairingMode is testAirPlayDevice as a GUI-managed child sees it.
func withPairingMode(mode string) playback.Device {
	d := testAirPlayDevice
	d.PairingMode = mode
	return d
}

const testPassword = "correct horse #1 ü"

// passwordPair stands in for airplaycast.Pair with PairConfig.Password: it
// accepts testPassword and allows three tries.
func passwordPair(t *testing.T) func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error) {
	return func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		if !cfg.Password {
			t.Errorf("password receiver paired without PairConfig.Password")
		}
		for attempt := 1; ; attempt++ {
			cfg.Stage(airplaycast.EnterPIN)
			password, err := cfg.PIN(ctx)
			if err != nil {
				return airplaycreds.Record{}, err
			}
			cfg.Stage(airplaycast.Verifying)
			if password == testPassword {
				rec := airplaycreds.Record{ReceiverID: cfg.PairingID, Addr: testAirPlayAddr, Name: cfg.Name, Password: password}
				return rec, cfg.Store.Save(rec)
			}
			if attempt == 3 {
				return airplaycreds.Record{}, airplay.ErrWrongPIN
			}
			cfg.Stage(airplaycast.WrongPIN)
		}
	}
}

func TestAirPlayPasswordPairingFlow(t *testing.T) {
	tt := []struct {
		name      string
		passwords []string
		want      string
		wantError string
	}{
		{name: "wrong password asks again", passwords: []string{"nope 1", testPassword}, want: pairPaired},
		{name: "three wrong passwords fail", passwords: []string{"nope 1", "nope 2", "nope 3"}, want: pairFailed, wantError: "Wrong password"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			h, _ := airplayHandlerWith(t, store, passwordPair(t), passwordReceiver)
			server := httptest.NewServer(h)
			defer server.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ws := &wsLog{t: t, conn: conn}
			ws.until(devicesHave(capPairingRequired, true))
			ws.until(func(m wsMessage) bool { return m.Type == "state.snapshot" })

			ws.send("airplay.pair_start", "start", map[string]any{"device_id": testAirPlayDevID})
			for i, password := range tc.passwords {
				prompt := ws.until(pairStatus(pairEnterPIN))
				var dto airplayPairDTO
				if err := json.Unmarshal(prompt.Payload, &dto); err != nil {
					t.Fatal(err)
				}
				if wantError := i > 0; !dto.Password || (dto.Error == "Wrong password, try again.") != wantError {
					t.Fatalf("prompt %d = %+v", i, dto)
				}
				ws.send("airplay.pair_pin", "pin-"+strconv.Itoa(i), map[string]any{"pin": password})
			}
			final := ws.until(pairStatus(tc.want))
			var dto airplayPairDTO
			if err := json.Unmarshal(final.Payload, &dto); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(dto.Error, tc.wantError) || (tc.wantError == "") != (dto.Error == "") {
				t.Fatalf("final state = %+v", dto)
			}
			rec, found, err := store.Lookup(airplaycreds.Key{ReceiverID: testAirPlayID})
			if err != nil || found != (tc.want == pairPaired) || (found && rec.Password != testPassword) {
				t.Fatalf("stored = %v, err=%v", found, err)
			}
			if found {
				ws.until(devicesHave(capPairingRequired, false))
			}
			for _, frame := range ws.raw {
				for _, password := range tc.passwords {
					if strings.Contains(frame, password) {
						t.Fatalf("password leaked: %s", frame)
					}
				}
			}
		})
	}
}

// promptPair asks for one PIN or password and hands it to got.
func promptPair(got chan<- string) func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error) {
	return func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		cfg.Stage(airplaycast.EnterPIN)
		pin, err := cfg.PIN(ctx)
		if err != nil {
			return airplaycreds.Record{}, err
		}
		got <- pin
		return airplaycreds.Record{}, ctx.Err()
	}
}

func TestAirPlayPairingInputValidation(t *testing.T) {
	tt := []struct {
		name     string
		receiver func(string) (airplay.ReceiverInfo, bool)
		pin      string
		ok       bool
	}{
		{name: "PIN: 4 digits", receiver: pinReceiver, pin: "4821", ok: true},
		{name: "PIN: not digits", receiver: pinReceiver, pin: "12a4"},
		{name: "PIN: too long", receiver: pinReceiver, pin: "48210"},
		{name: "password: any text, kept as typed", receiver: passwordReceiver, pin: " pass word ü! ", ok: true},
		{name: "password: empty", receiver: passwordReceiver, pin: ""},
		{name: "password: control character", receiver: passwordReceiver, pin: "pass\nword"},
		{name: "password: too long", receiver: passwordReceiver, pin: strings.Repeat("a", maxPasswordLen+1)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan string, 1)
			h, _ := airplayHandlerWith(t, testStore(t), promptPair(got), tc.receiver)
			if result := command(t, h, "airplay.pair_start", `{"device_id":"ap"}`); !result.OK() {
				t.Fatalf("start = %+v", result)
			}
			deadline := time.Now().Add(3 * time.Second)
			for h.airplayPairSnapshot().Status != pairEnterPIN {
				if time.Now().After(deadline) {
					t.Fatalf("no prompt: %+v", h.airplayPairSnapshot())
				}
				time.Sleep(time.Millisecond)
			}
			payload, err := json.Marshal(map[string]string{"pin": tc.pin})
			if err != nil {
				t.Fatal(err)
			}
			result := command(t, h, "airplay.pair_pin", string(payload))
			if result.OK() != tc.ok || strings.Contains(result.Message, tc.pin) && tc.pin != "" {
				t.Fatalf("pair_pin = %+v, want ok=%v", result, tc.ok)
			}
			if !tc.ok {
				if status := h.airplayPairSnapshot().Status; status != pairEnterPIN {
					t.Fatalf("status after rejected input = %s", status)
				}
				return
			}
			select {
			case pin := <-got:
				if pin != tc.pin {
					t.Fatalf("Pair got %q, want %q", pin, tc.pin)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("input never reached Pair")
			}
		})
	}
}
