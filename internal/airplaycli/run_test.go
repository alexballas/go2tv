package airplaycli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/httphandlers"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/airplaymedia"
)

const testTarget = "airplay://192.0.2.1:7000"

// fakeSession stands in for one *airplay.Session.
type fakeSession struct {
	rcv     *fakeReceiver
	mu      sync.Mutex
	plays   []string
	start   error
	done    chan struct{}
	closeMu sync.Once
}

func (f *fakeSession) Play(_ context.Context, rawURL string, _ airplay.PlayOptions) error {
	start := f.rcv.nextStart()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plays = append(f.plays, rawURL)
	f.start = start
	return nil
}

func (f *fakeSession) Clear(context.Context) error {
	f.rcv.mu.Lock()
	defer f.rcv.mu.Unlock()
	return f.rcv.clearErr
}

func (f *fakeSession) WaitStarted(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.start
}
func (f *fakeSession) Pause(context.Context) error                   { return nil }
func (f *fakeSession) Resume(context.Context) error                  { return nil }
func (f *fakeSession) Seek(context.Context, time.Duration) error     { return nil }
func (f *fakeSession) SetVolume(context.Context, float64) error      { return nil }
func (f *fakeSession) ReadVolumeDB(context.Context) (float64, error) { return 0, nil }
func (f *fakeSession) SelectSubtitle(context.Context, int) error     { return nil }
func (f *fakeSession) Info() airplay.ReceiverInfo                    { return airplay.ReceiverInfo{} }
func (f *fakeSession) Done() <-chan struct{}                         { return f.done }
func (f *fakeSession) Err() error                                    { return nil }
func (f *fakeSession) Status() airplay.Status                        { return f.rcv.status() }
func (f *fakeSession) PlaybackInfo(context.Context) (airplay.Status, error) {
	return f.rcv.status(), nil
}
func (f *fakeSession) Close() error {
	f.closeMu.Do(func() { close(f.done) })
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

// fakeReceiver dials fake sessions; startErrs answer the items in order.
type fakeReceiver struct {
	mu        sync.Mutex
	sessions  []*fakeSession
	auths     []airplay.Auth
	startErrs []error
	st        airplay.Status
	// password, when set, is the only AirPlay password the receiver takes.
	password string
	// dialErr, when set, fails every later dial.
	dialErr error
	// clearErr, when set, refuses to remove a queued item.
	clearErr error
}

func (r *fakeReceiver) dial(_ context.Context, _ string, auth airplay.Auth, _ airplay.Options) (airplaycast.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dialErr != nil {
		return nil, r.dialErr
	}
	if r.password != "" && auth.Password != r.password {
		return nil, fmt.Errorf("pair-setup: %w: %w", airplay.ErrWrongPIN, airplay.ErrPairingRejected)
	}
	s := &fakeSession{rcv: r, done: make(chan struct{})}
	r.sessions = append(r.sessions, s)
	r.auths = append(r.auths, auth)
	return s, nil
}

// nextStart is how the receiver answers the next queued item.
func (r *fakeReceiver) nextStart() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.startErrs) == 0 {
		return nil
	}
	err := r.startErrs[0]
	r.startErrs = r.startErrs[1:]
	return err
}

func (r *fakeReceiver) status() airplay.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st
}

func (r *fakeReceiver) allClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		if !s.closed() {
			return false
		}
	}
	return true
}

// fakeMedia queues Prepare results and records the requests.
type fakeMedia struct {
	mu       sync.Mutex
	out      []*airplaymedia.Prepared
	requests []airplaymedia.Request
}

func (m *fakeMedia) prepare(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, req)
	if len(m.out) == 0 {
		return nil, errors.New("unexpected Prepare")
	}
	p := m.out[0]
	m.out = m.out[1:]
	return p, nil
}

type fakeJob struct {
	dir    string
	mu     sync.Mutex
	closed bool
}

func (j *fakeJob) Dir() string                 { return j.dir }
func (j *fakeJob) Playlist() string            { return "master.m3u8" }
func (j *fakeJob) HDR() bool                   { return false }
func (j *fakeJob) Ready(context.Context) error { return nil }
func (j *fakeJob) Done() <-chan struct{}       { return nil }
func (j *fakeJob) Err() error                  { return nil }
func (j *fakeJob) Complete() bool              { return false }
func (j *fakeJob) Subtitles() bool             { return false }
func (j *fakeJob) Origin() float64             { return 0 }
func (j *fakeJob) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	return nil
}
func (j *fakeJob) isClosed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.closed
}

type uiFunc func(ctx context.Context, s *Session) error

func (f uiFunc) Run(ctx context.Context, s *Session) error { return f(ctx, s) }

func fileMedia(t *testing.T, fallback bool) *airplaymedia.Prepared {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return &airplaymedia.Prepared{Form: airplaymedia.FormFile, Path: path, MediaType: "video/mp4",
		PlayType: airplay.MediaTypeFile, SubtitleTrack: -1, Seekable: true, TranscodeFallback: fallback}
}

// cleanedUp reports whether Cleanup ran on p.
func cleanedUp(p *airplaymedia.Prepared) bool {
	_, err := p.Register(httphandlers.NewServer("127.0.0.1:0"), "")
	return errors.Is(err, airplaymedia.ErrCleanedUp)
}

func testCreds() string {
	return airplay.Credentials{
		ReceiverKey: make([]byte, 32), Seed: make([]byte, 32),
		ReceiverID: []byte("psi-1"), ClientID: []byte("client"),
	}.String()
}

func newTestDeps(rcv *fakeReceiver, media *fakeMedia, tty io.ReadCloser) deps {
	return deps{
		newClient: func(cfg airplaycast.Config) *airplaycast.Client {
			cfg.Dial = rcv.dial
			cfg.Probe = func(context.Context, string) (airplay.ReceiverInfo, error) {
				return airplay.ReceiverInfo{}, airplay.ErrInfoRestricted // macOS before pairing
			}
			return airplaycast.New(cfg)
		},
		pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
			pin, err := cfg.PIN(ctx)
			if err != nil {
				return airplaycreds.Record{}, err
			}
			if pin != "1234" {
				return airplaycreds.Record{}, airplay.ErrWrongPIN
			}
			rec := airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}
			return rec, cfg.Store.Save(rec)
		},
		prepare: media.prepare,
		openTTY: func() (io.ReadCloser, error) {
			if tty == nil {
				return nil, ErrNoTTY
			}
			return tty, nil
		},
		listen: func(string) (string, error) { return "127.0.0.1:0", nil },
	}
}

func newStore(t *testing.T) airplaycreds.Store {
	t.Helper()
	return airplaycreds.NewFileStore(filepath.Join(t.TempDir(), "airplay-pairings.json"))
}

func TestRunUnpairedReceiver(t *testing.T) {
	tt := []struct {
		name     string
		program  string
		tty      io.ReadCloser
		wantErr  error
		wantHint string
	}{
		{name: "no terminal gives the pair hint", wantErr: ErrNotPaired, wantHint: "run go2tv -pair -t " + testTarget},
		{name: "go2tv-lite hint names go2tv-lite", program: "go2tv-lite", wantErr: ErrNotPaired, wantHint: "run go2tv-lite -pair -t " + testTarget},
		{name: "terminal pairs inline and plays", tty: io.NopCloser(strings.NewReader("1234\n"))},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rcv := &fakeReceiver{}
			media := &fakeMedia{out: []*airplaymedia.Prepared{fileMedia(t, false)}}
			store := newStore(t)
			played := false
			ui := uiFunc(func(context.Context, *Session) error { played = true; return nil })
			var out bytes.Buffer
			err := run(context.Background(), Config{Target: testTarget, MediaPath: "movie.mp4", Store: store, Out: &out, Program: tc.program},
				ui, newTestDeps(rcv, media, tc.tty))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if !strings.Contains(err.Error(), tc.wantHint) {
					t.Fatalf("error %q lacks the pair command", err)
				}
				if played || len(media.requests) > 0 {
					t.Fatal("unpaired Run prepared or played media")
				}
				return
			}
			if !played || len(rcv.auths) != 1 || rcv.auths[0].Creds == nil {
				t.Fatalf("played=%v auths=%+v, want one session with the new credentials", played, rcv.auths)
			}
			if !rcv.allClosed() {
				t.Fatal("receiver session left open after Run")
			}
		})
	}
}

// A cast to a receiver that requires its AirPlay password asks for it inline
// (or, without a terminal, names the -pair command), also when the stored
// password stopped working; the new one is saved and used.
func TestRunPasswordReceiver(t *testing.T) {
	const password = "new pass"
	tt := []struct {
		name      string
		announced bool   // mDNS announces pw
		deviceID  string // mDNS announces only deviceid, without psi
		stored    string // password saved before the cast
		tty       io.ReadCloser
		wantErr   error
		wantOut   string
	}{
		{name: "no terminal names -pair", announced: true, wantErr: ErrNotPaired},
		{name: "asks inline and plays", announced: true, tty: io.NopCloser(strings.NewReader(password + "\n")),
			wantOut: "AirPlay password for 192.0.2.1: "},
		// mDNS missed it and macOS hides /info: only the stored record tells.
		{name: "stored password rejected, asks again", stored: "old pass", tty: io.NopCloser(strings.NewReader(password + "\n")),
			wantOut: "The saved AirPlay password for 192.0.2.1 was rejected"},
		{name: "stored password rejected after deviceid replaces psi", deviceID: "AA:BB:CC:DD:EE:FF",
			stored: "old pass", tty: io.NopCloser(strings.NewReader(password + "\n")),
			wantOut: "The saved AirPlay password for 192.0.2.1 was rejected\nAirPlay password for 192.0.2.1: "},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rcv := &fakeReceiver{password: password}
			media := &fakeMedia{out: []*airplaymedia.Prepared{fileMedia(t, false)}}
			store := newStore(t)
			if tc.stored != "" {
				if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", DeviceID: tc.deviceID, Addr: "192.0.2.1:7000", Password: tc.stored}); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			d := newTestDeps(rcv, media, tc.tty)
			d.receiver = func(string) (airplay.ReceiverInfo, bool) {
				if tc.deviceID != "" {
					return airplay.ReceiverInfo{PairingID: tc.deviceID, DeviceID: tc.deviceID}, true
				}
				return airplay.ReceiverInfo{PairingID: "psi-1", PasswordRequired: true}, tc.announced
			}
			var gotPassword bool
			d.pair = func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
				gotPassword = cfg.Password
				pw, err := cfg.PIN(ctx)
				if err != nil {
					return airplaycreds.Record{}, err
				}
				rec := airplaycreds.Record{ReceiverID: "psi-1", DeviceID: tc.deviceID, Addr: "192.0.2.1:7000", Password: pw}
				return rec, cfg.Store.Save(rec)
			}
			played := false
			ui := uiFunc(func(context.Context, *Session) error { played = true; return nil })
			var out bytes.Buffer
			err := run(context.Background(), Config{Target: testTarget, MediaPath: "movie.mp4", Store: store, Out: &out}, ui, d)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if !strings.Contains(err.Error(), "password") || !strings.Contains(err.Error(), "go2tv -pair -t "+testTarget) {
					t.Fatalf("error %q lacks the password hint", err)
				}
				return
			}
			if !gotPassword {
				t.Fatal("inline pairing asked for a PIN, want the password")
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("output %q lacks %q", out.String(), tc.wantOut)
			}
			last := rcv.auths[len(rcv.auths)-1]
			if !played || !last.Transient || last.Password != password {
				t.Fatalf("played=%v last auth transient=%v, want playback with the new password", played, last.Transient)
			}
		})
	}
}

func TestRunRefusedDirectPlayTranscodes(t *testing.T) {
	refused := fmt.Errorf("%w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout)
	tt := []struct {
		name        string
		fallback    bool
		hdr         bool
		wantErr     error
		wantPrepare int
	}{
		{name: "fallback retries as transcode", fallback: true, wantPrepare: 2},
		{name: "hdr retries tone-mapped to SDR", fallback: true, hdr: true, wantPrepare: 2},
		{name: "no fallback reports the refusal", wantErr: airplay.ErrCouldNotPlay, wantPrepare: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rcv := &fakeReceiver{startErrs: []error{refused}}
			direct, transcoded := fileMedia(t, tc.fallback), fileMedia(t, false)
			direct.SDRFallback = tc.hdr
			media := &fakeMedia{out: []*airplaymedia.Prepared{direct, transcoded}}
			store := newStore(t)
			if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			var playing *airplaymedia.Prepared
			ui := uiFunc(func(_ context.Context, s *Session) error { playing = s.Media(); return nil })
			err := run(context.Background(), Config{Target: testTarget, MediaPath: "movie.mkv", Store: store, Out: io.Discard},
				ui, newTestDeps(rcv, media, nil))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.wantErr)
			}
			if len(media.requests) != tc.wantPrepare {
				t.Fatalf("Prepare called %d times, want %d", len(media.requests), tc.wantPrepare)
			}
			if tc.fallback {
				retry := media.requests[1]
				if retry.ForceSDR != tc.hdr || retry.ForceTranscode == tc.hdr || playing != transcoded {
					t.Fatalf("retry ForceSDR=%v ForceTranscode=%v, UI media is the retry: %v", retry.ForceSDR, retry.ForceTranscode, playing == transcoded)
				}
				if !cleanedUp(transcoded) {
					t.Fatal("transcoded media not cleaned up after Run")
				}
			}
			if !cleanedUp(direct) {
				t.Fatal("refused media not cleaned up")
			}
			if !rcv.allClosed() {
				t.Fatal("receiver session left open")
			}
			// A new session would show macOS's accept prompt again.
			if len(rcv.sessions) != 1 {
				t.Fatalf("dialed %d sessions, want the retry on the first", len(rcv.sessions))
			}
		})
	}
}

// A speaker mDNS has not announced yet must still be cast to as a speaker:
// as a video receiver it refuses the play queue SETUP.
func TestRunSpeakerTarget(t *testing.T) {
	var speaker airplay.Features
	speaker[0] = 1<<airplay.FeatureAudio | 1<<airplay.FeatureUnifiedControl
	pi := airplay.ReceiverInfo{Name: "Pi Speaker", Model: "Shairport Sync", Features: speaker}
	tt := []struct {
		name     string
		mdns     bool
		probeErr error
		want     bool
	}{
		{name: "announced", mdns: true, want: true},
		{name: "unannounced, read from /info", want: true},
		{name: "unreadable /info still dials", probeErr: errors.New("timeout")},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			errDialed := errors.New("dialed")
			var got airplaycast.Config
			d := newTestDeps(&fakeReceiver{dialErr: errDialed}, &fakeMedia{}, nil)
			newClient := d.newClient
			d.newClient = func(cfg airplaycast.Config) *airplaycast.Client {
				got = cfg
				cfg.DialAudio = func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.AudioSession, error) {
					return nil, errDialed
				}
				return newClient(cfg)
			}
			d.receiver = func(string) (airplay.ReceiverInfo, bool) { return pi, tc.mdns }
			d.probe = func(context.Context, string) (airplay.ReceiverInfo, error) { return pi, tc.probeErr }
			store := newStore(t)
			if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			err := run(context.Background(), Config{Target: testTarget, MediaPath: "song.mp3", Store: store, Out: io.Discard}, nil, d)
			if !errors.Is(err, errDialed) {
				t.Fatalf("Run error = %v, want the dial error", err)
			}
			if got.AudioOnly != tc.want || (tc.want && got.Model != pi.Model) {
				t.Fatalf("AudioOnly %v model %q, want speaker %v with model %q", got.AudioOnly, got.Model, tc.want, pi.Model)
			}
		})
	}
}

// A speaker refusing the stream has no accept prompt: the error must not
// send the user to one.
func TestRunSpeakerRefusedSetupExplains(t *testing.T) {
	var speaker airplay.Features
	speaker[0] = 1<<airplay.FeatureAudio | 1<<airplay.FeatureUnifiedControl
	pi := airplay.ReceiverInfo{Name: "Pi Speaker", Model: "Shairport Sync", Features: speaker}
	refused := fmt.Errorf("DialAudio: %w: setupRequest: status 400", airplay.ErrSetupRefused)
	d := newTestDeps(&fakeReceiver{}, &fakeMedia{}, nil)
	newClient := d.newClient
	d.newClient = func(cfg airplaycast.Config) *airplaycast.Client {
		cfg.DialAudio = func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.AudioSession, error) {
			return nil, refused
		}
		return newClient(cfg)
	}
	d.receiver = func(string) (airplay.ReceiverInfo, bool) { return pi, true }
	store := newStore(t)
	if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	err := run(context.Background(), Config{Target: testTarget, MediaPath: "song.mp3", Store: store, Out: io.Discard}, nil, d)
	if !errors.Is(err, airplay.ErrSetupRefused) || !strings.Contains(err.Error(), "may not support this kind of stream") || strings.Contains(err.Error(), "accept") {
		t.Fatalf("Run = %v, want the refusal explained", err)
	}
}

func TestSessionSkipRestartsBeyondProducedRange(t *testing.T) {
	rcv := &fakeReceiver{st: airplay.Status{State: "playing", Started: true, Rate: 1, Position: 10 * time.Second,
		Seekable: airplay.TimeRange{End: 20 * time.Second}}}
	job1, job2 := &fakeJob{dir: t.TempDir()}, &fakeJob{dir: t.TempDir()}
	first := &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Job: job1, PlayType: airplay.MediaTypeFile, Duration: 600, Seekable: true, SubtitleTrack: -1}
	second := &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Job: job2, PlayType: airplay.MediaTypeFile, Duration: 600, Offset: 38, Seekable: true, SubtitleTrack: -1}
	media := &fakeMedia{out: []*airplaymedia.Prepared{first, second}}
	store := newStore(t)
	if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var target int
	var after *airplaymedia.Prepared
	ui := uiFunc(func(ctx context.Context, s *Session) error {
		var err error
		target, err = s.Skip(ctx, 30)
		after = s.Media()
		return err
	})
	if err := run(context.Background(), Config{Target: testTarget, MediaPath: "movie.mkv", Store: store, Out: io.Discard},
		ui, newTestDeps(rcv, media, nil)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if target != 40 || len(media.requests) != 2 || media.requests[1].SeekSeconds != 40 {
		t.Fatalf("skip target %d, requests %d, want restart at 40", target, len(media.requests))
	}
	if after != second || !job1.isClosed() {
		t.Fatalf("after restart: media switched %v, old job closed %v", after == second, job1.isClosed())
	}
	if !job2.isClosed() || !rcv.allClosed() {
		t.Fatal("restarted job or session left running after Run")
	}
}

func TestSessionSkipFailedRestartReportsCause(t *testing.T) {
	declined := fmt.Errorf("pair-pin-start: %w", airplay.ErrPairingDeclined)
	tt := []struct {
		name      string
		clearErr  error   // the receiver keeps the item: the restart reconnects
		dialErr   error   // that reconnect fails
		startErrs []error // per item WaitStarted
		wantErr   error
		wantHint  string
	}{
		{name: "unanswered accept prompt names it", clearErr: errors.New("removePlayQueueItem: status 501"), dialErr: declined, wantErr: airplay.ErrPairingDeclined,
			wantHint: "accept the AirPlay request on 192.0.2.1"},
		{name: "refused restart item names it", startErrs: []error{nil, airplay.ErrCouldNotPlay}, wantErr: airplay.ErrCouldNotPlay,
			wantHint: "format not supported"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			rcv := &fakeReceiver{startErrs: tc.startErrs, st: airplay.Status{State: "playing", Started: true, Rate: 1,
				Position: 10 * time.Second, Seekable: airplay.TimeRange{End: 20 * time.Second}}}
			hls := func() *airplaymedia.Prepared {
				return &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Job: &fakeJob{dir: t.TempDir()},
					PlayType: airplay.MediaTypeFile, Duration: 600, Seekable: true, SubtitleTrack: -1}
			}
			media := &fakeMedia{out: []*airplaymedia.Prepared{hls(), hls()}}
			store := newStore(t)
			if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			ui := uiFunc(func(ctx context.Context, s *Session) error {
				rcv.mu.Lock()
				rcv.clearErr, rcv.dialErr = tc.clearErr, tc.dialErr
				rcv.mu.Unlock()
				if _, err := s.Skip(ctx, 30); err == nil {
					t.Fatal("Skip succeeded, want the restart to fail")
				}
				st, err := s.Client.GetStatus(ctx)
				ended, why := s.Watch.Step(st, err)
				if !ended {
					t.Fatal("cast kept running without a session")
				}
				return why
			})
			err := run(context.Background(), Config{Target: testTarget, MediaPath: "movie.mkv", Store: store, Out: io.Discard},
				ui, newTestDeps(rcv, media, nil))
			if !errors.Is(err, tc.wantErr) || errors.Is(err, ErrConnectionLost) || !strings.Contains(err.Error(), tc.wantHint) {
				t.Fatalf("Run = %v, want %v with hint %q", err, tc.wantErr, tc.wantHint)
			}
		})
	}
}

func TestPrintUIReturnsOnFinished(t *testing.T) {
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	defer func() { pollInterval = old }()
	rcv := &fakeReceiver{st: airplay.Status{State: "stopped", Reason: "ended", Started: true}}
	media := &fakeMedia{out: []*airplaymedia.Prepared{fileMedia(t, false)}}
	store := newStore(t)
	if err := store.Save(airplaycreds.Record{ReceiverID: "psi-1", Addr: "192.0.2.1:7000", Credentials: testCreds()}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx, Config{Target: testTarget, MediaPath: "movie.mp4", Store: store, Out: &out}, PrintUI{}, newTestDeps(rcv, media, nil))
	if err != nil || ctx.Err() != nil {
		t.Fatalf("Run = %v (ctx %v), want a clean return at the end of media", err, ctx.Err())
	}
	if !strings.Contains(out.String(), "Finished") {
		t.Fatalf("output %q lacks Finished", out.String())
	}
}

func TestEndWatchErrors(t *testing.T) {
	statusErr := errors.New("status failed")
	tt := []struct {
		name    string
		loading bool
		errs    []error
		st      airplaycast.Status
		want    bool
		wantErr error
	}{
		{name: "our close ends cleanly", errs: []error{net.ErrClosed}, want: true},
		{name: "one failed poll keeps playing", errs: []error{statusErr}},
		{name: "repeated failed polls end", errs: []error{statusErr, statusErr, statusErr}, want: true, wantErr: ErrConnectionLost},
		{name: "failed polls during a restart are ignored", loading: true, errs: []error{statusErr, statusErr, statusErr, statusErr}},
		{name: "receiver error ends with failure", st: airplaycast.Status{PlayerState: airplaycast.StateIdle, IdleReason: airplaycast.IdleError, ItemID: 1}, want: true, wantErr: ErrPlaybackFailed},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var w EndWatch
			w.LoadDone(1)
			if tc.loading {
				w.BeginLoad()
			}
			var got bool
			var why error
			if len(tc.errs) == 0 {
				got, why = w.Step(tc.st, nil)
			}
			for _, err := range tc.errs {
				got, why = w.Step(airplaycast.Status{}, err)
			}
			if got != tc.want || !errors.Is(why, tc.wantErr) {
				t.Fatalf("Step = %v, %v; want %v, %v", got, why, tc.want, tc.wantErr)
			}
		})
	}
}

func TestPlanSkip(t *testing.T) {
	playing := func(cur, seekEnd, dur float64) airplaycast.Status {
		return airplaycast.Status{PlayerState: airplaycast.StatePlaying, Current: cur, SeekableEnd: seekEnd, Duration: dur}
	}
	tt := []struct {
		name    string
		m       skipMedia
		st      airplaycast.Status
		delta   int
		want    skipPlan
		wantErr error
	}{
		{name: "direct file seeks natively", st: playing(10, 100, 100), delta: 30, want: skipPlan{target: 40, seek: 40}},
		{name: "direct file clamps to seekable range", st: playing(90, 100, 200), delta: 30, want: skipPlan{target: 100, seek: 100}},
		{name: "hls inside range after restart seeks relative to offset", m: skipMedia{offset: 300, duration: 600, restartable: true},
			st: playing(5, 60, 0), delta: 30, want: skipPlan{target: 335, seek: 35}},
		{name: "hls back before restart point restarts", m: skipMedia{offset: 300, duration: 600, restartable: true},
			st: playing(5, 60, 0), delta: -10, want: skipPlan{restart: true, target: 295}},
		{name: "live refuses", m: skipMedia{live: true}, st: playing(10, 0, 0), delta: 30, wantErr: ErrLiveSeek},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planSkip(tc.m, tc.st, tc.delta)
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Fatalf("planSkip = %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// go2tv-lite shares this package; it must not pull in tcell or Fyne.
func TestNoTerminalUIDeps(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not in PATH")
	}
	out, err := exec.Command(gobin, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for dep := range strings.FieldsSeq(string(out)) {
		if strings.Contains(dep, "gdamore/tcell") || strings.HasPrefix(dep, "fyne.io/") || strings.Contains(dep, "internal/interactive") {
			t.Fatalf("airplaycli depends on %s", dep)
		}
	}
}
