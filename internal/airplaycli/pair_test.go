package airplaycli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

func TestReadPIN(t *testing.T) {
	tt := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{name: "retries until 4 digits", input: "12a4\n123\n1234\n", want: "1234"},
		{name: "trims terminal line endings", input: " 0042\r\n", want: "0042"},
		{name: "input closed before a PIN", input: "12\n", wantErr: io.EOF},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			lines := newLineSource(strings.NewReader(tc.input))
			defer lines.Close()
			got, err := readPIN(context.Background(), lines, io.Discard, "PIN: ")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("readPIN error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("readPIN = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadPINCancelWhileReading(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	lines := newLineSource(r)
	defer lines.Close()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := readPIN(ctx, lines, io.Discard, "PIN: ")
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the read block
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("readPIN error = %v, want context.Canceled", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("readPIN kept waiting on the terminal after ctx was cancelled")
	}
}

func TestPairTarget(t *testing.T) {
	tt := []struct {
		name   string
		target string
		noTTY  bool
		// transient: the receiver announces PIN-less sessions (shairport-sync
		// has no screen; its fixed PIN is not shown); refused: yet it
		// refuses them, so it needs a PIN after all.
		transient, refused bool
		// ptpErr makes the receiver a speaker that refuses NTP timing after
		// the PIN-less pair-setup, and fails the PTP retry with ptpErr.
		ptpErr   error
		wantErr  error
		wantAddr string
	}{
		{name: "http target rejected", target: "http://192.0.2.1:7000", wantErr: devices.ErrAirPlayTarget},
		{name: "no terminal for the PIN", target: "airplay://192.0.2.1:7000", noTTY: true, wantErr: ErrNoTTY},
		{name: "pairs and saves", target: "airplay://192.0.2.1:7000", wantAddr: "http://192.0.2.1:7000"},
		{name: "PIN-less receiver needs no pairing", target: "airplay://192.0.2.1:7000", noTTY: true, transient: true},
		{name: "announced PIN-less but refused: PIN pairing", target: "airplay://192.0.2.1:7000", transient: true, refused: true,
			wantAddr: "http://192.0.2.1:7000"},
		{name: "PIN-less speaker without PTP ports needs no pairing", target: "airplay://192.0.2.1:7000", noTTY: true,
			transient: true, ptpErr: airplay.ErrPTPPorts},
		{name: "PIN-less speaker without PTP support needs no pairing", target: "airplay://192.0.2.1:7000", noTTY: true,
			transient: true, ptpErr: airplay.ErrNeedsPTP},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var gotCfg airplaycast.PairConfig
			var gotPIN string
			paired := false
			d := deps{
				openTTY: func() (io.ReadCloser, error) {
					if tc.noTTY {
						return nil, ErrNoTTY
					}
					return io.NopCloser(strings.NewReader("1234\n")), nil
				},
				pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
					paired, gotCfg = true, cfg
					pin, err := cfg.PIN(ctx)
					gotPIN = pin
					return airplaycreds.Record{Name: cfg.Name}, err
				},
				// macOS refuses /info before pairing: only mDNS names it.
				receiver: func(string) (airplay.ReceiverInfo, bool) {
					info := airplay.ReceiverInfo{Name: "Living Room", PairingID: "PSI-1"}
					if tc.transient {
						info.Features[0] = 1 << airplay.FeatureSystemPairing
					}
					return info, true
				},
				newClient: func(cfg airplaycast.Config) *airplaycast.Client {
					rcv := &fakeReceiver{}
					if tc.refused {
						rcv.password = "secret" // takes no PIN-less session
					}
					cfg.Dial = rcv.dial
					if tc.ptpErr != nil {
						cfg.AudioOnly = true
						cfg.DialAudio = func(_ context.Context, _ string, _ airplay.Auth, opts airplay.Options) (airplaycast.AudioSession, error) {
							if opts.PTP {
								return nil, fmt.Errorf("DialAudio: usePTP: %w", tc.ptpErr)
							}
							return nil, fmt.Errorf("DialAudio: %w: %w", airplay.ErrNeedsPTP, airplay.ErrNotAccepted)
						}
					}
					return airplaycast.New(cfg)
				},
			}
			var out bytes.Buffer
			err := pairTarget(context.Background(), tc.target, nil, &out, d)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Pair error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil || (tc.transient && !tc.refused) {
				if paired {
					t.Fatal("Pair contacted the receiver despite the error")
				}
				if tc.transient && !strings.Contains(out.String(), "Living Room needs no pairing") {
					t.Fatalf("output %q does not say no pairing is needed", out.String())
				}
				return
			}
			if gotCfg.Addr != tc.wantAddr || gotPIN != "1234" {
				t.Fatalf("paired addr %q pin %q, want %q 1234", gotCfg.Addr, gotPIN, tc.wantAddr)
			}
			if gotCfg.Name != "Living Room" || gotCfg.PairingID != "PSI-1" {
				t.Fatalf("pair config name %q id %q, want the announced Living Room PSI-1", gotCfg.Name, gotCfg.PairingID)
			}
			if !strings.Contains(out.String(), "Paired with Living Room") {
				t.Fatalf("output %q lacks the success line", out.String())
			}
		})
	}
}

// A receiver that requires its AirPlay password (mDNS pw, or /info when mDNS
// missed it) is paired with the password read from stdin, so scripts can
// pipe it; the password is never printed. Other receivers keep the PIN flow.
func TestPairTargetPassword(t *testing.T) {
	const secret = "pass word" // inner spaces are part of a password
	tt := []struct {
		name         string
		mdns         *airplay.ReceiverInfo
		probe        airplay.ReceiverInfo
		probeErr     error
		wantPassword bool
		wantOut      []string
	}{
		{
			name:         "mDNS announces a password",
			mdns:         &airplay.ReceiverInfo{Name: "Living Room", PasswordRequired: true},
			wantPassword: true,
			wantOut: []string{"AirPlay password for Living Room: ", "Wrong password, try again",
				"Accept the AirPlay request on Living Room", "Password accepted by Living Room"},
		},
		{
			name:         "not announced, /info says password",
			probe:        airplay.ReceiverInfo{Name: "Mac", PasswordRequired: true},
			wantPassword: true,
			wantOut:      []string{"AirPlay password for Mac: "},
		},
		{
			name:     "not announced, /info hidden: PIN",
			probeErr: airplay.ErrInfoRestricted,
			wantOut:  []string{"PIN shown on the receiver: ", "Paired with 192.0.2.1"},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var gotCfg airplaycast.PairConfig
			var got string
			d := deps{
				// No terminal: a password still comes from stdin.
				openTTY: func() (io.ReadCloser, error) {
					if tc.wantPassword {
						return nil, ErrNoTTY
					}
					return io.NopCloser(strings.NewReader("1234\n")), nil
				},
				stdin: io.NopCloser(strings.NewReader("wrong\n" + secret + "\r\n")),
				receiver: func(string) (airplay.ReceiverInfo, bool) {
					if tc.mdns == nil {
						return airplay.ReceiverInfo{}, false
					}
					return *tc.mdns, true
				},
				probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
					return tc.probe, tc.probeErr
				},
				pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
					gotCfg = cfg
					for {
						cfg.Stage(airplaycast.EnterPIN)
						pin, err := cfg.PIN(ctx)
						if err != nil {
							return airplaycreds.Record{}, err
						}
						got = pin
						if cfg.Password && pin != secret {
							cfg.Stage(airplaycast.WrongPIN)
							continue
						}
						cfg.Stage(airplaycast.WaitingAccept) // macOS accept prompt
						return airplaycreds.Record{Name: cfg.Name}, nil
					}
				},
			}
			var out bytes.Buffer
			if err := pairTarget(context.Background(), testTarget, nil, &out, d); err != nil {
				t.Fatalf("Pair error = %v", err)
			}
			if gotCfg.Password != tc.wantPassword {
				t.Fatalf("PairConfig.Password = %v, want %v", gotCfg.Password, tc.wantPassword)
			}
			want := "1234"
			if tc.wantPassword {
				want = secret
			}
			if got != want {
				t.Fatalf("pair got %q, want %q", got, want)
			}
			for _, s := range tc.wantOut {
				if !strings.Contains(out.String(), s) {
					t.Fatalf("output %q lacks %q", out.String(), s)
				}
			}
			if strings.Contains(out.String(), secret) {
				t.Fatalf("output %q shows the password", out.String())
			}
		})
	}
}
