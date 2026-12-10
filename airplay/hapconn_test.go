package airplay

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestHAPConnTruncatedFrameIsSticky(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	var wire bytes.Buffer
	enc, err := newHAPConn(rwConn{w: &wire}, key, key)
	if err != nil {
		t.Fatalf("newHAPConn: %v", err)
	}
	if _, err := enc.Write([]byte("RTSP/1.0 200 OK\r\n\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	frame := wire.Bytes()

	tt := []struct {
		name string
		keep int
	}{
		{"cut in length header", 1},
		{"cut after length header", 2},
		{"cut in ciphertext", len(frame) - 5},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h, err := newHAPConn(rwConn{r: bytes.NewReader(frame[:tc.keep]), w: &out}, key, key)
			if err != nil {
				t.Fatalf("newHAPConn: %v", err)
			}
			buf := make([]byte, 64)
			if _, err := h.Read(buf); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("first read: err = %v, want unexpected EOF", err)
			}
			// A later read must not look like a clean close.
			if _, err := h.Read(buf); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("second read: err = %v, want unexpected EOF", err)
			}
			if _, err := h.Write([]byte("GET /info RTSP/1.0\r\n\r\n")); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("write after broken read: err = %v, want unexpected EOF", err)
			}
			if out.Len() != 0 {
				t.Fatalf("wrote %d bytes on a desynced stream", out.Len())
			}
		})
	}
}
