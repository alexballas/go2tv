package devicelist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// pairedStore is a credential file holding a pairing for receiverID.
func pairedStore(t *testing.T, receiverID string) airplaycreds.Store {
	t.Helper()
	return pairedStoreRecord(t, airplaycreds.Record{ReceiverID: receiverID, Addr: "192.168.1.40:7000"})
}

// pairedStoreRecord is a credential file holding rec.
func pairedStoreRecord(t *testing.T, rec airplaycreds.Record) airplaycreds.Store {
	t.Helper()
	store := airplaycreds.NewFileStore(filepath.Join(t.TempDir(), "airplay-pairings.json"))
	if rec.Password == "" {
		rec.Credentials = "creds"
	}
	if err := store.Save(rec); err != nil {
		t.Fatalf("save pairing: %v", err)
	}
	return store
}

// go2tv -l -json is a scripting contract: one JSON array on stdout, merged
// across rounds so one lost multicast reply does not drop a device, and an
// empty network is [] rather than an error. AirPlay entries carry the
// airplay:// target -t accepts and their pairing state; other entries keep
// their original shape.
func TestWriteJSON(t *testing.T) {
	tv := devices.Device{Name: `Living "Room" TV`, Addr: "http://192.168.1.20:9197/dmr", Type: devices.DeviceTypeDLNA}
	speaker := devices.Device{Name: "Kitchen", Addr: "http://192.168.1.30:8009", Type: devices.DeviceTypeChromecast, IsAudioOnly: true}
	mac := devices.Device{Name: "iMac", Addr: "http://192.168.1.40:7000", Type: devices.DeviceTypeAirPlay, ID: "PSI-MAC"}
	appleTV := devices.Device{Name: "Bedroom", Addr: "http://192.168.1.41:7000", Type: devices.DeviceTypeAirPlay, ID: "PSI-ATV"}
	store := pairedStore(t, mac.ID)
	errNetwork := errors.New("network down")

	type round struct {
		found  []devices.Device
		err    error
		hidden []string
	}
	tt := []struct {
		name       string
		rounds     []round
		cancelled  bool
		want       []Entry
		wantErr    bool
		wantHidden []string
	}{
		{
			name:   "second round fills a lost reply",
			rounds: []round{{found: []devices.Device{tv}}, {found: []devices.Device{tv, speaker}}},
			want: []Entry{
				{Name: "Kitchen", URL: speaker.Addr, Type: devices.DeviceTypeChromecast, AudioOnly: true},
				{Name: tv.Name, URL: tv.Addr, Type: devices.DeviceTypeDLNA},
			},
		},
		{
			name:   "no devices",
			rounds: []round{{err: devices.ErrNoDeviceAvailable}, {err: devices.ErrNoDeviceAvailable}},
			want:   []Entry{},
		},
		{
			name:   "scan error but a round found devices",
			rounds: []round{{err: errNetwork}, {found: []devices.Device{tv}}},
			want:   []Entry{{Name: tv.Name, URL: tv.Addr, Type: devices.DeviceTypeDLNA}},
		},
		{
			name:    "scan error and nothing found",
			rounds:  []round{{err: errNetwork}, {err: errNetwork}},
			wantErr: true,
		},
		{
			name:   "clean empty round beats a failed one",
			rounds: []round{{err: errNetwork}, {err: devices.ErrNoDeviceAvailable}},
			want:   []Entry{},
		},
		{
			name:      "cancelled with nothing found",
			rounds:    []round{{err: devices.ErrNoDeviceAvailable}, {err: devices.ErrNoDeviceAvailable}},
			cancelled: true,
			wantErr:   true,
		},
		{
			// The stderr notice must not lose a relay seen only in round one.
			name: "hidden URLs are the union across rounds",
			rounds: []round{
				{found: []devices.Device{tv}, hidden: []string{"http://192.168.1.50:49152/d.xml"}},
				{found: []devices.Device{tv}, hidden: []string{"http://192.168.1.60:1400/d.xml"}},
			},
			want:       []Entry{{Name: tv.Name, URL: tv.Addr, Type: devices.DeviceTypeDLNA}},
			wantHidden: []string{"http://192.168.1.50:49152/d.xml", "http://192.168.1.60:1400/d.xml"},
		},
		{
			name:   "AirPlay entries list after DLNA with airplay targets and pairing",
			rounds: []round{{found: []devices.Device{mac, tv}}, {found: []devices.Device{mac, appleTV, tv}}},
			want: []Entry{
				{Name: tv.Name, URL: tv.Addr, Type: devices.DeviceTypeDLNA},
				{Name: "Bedroom", URL: "airplay://192.168.1.41:7000", Type: devices.DeviceTypeAirPlay, ID: "PSI-ATV", Paired: new(false)},
				{Name: "iMac", URL: "airplay://192.168.1.40:7000", Type: devices.DeviceTypeAirPlay, ID: "PSI-MAC", Paired: new(true)},
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			origScan, origHidden, origStore, origReceiver := scan, hidden, openStore, receiver
			t.Cleanup(func() { scan, hidden, openStore, receiver = origScan, origHidden, origStore, origReceiver })
			openStore = func() airplaycreds.Store { return store }
			receiver = func(string) (airplay.ReceiverInfo, bool) { return airplay.ReceiverInfo{}, false }
			calls := 0
			scan = func(context.Context, int) ([]devices.Device, error) {
				r := tc.rounds[calls]
				calls++
				return r.found, r.err
			}
			hidden = func() []string { return tc.rounds[calls-1].hidden }

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			var out bytes.Buffer
			gotHidden, err := WriteJSON(ctx, &out)
			if !tc.cancelled && calls != scanRounds {
				t.Fatalf("scan rounds = %d, want %d", calls, scanRounds)
			}
			if !slices.Equal(gotHidden, tc.wantHidden) {
				t.Fatalf("hidden = %q, want %q", gotHidden, tc.wantHidden)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if strings.Count(out.String(), "\n") != 1 {
				t.Fatalf("output is not a single line: %q", out.String())
			}
			var got []Entry
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("output is not JSON: %v (%q)", err, out.String())
			}
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("entries = %s, want %+v", out.String(), tc.want)
			}
		})
	}
}

// -l tells the user to run go2tv -pair only when a cast would need it: a
// stored pairing or a PIN-less transient receiver needs none.
func TestAirPlayPairing(t *testing.T) {
	const id = "PSI-1"
	dev := devices.Device{Name: "Living Room", Addr: "http://192.168.1.40:7000", Type: devices.DeviceTypeAirPlay, ID: id}
	transient := airplay.ReceiverInfo{PairingID: id, Features: airplay.Features{1<<airplay.FeatureUnifiedControl | 1<<airplay.FeatureCoreUtilsPairing | 1<<airplay.FeatureVideoV2}}
	pin := transient
	pin.StatusFlags = airplay.FlagPINRequired
	pinMAC := pin
	pinMAC.DeviceID = "AA:BB:CC:DD:EE:FF"
	password := airplay.ReceiverInfo{PairingID: id, PasswordRequired: true}

	tt := []struct {
		name          string
		store         airplaycreds.Store
		info          *airplay.ReceiverInfo
		wantPaired    bool
		wantNeedsPair bool
	}{
		{name: "stored pairing", store: pairedStore(t, id), info: &pin, wantPaired: true},
		{name: "stored pairing, id case differs", store: pairedStore(t, strings.ToLower(id)), info: &pin, wantPaired: true},
		{name: "PIN receiver without pairing", store: pairedStore(t, "OTHER"), info: &pin, wantNeedsPair: true},
		{name: "transient receiver without pairing", store: pairedStore(t, "OTHER"), info: &transient},
		{
			name:       "password receiver, password stored",
			store:      pairedStoreRecord(t, airplaycreds.Record{ReceiverID: id, Addr: "192.168.1.40:7000", Password: "secret"}),
			info:       &password,
			wantPaired: true,
		},
		{name: "password receiver without password", store: pairedStore(t, "OTHER"), info: &password, wantNeedsPair: true},
		{name: "receiver discovery does not know", store: pairedStore(t, "OTHER"), wantNeedsPair: true},
		{name: "no credential store", info: &pin, wantNeedsPair: true},
		{
			// A reset receiver keeps its MAC but announces a new psi; the
			// old pairing no longer verifies, so the cast asks for a PIN.
			name:          "same deviceid, older pairing identity",
			store:         pairedStoreRecord(t, airplaycreds.Record{ReceiverID: "OLD-PSI", DeviceID: pinMAC.DeviceID, Addr: "192.168.1.40:7000"}),
			info:          &pinMAC,
			wantNeedsPair: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			orig := receiver
			t.Cleanup(func() { receiver = orig })
			receiver = func(string) (airplay.ReceiverInfo, bool) {
				if tc.info == nil {
					return airplay.ReceiverInfo{}, false
				}
				return *tc.info, true
			}
			paired, needsPair := AirPlayPairing(tc.store, dev)
			if paired != tc.wantPaired || needsPair != tc.wantNeedsPair {
				t.Fatalf("AirPlayPairing = (%v, %v), want (%v, %v)", paired, needsPair, tc.wantPaired, tc.wantNeedsPair)
			}
		})
	}
}

// -l tells a password receiver apart: its hint asks for the password, not a
// PIN pairing, and names the running program.
func TestAirPlayNote(t *testing.T) {
	dev := devices.Device{Name: "Mac", Addr: "http://192.168.1.40:7000", Type: devices.DeviceTypeAirPlay, ID: "PSI-1"}
	tt := []struct {
		name    string
		info    airplay.ReceiverInfo
		program string
		want    string
	}{
		{name: "PIN receiver", info: airplay.ReceiverInfo{StatusFlags: airplay.FlagPINRequired}, program: "go2tv",
			want: " (not paired: go2tv -pair -t airplay://192.168.1.40:7000)"},
		{name: "password receiver", info: airplay.ReceiverInfo{PasswordRequired: true}, program: "go2tv-lite",
			want: " (password required: go2tv-lite -pair -t airplay://192.168.1.40:7000)"},
		{name: "transient receiver", info: airplay.ReceiverInfo{Features: airplay.Features{1 << airplay.FeatureCoreUtilsPairing}}, program: "go2tv"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			orig := receiver
			t.Cleanup(func() { receiver = orig })
			receiver = func(string) (airplay.ReceiverInfo, bool) { return tc.info, true }
			if got := AirPlayNote(nil, dev, tc.program); got != tc.want {
				t.Fatalf("AirPlayNote = %q, want %q", got, tc.want)
			}
		})
	}
}
