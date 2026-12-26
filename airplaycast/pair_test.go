package airplaycast

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycreds"
)

// fakePairing scripts pair-setups: finishErrs[i] answers the i-th PIN.
type fakePairing struct {
	mu         sync.Mutex
	creds      airplay.Credentials
	startErr   error
	finishErrs []error
	starts     int
	closes     int
	pins       []string
}

func (f *fakePairing) start(_ context.Context, addr, _ string) (pairer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if addr != testAddr {
		return nil, fmt.Errorf("start %q: wrong address", addr)
	}
	if f.startErr != nil {
		return nil, f.startErr
	}
	f.starts++
	return &fakePairer{f: f, n: f.starts - 1}, nil
}

func (f *fakePairing) counts() (starts, closes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.closes
}

type fakePairer struct {
	f *fakePairing
	n int
}

func (p *fakePairer) Finish(_ context.Context, pin string) (airplay.Credentials, error) {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	p.f.pins = append(p.f.pins, pin)
	if p.n < len(p.f.finishErrs) && p.f.finishErrs[p.n] != nil {
		return airplay.Credentials{}, p.f.finishErrs[p.n]
	}
	return p.f.creds, nil
}

func (p *fakePairer) Close() error {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	p.f.closes++
	return nil
}

func TestPair(t *testing.T) {
	wrongPIN := fmt.Errorf("Finish: /pair-setup: code 0x2: %w: %w", airplay.ErrWrongPIN, airplay.ErrPairingRejected)
	tt := []struct {
		name       string
		startErr   error
		finishErrs []error
		pins       []string
		wantErr    error
		wantStages []PairStage
		wantPINs   []string
		wantStarts int
	}{
		{
			name:       "wrong PIN then right PIN",
			finishErrs: []error{wrongPIN},
			pins:       []string{"1111", " 2222\n"},
			wantPINs:   []string{"1111", "2222"},
			wantStages: []PairStage{
				WaitingAccept, EnterPIN, Verifying, WrongPIN,
				WaitingAccept, EnterPIN, Verifying,
			},
			wantStarts: 2,
		},
		{
			name:       "three wrong PINs give up",
			finishErrs: []error{wrongPIN, wrongPIN, wrongPIN, nil},
			pins:       []string{"1", "2", "3", "4"},
			wantErr:    airplay.ErrWrongPIN,
			wantPINs:   []string{"1", "2", "3"},
			wantStarts: 3,
		},
		{
			name:       "accept prompt declined",
			startErr:   fmt.Errorf("StartPairing: %w", airplay.ErrPairingDeclined),
			wantErr:    airplay.ErrPairingDeclined,
			wantStages: []PairStage{WaitingAccept},
		},
		{
			name:       "backoff is not retried",
			finishErrs: []error{fmt.Errorf("Finish: %w: %w", airplay.ErrPairingBackoff, airplay.ErrPairingRejected)},
			pins:       []string{"1111"},
			wantErr:    airplay.ErrPairingBackoff,
			wantPINs:   []string{"1111"},
			wantStarts: 1,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakePairing{creds: testCreds("PSI"), startErr: tc.startErr, finishErrs: tc.finishErrs}
			store := newStore()
			var stages []PairStage
			pins := slices.Clone(tc.pins)
			rec, err := Pair(context.Background(), PairConfig{
				Addr: "http://" + testAddr, Name: "Living Room", PairingID: "PSI", Store: store,
				Stage: func(s PairStage) { stages = append(stages, s) },
				PIN: func(context.Context) (string, error) {
					pin := pins[0]
					pins = pins[1:]
					return pin, nil
				},
				Probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
					return airplay.ReceiverInfo{PairingID: "PSI", DeviceID: "AA:BB:CC:DD:EE:FF"}, nil
				},
				start: fake.start,
			})
			starts, closes := fake.counts()
			if starts != tc.wantStarts || closes != starts {
				t.Fatalf("starts = %d closes = %d, want %d of each", starts, closes, tc.wantStarts)
			}
			if !slices.Equal(fake.pins, tc.wantPINs) {
				t.Fatalf("PINs tried = %q, want %q", fake.pins, tc.wantPINs)
			}
			if tc.wantStages != nil && !slices.Equal(stages, tc.wantStages) {
				t.Fatalf("stages = %v, want %v", stages, tc.wantStages)
			}
			recs, lerr := store.List()
			if lerr != nil {
				t.Fatalf("List: %v", lerr)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Pair err = %v, want %v", err, tc.wantErr)
				}
				if len(recs) != 0 {
					t.Fatalf("failed pairing saved %v", recs)
				}
				return
			}
			if err != nil {
				t.Fatalf("Pair: %v", err)
			}
			if len(recs) != 1 || recs[0].Credentials != fake.creds.String() {
				t.Fatalf("saved %v, want one record with the new credentials", recs)
			}
			if rec.ReceiverID != "PSI" || rec.DeviceID != "AA:BB:CC:DD:EE:FF" || rec.Addr != testAddr || rec.Name != "Living Room" {
				t.Fatalf("record = %v", rec)
			}
			// The saved record is what the next Connect uses.
			d := &fakeDialer{}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingPIN, Store: store, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			if err := c.Connect(context.Background()); err != nil {
				t.Fatalf("Connect after Pair: %v", err)
			}
			if d.auths[0].Creds == nil || d.auths[0].Creds.String() != fake.creds.String() {
				t.Fatalf("Connect did not use the paired credentials")
			}
		})
	}
}

// A pairing is used by the next cast to the receiver as discovery announces
// it. shairport-sync pairs as its deviceid and announces an unrelated psi.
func TestPairingUsedByNextConnect(t *testing.T) {
	tt := []struct {
		name               string
		credsID            string
		psi, deviceID      string
		probe              airplay.ReceiverInfo
		probeErr           error
		connectID, connMAC string
	}{
		{name: "Apple receiver, psi is the pairing identity", credsID: "PSI", psi: "PSI", deviceID: "AA:BB:CC:DD:EE:FF",
			probeErr: airplay.ErrInfoRestricted, connectID: "PSI"},
		{name: "shairport-sync pairs as its deviceid", credsID: "b8:27:eb:52:99:f0",
			psi: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", deviceID: "b8:27:eb:52:99:f0",
			probe:     airplay.ReceiverInfo{PairingID: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", DeviceID: "B8:27:EB:52:99:F0"},
			connectID: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", connMAC: "B8:27:EB:52:99:F0"},
		{name: "shairport-sync, /info unreadable while pairing", credsID: "b8:27:eb:52:99:f0",
			psi: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", deviceID: "B8:27:EB:52:99:F0", probeErr: errors.New("timeout"),
			connectID: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", connMAC: "B8:27:EB:52:99:F0"},
		// Samsung CU8572: pairs as its Wi-Fi MAC, neither its psi nor deviceid.
		{name: "Samsung TV pairs as an id it never announces", credsID: "88:3D:BD:45:46:BB",
			psi: "00000000-0000-0000-0000-883DBD4546BB", deviceID: "E0:03:6B:4A:62:2C",
			probe:     airplay.ReceiverInfo{PairingID: "00000000-0000-0000-0000-883DBD4546BB", DeviceID: "E0:03:6B:4A:62:2C"},
			connectID: "00000000-0000-0000-0000-883DBD4546BB", connMAC: "E0:03:6B:4A:62:2C"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakePairing{creds: testCreds(tc.credsID)}
			store := newStore()
			_, err := Pair(t.Context(), PairConfig{
				Addr: "http://" + testAddr, PairingID: tc.psi, DeviceID: tc.deviceID, Store: store,
				PIN: func(context.Context) (string, error) { return "3939", nil },
				Probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
					return tc.probe, tc.probeErr
				},
				start: fake.start,
			})
			if err != nil {
				t.Fatalf("Pair: %v", err)
			}
			// Transient-capable: only a found pairing makes Connect use creds.
			d := &fakeDialer{}
			c := New(Config{Addr: testAddr, PairingID: tc.connectID, DeviceID: tc.connMAC, Mode: airplay.PairingTransient,
				Store: store, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			if err := c.Connect(t.Context()); err != nil {
				t.Fatalf("Connect after Pair: %v", err)
			}
			if d.auths[0].Creds == nil || d.auths[0].Creds.String() != fake.creds.String() {
				t.Fatalf("Connect did not use the paired credentials")
			}
		})
	}
}

func TestPairCancelWhileWaitingForPIN(t *testing.T) {
	fake := &fakePairing{creds: testCreds("PSI")}
	store := newStore()
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan struct{})
	never := make(chan struct{})
	defer close(never)
	errc := make(chan error, 1)
	go func() {
		_, err := Pair(ctx, PairConfig{
			Addr: testAddr, Store: store, Probe: noProbe(t), start: fake.start,
			// A PIN source that ignores ctx must not keep Pair waiting.
			PIN: func(context.Context) (string, error) {
				close(asked)
				<-never
				return "", nil
			},
		})
		errc <- err
	}()
	<-asked
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Pair err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Pair still waiting for the PIN after cancel")
	}
	if starts, closes := fake.counts(); starts != 1 || closes != 1 {
		t.Fatalf("starts = %d closes = %d, want the pairing closed", starts, closes)
	}
	if recs, _ := store.List(); len(recs) != 0 {
		t.Fatalf("cancelled pairing saved %v", recs)
	}
}

// A password receiver (macOS "Require password") pairs with its password as
// the transient PIN; only a password the receiver accepted is saved.
func TestPairPassword(t *testing.T) {
	wrong := fmt.Errorf("Dial: /pair-setup: code 0x2: %w: %w", airplay.ErrWrongPIN, airplay.ErrPairingRejected)
	tt := []struct {
		name       string
		inputs     []string
		verifyErrs []error
		wantErr    error
		wantStages []PairStage
	}{
		{
			name: "right password saved", inputs: []string{"la la"}, verifyErrs: []error{nil},
			wantStages: []PairStage{EnterPIN, Verifying, WaitingAccept},
		},
		{
			name: "wrong password asked again", inputs: []string{"nope", "la la"}, verifyErrs: []error{wrong, nil},
			wantStages: []PairStage{EnterPIN, Verifying, WaitingAccept, WrongPIN, EnterPIN, Verifying, WaitingAccept},
		},
		{
			name: "declined prompt is not a wrong password", inputs: []string{"la la"},
			verifyErrs: []error{fmt.Errorf("Dial: %w", airplay.ErrNotAccepted)}, wantErr: airplay.ErrNotAccepted,
			wantStages: []PairStage{EnterPIN, Verifying, WaitingAccept},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := newStore()
			var tried []string
			var got []PairStage
			inputs := tc.inputs
			rec, err := Pair(context.Background(), PairConfig{
				Addr: "http://" + testAddr, Name: "iMac", PairingID: "PSI", Store: store, Password: true,
				Stage: func(s PairStage) { got = append(got, s) },
				PIN: func(context.Context) (string, error) {
					in := inputs[0]
					inputs = inputs[1:]
					return in + "\n", nil
				},
				Probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
					return airplay.ReceiverInfo{}, airplay.ErrInfoRestricted
				},
				verify: func(_ context.Context, addr, password string, opts airplay.Options) error {
					if addr != testAddr {
						t.Fatalf("verify addr = %q", addr)
					}
					tried = append(tried, password)
					opts.OnAcceptPrompt()
					err := tc.verifyErrs[0]
					tc.verifyErrs = tc.verifyErrs[1:]
					return err
				},
			})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("Pair err = %v, want %v", err, tc.wantErr)
			}
			if !slices.Equal(got, tc.wantStages) {
				t.Fatalf("stages = %v, want %v", got, tc.wantStages)
			}
			// Spaces inside a password are kept.
			if tried[len(tried)-1] != "la la" {
				t.Fatalf("passwords tried = %q", tried)
			}
			saved, ok, _ := store.Lookup(airplaycreds.Key{ReceiverID: "PSI"})
			if tc.wantErr != nil {
				if ok {
					t.Fatalf("saved %v after a failed pairing", saved)
				}
				return
			}
			if !ok || saved.Password != "la la" || saved.Credentials != "" || rec.Password != "la la" {
				t.Fatalf("saved = %v ok=%v, want the password record", saved, ok)
			}
		})
	}
}
