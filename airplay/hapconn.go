package airplay

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
)

// hapFrameLen is the max plaintext per encrypted frame (HAP 5.2.2).
const hapFrameLen = 1024

// ErrFrameTooLarge reports an encrypted frame longer than HAP allows.
var ErrFrameTooLarge = errors.New("hap frame too large")

// errHAPIdle wraps a read timeout before any byte of a frame: not sticky, as
// the stream stays in step.
var errHAPIdle = errors.New("no frame before deadline")

func deriveKey(secret []byte, salt, info string) ([]byte, error) {
	k, err := hkdf.Key(sha512.New, secret, []byte(salt), info, 32)
	if err != nil {
		return nil, fmt.Errorf("deriveKey: %w", err)
	}
	return k, nil
}

// counterNonce is 4 zero bytes followed by a little endian 64 bit counter.
func counterNonce(n uint64) []byte {
	nonce := make([]byte, chacha20poly1305.NonceSize)
	binary.LittleEndian.PutUint64(nonce[4:], n)
	return nonce
}

// labelNonce pads a short ASCII label (e.g. "PV-Msg02") to 12 bytes on the left.
func labelNonce(label string) []byte {
	nonce := make([]byte, chacha20poly1305.NonceSize)
	copy(nonce[chacha20poly1305.NonceSize-len(label):], label)
	return nonce
}

func sealLabel(key []byte, label string, plain []byte) ([]byte, error) {
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, fmt.Errorf("sealLabel: %w", err)
	}
	return aead.Seal(nil, labelNonce(label), plain, nil), nil
}

func openLabel(key []byte, label string, sealed []byte) ([]byte, error) {
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, fmt.Errorf("openLabel: %w", err)
	}
	plain, err := aead.Open(nil, labelNonce(label), sealed, nil)
	if err != nil {
		return nil, fmt.Errorf("openLabel: %w", err)
	}
	return plain, nil
}

// hapConn encrypts a stream with HAP framing: 2 byte little endian length,
// then ChaCha20-Poly1305 ciphertext with the length as additional data.
// The first read or write error is sticky: a partial frame desyncs the nonce
// counters, so every later call returns it. A read timeout before a frame
// starts is not: nothing was consumed.
type hapConn struct {
	net.Conn

	wmu  sync.Mutex
	out  cipher.AEAD
	outN uint64

	in    cipher.AEAD
	inN   uint64
	plain []byte

	emu sync.Mutex
	err error
}

func newHAPConn(c net.Conn, outKey, inKey []byte) (*hapConn, error) {
	out, err := chacha20poly1305.New(outKey)
	if err != nil {
		return nil, fmt.Errorf("newHAPConn: %w", err)
	}
	in, err := chacha20poly1305.New(inKey)
	if err != nil {
		return nil, fmt.Errorf("newHAPConn: %w", err)
	}
	return &hapConn{Conn: c, out: out, in: in}, nil
}

func (h *hapConn) stickyErr() error {
	h.emu.Lock()
	defer h.emu.Unlock()
	return h.err
}

// setErr records err unless an earlier error is already recorded, and returns
// the recorded one.
func (h *hapConn) setErr(err error) error {
	h.emu.Lock()
	defer h.emu.Unlock()
	if h.err == nil {
		h.err = err
	}
	return h.err
}

func (h *hapConn) Write(p []byte) (int, error) {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	if err := h.stickyErr(); err != nil {
		return 0, err
	}

	var buf []byte
	for rest := p; len(rest) > 0; {
		n := min(len(rest), hapFrameLen)
		var hdr [2]byte
		binary.LittleEndian.PutUint16(hdr[:], uint16(n))
		buf = append(buf, hdr[:]...)
		buf = h.out.Seal(buf, counterNonce(h.outN), rest[:n], hdr[:])
		h.outN++
		rest = rest[n:]
	}
	if _, err := h.Conn.Write(buf); err != nil {
		return 0, h.setErr(fmt.Errorf("hapConn write: %w", err))
	}
	return len(p), nil
}

func (h *hapConn) Read(p []byte) (int, error) {
	if err := h.stickyErr(); err != nil {
		return 0, err
	}
	for len(h.plain) == 0 {
		plain, err := h.readFrame()
		if errors.Is(err, errHAPIdle) {
			return 0, err
		}
		if err != nil {
			return 0, h.setErr(err)
		}
		h.plain = plain
	}
	n := copy(p, h.plain)
	h.plain = h.plain[n:]
	return n, nil
}

// readFrame reads and decrypts one frame. A clean EOF before a frame starts
// is returned as io.EOF; EOF inside a frame is io.ErrUnexpectedEOF.
func (h *hapConn) readFrame() ([]byte, error) {
	var hdr [2]byte
	if got, err := io.ReadFull(h.Conn, hdr[:]); err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}
		if got == 0 && isTimeout(err) {
			// No frame started: the stream is still in step.
			return nil, fmt.Errorf("hapConn read: %w: %w", errHAPIdle, err)
		}
		return nil, fmt.Errorf("hapConn read: %w", err)
	}
	n := int(binary.LittleEndian.Uint16(hdr[:]))
	if n > hapFrameLen {
		return nil, fmt.Errorf("hapConn read: %w", ErrFrameTooLarge)
	}
	sealed := make([]byte, n+h.in.Overhead())
	if _, err := io.ReadFull(h.Conn, sealed); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("hapConn read: %w", err)
	}
	plain, err := h.in.Open(sealed[:0], counterNonce(h.inN), sealed, hdr[:])
	if err != nil {
		return nil, fmt.Errorf("hapConn read: %w", err)
	}
	h.inN++
	return plain, nil
}
