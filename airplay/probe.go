package airplay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"howett.net/plist"
)

// receiverDialTimeout bounds the TCP connect to a receiver.
const receiverDialTimeout = 10 * time.Second

var (
	// ErrInfoRestricted reports a receiver that hides /info from unpaired
	// senders (macOS with "Anyone on the same network").
	ErrInfoRestricted = errors.New("airplay receiver hides /info until paired")
	// ErrBadInfo reports an /info reply that is not a plist dictionary.
	ErrBadInfo = errors.New("invalid airplay /info reply")
)

// receiverLinkTimeout is how long a receiver connection outlasts a network
// dropout (see linkControl): longer than feedbackTimeout, so the feedback
// verdict comes first.
const receiverLinkTimeout = 90 * time.Second

// dialReceiver opens a TCP connection to addr, bounded by receiverDialTimeout.
func dialReceiver(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{Timeout: receiverDialTimeout, Control: linkControl}).DialContext(ctx, "tcp", withPort(addr))
}

// Probe reads the receiver's unauthenticated GET /info ("host" or "host:port").
func Probe(ctx context.Context, addr string) (ReceiverInfo, error) {
	nc, err := dialReceiver(ctx, addr)
	if err != nil {
		return ReceiverInfo{}, fmt.Errorf("Probe: %w", err)
	}
	c := newRTSPConn(nc)
	defer c.Close()

	req := request{method: "GET", uri: "/info", proto: protoRTSP, headers: []header{{"User-Agent", userAgent}}}
	resp, err := c.do(ctx, req)
	if err != nil {
		return ReceiverInfo{}, fmt.Errorf("Probe: %w", err)
	}
	if err := checkStatus(req, resp); err != nil {
		switch resp.code {
		case 401, 403, 470:
			return ReceiverInfo{}, fmt.Errorf("Probe: %w: %w", ErrInfoRestricted, err)
		}
		return ReceiverInfo{}, fmt.Errorf("Probe: %w", err)
	}
	info, err := decodeInfo(resp.body)
	if err != nil {
		return ReceiverInfo{}, fmt.Errorf("Probe: %w", err)
	}
	return info, nil
}

// decodeInfo decodes an /info plist. Top-level keys win over the embedded
// txtAirPlay record, which fills in what they lack (often psi and fex bits).
func decodeInfo(body []byte) (ReceiverInfo, error) {
	var m map[string]any
	if _, err := plist.Unmarshal(body, &m); err != nil || m == nil {
		return ReceiverInfo{}, fmt.Errorf("decodeInfo: %w", ErrBadInfo)
	}
	var r ReceiverInfo
	txt := make(map[string]string)
	if raw, ok := m["txtAirPlay"].([]byte); ok {
		if rec, err := parseTXTRecord(raw); err == nil {
			for k, v := range rec {
				txt[strings.ToLower(k)] = v
			}
			r, _ = parseTXT(txt)
		}
	}
	if v, ok := plistUint(m["features"]); ok {
		r.Features[0] = v
	}
	if v, ok := plistUint(m["statusFlags"]); ok {
		r.StatusFlags = v
	}
	if v, ok := plistUint(m["acl"]); ok {
		r.ACL = int(v)
	}
	if v, ok := m["pw"].(bool); ok {
		r.PasswordRequired = r.PasswordRequired || v
	}
	str := func(key string) string { s, _ := m[key].(string); return strings.TrimSpace(s) }
	r.DeviceID = cmp.Or(str("deviceID"), str("deviceid"), r.DeviceID)
	r.Model = cmp.Or(str("model"), r.Model)
	r.Name = cmp.Or(str("name"), r.Name)
	r.PairingID = cmp.Or(str("psi"), txt["psi"], str("pi"), txt["pi"], r.DeviceID)
	if r.PairingID == "" {
		return ReceiverInfo{}, fmt.Errorf("decodeInfo: %w", ErrNoReceiverID)
	}
	return r, nil
}

// parseTXTRecord splits DNS TXT wire data (length-prefixed "key=value").
func parseTXTRecord(b []byte) (map[string]string, error) {
	out := make(map[string]string)
	for len(b) > 0 {
		n := int(b[0])
		if len(b) < 1+n {
			return nil, fmt.Errorf("parseTXTRecord: %w", ErrBadInfo)
		}
		kv := string(b[1 : 1+n])
		b = b[1+n:]
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			out[k] = v
		}
	}
	return out, nil
}

// plistUint keeps all 64 bits (number() goes through float64).
func plistUint(v any) (uint64, bool) {
	switch n := v.(type) {
	case uint64:
		return n, true
	case int64:
		return uint64(n), true
	case int:
		return uint64(n), true
	case uint32:
		return uint64(n), true
	case int32:
		return uint64(n), true
	case float64:
		if n >= 0 {
			return uint64(n), true
		}
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}
