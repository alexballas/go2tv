package gui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/test"
	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// fakeReceiverPair follows airplaycast.Pair's stage order against a receiver
// whose PIN is pin, or whose password is pin when the config asks for a
// password, saving the record on success.
func fakeReceiverPair(pin string) func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error) {
	return func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		for attempt := 1; ; attempt++ {
			if !cfg.Password {
				cfg.Stage(airplaycast.WaitingAccept)
			}
			cfg.Stage(airplaycast.EnterPIN)
			got, err := cfg.PIN(ctx)
			if err != nil {
				return airplaycreds.Record{}, err
			}
			cfg.Stage(airplaycast.Verifying)
			if got == pin {
				break
			}
			if attempt == 3 {
				return airplaycreds.Record{}, airplay.ErrWrongPIN
			}
			cfg.Stage(airplaycast.WrongPIN)
		}
		rec := airplaycreds.Record{ReceiverID: cfg.PairingID, Credentials: "creds"}
		if cfg.Password {
			rec = airplaycreds.Record{ReceiverID: cfg.PairingID, Password: pin}
		}
		return rec, cfg.Store.Save(rec)
	}
}

func TestPairingFlow(t *testing.T) {
	tt := []struct {
		name      string
		password  bool     // receiver requires its AirPlay password
		secret    string   // the receiver's PIN or password
		pins      []string // typed each time the dialog asks for a PIN
		cancel    bool     // user closes the dialog when the PIN is asked
		wantErr   error
		wantSaved bool
		wantText  string // shown at some point
		notText   string // never shown
	}{
		{name: "right PIN", secret: "4321", pins: []string{"4321"}, wantSaved: true, wantText: "Enter the PIN shown on Mac."},
		{name: "wrong PIN then right PIN", secret: "4321", pins: []string{"1111", "4321"}, wantSaved: true,
			wantText: "Wrong PIN. Enter the new PIN shown on Mac."},
		{name: "dialog closed", secret: "4321", cancel: true, wantErr: context.Canceled},
		{name: "three wrong PINs", secret: "4321", pins: []string{"1111", "2222", "3333"}, wantErr: airplay.ErrWrongPIN},
		{name: "password", password: true, secret: "pass word", pins: []string{"pass word"}, wantSaved: true,
			wantText: "Enter the AirPlay password of Mac.", notText: "PIN"},
		{name: "wrong password then right one", password: true, secret: "pass word", pins: []string{"1234", "pass word"},
			wantSaved: true, wantText: "Wrong password. Try again.", notText: "PIN"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store := airplaycreds.NewPrefsStore(mapPrefs{}, "")
			views := make(chan pairingView, 32)
			flow := newPairingFlow("Mac", tc.password, func(v pairingView) { views <- v })
			if flow.submit(tc.secret) {
				t.Fatal("PIN accepted before the receiver asked for one")
			}
			shown := []string{flow.startText()}

			type result struct{ err error }
			done := make(chan result, 1)
			go func() {
				_, err := flow.run(ctx, airplaycast.PairConfig{PairingID: "psi", Store: store}, fakeReceiverPair(tc.secret))
				done <- result{err}
			}()

			malformed := []string{"12a4", "123"}
			if tc.password {
				malformed = []string{""}
			}
			pins := tc.pins
			var res result
		loop:
			for {
				select {
				case v := <-views:
					shown = append(shown, v.text)
					if !v.pinWanted {
						continue
					}
					if tc.cancel {
						cancel()
						continue
					}
					for _, bad := range malformed {
						if flow.submit(bad) {
							t.Fatalf("malformed PIN %q submitted", bad)
						}
					}
					if len(pins) == 0 {
						t.Fatal("asked for more PINs than expected")
					}
					if !flow.submit(pins[0]) {
						t.Fatalf("PIN %q not delivered", pins[0])
					}
					pins = pins[1:]
				case res = <-done:
					break loop
				case <-time.After(5 * time.Second):
					t.Fatal("pairing did not finish")
				}
			}
			if !errors.Is(res.err, tc.wantErr) {
				t.Fatalf("run() error = %v, want %v", res.err, tc.wantErr)
			}
			recs, err := store.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			// A password pairing saves the password, not credentials.
			saved := len(recs) == 1 && recs[0].ReceiverID == "psi" && (recs[0].Password != "") == tc.password
			if saved != tc.wantSaved {
				t.Fatalf("saved records = %v, want saved=%v password=%v", recs, tc.wantSaved, tc.password)
			}
			all := strings.Join(shown, "\n")
			if tc.wantText != "" && !strings.Contains(all, tc.wantText) {
				t.Fatalf("dialog showed %q, want %q", shown, tc.wantText)
			}
			if tc.notText != "" && strings.Contains(all, tc.notText) {
				t.Fatalf("dialog showed %q, must not mention %q", shown, tc.notText)
			}
		})
	}
}

func TestPINEntryAcceptsFourDigits(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	tt := []struct {
		name  string
		typed string
		paste string
		want  string
	}{
		{name: "typing stops at four digits", typed: "12a3 456", want: "1234"},
		{name: "paste keeps digits", paste: "9-8 7x6 5", want: "9876"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			entry := newPINEntry()
			test.Type(entry, tc.typed)
			if tc.paste != "" {
				clipboard := app.Clipboard()
				clipboard.SetContent(tc.paste)
				entry.TypedShortcut(&fyne.ShortcutPaste{Clipboard: clipboard})
			}
			if entry.Text != tc.want {
				t.Fatalf("PIN entry = %q, want %q", entry.Text, tc.want)
			}
		})
	}
}

// Desktop and mobile settings list pairings through the same helpers.
func TestAirPlayPairingsList(t *testing.T) {
	recs := []airplaycreds.Record{
		{ReceiverID: "psi-3", Name: " living room\t", Addr: "192.0.2.3:7000"},
		{ReceiverID: "psi-2", Addr: "192.0.2.2:7000"},
		{ReceiverID: "psi-1", Name: "Office Mac", Addr: "192.0.2.1:7000"},
		{DeviceID: "AA:BB:CC:DD:EE:FF"},
	}
	sortAirPlayPairings(recs)
	var got []string
	for _, rec := range recs {
		got = append(got, airplayPairingName(rec))
	}
	want := []string{"192.0.2.2:7000", "AA:BB:CC:DD:EE:FF", "living room", "Office Mac"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("pairings listed as %q, want %q", got, want)
	}
}
