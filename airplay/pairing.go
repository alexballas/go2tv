package airplay

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrBadCredentials reports credentials that cannot be parsed.
	ErrBadCredentials = errors.New("invalid airplay credentials")
	// ErrPairingRejected reports any TLV error from the receiver. The specific
	// errors below wrap it.
	ErrPairingRejected = errors.New("airplay pairing rejected by receiver")
	// ErrReceiverIdentity reports a receiver that failed to prove its identity.
	ErrReceiverIdentity = errors.New("airplay receiver identity check failed")
	// ErrWrongPIN reports a pair-setup PIN the receiver did not accept.
	ErrWrongPIN = errors.New("airplay pairing: wrong PIN")
	// ErrCredentialsRevoked reports stored credentials the receiver no longer
	// accepts (pairing removed on the receiver); pair again.
	ErrCredentialsRevoked = errors.New("airplay pairing: receiver no longer accepts these credentials")
	// ErrPairingBackoff reports a receiver refusing attempts for a while.
	ErrPairingBackoff = errors.New("airplay pairing: too many attempts, try again later")
	// ErrMaxPeers reports a receiver with no room for another pairing.
	ErrMaxPeers = errors.New("airplay pairing: receiver has too many paired senders")
	// ErrPairingBusy reports a receiver busy pairing with someone else.
	ErrPairingBusy = errors.New("airplay pairing: receiver is busy")
	// ErrPairingDeclined reports a refused /pair-pin-start: the accept prompt
	// was declined or left unanswered, or the receiver refuses this sender.
	ErrPairingDeclined = errors.New("airplay pairing: receiver declined the request")
	// ErrPairingProtocol reports a pair-setup reply missing required fields.
	ErrPairingProtocol = errors.New("airplay pairing: malformed receiver reply")
)

const (
	// transientPIN is the fixed PIN of PIN-less (transient) pairing.
	transientPIN = "3939"
	// pairPromptTimeout bounds /pair-pin-start when ctx has no deadline; macOS
	// holds it behind its "would like to AirPlay" prompt.
	pairPromptTimeout = 120 * time.Second
	// DefaultPairingName is the sender name receivers list for a pairing.
	DefaultPairingName = "go2tv"

	hkpPIN       = "3"
	hkpTransient = "4"
)

// Credentials are the long term keys from a completed pair-setup.
// String/ParseCredentials use pyatv's "ltpk:ltsk:atv_id:client_id" hex format.
type Credentials struct {
	// ReceiverKey is the receiver's long term Ed25519 public key.
	ReceiverKey ed25519.PublicKey
	// Seed is our long term Ed25519 private key seed.
	Seed []byte
	// ReceiverID and ClientID are the pairing identifiers of both ends.
	ReceiverID, ClientID []byte
}

func (c Credentials) String() string {
	return strings.Join([]string{
		hex.EncodeToString(c.ReceiverKey), hex.EncodeToString(c.Seed),
		hex.EncodeToString(c.ReceiverID), hex.EncodeToString(c.ClientID),
	}, ":")
}

// ParseCredentials parses the output of Credentials.String.
func ParseCredentials(s string) (Credentials, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 4 {
		return Credentials{}, fmt.Errorf("ParseCredentials: %w", ErrBadCredentials)
	}
	var raw [4][]byte
	for i, p := range parts {
		b, err := hex.DecodeString(p)
		if err != nil || len(b) == 0 {
			return Credentials{}, fmt.Errorf("ParseCredentials: %w", ErrBadCredentials)
		}
		raw[i] = b
	}
	if len(raw[0]) != ed25519.PublicKeySize || len(raw[1]) != ed25519.SeedSize {
		return Credentials{}, fmt.Errorf("ParseCredentials: %w", ErrBadCredentials)
	}
	return Credentials{ReceiverKey: raw[0], Seed: raw[1], ReceiverID: raw[2], ClientID: raw[3]}, nil
}

// pairHeaders names the sender in X-Apple-Client-Name ("" sends none), as
// owntone and pair_ap do (shairport-sync reads it from AirPlay 2 POSTs):
// /pair-pin-start raises macOS's accept prompt before SETUP sends a name.
func pairHeaders(hkp, name string) []header {
	hdrs := []header{
		{"User-Agent", "AirPlay/320.20"},
		{"Connection", "keep-alive"},
		{"X-Apple-HKP", hkp},
		{"Content-Type", contentOctet},
	}
	if name != "" {
		hdrs = append(hdrs, header{"X-Apple-Client-Name", name})
	}
	return hdrs
}

func postTLV(ctx context.Context, c *rtspConn, hkp, name, path string, items ...tlvItem) (map[byte][]byte, error) {
	req := request{method: "POST", uri: path, proto: protoHTTP, headers: pairHeaders(hkp, name), body: encodeTLV8(items...)}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(req, resp); err != nil {
		return nil, err
	}
	tlv, err := decodeTLV8(resp.body)
	if err != nil {
		return nil, err
	}
	if e, ok := tlv[tlvError]; ok {
		return nil, tlvFailure(path, e)
	}
	return tlv, nil
}

// tlvFailure maps a HAP TLV error code to a typed error wrapping ErrPairingRejected.
func tlvFailure(path string, raw []byte) error {
	var code byte
	if len(raw) > 0 {
		code = raw[len(raw)-1]
	}
	var kind error
	switch code {
	case 0x02: // authentication
		kind = ErrWrongPIN
		if path == "/pair-verify" {
			kind = ErrCredentialsRevoked
		}
	case 0x03, 0x05: // backoff, max tries
		kind = ErrPairingBackoff
	case 0x04:
		kind = ErrMaxPeers
	case 0x06, 0x07: // unavailable, busy
		kind = ErrPairingBusy
	default:
		return fmt.Errorf("%s: code %#x: %w", path, code, ErrPairingRejected)
	}
	return fmt.Errorf("%s: code %#x: %w: %w", path, code, kind, ErrPairingRejected)
}

// pinStart sends /pair-pin-start, which macOS holds behind its accept prompt
// (~15s unanswered, then 400). Bounded only by ctx, or pairPromptTimeout
// when ctx has no deadline.
func pinStart(ctx context.Context, c *rtspConn, hkp, name string) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, pairPromptTimeout)
		defer cancel()
	}
	req := request{method: "POST", uri: "/pair-pin-start", proto: protoHTTP, headers: pairHeaders(hkp, name)}
	resp, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	if err := checkStatus(req, resp); err != nil {
		switch resp.code {
		case 400, 403:
			return fmt.Errorf("%w: %w", ErrPairingDeclined, err)
		}
		return err
	}
	return nil
}

// Pairing is a pair-setup in progress. The receiver shows a PIN once
// StartPairing returns; pass it to Finish.
type Pairing struct {
	// Name is how the receiver lists this sender; "" sends none.
	Name       string
	conn       *rtspConn
	salt, pubB []byte
}

// StartPairing asks the receiver to show a PIN. macOS receivers first ask the
// user to accept the sender and hold the request meanwhile, so callers should
// show "accept on the receiver" while it runs. name is how the receiver lists
// this sender, in that prompt too; "" sends none.
func StartPairing(ctx context.Context, addr, name string) (*Pairing, error) {
	nc, err := dialReceiver(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("StartPairing: %w", err)
	}
	c := newRTSPConn(nc)
	if err := pinStart(ctx, c, hkpPIN, name); err != nil {
		c.Close()
		return nil, fmt.Errorf("StartPairing: %w", err)
	}
	tlv, err := postTLV(ctx, c, hkpPIN, name, "/pair-setup", tlvItem{tlvMethod, []byte{0}}, tlvItem{tlvSeqNo, []byte{1}})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("StartPairing: %w", err)
	}
	salt, pubB := tlv[tlvSalt], tlv[tlvPublicKey]
	if len(salt) == 0 || len(pubB) == 0 {
		c.Close()
		return nil, fmt.Errorf("StartPairing: no salt or public key: %w", ErrPairingProtocol)
	}
	return &Pairing{Name: name, conn: c, salt: salt, pubB: pubB}, nil
}

// Finish completes pair-setup with the PIN shown on the receiver.
func (p *Pairing) Finish(ctx context.Context, pin string) (Credentials, error) {
	defer p.conn.Close()

	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	signer := ed25519.NewKeyFromSeed(seed)
	ltpk := signer.Public().(ed25519.PublicKey)

	srp, err := newSRPClient(seed, pin, p.salt, p.pubB)
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	tlv, err := postTLV(ctx, p.conn, hkpPIN, p.Name, "/pair-setup",
		tlvItem{tlvSeqNo, []byte{3}}, tlvItem{tlvPublicKey, srp.A.Bytes()}, tlvItem{tlvProof, srp.M1})
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	// No proof (or a wrong one) means the peer does not know the PIN.
	if err := srp.verifyServer(tlv[tlvProof]); err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}

	encKey, err := deriveKey(srp.K, "Pair-Setup-Encrypt-Salt", "Pair-Setup-Encrypt-Info")
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	signX, err := deriveKey(srp.K, "Pair-Setup-Controller-Sign-Salt", "Pair-Setup-Controller-Sign-Info")
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	clientID := []byte(strings.ToUpper(uuid.NewString()))
	sig := ed25519.Sign(signer, bytes.Join([][]byte{signX, clientID, ltpk}, nil))
	m5 := []tlvItem{{tlvIdentifier, clientID}, {tlvPublicKey, ltpk}, {tlvSignature, sig}}
	if p.Name != "" {
		m5 = append(m5, tlvItem{tlvName, opackName(p.Name)})
	}
	sealed, err := sealLabel(encKey, "PS-Msg05", encodeTLV8(m5...))
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	tlv, err = postTLV(ctx, p.conn, hkpPIN, p.Name, "/pair-setup", tlvItem{tlvSeqNo, []byte{5}}, tlvItem{tlvEncryptedData, sealed})
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	plain, err := openLabel(encKey, "PS-Msg06", tlv[tlvEncryptedData])
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	dev, err := decodeTLV8(plain)
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	devID, devKey, devSig := dev[tlvIdentifier], dev[tlvPublicKey], dev[tlvSignature]
	accX, err := deriveKey(srp.K, "Pair-Setup-Accessory-Sign-Salt", "Pair-Setup-Accessory-Sign-Info")
	if err != nil {
		return Credentials{}, fmt.Errorf("Finish: %w", err)
	}
	if len(devKey) != ed25519.PublicKeySize ||
		!ed25519.Verify(devKey, bytes.Join([][]byte{accX, devID, devKey}, nil), devSig) {
		return Credentials{}, fmt.Errorf("Finish: %w", ErrReceiverIdentity)
	}
	return Credentials{ReceiverKey: devKey, Seed: seed, ReceiverID: devID, ClientID: clientID}, nil
}

// Close aborts a pairing that will not be finished.
func (p *Pairing) Close() error { return p.conn.Close() }

// pairVerify authenticates both ends with stored credentials and returns the
// shared secret used to derive channel keys.
func pairVerify(ctx context.Context, c *rtspConn, cr Credentials) ([]byte, error) {
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	ourPub := eph.PublicKey().Bytes()
	tlv, err := postTLV(ctx, c, hkpPIN, DefaultPairingName, "/pair-verify", tlvItem{tlvSeqNo, []byte{1}}, tlvItem{tlvPublicKey, ourPub})
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	devPubRaw := tlv[tlvPublicKey]
	devPub, err := ecdh.X25519().NewPublicKey(devPubRaw)
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	shared, err := eph.ECDH(devPub)
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	key, err := deriveKey(shared, "Pair-Verify-Encrypt-Salt", "Pair-Verify-Encrypt-Info")
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	plain, err := openLabel(key, "PV-Msg02", tlv[tlvEncryptedData])
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	dev, err := decodeTLV8(plain)
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	if !bytes.Equal(dev[tlvIdentifier], cr.ReceiverID) ||
		!ed25519.Verify(cr.ReceiverKey, bytes.Join([][]byte{devPubRaw, dev[tlvIdentifier], ourPub}, nil), dev[tlvSignature]) {
		return nil, fmt.Errorf("pairVerify: %w", ErrReceiverIdentity)
	}

	sig := ed25519.Sign(ed25519.NewKeyFromSeed(cr.Seed), bytes.Join([][]byte{ourPub, cr.ClientID, devPubRaw}, nil))
	sealed, err := sealLabel(key, "PV-Msg03", encodeTLV8(tlvItem{tlvIdentifier, cr.ClientID}, tlvItem{tlvSignature, sig}))
	if err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	if _, err := postTLV(ctx, c, hkpPIN, DefaultPairingName, "/pair-verify", tlvItem{tlvSeqNo, []byte{3}}, tlvItem{tlvEncryptedData, sealed}); err != nil {
		return nil, fmt.Errorf("pairVerify: %w", err)
	}
	return shared, nil
}

// pairTransient runs PIN-less pair-setup (M1-M4 with PIN 3939, no M5) for one
// session and returns the SRP session key, used in place of the pair-verify
// secret to derive the channel keys.
func pairTransient(ctx context.Context, c *rtspConn, password string) ([]byte, error) {
	// session.go passes no name, so Options.Name is not sent here.
	if err := pinStart(ctx, c, hkpTransient, DefaultPairingName); err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	tlv, err := postTLV(ctx, c, hkpTransient, DefaultPairingName, "/pair-setup",
		tlvItem{tlvMethod, []byte{0}}, tlvItem{tlvSeqNo, []byte{1}}, tlvItem{tlvFlags, []byte{tlvFlagTransient}})
	if err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	salt, pubB := tlv[tlvSalt], tlv[tlvPublicKey]
	if len(salt) == 0 || len(pubB) == 0 {
		return nil, fmt.Errorf("pairTransient: no salt or public key: %w", ErrPairingProtocol)
	}
	a := make([]byte, 32)
	if _, err := rand.Read(a); err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	pin := transientPIN
	if password != "" {
		pin = password
	}
	srp, err := newSRPClient(a, pin, salt, pubB)
	if err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	tlv, err = postTLV(ctx, c, hkpTransient, DefaultPairingName, "/pair-setup",
		tlvItem{tlvSeqNo, []byte{3}}, tlvItem{tlvPublicKey, srp.A.Bytes()}, tlvItem{tlvProof, srp.M1})
	if err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	if err := srp.verifyServer(tlv[tlvProof]); err != nil {
		return nil, fmt.Errorf("pairTransient: %w", err)
	}
	return srp.K, nil
}

// opackName is OPACK {"name": name}, the M5 Name value (as pyatv sends it).
func opackName(name string) []byte {
	if len(name) > 0xFF {
		name = strings.ToValidUTF8(name[:0xFF], "")
	}
	out := []byte{0xE1}
	for _, s := range []string{"name", name} {
		if len(s) <= 0x20 {
			out = append(out, 0x40+byte(len(s)))
		} else {
			out = append(out, 0x61, byte(len(s)))
		}
		out = append(out, s...)
	}
	return out
}

// withPort appends the default AirPlay port when addr has none. Bracketed and
// zoned IPv6 literals are accepted.
func withPort(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	host := strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
	return net.JoinHostPort(host, "7000")
}
