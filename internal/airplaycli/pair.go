// Package airplaycli pairs with and casts to AirPlay receivers from the go2tv
// command line. It imports no terminal UI library, so go2tv-lite shares it.
package airplaycli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"golang.org/x/term"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

const (
	// pairTimeout bounds a whole pairing, accept prompt and PIN entry included.
	pairTimeout = 3 * time.Minute
	// probeTimeout bounds the /info read of a receiver mDNS did not announce.
	probeTimeout = 3 * time.Second
)

var (
	// ErrNoTTY reports that no terminal is available to read a PIN from.
	ErrNoTTY = errors.New("no terminal to read the PIN from")
	// ErrNotPaired reports an unpaired receiver when the PIN cannot be asked.
	ErrNotPaired = errors.New("not paired")
)

// OpenTTY opens the terminal for PIN input: stdin when it is a terminal,
// else /dev/tty (CONIN$ on Windows), so a piped stdin can still pair.
func OpenTTY() (io.ReadCloser, error) {
	if fd := os.Stdin.Fd(); isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd) {
		return keepOpen{os.Stdin}, nil
	}
	f, err := openConsole()
	if err != nil {
		return nil, fmt.Errorf("OpenTTY: %w: %w", ErrNoTTY, err)
	}
	return f, nil
}

// keepOpen is a file Close leaves open (stdin); its Fd allows no-echo reads.
type keepOpen struct{ *os.File }

func (keepOpen) Close() error { return nil }

// Pair pairs with the receiver at target (airplay://host:port), reading the
// PIN from the terminal, and saves the credentials in store. A receiver that
// requires its AirPlay password gets the password instead, read from stdin:
// without echo on a terminal, else one line, so scripts can pipe it. A
// receiver that takes a PIN-less session is not paired: casts need none,
// and it may show no PIN (shairport-sync).
func Pair(ctx context.Context, target string, store airplaycreds.Store, w io.Writer) error {
	return pairTarget(ctx, target, store, w, defaultDeps())
}

func pairTarget(ctx context.Context, target string, store airplaycreds.Store, w io.Writer, d deps) error {
	if w == nil {
		w = os.Stdout
	}
	addr, err := devices.AirPlayHTTPAddr(target)
	if err != nil {
		return fmt.Errorf("Pair: %w", err)
	}
	// The announced name and pairing mode: macOS refuses /info before
	// pairing, so the record would otherwise be listed by address.
	info, _ := d.receiverInfo(ctx, addr)
	mode := info.PairingMode()
	if mode == airplay.PairingTransient {
		name := cmp.Or(info.Name, hostOf(addr))
		ok, err := d.pinLess(ctx, addr, info, w)
		switch {
		case err != nil:
			return fmt.Errorf("Pair: %w", err)
		case ok:
			fmt.Fprintf(w, "%s needs no pairing: it accepts PIN-less AirPlay sessions\n", name)
			return nil
		}
		fmt.Fprintf(w, "%s refused a PIN-less session: pairing with a PIN\n", name)
	}
	password := mode == airplay.PairingPassword
	open := d.openTTY
	if password {
		open = d.openStdin
	}
	in, err := open()
	if err != nil {
		return fmt.Errorf("Pair: %w", err)
	}
	defer in.Close()
	cfg := airplaycast.PairConfig{
		Addr: addr, Name: info.Name, PairingID: info.PairingID, DeviceID: info.DeviceID,
		Store: store, Password: password,
	}
	if _, err := pairOn(ctx, d.pair, cfg, in, w); err != nil {
		return fmt.Errorf("Pair: %w", err)
	}
	return nil
}

// pinLess reports whether the receiver takes a PIN-less session the way a
// cast opens one: some announce it yet refuse it, and then need a PIN.
func (d deps) pinLess(ctx context.Context, addr string, info airplay.ReceiverInfo, w io.Writer) (bool, error) {
	name := cmp.Or(info.Name, hostOf(addr))
	newClient := d.newClient
	if newClient == nil {
		newClient = airplaycast.New
	}
	c := newClient(airplaycast.Config{
		Addr: addr, Name: name, PairingID: info.PairingID, DeviceID: info.DeviceID, Model: info.Model, Features: info.Features,
		Mode: airplay.PairingTransient, AudioOnly: devices.AirPlayAudioOnly(info),
		OnAcceptPrompt: func() { fmt.Fprintln(w, "Accept the AirPlay request on "+name) },
	})
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, pairTimeout)
	defer cancel()
	fmt.Fprintf(w, "Trying a PIN-less session with %s…\n", name)
	err := c.Connect(ctx)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, airplaycast.ErrPairingRequired):
		return false, nil
	case errors.Is(err, airplay.ErrNeedsPTP):
		// The speaker took the PIN-less pair-setup, then refused NTP timing;
		// only PTP timing failed, which pairing does not fix.
		fmt.Fprintf(w, "Casting to %s needs PTP timing: %v\n", name, err)
		return true, nil
	}
	return false, fmt.Errorf("pinLess: %w", err)
}

// receiverInfo is what mDNS announced for addr, else its /info when
// readable; ok=false when neither is known.
func (d deps) receiverInfo(ctx context.Context, addr string) (airplay.ReceiverInfo, bool) {
	if info, ok := d.lookup(addr); ok || d.probe == nil {
		return info, ok
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	info, err := d.probe(ctx, hostPort(addr))
	if err != nil {
		return airplay.ReceiverInfo{}, false
	}
	return info, true
}

// openStdin is stdin, which Close leaves open.
func (d deps) openStdin() (io.ReadCloser, error) {
	if d.stdin != nil {
		return d.stdin, nil
	}
	return keepOpen{os.Stdin}, nil
}

// pairOn runs one interactive pairing, reading the PIN or, with
// cfg.Password, the password from in; cfg gets the stage and PIN hooks.
func pairOn(ctx context.Context, pair pairFunc, cfg airplaycast.PairConfig, in io.Reader, w io.Writer) (airplaycreds.Record, error) {
	ctx, cancel := context.WithTimeout(ctx, pairTimeout)
	defer cancel()
	lines := newLineSource(in)
	defer lines.Close()
	name := cmp.Or(cfg.Name, hostOf(cfg.Addr))
	switch {
	case cfg.Password:
		cfg.Stage = func(s airplaycast.PairStage) {
			switch s {
			case airplaycast.WrongPIN:
				fmt.Fprintln(w, "Wrong password, try again")
			case airplaycast.Verifying:
				fmt.Fprintln(w, "Verifying password…")
			case airplaycast.WaitingAccept:
				fmt.Fprintln(w, "Accept the AirPlay request on "+name)
			}
		}
		cfg.PIN = func(ctx context.Context) (string, error) {
			return readPassword(ctx, in, lines, w, "AirPlay password for "+name+": ")
		}
	default:
		fmt.Fprintln(w, "Accept the request on the receiver if asked…")
		cfg.Stage = func(s airplaycast.PairStage) {
			switch s {
			case airplaycast.WrongPIN:
				fmt.Fprintln(w, "Wrong PIN. The receiver shows a new one.")
			case airplaycast.Verifying:
				fmt.Fprintln(w, "Verifying PIN…")
			}
		}
		cfg.PIN = func(ctx context.Context) (string, error) {
			return readPIN(ctx, lines, w, "PIN shown on the receiver: ")
		}
	}
	rec, err := pair(ctx, cfg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return rec, fmt.Errorf("pairing timed out: %w", err)
		}
		return rec, err
	}
	switch {
	case cfg.Password:
		fmt.Fprintf(w, "Password accepted by %s and saved\n", cmp.Or(rec.Name, name))
	default:
		fmt.Fprintf(w, "Paired with %s\n", cmp.Or(rec.Name, name))
	}
	return rec, nil
}

// readPassword prompts for the receiver's password: without echo from a
// terminal, else one line. Only the line ending is cut, as passwords may
// hold spaces. It returns as soon as ctx ends.
func readPassword(ctx context.Context, in io.Reader, lines *lineSource, w io.Writer, prompt string) (string, error) {
	fmt.Fprint(w, prompt)
	if fd, ok := terminalFD(in); ok {
		pw, err := readNoEcho(ctx, fd)
		if ctx.Err() == nil {
			fmt.Fprintln(w) // the hidden Enter did not end the prompt line
		}
		if err != nil {
			return "", fmt.Errorf("readPassword: %w", err)
		}
		return pw, nil
	}
	line, err := lines.next(ctx)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintln(w)
		}
		return "", fmt.Errorf("readPassword: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// terminalFD is in's descriptor when in is a terminal.
func terminalFD(in io.Reader) (int, bool) {
	f, ok := in.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	fd := int(f.Fd())
	return fd, term.IsTerminal(fd)
}

// readNoEcho reads a line from terminal fd with echo off. When ctx ends first
// it gives the echo back at once: the read stays blocked until Enter, and
// the program may exit before that.
func readNoEcho(ctx context.Context, fd int) (string, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return "", fmt.Errorf("readNoEcho: %w", err)
	}
	type result struct {
		b   []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		b, err := term.ReadPassword(fd)
		ch <- result{b, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return "", fmt.Errorf("readNoEcho: %w", r.err)
		}
		return string(r.b), nil
	case <-ctx.Done():
		_ = term.Restore(fd, state)
		return "", ctx.Err()
	}
}

// readPIN prompts until a 4-digit PIN is entered. It returns as soon as ctx
// ends, even while the terminal read blocks.
func readPIN(ctx context.Context, lines *lineSource, w io.Writer, prompt string) (string, error) {
	for {
		fmt.Fprint(w, prompt)
		line, err := lines.next(ctx)
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintln(w)
			}
			return "", fmt.Errorf("readPIN: %w", err)
		}
		if pin := strings.TrimSpace(line); airplaycast.ValidPIN(pin) {
			return pin, nil
		}
		fmt.Fprintln(w, "The PIN is the 4 digits shown on the receiver.")
	}
}

// lineSource reads lines on demand from a blocking reader. A read only runs
// while a caller waits for a line, so nothing keeps consuming the terminal
// after the PIN was read (the tcell screen reads it next).
type lineSource struct {
	mu      sync.Mutex
	pending bool // a read was requested and its line not taken yet
	req     chan struct{}
	res     chan lineResult
	done    chan struct{}
	once    sync.Once
}

type lineResult struct {
	line string
	err  error
}

func newLineSource(r io.Reader) *lineSource {
	l := &lineSource{req: make(chan struct{}), res: make(chan lineResult), done: make(chan struct{})}
	go l.loop(bufio.NewReader(r))
	return l
}

func (l *lineSource) loop(br *bufio.Reader) {
	for {
		select {
		case <-l.req:
		case <-l.done:
			return
		}
		line, err := br.ReadString('\n')
		if err != nil && line != "" {
			err = nil // last line without newline; the error comes next time
		}
		select {
		case l.res <- lineResult{line, err}:
		case <-l.done:
			return
		}
	}
}

// next returns the next line. A cancelled call leaves its read pending; the
// following call takes that line.
func (l *lineSource) next(ctx context.Context) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.pending {
		select {
		case l.req <- struct{}{}:
			l.pending = true
		case <-l.done:
			return "", io.ErrClosedPipe
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	select {
	case r := <-l.res:
		l.pending = false
		return r.line, r.err
	case <-l.done:
		return "", io.ErrClosedPipe
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Close stops the reader goroutine once its current read returns.
func (l *lineSource) Close() {
	l.once.Do(func() { close(l.done) })
}

// hostPort is the host:port of an http://host:port address.
func hostPort(addr string) string {
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
		return u.Host
	}
	return addr
}

// hostOf is the host of an http://host:port address.
func hostOf(addr string) string {
	if u, err := url.Parse(addr); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return addr
}
