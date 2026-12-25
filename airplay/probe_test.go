package airplay

import (
	"context"
	"errors"
	"testing"
	"time"
)

// txtRecord encodes DNS TXT wire data, as /info's txtAirPlay carries it.
func txtRecord(kv ...string) []byte {
	var out []byte
	for _, s := range kv {
		out = append(out, byte(len(s)))
		out = append(out, s...)
	}
	return out
}

func TestProbe(t *testing.T) {
	const psi = "B1CB83CE-75BB-4E87-873C-757630995176"
	tt := []struct {
		name      string
		reply     func(t *testing.T) pairReply
		family    Family
		mode      PairingMode
		pairingID string
		deviceID  string
		highBit   bool
		err       error
	}{
		{
			name: "macOS info",
			reply: func(t *testing.T) pairReply {
				return pairReply{code: 200, body: bplist(t, map[string]any{
					"features": uint64(0x38174FCE4A7FCFD5), "statusFlags": 4, "deviceID": "B2:CB:83:CE:75:BB",
					"psi": psi, "pi": "03c5a1c4", "model": "iMac19,1", "name": "iMac",
				})}
			},
			family: FamilyV2Video, mode: PairingTransient, pairingID: psi, deviceID: "B2:CB:83:CE:75:BB",
		},
		{
			// Credentials are stored by psi, so it must be found even when only the TXT copy has it.
			name: "psi and fex only in txtAirPlay",
			reply: func(t *testing.T) pairReply {
				return pairReply{code: 200, body: bplist(t, map[string]any{
					"features": uint64(0x38174FCE4A7FCFD5), "statusFlags": 0x8, "deviceID": "B2:CB:83:CE:75:BB",
					"txtAirPlay": txtRecord("deviceid=B2:CB:83:CE:75:BB", "features=0x4A7FCFD5,0x38174FCE",
						"fex=1c9/Ss5PFzg2IQxA", "psi="+psi, "flags=0x4"),
				})}
			},
			family: FamilyV2Video, mode: PairingPIN, pairingID: psi, deviceID: "B2:CB:83:CE:75:BB", highBit: true,
		},
		{
			name:  "hidden until paired",
			reply: func(*testing.T) pairReply { return pairReply{code: 403} },
			err:   ErrInfoRestricted,
		},
		{
			name:  "not a plist",
			reply: func(*testing.T) pairReply { return pairReply{code: 200, body: []byte("<html>")} },
			err:   ErrBadInfo,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.reply(t)
			addr, peer := listenPairPeer(t, func(*message) pairReply { return reply })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			info, err := Probe(ctx, addr)
			if got := peer.paths(); len(got) != 1 || got[0] != "GET /info" {
				t.Fatalf("requests = %v, want GET /info", got)
			}
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("Probe err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if info.Family() != tc.family || info.PairingMode() != tc.mode {
				t.Fatalf("Probe = %v/%v, want %v/%v", info.Family(), info.PairingMode(), tc.family, tc.mode)
			}
			if info.PairingID != tc.pairingID || info.DeviceID != tc.deviceID {
				t.Fatalf("Probe ids = %q/%q, want %q/%q", info.PairingID, info.DeviceID, tc.pairingID, tc.deviceID)
			}
			if info.Features.Has(94) != tc.highBit {
				t.Fatalf("fex bit 94 = %t, want %t", info.Features.Has(94), tc.highBit)
			}
		})
	}
}
