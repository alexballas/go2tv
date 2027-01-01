package airplaycast

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycreds"
)

const (
	// PINLength is the number of digits in the PIN receivers show.
	PINLength = 4
	// maxPINAttempts is how many PINs Pair tries; each retry shows a new one.
	maxPINAttempts = 3
	// pairProbeTimeout bounds the best-effort /info read after pairing.
	pairProbeTimeout = 3 * time.Second
)

// PairStage is where a pairing is; UIs show it to the user.
type PairStage int

const (
	// WaitingAccept: asking the receiver for a PIN. macOS first asks its user
	// to accept go2tv; show "Accept the request on <device>".
	WaitingAccept PairStage = iota
	// EnterPIN: the receiver shows a PIN; PairConfig.PIN is called next.
	EnterPIN
	// Verifying: checking the PIN.
	Verifying
	// WrongPIN: the PIN was rejected; WaitingAccept follows for a new one.
	WrongPIN
)

func (s PairStage) String() string {
	switch s {
	case WaitingAccept:
		return "waiting_accept"
	case EnterPIN:
		return "enter_pin"
	case Verifying:
		return "verifying"
	case WrongPIN:
		return "wrong_pin"
	}
	return "unknown"
}

// ValidPIN reports whether s is a PIN as receivers show it: PINLength digits.
func ValidPIN(s string) bool {
	if len(s) != PINLength {
		return false
	}
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// pairer is a started pair-setup, *airplay.Pairing outside tests.
type pairer interface {
	Finish(ctx context.Context, pin string) (airplay.Credentials, error)
	Close() error
}

func startPairing(ctx context.Context, addr, sender string) (pairer, error) {
	p, err := airplay.StartPairing(ctx, addr, cmp.Or(sender, airplay.DefaultPairingName))
	if err != nil {
		return nil, err
	}
	return p, nil
}

// PairConfig configures Pair.
type PairConfig struct {
	// Addr is the receiver address, in any form Config.Addr accepts.
	Addr string
	// Name is the receiver's display name, saved in the record.
	Name string
	// SenderName is how the receiver lists go2tv; default airplay.DefaultPairingName.
	SenderName string
	// PairingID is the receiver's TXT psi, when known.
	PairingID string
	// DeviceID is the receiver's TXT deviceid, when known; /info wins.
	DeviceID string
	// Store receives the new record; nil skips saving.
	Store airplaycreds.Store
	// Stage, when set, is called on each stage, from Pair's goroutine.
	Stage func(PairStage)
	// PIN returns the PIN the receiver shows. It should return ctx.Err()
	// when ctx ends; Pair does not wait for it beyond that.
	PIN func(ctx context.Context) (string, error)
	// Password pairs a receiver that requires its AirPlay password
	// (airplay.PairingPassword): PIN returns the password, which Pair checks
	// with a session and saves. Stages: EnterPIN, Verifying, WaitingAccept
	// while the receiver's accept prompt is open, WrongPIN on a wrong one.
	Password bool
	Logger   *slog.Logger
	// Probe reads /info for the record's DeviceID; airplay.Probe by default.
	Probe ProbeFunc

	start  func(ctx context.Context, addr, sender string) (pairer, error)
	verify func(ctx context.Context, addr, password string, opts airplay.Options) error
}

// verifyPassword opens and closes a session authenticated with password.
func verifyPassword(ctx context.Context, addr, password string, opts airplay.Options) error {
	sess, err := airplay.Dial(ctx, addr, airplay.Auth{Transient: true, Password: password}, opts)
	if err != nil {
		return err
	}
	return sess.Close()
}

// Pair runs a PIN pair-setup with the receiver and saves the credentials.
// A wrong PIN is retried with a new PIN, up to three PINs in all. Errors to
// tell apart: airplay.ErrPairingDeclined (not accepted on the receiver),
// airplay.ErrWrongPIN, airplay.ErrPairingBackoff, airplay.ErrMaxPeers,
// airplay.ErrPairingBusy and ctx's error.
func Pair(ctx context.Context, cfg PairConfig) (airplaycreds.Record, error) {
	if cfg.PIN == nil {
		return airplaycreds.Record{}, fmt.Errorf("Pair: %w", ErrNoPINInput)
	}
	addr := normalizeAddr(cfg.Addr)
	if addr == "" {
		return airplaycreds.Record{}, fmt.Errorf("Pair: %w", ErrNoAddr)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	start := cfg.start
	if start == nil {
		start = startPairing
	}
	stage := func(s PairStage) {
		if cfg.Stage != nil {
			cfg.Stage(s)
		}
	}

	var (
		creds    airplay.Credentials
		password string
	)
	for attempt := 1; ; attempt++ {
		var err error
		switch {
		case cfg.Password:
			password, err = passwordOnce(ctx, cfg, addr, stage)
		default:
			creds, err = pairOnce(ctx, cfg, start, addr, stage)
		}
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return airplaycreds.Record{}, fmt.Errorf("Pair: %w", ctx.Err())
		}
		if errors.Is(err, airplay.ErrWrongPIN) && attempt < maxPINAttempts {
			log.Debug("airplay pairing: wrong PIN or password", "addr", addr, "attempt", attempt)
			stage(WrongPIN)
			continue
		}
		return airplaycreds.Record{}, fmt.Errorf("Pair: %w", err)
	}

	rec := pairRecord(ctx, cfg, addr, creds)
	if cfg.Password {
		rec.Credentials, rec.Password = "", password
	}
	// pairing_id: what the receiver paired as, which may not be the record key.
	log.Info("airplay paired", "record", rec, "pairing_id", string(creds.ReceiverID))
	if cfg.Store == nil {
		return rec, nil
	}
	if err := cfg.Store.Save(rec); err != nil {
		return rec, fmt.Errorf("Pair: %w", err)
	}
	return rec, nil
}

// pairOnce runs one pair-setup with one PIN.
func pairOnce(ctx context.Context, cfg PairConfig, start func(context.Context, string, string) (pairer, error),
	addr string, stage func(PairStage)) (airplay.Credentials, error) {
	stage(WaitingAccept)
	p, err := start(ctx, addr, cfg.SenderName)
	if err != nil {
		return airplay.Credentials{}, err
	}
	defer p.Close()
	stage(EnterPIN)
	pin, err := readPIN(ctx, cfg.PIN)
	if err != nil {
		return airplay.Credentials{}, err
	}
	stage(Verifying)
	return p.Finish(ctx, strings.TrimSpace(pin))
}

// passwordOnce reads the password and checks it with a session.
func passwordOnce(ctx context.Context, cfg PairConfig, addr string, stage func(PairStage)) (string, error) {
	stage(EnterPIN)
	password, err := readPIN(ctx, cfg.PIN)
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", airplay.ErrWrongPIN
	}
	stage(Verifying)
	verify := cfg.verify
	if verify == nil {
		verify = verifyPassword
	}
	opts := airplay.Options{
		Name:           cmp.Or(cfg.SenderName, airplay.DefaultPairingName),
		Logger:         cfg.Logger,
		OnAcceptPrompt: func() { stage(WaitingAccept) },
	}
	if err := verify(ctx, addr, password, opts); err != nil {
		return "", err
	}
	return password, nil
}

// readPIN calls fn but returns as soon as ctx ends.
func readPIN(ctx context.Context, fn func(context.Context) (string, error)) (string, error) {
	type result struct {
		pin string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		pin, err := fn(ctx)
		ch <- result{pin, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return "", r.err
		}
		// Passwords may contain spaces: PINs are trimmed by the caller.
		return strings.TrimRight(r.pin, "\r\n"), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// pairRecord builds the store record. ReceiverID is the pairing identity
// (usually the TXT psi), DeviceID comes from /info when it answers.
func pairRecord(ctx context.Context, cfg PairConfig, addr string, creds airplay.Credentials) airplaycreds.Record {
	probe := cfg.Probe
	if probe == nil {
		probe = airplay.Probe
	}
	pctx, cancel := context.WithTimeout(ctx, pairProbeTimeout)
	info, _ := probe(pctx, addr) // best effort: macOS may still hide /info
	cancel()

	id := string(creds.ReceiverID)
	if !utf8.ValidString(id) {
		id = hex.EncodeToString(creds.ReceiverID)
	}
	rec := airplaycreds.Record{
		ReceiverID:  cmp.Or(id, cfg.PairingID, info.PairingID),
		DeviceID:    cmp.Or(info.DeviceID, cfg.DeviceID),
		Addr:        addr,
		Name:        cmp.Or(cfg.Name, info.Name),
		Credentials: creds.String(),
		PairedAt:    time.Now().UTC(),
	}
	announced := cmp.Or(cfg.PairingID, info.PairingID)
	switch {
	case announced == "" || strings.EqualFold(announced, rec.ReceiverID):
	case rec.DeviceID == "":
		// The announced id is not the pairing identity: the deviceid fallback.
		rec.DeviceID = announced
	case !strings.EqualFold(rec.DeviceID, rec.ReceiverID):
		// Pairs as an id it never announces (Samsung TVs: the Wi-Fi MAC):
		// key by the announced one, the only id Connect can look up.
		rec.ReceiverID = announced
	}
	return rec
}
