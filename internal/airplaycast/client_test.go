package airplaycast

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

const testAddr = "192.168.1.20:7000"

// fakeSession stands in for *airplay.Session.
type fakeSession struct {
	mu       sync.Mutex
	st       airplay.Status
	playErr  error
	clearErr error // fails Clear: a receiver refusing to remove an item
	// dropOnClear ends the session after a removal it accepted; dropOnWait
	// with the next WaitStarted answer.
	dropOnClear, dropOnWait bool
	// waitErrs answer WaitStarted per item before waitErr does.
	waitErrs  []error
	clears    int
	waitErr   error
	waitBlock bool
	volErr    error
	recvDB    float64 // receiver level ReadVolumeDB answers when recvKnown
	recvKnown bool
	model     string // Info().Model
	// readErr fails ReadVolumeDB, then ends the session when readEnds.
	readErr  error
	readEnds bool
	readGate chan struct{} // ReadVolumeDB waits for it, when set
	// ReadVolumeDB answers the level when the gate opens (after levels set
	// meanwhile), or with staleRead the one when it was asked.
	staleRead bool
	// appleFloor answers -30 after a mute, like macOS (set an Apple model).
	appleFloor bool
	reading    chan struct{} // closed once ReadVolumeDB is called, when set
	reads      int
	plays      []airplay.PlayOptions
	urls       []string
	subs       []int
	started    bool // WaitStarted returned nil
	earlySub   bool // SelectSubtitle arrived before the item started
	volumes    []float64
	onVolume   func() // runs in SetVolume, before it returns volErr
	resumes    int
	pauses     int
	done       chan struct{}
	closeOnce  sync.Once
}

func newFakeSession() *fakeSession {
	return &fakeSession{
		done: make(chan struct{}),
		st:   airplay.Status{State: "playing", Rate: 1, Started: true},
	}
}

func (f *fakeSession) Play(_ context.Context, rawURL string, po airplay.PlayOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = append(f.urls, rawURL)
	f.plays = append(f.plays, po)
	return f.playErr
}

func (f *fakeSession) Clear(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears++
	if f.dropOnClear {
		f.closeOnce.Do(func() { close(f.done) })
	}
	return f.clearErr
}

func (f *fakeSession) WaitStarted(ctx context.Context) error {
	f.mu.Lock()
	block, err := f.waitBlock, f.waitErr
	if len(f.waitErrs) > 0 {
		err, f.waitErrs = f.waitErrs[0], f.waitErrs[1:]
	}
	f.started = !block && err == nil
	if f.dropOnWait {
		f.dropOnWait = false
		f.closeOnce.Do(func() { close(f.done) })
	}
	f.mu.Unlock()
	if !block {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		return airplay.ErrClosed
	}
}

func (f *fakeSession) Pause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses++
	return nil
}

func (f *fakeSession) Resume(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes++
	return nil
}

func (f *fakeSession) Seek(context.Context, time.Duration) error { return nil }

func (f *fakeSession) SetVolume(_ context.Context, pct float64) error {
	f.mu.Lock()
	f.volumes = append(f.volumes, pct)
	on, err := f.onVolume, f.volErr
	if err == nil {
		f.recvDB = airplay.VolumeDB(pct)
		if pct == 0 && f.appleFloor {
			f.recvDB = -30
		}
	}
	f.mu.Unlock()
	if on != nil {
		on()
	}
	return err
}

func (f *fakeSession) ReadVolumeDB(ctx context.Context) (float64, error) {
	f.mu.Lock()
	f.reads++
	gate, reading, asked := f.readGate, f.reading, f.recvDB
	f.reading = nil
	f.mu.Unlock()
	if reading != nil {
		close(reading)
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		if f.readEnds {
			f.closeOnce.Do(func() { close(f.done) })
		}
		return 0, f.readErr
	}
	if !f.recvKnown {
		return 0, airplay.ErrVolumeUnsupported
	}
	if f.staleRead {
		return asked, nil
	}
	return f.recvDB, nil
}

func (f *fakeSession) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fakeSession) SelectSubtitle(_ context.Context, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs = append(f.subs, id)
	f.earlySub = f.earlySub || !f.started
	return nil
}

func (f *fakeSession) PlaybackInfo(context.Context) (airplay.Status, error) {
	select {
	case <-f.done:
		return f.Status(), airplay.ErrClosed
	default:
	}
	return f.Status(), nil
}

func (f *fakeSession) Status() airplay.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *fakeSession) setStatus(st airplay.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st = st
}

func (f *fakeSession) Info() airplay.ReceiverInfo { return airplay.ReceiverInfo{Model: f.model} }
func (f *fakeSession) Done() <-chan struct{}      { return f.done }
func (f *fakeSession) Err() error                 { return nil }

func (f *fakeSession) Close() error {
	f.closeOnce.Do(func() { close(f.done) })
	return nil
}

func (f *fakeSession) closed() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// fakeDialer hands out sessions made by next, which gets the dial index.
type fakeDialer struct {
	mu       sync.Mutex
	auths    []airplay.Auth
	sessions []*fakeSession
	next     func(n int) (*fakeSession, error)
}

func (d *fakeDialer) dial(_ context.Context, addr string, auth airplay.Auth, _ airplay.Options) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if addr != testAddr {
		return nil, fmt.Errorf("dial %q: %w", addr, net.ErrClosed)
	}
	n := len(d.auths)
	d.auths = append(d.auths, auth)
	next := d.next
	if next == nil {
		next = func(int) (*fakeSession, error) { return newFakeSession(), nil }
	}
	s, err := next(n)
	if err != nil {
		return nil, err
	}
	d.sessions = append(d.sessions, s)
	return s, nil
}

func (d *fakeDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.auths)
}

func (d *fakeDialer) session(i int) *fakeSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[i]
}

type mapPrefs map[string]string

func (m mapPrefs) String(k string) string { return m[k] }
func (m mapPrefs) SetString(k, v string)  { m[k] = v }
func newStore() *airplaycreds.PrefsStore  { return airplaycreds.NewPrefsStore(mapPrefs{}, "") }

// noProbe fails the test on a probe: it would reach the network.
func noProbe(t *testing.T) ProbeFunc {
	return func(context.Context, string) (airplay.ReceiverInfo, error) {
		t.Errorf("unexpected probe")
		return airplay.ReceiverInfo{}, airplay.ErrInfoRestricted
	}
}
func restrictedProbe(context.Context, string) (airplay.ReceiverInfo, error) {
	return airplay.ReceiverInfo{}, fmt.Errorf("Probe: %w", airplay.ErrInfoRestricted)
}

// testSeed is recognisable in logs.
var testSeed = bytes.Repeat([]byte{0xAB}, ed25519.SeedSize)

func testCreds(receiverID string) airplay.Credentials {
	return airplay.Credentials{
		ReceiverKey: bytes.Repeat([]byte{0x11}, ed25519.PublicKeySize),
		Seed:        testSeed,
		ReceiverID:  []byte(receiverID),
		ClientID:    []byte("CLIENT"),
	}
}

func testRecord(receiverID, deviceID, addr string) airplaycreds.Record {
	return airplaycreds.Record{
		ReceiverID: receiverID, DeviceID: deviceID, Addr: addr,
		Credentials: testCreds(cmpOr(receiverID, deviceID)).String(),
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// loadedClient is a client with one playing item on a fake session.
func loadedClient(t *testing.T, d *fakeDialer) *Client {
	t.Helper()
	c := New(Config{Addr: "http://" + testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
	t.Cleanup(func() { _ = c.ForceClose() })
	if err := c.Load(context.Background(), LoadRequest{URL: "http://h/a.mp4", SubtitleTrack: -1}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return c
}

func TestConnectResolvesAuth(t *testing.T) {
	busy := fmt.Errorf("/pair-setup: code 0x6: %w: %w", airplay.ErrPairingBusy, airplay.ErrPairingRejected)
	tt := []struct {
		name    string
		cfg     Config
		stored  []airplaycreds.Record
		probe   ProbeFunc
		dialErr error
		// dialErrOnce fails only the first dial with dialErr.
		dialErrOnce bool
		wantAuth    string // "creds", "transient" or "" (no successful dial); of the last dial
		wantErr     error
		wantDials   int
		wantForgot  bool
	}{
		{
			name:     "stored credentials by pairing id",
			cfg:      Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			stored:   []airplaycreds.Record{testRecord("PSI", "", "10.0.0.9:7000")},
			wantAuth: "creds", wantDials: 1,
		},
		{
			name:     "announced deviceid finds record keyed by psi",
			cfg:      Config{PairingID: "AA:BB:CC:DD:EE:FF", Mode: airplay.PairingPIN},
			stored:   []airplaycreds.Record{testRecord("PSI", "AA:BB:CC:DD:EE:FF", "")},
			wantAuth: "creds", wantDials: 1,
		},
		{
			name: "probe finds psi when discovery gave none",
			cfg:  Config{},
			probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
				return airplay.ReceiverInfo{PairingID: "PSI", DeviceID: "AA:BB"}, nil
			},
			stored:   []airplaycreds.Record{testRecord("PSI", "", "")},
			wantAuth: "creds", wantDials: 1,
		},
		{
			name:    "record of another receiver on a reused address is not used",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPIN},
			stored:  []airplaycreds.Record{testRecord("OTHER", "", testAddr)},
			wantErr: ErrPairingRequired,
		},
		{
			name:    "revoked credentials are forgotten",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPIN},
			stored:  []airplaycreds.Record{testRecord("PSI", "", "")},
			dialErr: fmt.Errorf("Dial: /pair-verify: code 0x2: %w: %w", airplay.ErrCredentialsRevoked, airplay.ErrPairingRejected),
			wantErr: ErrPairingRequired, wantDials: 1, wantForgot: true,
		},
		{
			name:    "receiver identity mismatch is forgotten",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPIN},
			stored:  []airplaycreds.Record{testRecord("PSI", "", "")},
			dialErr: fmt.Errorf("Dial: %w", airplay.ErrReceiverIdentity),
			wantErr: ErrPairingRequired, wantDials: 1, wantForgot: true,
		},
		{
			// shairport-sync reset: its pairing no longer verifies, but it
			// takes PIN-less sessions, so the cast needs no PIN dialog.
			name:    "stale pairing of a PIN-less receiver is forgotten, then PIN-less",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			stored:  []airplaycreds.Record{testRecord("PSI", "", "")},
			dialErr: fmt.Errorf("Dial: %w", airplay.ErrReceiverIdentity), dialErrOnce: true,
			wantAuth: "transient", wantDials: 2, wantForgot: true,
		},
		{
			name:    "address-only match is kept on identity mismatch",
			cfg:     Config{},
			probe:   restrictedProbe,
			stored:  []airplaycreds.Record{testRecord("OTHER", "", testAddr)},
			dialErr: fmt.Errorf("Dial: %w", airplay.ErrReceiverIdentity),
			wantErr: ErrPairingRequired, wantDials: 1,
		},
		{
			name:     "transient receiver without record",
			cfg:      Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			wantAuth: "transient", wantDials: 1,
		},
		{
			name: "unknown mode resolved by probe",
			cfg:  Config{PairingID: "PSI"},
			probe: func(context.Context, string) (airplay.ReceiverInfo, error) {
				var f airplay.Features
				f[0] = 1 << airplay.FeatureSystemPairing
				return airplay.ReceiverInfo{PairingID: "PSI", Features: f}, nil
			},
			wantAuth: "transient", wantDials: 1,
		},
		{
			name:    "transient refused falls back to PIN pairing",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			dialErr: fmt.Errorf("Dial: /pair-setup: code 0x2: %w: %w", airplay.ErrWrongPIN, airplay.ErrPairingRejected),
			wantErr: ErrPairingRequired, wantDials: 1,
		},
		{
			name:    "transient denied falls back to PIN pairing",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			dialErr: fmt.Errorf("Dial: %w", airplay.ErrDenied),
			wantErr: ErrPairingRequired, wantDials: 1,
		},
		{
			name:    "busy receiver is not a pairing problem",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			dialErr: busy,
			wantErr: airplay.ErrPairingBusy, wantDials: 1,
		},
		{
			name:    "accept prompt declined is reported as such",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingTransient},
			dialErr: fmt.Errorf("Dial: %w", airplay.ErrNotAccepted),
			wantErr: airplay.ErrNotAccepted, wantDials: 1,
		},
		{
			name:    "PIN receiver without record needs pairing",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPIN},
			wantErr: ErrPairingRequired,
		},
		{
			name:    "hidden /info means PIN pairing",
			cfg:     Config{PairingID: "PSI"},
			probe:   restrictedProbe,
			wantErr: ErrPairingRequired,
		},
		{
			name:    "password receiver without record asks for the password",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPassword},
			wantErr: airplay.ErrPasswordRequired,
		},
		{
			name:     "stored password signs in transiently",
			cfg:      Config{PairingID: "PSI", Mode: airplay.PairingPassword},
			stored:   []airplaycreds.Record{{ReceiverID: "PSI", Password: "secret"}},
			wantAuth: "password", wantDials: 1,
		},
		{
			name:    "changed password is forgotten and asked again",
			cfg:     Config{PairingID: "PSI", Mode: airplay.PairingPassword},
			stored:  []airplaycreds.Record{{ReceiverID: "PSI", Password: "old"}},
			dialErr: fmt.Errorf("Dial: /pair-setup: code 0x2: %w: %w", airplay.ErrWrongPIN, airplay.ErrPairingRejected),
			wantErr: ErrPairingRequired, wantDials: 1, wantForgot: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := newStore()
			for _, r := range tc.stored {
				if err := store.Save(r); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			d := &fakeDialer{next: func(n int) (*fakeSession, error) {
				if tc.dialErr != nil && (n == 0 || !tc.dialErrOnce) {
					return nil, tc.dialErr
				}
				return newFakeSession(), nil
			}}
			cfg := tc.cfg
			cfg.Addr, cfg.Store, cfg.Dial = "http://"+testAddr, store, d.dial
			cfg.Probe = tc.probe
			if cfg.Probe == nil {
				cfg.Probe = func(context.Context, string) (airplay.ReceiverInfo, error) {
					t.Fatalf("unexpected probe")
					return airplay.ReceiverInfo{}, nil
				}
			}
			c := New(cfg)
			defer c.ForceClose()

			err := c.Connect(context.Background())
			if tc.wantErr == nil && err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("Connect err = %v, want %v", err, tc.wantErr)
			}
			if got := d.count(); got != tc.wantDials {
				t.Fatalf("dials = %d, want %d", got, tc.wantDials)
			}
			if tc.wantAuth != "" {
				a := d.auths[len(d.auths)-1]
				got := "transient"
				switch {
				case a.Creds != nil:
					got = "creds"
				case a.Password != "":
					got = "password"
				}
				if got != tc.wantAuth || !c.IsConnected() {
					t.Fatalf("auth = %s connected=%v, want %s connected", got, c.IsConnected(), tc.wantAuth)
				}
			}
			recs, err := store.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if forgot := len(recs) < len(tc.stored); forgot != tc.wantForgot {
				t.Fatalf("forgot = %v, want %v (left %d of %d)", forgot, tc.wantForgot, len(recs), len(tc.stored))
			}
		})
	}
}

func TestGetStatusMapping(t *testing.T) {
	tt := []struct {
		name      string
		st        airplay.Status
		paused    bool // Pause sent through the client first
		want      string
		reason    string
		seekable  float64
		wantLive  bool
		wantCurr  float64
		wantDurat float64
	}{
		{name: "loading", st: airplay.Status{State: "loading"}, want: StateBuffering},
		{
			name: "playing", st: airplay.Status{State: "playing", Rate: 1, Started: true, Position: 5 * time.Second,
				Duration: 60 * time.Second, Seekable: airplay.TimeRange{End: 50 * time.Second}},
			want: StatePlaying, seekable: 50, wantCurr: 5, wantDurat: 60,
		},
		{name: "paused", st: airplay.Status{State: "paused", Started: true}, want: StatePaused},
		{name: "rate 0 after our pause", st: airplay.Status{State: "playing", Started: true}, paused: true, want: StatePaused},
		{
			// macOS playing events may carry no rate; that is not a pause.
			name: "playing without rate", st: airplay.Status{State: "playing", Started: true, Duration: 30 * time.Second},
			want: StatePlaying, seekable: 30, wantDurat: 30,
		},
		{name: "played to end", st: airplay.Status{State: "stopped", Reason: "ended", Started: true}, want: StateIdle, reason: IdleFinished},
		{name: "removed", st: airplay.Status{State: "stopped", Reason: "removed", Started: true}, want: StateIdle, reason: IdleCancelled},
		{name: "failed", st: airplay.Status{State: "playing", Failed: true, Reason: "error"}, want: StateIdle, reason: IdleError},
		{
			name: "live radio", st: airplay.Status{State: "playing", Rate: 1, Started: true, Live: true, Position: 7 * time.Second},
			want: StatePlaying, wantLive: true, wantCurr: 7,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{}
			c := loadedClient(t, d)
			if tc.paused {
				if err := c.Pause(context.Background()); err != nil {
					t.Fatalf("Pause: %v", err)
				}
			}
			d.session(0).setStatus(tc.st)
			got, err := c.GetStatus(context.Background())
			if err != nil {
				t.Fatalf("GetStatus: %v", err)
			}
			if got.PlayerState != tc.want || got.IdleReason != tc.reason {
				t.Fatalf("state = %s/%s, want %s/%s", got.PlayerState, got.IdleReason, tc.want, tc.reason)
			}
			if got.SeekableEnd != tc.seekable || got.Live != tc.wantLive || got.Current != tc.wantCurr || got.Duration != tc.wantDurat {
				t.Fatalf("status = %+v", got)
			}
			if got.ItemID != 1 {
				t.Fatalf("ItemID = %d, want 1", got.ItemID)
			}
		})
	}
}

func TestGetStatusFailsOnceSessionEnds(t *testing.T) {
	d := &fakeDialer{}
	c := loadedClient(t, d)
	d.session(0).Close() // receiver gone
	if _, err := c.GetStatus(context.Background()); err == nil {
		t.Fatalf("GetStatus after session end: want error")
	}
	if c.IsConnected() {
		t.Fatalf("IsConnected after session end")
	}
}

// A new session costs a new pairing, which macOS holds behind its accept
// prompt again: the next item replaces the queued one on the same session.
func TestLoadReplacesItem(t *testing.T) {
	refused := errors.New("command removePlayQueueItem: status 501")
	tt := []struct {
		name        string
		clearErr    error
		dropOnClear bool
		st          airplay.Status // the first item's, when set
		wantDials   int
	}{
		{name: "on the same session", wantDials: 1},
		{name: "on a new session when the receiver keeps the item", clearErr: refused, wantDials: 2},
		// Receivers drop a failed item themselves, but keep one played to
		// its end: the next would queue behind it.
		{name: "on the same session when the kept item failed", clearErr: refused, st: airplay.Status{State: "loading", Failed: true}, wantDials: 1},
		{name: "on a new session when the kept item played to its end", clearErr: refused, st: airplay.Status{State: "stopped", Reason: "ended", Started: true}, wantDials: 2},
		{name: "on a new session when the receiver drops it after the removal", dropOnClear: true, wantDials: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(n int) (*fakeSession, error) {
				s := newFakeSession()
				if n == 0 {
					s.clearErr, s.dropOnClear = tc.clearErr, tc.dropOnClear
				}
				return s, nil
			}}
			c := loadedClient(t, d)
			if tc.st != (airplay.Status{}) {
				d.session(0).setStatus(tc.st)
			}
			first := d.session(0)
			if err := c.Load(context.Background(), LoadRequest{URL: "http://h/b.mp4", SubtitleTrack: -1}); err != nil {
				t.Fatalf("second Load: %v", err)
			}
			if d.count() != tc.wantDials {
				t.Fatalf("dials = %d, want %d", d.count(), tc.wantDials)
			}
			if first.clears != 1 {
				t.Fatalf("Clear calls = %d, want 1", first.clears)
			}
			last := d.session(d.count() - 1)
			if !slices.Contains(last.urls, "http://h/b.mp4") || last.closed() {
				t.Fatalf("new item on session %d: urls %v closed %v", d.count()-1, last.urls, last.closed())
			}
			if tc.wantDials > 1 && (!first.closed() || d.auths[1] != d.auths[0]) {
				t.Fatalf("redial: first closed %v, auths %+v", first.closed(), d.auths)
			}
			if c.ItemID() != 2 {
				t.Fatalf("ItemID = %d, want 2", c.ItemID())
			}
		})
	}
}

// A refused item keeps its session: the GUI/CLI retry (SDR, transcode) must
// not dial again, which macOS holds behind its accept prompt. A session lost
// meanwhile is dialed afresh.
func TestRefusedLoadKeepsSessionForRetry(t *testing.T) {
	refused := fmt.Errorf("WaitStarted: %w (receiver error -11850)", airplay.ErrCouldNotPlay)
	timedOut := fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout)
	tt := []struct {
		name      string
		waitErr   error
		st        airplay.Status // the refused item's
		lost      bool           // the receiver drops the session with the refusal
		wantDials int
	}{
		{name: "receiver error", waitErr: refused, st: airplay.Status{State: "loading", Failed: true, Reason: "error"}, wantDials: 1},
		{name: "start timeout", waitErr: timedOut, st: airplay.Status{State: "loading"}, wantDials: 1},
		{name: "session lost", waitErr: fmt.Errorf("WaitStarted: %w", airplay.ErrReceiverClosed), lost: true, wantDials: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(n int) (*fakeSession, error) {
				s := newFakeSession()
				if n == 0 {
					s.waitErrs, s.st, s.dropOnWait = []error{tc.waitErr}, tc.st, tc.lost
				}
				return s, nil
			}}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			if err := c.Load(context.Background(), LoadRequest{URL: "http://h/hdr.mp4", SubtitleTrack: -1}); !errors.Is(err, airplay.ErrCouldNotPlay) && !errors.Is(err, airplay.ErrReceiverClosed) {
				t.Fatalf("first Load = %v, want the receiver's refusal", err)
			}
			first := d.session(0)
			if c.IsConnected() == tc.lost || first.closed() != tc.lost {
				t.Fatalf("after refusal: connected %v, session closed %v; want session kept %v", c.IsConnected(), first.closed(), !tc.lost)
			}
			if err := c.Load(context.Background(), LoadRequest{URL: "http://h/sdr.m3u8", SubtitleTrack: -1, Transcoded: true}); err != nil {
				t.Fatalf("retry Load: %v", err)
			}
			if d.count() != tc.wantDials {
				t.Fatalf("dials = %d, want %d", d.count(), tc.wantDials)
			}
			last := d.session(d.count() - 1)
			if !slices.Contains(last.urls, "http://h/sdr.m3u8") || last.closed() || !c.IsConnected() {
				t.Fatalf("retry on session %d: urls %v closed %v", d.count()-1, last.urls, last.closed())
			}
			if !tc.lost && first.clears != 1 {
				t.Fatalf("refused item not removed before the retry: %d Clear calls", first.clears)
			}
		})
	}
}

func TestLoadReportsBufferingWithNewItemWhileStarting(t *testing.T) {
	d := &fakeDialer{}
	c := loadedClient(t, d)
	sess := d.session(0)
	sess.mu.Lock()
	sess.waitBlock = true
	sess.mu.Unlock()
	loadErr := make(chan error, 1)
	go func() {
		loadErr <- c.Load(context.Background(), LoadRequest{URL: "http://h/b.mp4", SubtitleTrack: -1})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st, err := c.GetStatus(context.Background())
		if err == nil && st.ItemID == 2 {
			if st.PlayerState != StateBuffering {
				t.Fatalf("state while starting = %s, want BUFFERING", st.PlayerState)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no status for the new item while it starts: %+v %v", st, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = c.ForceClose()
	if err := <-loadErr; err == nil {
		t.Fatalf("Load after ForceClose: want error")
	}
}

func TestLoadRetriesRefusedHLSAsFileOnce(t *testing.T) {
	notPlayable := fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout)
	tt := []struct {
		name      string
		req       LoadRequest
		waitErrs  []error // per item
		wantErr   error
		wantTypes []airplay.MediaType
	}{
		{
			name:      "auto m3u8 refused then plays as file",
			req:       LoadRequest{URL: "http://h/master.m3u8"},
			waitErrs:  []error{notPlayable, nil},
			wantTypes: []airplay.MediaType{airplay.MediaTypeAuto, airplay.MediaTypeFile},
		},
		{
			name:      "streaming refused twice gives up after one retry",
			req:       LoadRequest{URL: "http://h/x", MediaType: airplay.MediaTypeStreaming},
			waitErrs:  []error{notPlayable, notPlayable, nil},
			wantErr:   airplay.ErrCouldNotPlay,
			wantTypes: []airplay.MediaType{airplay.MediaTypeStreaming, airplay.MediaTypeFile},
		},
		{
			name:      "mp4 is not retried",
			req:       LoadRequest{URL: "http://h/a.mp4"},
			waitErrs:  []error{notPlayable},
			wantErr:   airplay.ErrCouldNotPlay,
			wantTypes: []airplay.MediaType{airplay.MediaTypeAuto},
		},
		{
			name:      "unreachable URL is not retried",
			req:       LoadRequest{URL: "http://h/master.m3u8"},
			waitErrs:  []error{fmt.Errorf("WaitStarted: %w", airplay.ErrCannotFetch)},
			wantErr:   airplay.ErrCannotFetch,
			wantTypes: []airplay.MediaType{airplay.MediaTypeAuto},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(int) (*fakeSession, error) {
				s := newFakeSession()
				s.waitErrs = slices.Clone(tc.waitErrs)
				return s, nil
			}}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			tc.req.SubtitleTrack = -1
			err := c.Load(context.Background(), tc.req)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("Load: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("Load err = %v, want %v", err, tc.wantErr)
			}
			var types []airplay.MediaType
			for i := range d.count() {
				s := d.session(i)
				for _, p := range s.plays {
					types = append(types, p.MediaType)
				}
				if i < d.count()-1 && !s.closed() {
					t.Fatalf("session %d left open", i)
				}
			}
			if !slices.Equal(types, tc.wantTypes) {
				t.Fatalf("queued as %v, want %v", types, tc.wantTypes)
			}
			if d.count() != 1 {
				t.Fatalf("dials = %d, want 1: the retry keeps the session", d.count())
			}
			if tc.wantErr != nil && !c.IsConnected() {
				t.Fatalf("refused item closed its session")
			}
		})
	}
}

// macOS ignores a subtitle selection sent before the item started.
func TestLoadSelectsSubtitleOnceStarted(t *testing.T) {
	tt := []struct {
		name     string
		waitErr  error
		wantSubs []int
	}{
		{name: "selected after start", wantSubs: []int{0}},
		{name: "skipped when the item never starts", waitErr: fmt.Errorf("WaitStarted: %w", airplay.ErrCouldNotPlay)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(int) (*fakeSession, error) {
				s := newFakeSession()
				s.waitErr = tc.waitErr
				return s, nil
			}}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			err := c.Load(context.Background(), LoadRequest{URL: "http://h/a.mp4", SubtitleTrack: 0})
			if !errors.Is(err, tc.waitErr) {
				t.Fatalf("Load err = %v, want %v", err, tc.waitErr)
			}
			s := d.session(0)
			if !slices.Equal(s.subs, tc.wantSubs) || s.earlySub {
				t.Fatalf("subtitle selections = %v (before start: %v), want %v", s.subs, s.earlySub, tc.wantSubs)
			}
		})
	}
}

// A transcode the receiver waits on must not be judged unplayable after the
// default start timeout.
func TestLoadGivesTranscodesLongerToStart(t *testing.T) {
	tt := []struct {
		name       string
		transcoded bool
		want       time.Duration
	}{
		{"remux keeps the session timeout", false, 0},
		{"transcode waits longer", true, TranscodeStartTimeout},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			if err := c.Load(context.Background(), LoadRequest{URL: "http://h/master.m3u8", MediaType: airplay.MediaTypeFile, SubtitleTrack: -1, Transcoded: tc.transcoded}); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := d.session(0).plays[0].StartTimeout; got != tc.want {
				t.Fatalf("StartTimeout = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLoadUnblocksOnForceCloseAndCancel(t *testing.T) {
	tt := []struct {
		name    string
		stop    func(c *Client, cancel context.CancelFunc)
		wantErr error
	}{
		{name: "ForceClose", stop: func(c *Client, _ context.CancelFunc) { _ = c.ForceClose() }, wantErr: net.ErrClosed},
		{name: "ctx cancel", stop: func(_ *Client, cancel context.CancelFunc) { cancel() }, wantErr: context.Canceled},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(int) (*fakeSession, error) {
				s := newFakeSession()
				s.waitBlock = true
				return s, nil
			}}
			c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			defer c.ForceClose()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- c.Load(ctx, LoadRequest{URL: "http://h/a.mkv", SubtitleTrack: -1}) }()
			for d.count() == 0 {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(10 * time.Millisecond) // let Load reach WaitStarted
			start := time.Now()
			tc.stop(c, cancel)
			select {
			case err := <-errc:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Load err = %v, want %v", err, tc.wantErr)
				}
				if took := time.Since(start); took > 100*time.Millisecond {
					t.Fatalf("Load returned after %s", took)
				}
			case <-time.After(time.Second):
				t.Fatalf("Load still blocked")
			}
			if !d.session(0).closed() || c.IsConnected() {
				t.Fatalf("session left open")
			}
		})
	}
}

func TestPlayResumesOnlyWhenPaused(t *testing.T) {
	d := &fakeDialer{}
	c := loadedClient(t, d)
	s := d.session(0)
	ctx := context.Background()
	if err := c.Play(ctx); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if s.resumes != 0 {
		t.Fatalf("Play on a playing item sent %d resumes", s.resumes)
	}
	if err := c.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// The receiver has not reported the pause yet.
	if err := c.Play(ctx); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if s.resumes != 1 {
		t.Fatalf("Play after Pause sent %d resumes, want 1", s.resumes)
	}
}

func TestStopKeepsClientUsable(t *testing.T) {
	d := &fakeDialer{}
	c := loadedClient(t, d)
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if c.IsConnected() || !d.session(0).closed() {
		t.Fatalf("Stop left the session open")
	}
	if _, err := c.GetStatus(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("GetStatus after Stop err = %v, want ErrNotConnected", err)
	}
	if err := c.Load(context.Background(), LoadRequest{URL: "http://h/b.mp4", SubtitleTrack: -1}); err != nil {
		t.Fatalf("Load after Stop: %v", err)
	}
	if !c.IsConnected() || d.count() != 2 {
		t.Fatalf("Load after Stop did not reconnect")
	}
}

func TestVolume(t *testing.T) {
	ctx := context.Background()
	t.Run("unsupported is cached", func(t *testing.T) {
		d := &fakeDialer{next: func(int) (*fakeSession, error) {
			s := newFakeSession()
			s.volErr = fmt.Errorf("SetVolume: %w", airplay.ErrVolumeUnsupported)
			return s, nil
		}}
		c := loadedClient(t, d)
		for range 3 {
			if err := c.SetVolume(ctx, 40); !errors.Is(err, ErrVolumeUnsupported) {
				t.Fatalf("SetVolume err = %v, want ErrVolumeUnsupported", err)
			}
		}
		if err := c.SetMuted(ctx, true); !errors.Is(err, ErrVolumeUnsupported) {
			t.Fatalf("SetMuted err = %v, want ErrVolumeUnsupported", err)
		}
		if n := len(d.session(0).volumes); n != 1 {
			t.Fatalf("receiver asked %d times, want 1", n)
		}
	})
	t.Run("mute and unmute restore the level", func(t *testing.T) {
		d := &fakeDialer{}
		c := loadedClient(t, d)
		if err := c.SetVolume(ctx, 40); err != nil {
			t.Fatalf("SetVolume: %v", err)
		}
		if err := c.SetMuted(ctx, true); err != nil {
			t.Fatalf("mute: %v", err)
		}
		st, err := c.GetStatus(ctx)
		if err != nil || !st.Muted || st.Volume != 40 {
			t.Fatalf("status after mute = %+v, %v", st, err)
		}
		if err := c.SetMuted(ctx, false); err != nil {
			t.Fatalf("unmute: %v", err)
		}
		if got := d.session(0).volumes; !slices.Equal(got, []float64{40, 0, 40}) {
			t.Fatalf("levels sent = %v, want [40 0 40]", got)
		}
	})
	t.Run("unmute from a silent level is audible", func(t *testing.T) {
		d := &fakeDialer{}
		c := loadedClient(t, d)
		if err := c.SetVolume(ctx, 0); err != nil {
			t.Fatalf("SetVolume: %v", err)
		}
		if err := c.SetMuted(ctx, true); err != nil {
			t.Fatalf("mute: %v", err)
		}
		if err := c.SetMuted(ctx, false); err != nil {
			t.Fatalf("unmute: %v", err)
		}
		if got := d.session(0).volumes; !slices.Equal(got, []float64{0, 0, defaultUnmuteLevel}) {
			t.Fatalf("levels sent = %v, want [0 0 %d]", got, defaultUnmuteLevel)
		}
	})
	t.Run("level re-applied to the next item", func(t *testing.T) {
		d := &fakeDialer{}
		c := loadedClient(t, d)
		if err := c.SetVolume(ctx, 30); err != nil {
			t.Fatalf("SetVolume: %v", err)
		}
		if err := c.SetMuted(ctx, true); err != nil {
			t.Fatalf("mute: %v", err)
		}
		sess := d.session(0)
		sent := len(sess.volumes)
		if err := c.Load(ctx, LoadRequest{URL: "http://h/b.mp4", SubtitleTrack: -1}); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := sess.volumes[sent:]; !slices.Equal(got, []float64{0}) {
			t.Fatalf("new item levels = %v, want muted [0]", got)
		}
		if err := c.SetMuted(ctx, false); err != nil {
			t.Fatalf("unmute: %v", err)
		}
		if got := sess.volumes[sent:]; !slices.Equal(got, []float64{0, 30}) {
			t.Fatalf("unmute levels = %v, want [0 30]", got)
		}
	})
}

func TestLoadReadsReceiverVolume(t *testing.T) {
	ctx := context.Background()
	tt := []struct {
		name string
		// cfgModel is discovery's model, infoModel the session's /info.
		cfgModel, infoModel string
		receiverDB          float64
		wantMuted           bool
		wantVolume          int
		// wantUnmute is the level unmute sends.
		wantUnmute int
	}{
		// An earlier session's mute (-144 dB) outlives it.
		{name: "left muted", receiverDB: airplay.VolumeDB(0), wantMuted: true, wantVolume: defaultUnmuteLevel, wantUnmute: defaultUnmuteLevel},
		{name: "unknown model at floor is not muted", receiverDB: -30, wantVolume: 0, wantUnmute: defaultUnmuteLevel},
		{name: "info model wins over discovery", cfgModel: "iMac19,1", infoModel: "ShairportSync", receiverDB: -30, wantVolume: 0, wantUnmute: defaultUnmuteLevel},
		// macOS answers -30 after a -144 mute.
		{name: "Apple receiver at floor is muted", cfgModel: "iMac19,1", receiverDB: -30, wantMuted: true, wantVolume: defaultUnmuteLevel, wantUnmute: defaultUnmuteLevel},
		{name: "Apple receiver by info at floor is muted", infoModel: "AppleTV11,1", receiverDB: -30, wantMuted: true, wantVolume: defaultUnmuteLevel, wantUnmute: defaultUnmuteLevel},
		{name: "Apple receiver audible", cfgModel: "iMac19,1", receiverDB: airplay.VolumeDB(1), wantVolume: 1, wantUnmute: 1},
		{name: "audible", receiverDB: airplay.VolumeDB(70), wantVolume: 70, wantUnmute: 70},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(int) (*fakeSession, error) {
				s := newFakeSession()
				s.recvDB, s.recvKnown, s.model = tc.receiverDB, true, tc.infoModel
				return s, nil
			}}
			c := New(Config{Addr: "http://" + testAddr, PairingID: "PSI", Model: tc.cfgModel, Mode: airplay.PairingTransient, Dial: d.dial, Probe: noProbe(t)})
			t.Cleanup(func() { _ = c.ForceClose() })
			if err := c.Load(ctx, LoadRequest{URL: "http://h/a.mp4", SubtitleTrack: -1}); err != nil {
				t.Fatalf("Load: %v", err)
			}
			c.bg.Wait()
			st, err := c.GetStatus(ctx)
			if err != nil || !st.VolumeKnown || st.Muted != tc.wantMuted || st.Volume != tc.wantVolume {
				t.Fatalf("status = %+v, %v; want known, muted %v, volume %d", st, err, tc.wantMuted, tc.wantVolume)
			}
			if got := d.session(0).volumes; len(got) != 0 {
				t.Fatalf("Load changed the receiver level: %v", got)
			}
			if err := c.SetMuted(ctx, false); err != nil {
				t.Fatalf("unmute: %v", err)
			}
			if got := d.session(0).volumes; !slices.Equal(got, []float64{float64(tc.wantUnmute)}) {
				t.Fatalf("unmute sent %v, want [%d]", got, tc.wantUnmute)
			}
		})
	}
}

// The level read never holds up Load. A level the user sets while it is in
// flight wins over a late reading. A mute or unmute made then, with no level
// known yet, waits for the reading: sent first, the receiver would answer
// with the mute and unmute could not restore the level. A reading late past
// that wait still sets the level; the mute is sent anyway.
func TestReceiverVolumeReadInFlight(t *testing.T) {
	ctx := context.Background()
	mute := func(c *Client) error { return c.SetMuted(ctx, true) }
	tt := []struct {
		name       string
		receiverDB float64
		appleFloor bool
		// staleRead answers the level from before the press, late.
		staleRead bool
		// readLate leaves the read unanswered past volumeReadWait; it lands
		// after the press, during its send with landDuringSend, or never with
		// neverAnswered.
		readLate, landDuringSend, neverAnswered bool
		press                                   func(*Client) error
		// failSend fails the press's send.
		failSend   bool
		wantSent   []float64 // levels the press sent
		wantMuted  bool
		wantVolume int
		// wantNext is the levels sent to the next item: on Load, then unmute.
		wantNext []float64
	}{
		{
			name:       "set level wins over late muted reading",
			receiverDB: airplay.VolumeDB(0),
			staleRead:  true,
			press:      func(c *Client) error { return c.SetVolume(ctx, 60) },
			wantSent:   []float64{60},
			wantVolume: 60,
			wantNext:   []float64{60, 60},
		},
		{
			name:       "mute keeps the level for unmute",
			receiverDB: airplay.VolumeDB(20),
			press:      mute,
			wantSent:   []float64{0},
			wantMuted:  true,
			wantVolume: 20,
			wantNext:   []float64{0, 20},
		},
		{
			name:       "mute keeps the level of a macOS receiver for unmute",
			receiverDB: airplay.VolumeDB(35),
			appleFloor: true,
			press:      mute,
			wantSent:   []float64{0},
			wantMuted:  true,
			wantVolume: 35,
			wantNext:   []float64{0, 35},
		},
		{
			name:       "unmute restores the receiver level",
			receiverDB: airplay.VolumeDB(35),
			appleFloor: true,
			press:      func(c *Client) error { return c.SetMuted(ctx, false) },
			wantSent:   []float64{35},
			wantVolume: 35,
			wantNext:   []float64{35, 35},
		},
		{
			name:       "late audible reading sets the level unmute restores",
			receiverDB: airplay.VolumeDB(20),
			staleRead:  true,
			readLate:   true,
			press:      mute,
			wantSent:   []float64{0},
			wantMuted:  true,
			wantVolume: 20,
			wantNext:   []float64{0, 20},
		},
		{
			name:           "failed mute keeps a muted reading landing during it",
			receiverDB:     airplay.VolumeDB(0),
			readLate:       true,
			landDuringSend: true,
			press:          mute,
			failSend:       true,
			wantSent:       []float64{0},
			wantMuted:      true,
			wantVolume:     defaultUnmuteLevel,
			wantNext:       []float64{defaultUnmuteLevel},
		},
		{
			name:          "unanswered read does not stop the mute",
			receiverDB:    airplay.VolumeDB(20),
			readLate:      true,
			neverAnswered: true,
			press:         mute,
			wantSent:      []float64{0},
			wantMuted:     true,
			wantVolume:    defaultUnmuteLevel,
			wantNext:      []float64{0, defaultUnmuteLevel},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if tc.readLate {
				old := volumeReadWait
				volumeReadWait = 10 * time.Millisecond
				t.Cleanup(func() { volumeReadWait = old })
			}
			gate, reading := make(chan struct{}), make(chan struct{})
			openGate := sync.OnceFunc(func() { close(gate) })
			var c *Client
			d := &fakeDialer{next: func(i int) (*fakeSession, error) {
				s := newFakeSession()
				s.recvDB, s.recvKnown, s.appleFloor = tc.receiverDB, true, tc.appleFloor
				if tc.appleFloor {
					s.model = "iMac19,1"
				}
				if i > 0 {
					return s, nil
				}
				s.readGate, s.reading, s.staleRead = gate, reading, tc.staleRead
				switch {
				case tc.landDuringSend:
					s.onVolume = func() {
						openGate()
						c.bg.Wait()
					}
				case !tc.readLate:
					// A level reaching the receiver first is what it answers.
					s.onVolume = openGate
				}
				if tc.failSend {
					s.volErr = errors.New("send lost")
				}
				return s, nil
			}}
			c = loadedClient(t, d) // returns with the read still blocked
			<-reading
			var err error
			switch {
			case tc.readLate:
				err = tc.press(c)
			default:
				pressed := make(chan error, 1)
				go func() { pressed <- tc.press(c) }()
				select {
				case err = <-pressed:
				case <-time.After(100 * time.Millisecond):
					// The press waits for the read: the receiver answers it.
					openGate()
					err = <-pressed
				}
			}
			if (err != nil) != tc.failSend {
				t.Fatalf("press err = %v, want failure %v", err, tc.failSend)
			}
			if got := d.session(0).volumes; !slices.Equal(got, tc.wantSent) {
				t.Fatalf("press sent %v, want %v", got, tc.wantSent)
			}
			if !tc.neverAnswered {
				openGate()
				c.bg.Wait()
			}
			st, err := c.GetStatus(ctx)
			if err != nil || st.Muted != tc.wantMuted || st.Volume != tc.wantVolume {
				t.Fatalf("status = %+v, %v; want muted %v at %d", st, err, tc.wantMuted, tc.wantVolume)
			}
			// The receiver takes levels again for the next item.
			sess := d.session(0)
			sess.mu.Lock()
			sess.volErr, sess.onVolume = nil, nil
			sent := len(sess.volumes)
			sess.mu.Unlock()
			if err := c.Load(ctx, LoadRequest{URL: "http://h/b.mp4", SubtitleTrack: -1}); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if err := c.SetMuted(ctx, false); err != nil {
				t.Fatalf("unmute: %v", err)
			}
			if got := sess.volumes[sent:]; !slices.Equal(got, tc.wantNext) {
				t.Fatalf("next item levels = %v, want %v", got, tc.wantNext)
			}
		})
	}
}

// A receiver that rejects the read or leaves it unanswered is not asked
// again: an unanswered read ends the session. A read lost with its session
// is retried once: the session may have ended for another reason (else a
// receiver left muted shows unmuted), or the read ended it (else every cast
// dies).
func TestReceiverVolumeReadFailureRetry(t *testing.T) {
	ctx := context.Background()
	lost := fmt.Errorf("ReadVolumeDB: %w: %w", airplay.ErrConnectionLost, io.EOF)
	tt := []struct {
		name     string
		readErr  error
		readEnds bool
		// failing is how many sessions fail the read; later ones answer.
		failing   int
		wantReads int // over 3 loads
	}{
		{name: "rejected", readErr: fmt.Errorf("ReadVolumeDB: %w", airplay.ErrVolumeUnsupported), failing: 1, wantReads: 1},
		{name: "unanswered", readErr: fmt.Errorf("ReadVolumeDB: %w: %w", airplay.ErrConnectionLost, os.ErrDeadlineExceeded), readEnds: true, failing: 1, wantReads: 1},
		{name: "lost once", readErr: lost, readEnds: true, failing: 1, wantReads: 3},
		{name: "lost every time", readErr: lost, readEnds: true, failing: 3, wantReads: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDialer{next: func(i int) (*fakeSession, error) {
				s := newFakeSession()
				s.recvDB, s.recvKnown = airplay.VolumeDB(50), true
				if i < tc.failing {
					s.readErr, s.readEnds = tc.readErr, tc.readEnds
				}
				return s, nil
			}}
			c := loadedClient(t, d)
			c.bg.Wait()
			for _, url := range []string{"http://h/b.mp4", "http://h/c.mp4"} {
				if err := c.Load(ctx, LoadRequest{URL: url, SubtitleTrack: -1}); err != nil {
					t.Fatalf("Load after failed read: %v", err)
				}
				c.bg.Wait()
			}
			n := 0
			for i := range d.count() {
				n += d.session(i).readCount()
			}
			if n != tc.wantReads {
				t.Fatalf("receiver asked %d times, want %d", n, tc.wantReads)
			}
		})
	}
}

func TestNormalizeAddr(t *testing.T) {
	tt := []struct{ in, want string }{
		{"http://192.168.1.20:7000", "192.168.1.20:7000"},
		{"airplay://192.168.1.20:7000/", "192.168.1.20:7000"},
		{"192.168.1.20", "192.168.1.20:7000"},
		{"http://[fe80::1%25en0]:7000", "[fe80::1%en0]:7000"},
		{"fe80::1", "[fe80::1]:7000"},
		{"", ""},
	}
	for _, tc := range tt {
		t.Run(tc.in, func(t *testing.T) {
			if got := normalizeAddr(tc.in); got != tc.want {
				t.Fatalf("normalizeAddr(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCredentialsStayOutOfLogs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	store := newStore()
	if err := store.Save(testRecord("PSI", "", "")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d := &fakeDialer{next: func(n int) (*fakeSession, error) {
		if n == 0 {
			return nil, fmt.Errorf("Dial: %w", airplay.ErrCredentialsRevoked)
		}
		return newFakeSession(), nil
	}}
	c := New(Config{Addr: testAddr, PairingID: "PSI", Mode: airplay.PairingPIN, Store: store, Dial: d.dial, Logger: log})
	defer c.ForceClose()
	if err := c.Connect(context.Background()); !errors.Is(err, ErrPairingRequired) {
		t.Fatalf("Connect err = %v", err)
	}
	_, err := Pair(context.Background(), PairConfig{
		Addr: testAddr, Store: store, Logger: log, Probe: restrictedProbe,
		PIN:   func(context.Context) (string, error) { return "1234", nil },
		start: (&fakePairing{creds: testCreds("PSI")}).start,
	})
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if buf.Len() == 0 {
		t.Fatalf("nothing logged; the check would be vacuous")
	}
	if bytes.Contains(bytes.ToLower(buf.Bytes()), []byte(hex.EncodeToString(testSeed))) {
		t.Fatalf("credentials seed in logs:\n%s", buf.String())
	}
}
