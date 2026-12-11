package airplay

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"howett.net/plist"
)

// pyatv_vectors.json is produced by pyatv (the implementation that first
// played video on a macOS 26 receiver), so these tests pin wire compatibility.
type vectors struct {
	SRP struct{ Pin, A, Salt, B, APub, K, M1, M2 string }
	HAP struct{ OutKey, Plain, Wire string }
	TLV struct{ Wire string }
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/pyatv_vectors.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var m map[string]map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	var v vectors
	s := m["srp"]
	v.SRP.Pin, v.SRP.A, v.SRP.Salt, v.SRP.B = s["pin"], s["a"], s["salt"], s["B"]
	v.SRP.APub, v.SRP.K, v.SRP.M1, v.SRP.M2 = s["A"], s["K"], s["M1"], s["M2"]
	v.HAP.OutKey, v.HAP.Plain, v.HAP.Wire = m["hap"]["out_key"], m["hap"]["plain"], m["hap"]["wire"]
	v.TLV.Wire = m["tlv"]["wire"]
	return v
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

func TestSRPMatchesReference(t *testing.T) {
	v := loadVectors(t)
	c, err := newSRPClient(unhex(t, v.SRP.A), v.SRP.Pin, unhex(t, v.SRP.Salt), unhex(t, v.SRP.B))
	if err != nil {
		t.Fatalf("newSRPClient: %v", err)
	}
	tt := []struct {
		name      string
		got, want []byte
	}{
		{"A", c.A.Bytes(), unhex(t, v.SRP.APub)},
		{"K", c.K, unhex(t, v.SRP.K)},
		{"M1", c.M1, unhex(t, v.SRP.M1)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if !bytes.Equal(tc.got, tc.want) {
				t.Fatalf("%s mismatch\n got %x\nwant %x", tc.name, tc.got, tc.want)
			}
		})
	}
	if err := c.verifyServer(unhex(t, v.SRP.M2)); err != nil {
		t.Fatalf("server proof rejected: %v", err)
	}
	if err := c.verifyServer(make([]byte, 64)); err == nil {
		t.Fatalf("wrong server proof accepted")
	}
}

// rwConn is a net.Conn backed by a reader and a writer.
type rwConn struct {
	net.Conn
	r io.Reader
	w io.Writer
}

func (c rwConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c rwConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func TestHAPFramingMatchesReference(t *testing.T) {
	v := loadVectors(t)
	key := unhex(t, v.HAP.OutKey)
	plain := unhex(t, v.HAP.Plain)
	wire := unhex(t, v.HAP.Wire)

	t.Run("encrypt", func(t *testing.T) {
		var out bytes.Buffer
		h, err := newHAPConn(rwConn{w: &out}, key, key)
		if err != nil {
			t.Fatalf("newHAPConn: %v", err)
		}
		for _, p := range [][]byte{plain, []byte("second")} {
			if _, err := h.Write(p); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
		if !bytes.Equal(out.Bytes(), wire) {
			t.Fatalf("ciphertext differs from reference")
		}
	})
	t.Run("decrypt", func(t *testing.T) {
		h, err := newHAPConn(rwConn{r: bytes.NewReader(wire)}, key, key)
		if err != nil {
			t.Fatalf("newHAPConn: %v", err)
		}
		got, err := io.ReadAll(h)
		if err != nil && err != io.EOF {
			t.Fatalf("read: %v", err)
		}
		want := append(append([]byte(nil), plain...), "second"...)
		if !bytes.Equal(got, want) {
			t.Fatalf("plaintext mismatch: got %d bytes, want %d", len(got), len(want))
		}
	})
}

func TestTLV8Fragments(t *testing.T) {
	v := loadVectors(t)
	long := make([]byte, 300)
	for i := range long {
		long[i] = byte(i)
	}
	got := encodeTLV8(tlvItem{tlvSeqNo, []byte{1}}, tlvItem{tlvEncryptedData, long})
	if want := unhex(t, v.TLV.Wire); !bytes.Equal(got, want) {
		t.Fatalf("encoding differs from reference\n got %x\nwant %x", got, want)
	}
	dec, err := decodeTLV8(got)
	if err != nil {
		t.Fatalf("decodeTLV8: %v", err)
	}
	if !bytes.Equal(dec[tlvEncryptedData], long) {
		t.Fatalf("fragmented value not reassembled")
	}
	if _, err := decodeTLV8(got[:len(got)-1]); err == nil {
		t.Fatalf("truncated input accepted")
	}
}

func TestParseCredentials(t *testing.T) {
	// Format written by pyatv, so existing pairings keep working.
	good := strings.Repeat("ab", 32) + ":" + strings.Repeat("cd", 32) + ":4231:3132"
	tt := []struct {
		name string
		in   string
		ok   bool
	}{
		{"pyatv format", good, true},
		{"three fields", "aa:bb:cc", false},
		{"short key", "aa:" + strings.Repeat("cd", 32) + ":42:31", false},
		{"not hex", strings.Replace(good, "ab", "zz", 1), false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			cr, err := ParseCredentials(tc.in)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseCredentials err = %v, want ok=%t", err, tc.ok)
			}
			if tc.ok && cr.String() != tc.in {
				t.Fatalf("round trip: got %q", cr.String())
			}
		})
	}
}

func bplist(t *testing.T, v any) []byte {
	t.Helper()
	b, err := plist.Marshal(v, plist.BinaryFormat)
	if err != nil {
		t.Fatalf("plist: %v", err)
	}
	return b
}

// eventRequest wraps msg the way the receiver does: params.data holds a nested bplist.
func eventRequest(t *testing.T, cseq string, msg map[string]any) []byte {
	t.Helper()
	body := bplist(t, map[string]any{"params": map[string]any{"data": bplist(t, msg)}})
	var b bytes.Buffer
	fmt.Fprintf(&b, "POST /command RTSP/1.0\r\nCSeq: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
		cseq, contentBplist, len(body))
	b.Write(body)
	return b.Bytes()
}

func cmt(ms int) map[string]any {
	return map[string]any{"value": ms, "timescale": 1000, "flags": 1, "epoch": 0}
}

// Messages as recorded from a macOS 26 receiver.
func TestEventsDriveStatus(t *testing.T) {
	statuses := make(chan Status, 16)
	s, _ := testSession(t, Options{OnStatus: func(st Status) { statuses <- st }}, nil)
	if err := s.Play(context.Background(), "http://10.0.0.2:3500/movie.mp4", PlayOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	reply := make(chan map[string]any, 1)
	s.mu.Lock()
	s.waiting[7] = infoWaiter{reply: reply}
	s.mu.Unlock()

	var in bytes.Buffer
	in.Write(eventRequest(t, "1", map[string]any{
		"type": "playbackState", "name": "playing",
		"params": map[string]any{"playbackState": "playing", "rate": 1.0, "position": cmt(0), "duration": cmt(60000)},
	}))
	in.Write(eventRequest(t, "2", map[string]any{
		"kind": "response", "messageID": 7,
		"info": map[string]any{"playbackState": "paused", "position": cmt(12250), "rate": 0.0},
	}))
	in.Write(eventRequest(t, "3", map[string]any{"type": "playbackState", "name": "stopped", "reason": "ended"}))

	var out bytes.Buffer
	if err := serveEvents(&in, &out, s.handleEvent); err == nil {
		t.Fatalf("serveEvents returned nil at EOF")
	}

	for _, cseq := range []string{"1", "2", "3"} {
		if !strings.Contains(out.String(), "RTSP/1.0 200 OK\r\nContent-Length: 0\r\nAudio-Latency: 0\r\nCSeq: "+cseq+"\r\n") {
			t.Fatalf("no ack for CSeq %s in %q", cseq, out.String())
		}
	}
	select {
	case info := <-reply:
		var st Status
		st.applyInfo(info)
		if st.State != "paused" || st.Position != 12250*time.Millisecond {
			t.Fatalf("playbackInfo reply decoded as %+v", st)
		}
	default:
		t.Fatalf("playbackInfo reply not routed to its request")
	}
	if last := s.Status(); !last.Ended() || last.Reason != "ended" || last.Duration != time.Minute || !last.Started {
		t.Fatalf("end of item not reported: %+v", last)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-statuses:
			if st.Ended() {
				return
			}
		case <-deadline:
			t.Fatalf("OnStatus never reported the end")
		}
	}
}

func TestTimingReplyEchoesSendTime(t *testing.T) {
	req := make([]byte, timingPacketLen)
	req[0] = 0x80
	copy(req[24:32], []byte{1, 2, 3, 4, 5, 6, 7, 8})
	now := time.Unix(1_700_000_000, 500_000_000)
	resp := timingReply(req, now)
	if resp[1] != 0xD3 || !bytes.Equal(resp[8:16], req[24:32]) {
		t.Fatalf("reply does not reference the request send time: %x", resp)
	}
	sec, frac := ntpTime(now)
	if sec != 1_700_000_000+ntpEpochOffset || frac != 1<<31 {
		t.Fatalf("ntpTime = %d.%d", sec, frac)
	}
}
