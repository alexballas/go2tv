package airplay

import (
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
)

// srpUser is the fixed SRP identity used by HAP pair-setup.
const srpUser = "Pair-Setup"

// RFC 5054 3072 bit group, generator 5.
var (
	srpN, _ = new(big.Int).SetString(""+
		"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74"+
		"020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F1437"+
		"4FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED"+
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3DC2007CB8A163BF05"+
		"98DA48361C55D39A69163FA8FD24CF5F83655D23DCA3AD961C62F356208552BB"+
		"9ED529077096966D670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B"+
		"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF695581718"+
		"3995497CEA956AE515D2261898FA051015728E5A8AAAC42DAD33170D04507A33"+
		"A85521ABDF1CBA64ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7"+
		"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6BF12FFA06D98A0864"+
		"D87602733EC86A64521F2B18177B200CBBE117577A615D6C770988C0BAD946E2"+
		"08E24FA074E5AB3143DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF", 16)
	srpG = big.NewInt(5)
)

// ErrSRPBadServerKey reports a server public key that is zero mod N.
var ErrSRPBadServerKey = errors.New("invalid srp server public key")

// ErrSRPProof reports a server proof that does not match the session.
var ErrSRPProof = errors.New("srp server proof mismatch")

// srpHash hashes the concatenation of its arguments. Integers are encoded
// big endian without padding, as the reference implementation does.
func srpHash(parts ...any) []byte {
	h := sha512.New()
	for _, p := range parts {
		switch v := p.(type) {
		case *big.Int:
			h.Write(v.Bytes())
		case []byte:
			h.Write(v)
		case string:
			h.Write([]byte(v))
		}
	}
	return h.Sum(nil)
}

func srpPad(v *big.Int) []byte {
	return v.FillBytes(make([]byte, (srpN.BitLen()+7)/8))
}

// srpClient holds the client side of one SRP-6a exchange.
type srpClient struct {
	a, A *big.Int
	// K is the session key, M1 the client proof, m2 the expected server proof.
	K, M1, m2 []byte
}

// newSRPClient computes A, K and both proofs for the server's salt and B.
// private is the client secret a, as big endian bytes.
func newSRPClient(private []byte, pin string, salt, serverPub []byte) (*srpClient, error) {
	B := new(big.Int).SetBytes(serverPub)
	if new(big.Int).Mod(B, srpN).Sign() == 0 {
		return nil, fmt.Errorf("newSRPClient: %w", ErrSRPBadServerKey)
	}
	a := new(big.Int).SetBytes(private)
	A := new(big.Int).Exp(srpG, a, srpN)

	k := new(big.Int).SetBytes(srpHash(srpN, srpPad(srpG)))
	u := new(big.Int).SetBytes(srpHash(srpPad(A), srpPad(B)))
	// The salt is hashed as raw bytes: a leading zero byte must be kept.
	x := new(big.Int).SetBytes(srpHash(salt, srpHash(srpUser+":"+pin)))

	// S = (B - k*g^x) ^ (a + u*x) mod N
	base := new(big.Int).Exp(srpG, x, srpN)
	base.Mul(base, k)
	base.Sub(B, base)
	base.Mod(base, srpN)
	exp := new(big.Int).Mul(u, x)
	exp.Add(exp, a)
	S := new(big.Int).Exp(base, exp, srpN)
	K := srpHash(S)

	hN := new(big.Int).SetBytes(srpHash(srpN))
	hG := new(big.Int).SetBytes(srpHash(srpG))
	hNxorG := new(big.Int).Xor(hN, hG)
	hI := new(big.Int).SetBytes(srpHash(srpUser))
	M1 := srpHash(hNxorG, hI, salt, A, B, K)
	m2 := srpHash(A, M1, K)

	return &srpClient{a: a, A: A, K: K, M1: M1, m2: m2}, nil
}

func (c *srpClient) verifyServer(proof []byte) error {
	if subtle.ConstantTimeCompare(proof, c.m2) != 1 {
		return fmt.Errorf("verifyServer: %w", ErrSRPProof)
	}
	return nil
}
