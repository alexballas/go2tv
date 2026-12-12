package airplay

import (
	"errors"
	"maps"
	"testing"
)

// iMacTXT is the _airplay._tcp TXT of the macOS 26 receiver go2tv was verified on.
var iMacTXT = map[string]string{
	"acl":      "0",
	"at":       "4",
	"deviceid": "B2:CB:83:CE:75:BB",
	"features": "0x4A7FCFD5,0x38174FCE",
	"fex":      "1c9/Ss5PFzg2IQxA",
	"flags":    "0x4",
	"model":    "iMac19,1",
	"pi":       "03c5a1c4-6a5e-4e0b-9b8e-1d0f5c0c3c2a",
	"psi":      "B1CB83CE-75BB-4E87-873C-757630995176",
	"srcvers":  "960.13.25",
}

func withTXT(base map[string]string, kv ...string) map[string]string {
	out := maps.Clone(base)
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			delete(out, kv[i])
			continue
		}
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestParseTXT(t *testing.T) {
	tt := []struct {
		name      string
		txt       map[string]string
		family    Family
		mode      PairingMode
		pairingID string
		bits      []int
		err       error
	}{
		{
			name: "live iMac", txt: iMacTXT, family: FamilyV2Video, mode: PairingTransient,
			pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
			bits:      []int{FeatureVideoV1, FeatureVideoV2, FeatureUnifiedControl, FeatureCoreUtilsPairing, 94},
		},
		{
			// Macs play the queue fine; pyatv/castor wrongly exclude them.
			name: "Apple Silicon Mac not excluded", txt: withTXT(iMacTXT, "model", "Mac14,3"),
			family: FamilyV2Video, mode: PairingTransient, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			// HomePods set the video bit but have no screen.
			name: "HomePod is an AirPlay 2 speaker", txt: withTXT(iMacTXT, "model", "AudioAccessory5,1"),
			family: FamilyV2Audio, mode: PairingTransient, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			// No screen for a PIN: the one-time pairing flag must not ask for one.
			name:   "HomePod one-time pairing flag stays transient",
			txt:    map[string]string{"features": "0x4A7FDFD5,0xBC157FDE", "flags": "0x18644", "model": "AudioAccessory5,1", "psi": "0A1B2C3D"},
			family: FamilyV2Audio, mode: PairingTransient, pairingID: "0A1B2C3D",
		},
		{
			// Third-party speakers may show a PIN (app, display): keep asking.
			name:   "third-party speaker one-time pairing flag needs PIN",
			txt:    map[string]string{"features": "0x405F4A00,0x1C340", "flags": "0x204", "deviceid": "11:22:33:44:55:66"},
			family: FamilyV2Audio, mode: PairingPIN, pairingID: "11:22:33:44:55:66",
		},
		{
			name:   "HomePod PIN flag needs PIN",
			txt:    map[string]string{"features": "0x4A7FDFD5,0xBC157FDE", "flags": "0x1864C", "model": "AudioAccessory5,1", "psi": "0A1B2C3D"},
			family: FamilyV2Audio, mode: PairingPIN, pairingID: "0A1B2C3D",
		},
		{
			name:   "AirPort Express without AirPlay 2",
			txt:    map[string]string{"features": "0x77", "model": "AirPort4,107", "deviceid": "11:22:33:44:55:66"},
			family: FamilyLegacyAudio, mode: PairingPIN, pairingID: "11:22:33:44:55:66",
		},
		{
			name:   "LG short low word",
			txt:    map[string]string{"features": "0x7F8AD0,0xB8BCF46", "deviceid": "AA:BB:CC:DD:EE:FF", "pi": "lg-pi"},
			family: FamilyV2Video, mode: PairingTransient, pairingID: "lg-pi",
			bits: []int{FeatureAudio, FeatureVideoV2, FeatureCoreUtilsPairing},
		},
		{
			name:   "shairport-sync speaker",
			txt:    map[string]string{"features": "0x405F4A00,0x1C340", "flags": "0x4", "deviceid": "11:22:33:44:55:66"},
			family: FamilyV2Audio, mode: PairingTransient, pairingID: "11:22:33:44:55:66",
		},
		{
			name:   "AirPlay 1 only receiver",
			txt:    map[string]string{"features": "0x5A7FFFF7,0x1E", "deviceid": "11:22:33:44:55:66"},
			family: FamilyLegacyVideo, mode: PairingPIN, pairingID: "11:22:33:44:55:66",
		},
		{
			name: "password", txt: withTXT(iMacTXT, "pw", "true"),
			family: FamilyV2Video, mode: PairingPassword, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "password status flag", txt: withTXT(iMacTXT, "flags", "0x84"),
			family: FamilyV2Video, mode: PairingPassword, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "one-time pairing flag needs PIN", txt: withTXT(iMacTXT, "flags", "0x204"),
			family: FamilyV2Video, mode: PairingPIN, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "PIN flag", txt: withTXT(iMacTXT, "flags", "0x8"),
			family: FamilyV2Video, mode: PairingPIN, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "current user only", txt: withTXT(iMacTXT, "acl", "1"),
			family: FamilyV2Video, mode: PairingUnsupported, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "home members only", txt: withTXT(iMacTXT, "act", "2"),
			family: FamilyV2Video, mode: PairingUnsupported, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{
			name: "pi when no psi", txt: withTXT(iMacTXT, "psi", ""),
			family: FamilyV2Video, mode: PairingTransient, pairingID: "03c5a1c4-6a5e-4e0b-9b8e-1d0f5c0c3c2a",
		},
		{
			name:   "raop ft and sf keys, mixed case",
			txt:    map[string]string{"FT": "0x4A7FCFD5,0x38174FCE", "SF": "0x8", "DeviceID": "B2:CB:83:CE:75:BB"},
			family: FamilyV2Video, mode: PairingPIN, pairingID: "B2:CB:83:CE:75:BB",
		},
		{
			name: "bad fex keeps the words", txt: withTXT(iMacTXT, "fex", "!!"),
			family: FamilyV2Video, mode: PairingTransient, pairingID: "B1CB83CE-75BB-4E87-873C-757630995176",
		},
		{name: "no identifier", txt: withTXT(iMacTXT, "psi", "", "pi", "", "deviceid", ""), err: ErrNoReceiverID},
		{name: "garbage features", txt: withTXT(iMacTXT, "features", "zz", "fex", ""), err: ErrBadFeatures},
		{name: "no features", txt: withTXT(iMacTXT, "features", "", "fex", ""), err: ErrBadFeatures},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			info, err := ParseTXT(tc.txt)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("ParseTXT err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTXT: %v", err)
			}
			if got := info.Family(); got != tc.family {
				t.Fatalf("Family = %v, want %v", got, tc.family)
			}
			if got := info.PairingMode(); got != tc.mode {
				t.Fatalf("PairingMode = %v, want %v", got, tc.mode)
			}
			if info.PairingID != tc.pairingID {
				t.Fatalf("PairingID = %q, want %q", info.PairingID, tc.pairingID)
			}
			for _, b := range tc.bits {
				if !info.Features.Has(b) {
					t.Fatalf("bit %d not set in %x", b, info.Features)
				}
			}
		})
	}
}

func TestParseFeatures(t *testing.T) {
	tt := []struct {
		name, features, fex string
		want                Features
	}{
		{"two words", "0x4A7FCFD5,0x38174FCE", "", Features{0x38174FCE4A7FCFD5, 0}},
		{"dropped leading zeros", "0x7F8AD0,0xB8BCF46", "", Features{0x0B8BCF46007F8AD0, 0}},
		{"one 64-bit word", "0x1C340405F4A00", "", Features{0x1C340405F4A00, 0}},
		{"fex adds bits above 63", "0x4A7FCFD5,0x38174FCE", "1c9/Ss5PFzg2IQxA", Features{0x38174FCE4A7FCFD5, 0x400C2136}},
		{"fex only", "", "1c9/Ss5PFzg2IQxA", Features{0x38174FCE4A7FCFD5, 0x400C2136}},
		{"padded fex", "0x1", "AAAAAAAAAAAC==", Features{1, 0x2}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseFeatures(tc.features, tc.fex)
			if err != nil {
				t.Fatalf("ParseFeatures: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ParseFeatures = %#x, want %#x", got, tc.want)
			}
		})
	}
}
