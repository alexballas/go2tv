package gui

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2/test"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/devices"
)

// fakeAirPlaySession is a connected receiver session.
type fakeAirPlaySession struct {
	done   chan struct{}
	once   sync.Once
	closed atomic.Int32
}

func newFakeAirPlaySession() *fakeAirPlaySession {
	return &fakeAirPlaySession{done: make(chan struct{})}
}

func (s *fakeAirPlaySession) Play(context.Context, string, airplay.PlayOptions) error { return nil }
func (s *fakeAirPlaySession) Clear(context.Context) error                             { return nil }
func (s *fakeAirPlaySession) WaitStarted(context.Context) error                       { return nil }
func (s *fakeAirPlaySession) Pause(context.Context) error                             { return nil }
func (s *fakeAirPlaySession) Resume(context.Context) error                            { return nil }
func (s *fakeAirPlaySession) Seek(context.Context, time.Duration) error               { return nil }
func (s *fakeAirPlaySession) SetVolume(context.Context, float64) error                { return nil }
func (s *fakeAirPlaySession) ReadVolumeDB(context.Context) (float64, error)           { return 0, nil }
func (s *fakeAirPlaySession) SelectSubtitle(context.Context, int) error               { return nil }
func (s *fakeAirPlaySession) PlaybackInfo(context.Context) (airplay.Status, error) {
	return airplay.Status{}, nil
}
func (s *fakeAirPlaySession) Status() airplay.Status     { return airplay.Status{} }
func (s *fakeAirPlaySession) Info() airplay.ReceiverInfo { return airplay.ReceiverInfo{} }
func (s *fakeAirPlaySession) Done() <-chan struct{}      { return s.done }
func (s *fakeAirPlaySession) Err() error                 { return nil }
func (s *fakeAirPlaySession) Close() error {
	s.closed.Add(1)
	s.once.Do(func() { close(s.done) })
	return nil
}

type mapPrefs map[string]string

func (p mapPrefs) String(key string) string    { return p[key] }
func (p mapPrefs) SetString(key, value string) { p[key] = value }

func testAirPlayRecord(t *testing.T, psi string) airplaycreds.Record {
	t.Helper()
	creds := airplay.Credentials{
		ReceiverKey: make([]byte, ed25519.PublicKeySize),
		Seed:        make([]byte, ed25519.SeedSize),
		ReceiverID:  []byte(psi),
		ClientID:    []byte("go2tv-test"),
	}
	return airplaycreds.Record{ReceiverID: psi, Credentials: creds.String()}
}

// withAirPlaySeams swaps the dial, probe and pairing seams for one test.
func withAirPlaySeams(t *testing.T, dial airplaycast.Dialer, pair func(context.Context, *FyneScreen, devType, bool) error) {
	t.Helper()
	oldDial, oldProbe, oldPair := airplayDial, airplayProbe, airplayPairing
	t.Cleanup(func() { airplayDial, airplayProbe, airplayPairing = oldDial, oldProbe, oldPair })
	airplayDial = dial
	airplayProbe = func(context.Context, string) (airplay.ReceiverInfo, error) {
		return airplay.ReceiverInfo{}, airplay.ErrInfoRestricted // macOS hides /info until paired
	}
	airplayPairing = pair
}

func TestConnectAirPlayForAction(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	const psi = "4D8A1C2E-psi"
	device := devType{id: psi, name: "Living Room Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}

	tt := []struct {
		name      string
		paired    bool
		password  bool // receiver requires its AirPlay password
		dialErr   error
		pairErr   error
		staleDial bool // a newer action starts while connecting
		wantErr   error
		wantDials int32
		wantPairs int32
		wantHint  string // status shown when the receiver holds the setup
	}{
		{name: "stored pairing connects", paired: true, wantDials: 1,
			wantHint: "Accept the AirPlay request on Living Room Mac"},
		{name: "unpaired receiver pairs then connects", wantDials: 1, wantPairs: 1,
			wantHint: "Accept the AirPlay request on Living Room Mac"},
		{name: "password receiver asks for the password then connects", password: true, wantDials: 1, wantPairs: 1},
		{name: "unanswered prompt is not retried", paired: true, dialErr: airplay.ErrNotAccepted,
			wantErr: airplay.ErrNotAccepted, wantDials: 1},
		{name: "closed pairing dialog", pairErr: context.Canceled, wantErr: context.Canceled, wantPairs: 1},
		{name: "stale action closes the session", paired: true, staleDial: true, wantErr: context.Canceled, wantDials: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			if tc.paired {
				if err := store.Save(testAirPlayRecord(t, psi)); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			screen := &FyneScreen{}
			screen.airplayStore = store
			actionID := screen.nextChromecastActionID()

			var dials, pairs atomic.Int32
			var hint string
			sess := newFakeAirPlaySession()
			withAirPlaySeams(t,
				func(_ context.Context, _ string, auth airplay.Auth, opts airplay.Options) (airplaycast.Session, error) {
					dials.Add(1)
					switch {
					case tc.password && (auth.Password != "secret" || !auth.Transient):
						t.Fatal("dialed a password receiver without its stored password")
					case !tc.password && auth.Creds == nil:
						t.Fatalf("dialed without stored credentials: %+v", auth)
					}
					if opts.OnAcceptPrompt != nil {
						opts.OnAcceptPrompt()
					}
					hint = screen.airplayStatusText()
					if tc.dialErr != nil {
						return nil, tc.dialErr
					}
					if tc.staleDial {
						screen.nextChromecastActionID()
					}
					return sess, nil
				},
				func(_ context.Context, _ *FyneScreen, _ devType, password bool) error {
					pairs.Add(1)
					if password != tc.password {
						t.Fatalf("pairing asked for a password = %v, want %v", password, tc.password)
					}
					if tc.pairErr != nil {
						return tc.pairErr
					}
					if password {
						return store.Save(airplaycreds.Record{ReceiverID: psi, Password: "secret"})
					}
					return store.Save(testAirPlayRecord(t, psi))
				})
			if tc.password {
				airplayProbe = func(context.Context, string) (airplay.ReceiverInfo, error) {
					return airplay.ReceiverInfo{PairingID: psi, PasswordRequired: true}, nil
				}
			}

			client, err := connectAirPlayForAction(context.Background(), screen, actionID, device)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || client != nil {
					t.Fatalf("connect = %v, %v; want error %v", client, err, tc.wantErr)
				}
			} else if err != nil || client == nil || !client.IsConnected() {
				t.Fatalf("connect = %v, %v; want a connected client", client, err)
			}
			if dials.Load() != tc.wantDials || pairs.Load() != tc.wantPairs {
				t.Fatalf("dials=%d pairs=%d, want %d and %d", dials.Load(), pairs.Load(), tc.wantDials, tc.wantPairs)
			}
			if tc.wantHint != "" && hint != tc.wantHint {
				t.Fatalf("status while the receiver holds setup = %q, want %q", hint, tc.wantHint)
			}
			if got := screen.airplayStatusText(); got != "" {
				t.Fatalf("status after connect = %q, want cleared", got)
			}
			if tc.staleDial && sess.closed.Load() == 0 {
				t.Fatal("stale action left the receiver session open")
			}
			if client != nil {
				_ = client.Close()
			}
		})
	}
}

// connectedAirPlayClient returns a client with an open session to addr.
func connectedAirPlayClient(t *testing.T, addr string) (*airplaycast.Client, *fakeAirPlaySession) {
	t.Helper()
	sess := newFakeAirPlaySession()
	client := airplaycast.New(airplaycast.Config{
		Addr:      addr,
		PairingID: "psi-" + addr,
		Mode:      airplay.PairingTransient,
		Dial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
			return sess, nil
		},
		Probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
			t.Error("probed a receiver with a known pairing mode")
			return airplay.ReceiverInfo{}, airplay.ErrInfoRestricted
		},
	})
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, sess
}

func TestAirPlayClientOwnership(t *testing.T) {
	mac := devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tv := devType{name: "TV", addr: "http://192.0.2.11:7000", deviceType: devices.DeviceTypeAirPlay}
	otherOnMacHost := devType{name: "UxPlay", addr: "http://192.0.2.10:7100", deviceType: devices.DeviceTypeAirPlay}
	castOnMacHost := devType{name: "Cast", addr: "http://192.0.2.10:8009", deviceType: devices.DeviceTypeChromecast}

	tt := []struct {
		name         string
		state        string
		active       devType
		closed       bool // receiver session ended
		wantActive   bool
		wantReusable bool // for mac
		wantCloseOn  bool // selection change closes the client
	}{
		{name: "playing", state: "Playing", active: mac, wantActive: true, wantReusable: true},
		{name: "paused", state: "Paused", active: mac, wantActive: true, wantReusable: true},
		{name: "starting on the device", state: "Stopped", active: mac, wantReusable: true},
		{name: "idle after playback", state: "Stopped", wantReusable: true, wantCloseOn: true},
		{name: "other device active", state: "Stopped", active: tv, wantReusable: true, wantCloseOn: true},
		{name: "other receiver on the same host", state: "Playing", active: otherOnMacHost, wantReusable: true},
		{name: "idle, other receiver on the same host chosen", state: "Stopped", active: otherOnMacHost, wantReusable: true, wantCloseOn: true},
		{name: "same host other protocol", state: "Playing", active: castOnMacHost, wantReusable: true},
		{name: "session ended", state: "Playing", active: mac, closed: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			client, sess := connectedAirPlayClient(t, mac.addr)
			if tc.closed {
				_ = sess.Close()
			}
			screen := &FyneScreen{State: tc.state, activeDevice: tc.active}
			screen.airplayClient = client

			if got := screen.activeAirPlayClient() == client; got != tc.wantActive {
				t.Fatalf("activeAirPlayClient owned = %v, want %v", got, tc.wantActive)
			}
			if got := screen.reusableAirPlayClientForDevice(mac) == client; got != tc.wantReusable {
				t.Fatalf("reusable for mac = %v, want %v", got, tc.wantReusable)
			}
			for _, other := range []devType{tv, otherOnMacHost} {
				if screen.reusableAirPlayClientForDevice(other) != nil {
					t.Fatalf("client reused for %s", other.name)
				}
			}
			if got := screen.shouldCloseAirPlayClientOnSelectionChange(tc.state); got != tc.wantCloseOn {
				t.Fatalf("close on selection change = %v, want %v", got, tc.wantCloseOn)
			}
		})
	}
}

func TestAirPlayClientOwnsDeviceAddress(t *testing.T) {
	tt := []struct {
		name   string
		client string
		device string
		want   bool
	}{
		{name: "same address", client: "http://192.0.2.10:7000", device: "http://192.0.2.10:7000", want: true},
		{name: "other port", client: "http://192.0.2.10:7000", device: "http://192.0.2.10:7100"},
		{name: "default port", client: "http://192.0.2.10", device: "http://192.0.2.10:7000", want: true},
		{name: "no port in the device's address", client: "http://192.0.2.10:7000", device: "http://192.0.2.10", want: true},
		{name: "IPv6 with a zone", client: "http://[fe80::1%25eth0]:7000", device: "http://[fe80::1%25eth0]:7000", want: true},
		{name: "IPv6, other port", client: "http://[fe80::1%25eth0]:7000", device: "http://[fe80::1%25eth0]:7100"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			client := airplaycast.New(airplaycast.Config{Addr: tc.client})
			device := devType{addr: tc.device, deviceType: devices.DeviceTypeAirPlay}
			if got := airplayClientOwnsDevice(client, device); got != tc.want {
				t.Fatalf("owns %s = %v, want %v", tc.device, got, tc.want)
			}
		})
	}
}

func TestInstallAirPlayClientForAction(t *testing.T) {
	addr := "http://192.0.2.10:7000"
	screen := &FyneScreen{}
	first, firstSess := connectedAirPlayClient(t, addr)
	stale := screen.nextChromecastActionID()
	current := screen.nextChromecastActionID()

	if screen.installAirPlayClientForAction(stale, first) || screen.airplayClientForStop() != nil {
		t.Fatal("stale action installed its client")
	}
	if !screen.installAirPlayClientForAction(current, first) {
		t.Fatal("current action could not install its client")
	}
	second, _ := connectedAirPlayClient(t, addr)
	if !screen.installAirPlayClientForAction(current, second) {
		t.Fatal("replacement not installed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for firstSess.closed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("replaced client kept its receiver session open")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := screen.airplayClientForStop(); got != second {
		t.Fatalf("airplayClientForStop = %p, want %p", got, second)
	}
	if screen.airplayClientForStop() != nil {
		t.Fatal("client handed to two teardowns")
	}
}

// A muted AirPlay session's red Unmute button must not outlive it when
// another device is chosen; a cast still playing keeps its state.
func TestAirPlaySelectionResetsMute(t *testing.T) {
	pi := devType{addr: "http://192.0.2.1:7000", deviceType: devices.DeviceTypeAirPlay}
	imac := devType{addr: "http://192.0.2.2:7000", deviceType: devices.DeviceTypeAirPlay}
	tv := devType{addr: "http://192.0.2.3:8080/dmr.xml", deviceType: devices.DeviceTypeDLNA}
	tv2 := devType{addr: "http://192.0.2.4:8080/dmr.xml", deviceType: devices.DeviceTypeDLNA}
	tt := []struct {
		name       string
		prev, next devType
		state      string
		want       bool
	}{
		{name: "AirPlay to AirPlay after the session", prev: pi, next: imac, state: "Stopped", want: true},
		{name: "AirPlay to DLNA", prev: pi, next: tv, state: "", want: true},
		{name: "browsing while AirPlay plays", prev: pi, next: imac, state: "Playing"},
		{name: "browsing while AirPlay is paused", prev: pi, next: tv, state: "Paused"},
		{name: "same receiver", prev: pi, next: pi, state: "Stopped"},
		{name: "DLNA only", prev: tv, next: tv2, state: "Stopped"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := airplaySelectionResetsMute(tc.prev, tc.next, tc.state); got != tc.want {
				t.Fatalf("airplaySelectionResetsMute = %v, want %v", got, tc.want)
			}
		})
	}
}
