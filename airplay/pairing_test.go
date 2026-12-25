package airplay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// pairReply is one answer of a fake receiver.
type pairReply struct {
	code  int
	body  []byte
	delay time.Duration
}

func pairTLVReply(items ...tlvItem) pairReply {
	return pairReply{code: 200, body: encodeTLV8(items...)}
}

// pairPeer answers HTTP/RTSP requests with handle and records them.
type pairPeer struct {
	mu   sync.Mutex
	reqs []*message
}

func (f *pairPeer) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.reqs {
		out = append(out, r.first[0]+" "+r.first[1])
	}
	return out
}

func (f *pairPeer) serve(conn net.Conn, handle func(*message) pairReply) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		req, err := readMessage(br)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		f.mu.Unlock()
		rep := handle(req)
		time.Sleep(rep.delay)
		var b bytes.Buffer
		fmt.Fprintf(&b, "HTTP/1.1 %d X\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n", rep.code, req.headers.Get("CSeq"), len(rep.body))
		b.Write(rep.body)
		if _, err := conn.Write(b.Bytes()); err != nil {
			return
		}
	}
}

// pipePairPeer connects an rtspConn to a fake receiver.
func pipePairPeer(t *testing.T, handle func(*message) pairReply) (*rtspConn, *pairPeer) {
	t.Helper()
	client, server := net.Pipe()
	f := &pairPeer{}
	go f.serve(server, handle)
	c := newRTSPConn(client)
	t.Cleanup(func() { c.Close() })
	return c, f
}

// listenPairPeer serves one TCP connection on loopback and returns its address.
func listenPairPeer(t *testing.T, handle func(*message) pairReply) (string, *pairPeer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &pairPeer{}
	go func() {
		c, err := ln.Accept()
		if err == nil {
			f.serve(c, handle)
		}
	}()
	return ln.Addr().String(), f
}

func pairBodyTLV(t *testing.T, m *message) map[byte][]byte {
	t.Helper()
	tlv, err := decodeTLV8(m.body)
	if err != nil {
		t.Errorf("request %s: %v", m.first[1], err)
	}
	return tlv
}

func pairRandBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

// testSRPServer is the receiver side of SRP-6a, as HAP pair-setup runs it.
type testSRPServer struct {
	salt    []byte
	b, B, v *big.Int
}

func newTestSRPServer(t *testing.T, pin string) *testSRPServer {
	t.Helper()
	salt := pairRandBytes(t, 16)
	x := new(big.Int).SetBytes(srpHash(salt, srpHash(srpUser+":"+pin)))
	v := new(big.Int).Exp(srpG, x, srpN)
	k := new(big.Int).SetBytes(srpHash(srpN, srpPad(srpG)))
	b := new(big.Int).SetBytes(pairRandBytes(t, 32))
	B := new(big.Int).Mul(k, v)
	B.Add(B, new(big.Int).Exp(srpG, b, srpN))
	B.Mod(B, srpN)
	return &testSRPServer{salt: salt, b: b, B: B, v: v}
}

// check verifies the client proof; ok is false for a wrong PIN.
func (s *testSRPServer) check(rawA, m1 []byte) (k, m2 []byte, ok bool) {
	A := new(big.Int).SetBytes(rawA)
	u := new(big.Int).SetBytes(srpHash(srpPad(A), srpPad(s.B)))
	S := new(big.Int).Exp(s.v, u, srpN)
	S.Mul(S, A)
	S.Exp(S.Mod(S, srpN), s.b, srpN)
	k = srpHash(S)
	hNG := new(big.Int).Xor(new(big.Int).SetBytes(srpHash(srpN)), new(big.Int).SetBytes(srpHash(srpG)))
	want := srpHash(hNG, new(big.Int).SetBytes(srpHash(srpUser)), s.salt, A, s.B, k)
	if subtle.ConstantTimeCompare(want, m1) != 1 {
		return nil, nil, false
	}
	return k, srpHash(A, m1, k), true
}

func TestPairTransient(t *testing.T) {
	tt := []struct {
		name string
		// promptDelay holds /pair-pin-start like macOS's accept prompt does.
		promptDelay time.Duration
		m4          func(m2 []byte) pairReply
		err         error
	}{
		{
			name: "accepted after the accept prompt", promptDelay: 300 * time.Millisecond,
			m4: func(m2 []byte) pairReply { return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}, tlvItem{tlvProof, m2}) },
		},
		{
			name: "refused", err: ErrPairingRejected,
			m4: func([]byte) pairReply {
				return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}, tlvItem{tlvError, []byte{2}})
			},
		},
		{
			name: "no server proof", err: ErrSRPProof,
			m4: func([]byte) pairReply { return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}) },
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestSRPServer(t, transientPIN)
			var serverK []byte
			c, f := pipePairPeer(t, func(m *message) pairReply {
				if hkp := m.headers.Get("X-Apple-HKP"); hkp != "4" {
					t.Errorf("%s X-Apple-HKP = %q, want 4", m.first[1], hkp)
				}
				if m.first[1] == "/pair-pin-start" {
					// macOS's accept prompt shows this name.
					if name := m.headers.Get("X-Apple-Client-Name"); name != DefaultPairingName {
						t.Errorf("/pair-pin-start X-Apple-Client-Name = %q, want %q", name, DefaultPairingName)
					}
					return pairReply{code: 200, delay: tc.promptDelay}
				}
				tlv := pairBodyTLV(t, m)
				switch tlv[tlvSeqNo][0] {
				case 1:
					if !bytes.Equal(tlv[tlvMethod], []byte{0}) || !bytes.Equal(tlv[tlvFlags], []byte{tlvFlagTransient}) {
						t.Errorf("M1 method %x flags %x, want 00 and 10", tlv[tlvMethod], tlv[tlvFlags])
					}
					return pairTLVReply(tlvItem{tlvSeqNo, []byte{2}}, tlvItem{tlvSalt, srv.salt}, tlvItem{tlvPublicKey, srv.B.Bytes()})
				case 3:
					k, m2, ok := srv.check(tlv[tlvPublicKey], tlv[tlvProof])
					if !ok {
						return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}, tlvItem{tlvError, []byte{2}})
					}
					serverK = k
					return tc.m4(m2)
				}
				return pairReply{code: 400}
			})
			// Shorter than the prompt: pair-pin-start must not use the request timeout.
			c.defaultTimeout = 100 * time.Millisecond

			k, err := pairTransient(context.Background(), c, "")
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("pairTransient err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("pairTransient: %v", err)
			}
			if !bytes.Equal(k, serverK) {
				t.Fatalf("session key differs from the receiver's")
			}
			want := []string{"POST /pair-pin-start", "POST /pair-setup", "POST /pair-setup"}
			if got := f.paths(); !slices.Equal(got, want) {
				t.Fatalf("requests = %v, want %v (no M5)", got, want)
			}
		})
	}
}

func TestStartPairingErrors(t *testing.T) {
	tt := []struct {
		name     string
		pinStart int
		m2       pairReply
		err      error
		rejected bool
	}{
		{name: "accept prompt declined", pinStart: 403, err: ErrPairingDeclined},
		{name: "accept prompt unanswered", pinStart: 400, err: ErrPairingDeclined},
		{name: "backoff", m2: pairTLVReply(tlvItem{tlvError, []byte{3}}), err: ErrPairingBackoff, rejected: true},
		{name: "max tries", m2: pairTLVReply(tlvItem{tlvError, []byte{5}}), err: ErrPairingBackoff, rejected: true},
		{name: "max peers", m2: pairTLVReply(tlvItem{tlvError, []byte{4}}), err: ErrMaxPeers, rejected: true},
		{name: "unavailable", m2: pairTLVReply(tlvItem{tlvError, []byte{6}}), err: ErrPairingBusy, rejected: true},
		{name: "busy", m2: pairTLVReply(tlvItem{tlvError, []byte{7}}), err: ErrPairingBusy, rejected: true},
		{name: "unknown code", m2: pairTLVReply(tlvItem{tlvError, []byte{1}}), err: ErrPairingRejected, rejected: true},
		{name: "no public key", m2: pairTLVReply(tlvItem{tlvSalt, []byte{1}}), err: ErrPairingProtocol},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			addr, _ := listenPairPeer(t, func(m *message) pairReply {
				if m.first[1] == "/pair-pin-start" {
					return pairReply{code: cmp.Or(tc.pinStart, 200)}
				}
				return tc.m2
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p, err := StartPairing(ctx, addr, DefaultPairingName)
			if err == nil {
				p.Close()
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("StartPairing err = %v, want %v", err, tc.err)
			}
			if errors.Is(err, ErrPairingRejected) != tc.rejected {
				t.Fatalf("StartPairing err = %v, wraps ErrPairingRejected = %t, want %t", err, !tc.rejected, tc.rejected)
			}
		})
	}
}

func TestFinish(t *testing.T) {
	const pin = "1234"
	tt := []struct {
		name    string
		pin     string
		noProof bool
		err     error
	}{
		{name: "paired", pin: pin},
		{name: "wrong PIN", pin: "0000", err: ErrWrongPIN},
		{name: "M4 without proof", pin: pin, noProof: true, err: ErrSRPProof},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestSRPServer(t, pin)
			devPub, devKey, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatalf("GenerateKey: %v", err)
			}
			devID := []byte("B1CB83CE-75BB-4E87-873C-757630995176")
			var k []byte
			var name []byte
			var promptName string
			addr, f := listenPairPeer(t, func(m *message) pairReply {
				if m.first[1] == "/pair-pin-start" {
					promptName = m.headers.Get("X-Apple-Client-Name")
					return pairReply{code: 200}
				}
				tlv := pairBodyTLV(t, m)
				switch tlv[tlvSeqNo][0] {
				case 1:
					return pairTLVReply(tlvItem{tlvSeqNo, []byte{2}}, tlvItem{tlvSalt, srv.salt}, tlvItem{tlvPublicKey, srv.B.Bytes()})
				case 3:
					var m2 []byte
					var ok bool
					k, m2, ok = srv.check(tlv[tlvPublicKey], tlv[tlvProof])
					switch {
					case !ok:
						return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}, tlvItem{tlvError, []byte{2}})
					case tc.noProof:
						return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}})
					}
					return pairTLVReply(tlvItem{tlvSeqNo, []byte{4}}, tlvItem{tlvProof, m2})
				case 5:
					encKey, _ := deriveKey(k, "Pair-Setup-Encrypt-Salt", "Pair-Setup-Encrypt-Info")
					plain, err := openLabel(encKey, "PS-Msg05", tlv[tlvEncryptedData])
					if err != nil {
						t.Errorf("open M5: %v", err)
						return pairReply{code: 400}
					}
					sub, _ := decodeTLV8(plain)
					ctrlX, _ := deriveKey(k, "Pair-Setup-Controller-Sign-Salt", "Pair-Setup-Controller-Sign-Info")
					if !ed25519.Verify(sub[tlvPublicKey], bytes.Join([][]byte{ctrlX, sub[tlvIdentifier], sub[tlvPublicKey]}, nil), sub[tlvSignature]) {
						t.Errorf("M5 signature does not verify")
					}
					name = sub[tlvName]
					accX, _ := deriveKey(k, "Pair-Setup-Accessory-Sign-Salt", "Pair-Setup-Accessory-Sign-Info")
					sig := ed25519.Sign(devKey, bytes.Join([][]byte{accX, devID, devPub}, nil))
					sealed, _ := sealLabel(encKey, "PS-Msg06", encodeTLV8(
						tlvItem{tlvIdentifier, devID}, tlvItem{tlvPublicKey, devPub}, tlvItem{tlvSignature, sig}))
					return pairTLVReply(tlvItem{tlvSeqNo, []byte{6}}, tlvItem{tlvEncryptedData, sealed})
				}
				return pairReply{code: 400}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p, err := StartPairing(ctx, addr, DefaultPairingName)
			if err != nil {
				t.Fatalf("StartPairing: %v", err)
			}
			// macOS's accept prompt, raised by /pair-pin-start, shows this name.
			if promptName != DefaultPairingName {
				t.Fatalf("/pair-pin-start X-Apple-Client-Name = %q, want %q", promptName, DefaultPairingName)
			}
			cr, err := p.Finish(ctx, tc.pin)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("Finish err = %v, want %v", err, tc.err)
				}
				if got := f.paths(); len(got) != 3 {
					t.Fatalf("requests after a failed M4 = %v, want no M5", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Finish: %v", err)
			}
			if !bytes.Equal(cr.ReceiverID, devID) || !bytes.Equal(cr.ReceiverKey, devPub) {
				t.Fatalf("credentials name receiver %q, want %q", cr.ReceiverID, devID)
			}
			// OPACK {"name": "go2tv"}: how the receiver lists this pairing.
			if want := []byte("\xe1\x44name\x45go2tv"); !bytes.Equal(name, want) {
				t.Fatalf("M5 name = %x, want %x", name, want)
			}
		})
	}
}

func TestPairVerifyRevoked(t *testing.T) {
	c, _ := pipePairPeer(t, func(*message) pairReply {
		return pairTLVReply(tlvItem{tlvSeqNo, []byte{2}}, tlvItem{tlvError, []byte{2}})
	})
	cr := Credentials{ReceiverKey: make([]byte, ed25519.PublicKeySize), Seed: make([]byte, ed25519.SeedSize), ReceiverID: []byte("r"), ClientID: []byte("c")}
	_, err := pairVerify(t.Context(), c, cr)
	if !errors.Is(err, ErrCredentialsRevoked) || errors.Is(err, ErrWrongPIN) {
		t.Fatalf("pairVerify err = %v, want ErrCredentialsRevoked (not ErrWrongPIN)", err)
	}
}

func TestWithPort(t *testing.T) {
	tt := []struct{ in, want string }{
		{"192.168.1.5", "192.168.1.5:7000"},
		{"192.168.1.5:7100", "192.168.1.5:7100"},
		{"[::1]", "[::1]:7000"},
		{"fe80::1%eth0", "[fe80::1%eth0]:7000"},
	}
	for _, tc := range tt {
		t.Run(tc.in, func(t *testing.T) {
			if got := withPort(tc.in); got != tc.want {
				t.Fatalf("withPort(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
