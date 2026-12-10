package airplay

import (
	"errors"
	"fmt"
)

// TLV8 tags used by HAP pair-setup and pair-verify.
const (
	tlvMethod        byte = 0x00
	tlvIdentifier    byte = 0x01
	tlvSalt          byte = 0x02
	tlvPublicKey     byte = 0x03
	tlvProof         byte = 0x04
	tlvEncryptedData byte = 0x05
	tlvSeqNo         byte = 0x06
	tlvError         byte = 0x07
	tlvSignature     byte = 0x0A
	tlvName          byte = 0x11 // OPACK {"name": ...}, the label receivers list
	tlvFlags         byte = 0x13

	// tlvFlagTransient asks pair-setup for a one-session pairing (M1-M4 only).
	tlvFlagTransient byte = 0x10
)

// ErrTLVTruncated reports a TLV8 item whose length runs past the buffer.
var ErrTLVTruncated = errors.New("truncated tlv8 item")

type tlvItem struct {
	tag   byte
	value []byte
}

// encodeTLV8 writes items in order. Values over 255 bytes are split into
// consecutive fragments with the same tag.
func encodeTLV8(items ...tlvItem) []byte {
	var out []byte
	for _, it := range items {
		v := it.value
		if len(v) == 0 {
			out = append(out, it.tag, 0)
			continue
		}
		for len(v) > 0 {
			n := min(len(v), 255)
			out = append(out, it.tag, byte(n))
			out = append(out, v[:n]...)
			v = v[n:]
		}
	}
	return out
}

// decodeTLV8 joins fragments of adjacent equal tags.
func decodeTLV8(b []byte) (map[byte][]byte, error) {
	out := make(map[byte][]byte)
	var last int = -1
	for len(b) > 0 {
		if len(b) < 2 {
			return nil, fmt.Errorf("decodeTLV8: %w", ErrTLVTruncated)
		}
		tag, n := b[0], int(b[1])
		if len(b) < 2+n {
			return nil, fmt.Errorf("decodeTLV8: %w", ErrTLVTruncated)
		}
		v := b[2 : 2+n]
		if int(tag) == last {
			out[tag] = append(out[tag], v...)
		} else {
			out[tag] = append([]byte(nil), v...)
		}
		last = int(tag)
		b = b[2+n:]
	}
	return out, nil
}
