package airplay

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Feature bits receivers announce in TXT features/fex and /info.
const (
	FeatureVideoV1          = 0  // AirPlay 1 video (/play)
	FeaturePhoto            = 1  // AirPlay 1 photo
	FeatureAudio            = 9  // audio
	FeatureUnifiedControl   = 38 // AirPlay 2 media control
	FeatureBufferedAudio    = 40
	FeaturePTP              = 41
	FeatureSystemPairing    = 43
	FeatureHKAccessControl  = 46
	FeatureCoreUtilsPairing = 48 // AirPlay 2 pairing and encryption
	FeatureVideoV2          = 49 // URL play queue on a remote control stream
)

// Status flags announced in TXT flags/sf and /info statusFlags.
const (
	FlagPINRequired            = 0x8
	FlagPasswordRequired       = 0x80
	FlagOneTimePairingRequired = 0x200
)

var (
	// ErrBadFeatures reports a missing or malformed features value.
	ErrBadFeatures = errors.New("invalid airplay features")
	// ErrNoReceiverID reports receiver info without psi, pi or deviceid.
	ErrNoReceiverID = errors.New("airplay receiver has no identifier")
)

// Features is the receiver's feature bitmap: bits 0-63, then 64-127 (fex).
type Features [2]uint64

// Has reports whether bit is set.
func (f Features) Has(bit int) bool {
	if bit < 0 || bit >= 128 {
		return false
	}
	return f[bit/64]&(1<<(bit%64)) != 0
}

// ParseFeatures reads a TXT features value, "0xWORD" or "0xLOW,0xHIGH" (leading
// zeros may be dropped, e.g. LG's "0x7F8AD0,0xB8BCF46"), and ORs in fex, the
// same bits as little-endian base64 that also covers bits above 63.
func ParseFeatures(features, fex string) (Features, error) {
	var f Features
	features, fex = strings.TrimSpace(features), strings.TrimSpace(fex)
	if features == "" && fex == "" {
		return f, fmt.Errorf("ParseFeatures: %w", ErrBadFeatures)
	}
	if features != "" {
		words := strings.Split(features, ",")
		switch len(words) {
		case 1:
			w, err := parseHexWord(words[0], 64)
			if err != nil {
				return Features{}, fmt.Errorf("ParseFeatures %q: %w", features, err)
			}
			f[0] = w
		case 2:
			lo, err := parseHexWord(words[0], 32)
			if err != nil {
				return Features{}, fmt.Errorf("ParseFeatures %q: %w", features, err)
			}
			hi, err := parseHexWord(words[1], 32)
			if err != nil {
				return Features{}, fmt.Errorf("ParseFeatures %q: %w", features, err)
			}
			f[0] = hi<<32 | lo
		default:
			return Features{}, fmt.Errorf("ParseFeatures %q: %w", features, ErrBadFeatures)
		}
	}
	if fex != "" {
		raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(fex, "="))
		if err != nil {
			return Features{}, fmt.Errorf("ParseFeatures fex %q: %w: %w", fex, ErrBadFeatures, err)
		}
		for i, b := range raw[:min(len(raw), 16)] {
			f[i/8] |= uint64(b) << (8 * (i % 8))
		}
	}
	return f, nil
}

func parseHexWord(s string, bits int) (uint64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return 0, ErrBadFeatures
	}
	v, err := strconv.ParseUint(s, 16, bits)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrBadFeatures, err)
	}
	return v, nil
}

// Family is how a receiver can be cast to.
type Family int

const (
	FamilyNone Family = iota
	// FamilyV2Video takes URLs on the AirPlay 2 play queue (what Session does).
	FamilyV2Video
	// FamilyLegacyVideo only speaks AirPlay 1 /play.
	FamilyLegacyVideo
	// FamilyV2Audio is an AirPlay 2 speaker (HomePod, AirPort Express 2,
	// third-party speakers): it takes audio streams (what AudioSession does).
	FamilyV2Audio
	// FamilyLegacyAudio is a speaker that only speaks AirPlay 1 (RAOP).
	FamilyLegacyAudio
)

func (f Family) String() string {
	switch f {
	case FamilyV2Video:
		return "airplay2-video"
	case FamilyLegacyVideo:
		return "legacy-video"
	case FamilyV2Audio:
		return "airplay2-audio"
	case FamilyLegacyAudio:
		return "legacy-audio"
	default:
		return "none"
	}
}

// PairingMode is how a sender authenticates to a receiver.
type PairingMode int

const (
	// PairingUnknown means not yet known; resolve it with Probe.
	PairingUnknown PairingMode = iota
	// PairingPIN needs a one-time pair-setup with the PIN the receiver shows.
	PairingPIN
	// PairingTransient may accept a PIN-less one-session pairing.
	PairingTransient
	// PairingPassword needs the receiver's AirPlay password, used as the
	// transient pairing PIN (Auth.Password).
	PairingPassword
	// PairingUnsupported restricts access to the current user or home members.
	PairingUnsupported
)

func (m PairingMode) String() string {
	switch m {
	case PairingPIN:
		return "pin"
	case PairingTransient:
		return "transient"
	case PairingPassword:
		return "password"
	case PairingUnsupported:
		return "unsupported"
	default:
		return "unknown"
	}
}

// ParsePairingMode is the inverse of PairingMode.String; anything else is
// PairingUnknown.
func ParsePairingMode(s string) PairingMode {
	switch s {
	case "pin":
		return PairingPIN
	case "transient":
		return PairingTransient
	case "password":
		return PairingPassword
	case "unsupported":
		return PairingUnsupported
	}
	return PairingUnknown
}

// ReceiverInfo is what a receiver announces about itself, from mDNS TXT or /info.
type ReceiverInfo struct {
	// DeviceID is the MAC style deviceid.
	DeviceID string
	// PairingID is psi (Credentials.ReceiverID on Apple receivers), else pi,
	// else DeviceID.
	PairingID string
	Model     string
	// Name is only set by Probe (/info); mDNS carries it in the instance name.
	Name        string
	Features    Features
	StatusFlags uint64
	// ACL is the access control level (0 anyone, 1 current user, 2 home).
	ACL int
	// AccessControlType is TXT act (2 means home members only).
	AccessControlType int
	PasswordRequired  bool
}

// Family classifies the receiver. Macs are not excluded: their play queue works.
func (r ReceiverInfo) Family() Family {
	f := r.Features
	airplay2 := f.Has(FeatureUnifiedControl) || f.Has(FeatureCoreUtilsPairing)
	video := f.Has(FeatureVideoV1) || f.Has(FeatureVideoV2)
	speaker := audioOnlyModel(r.Model) || (f.Has(FeatureAudio) && !video)
	switch {
	case speaker && airplay2:
		return FamilyV2Audio
	case speaker:
		return FamilyLegacyAudio
	case airplay2 && video:
		return FamilyV2Video
	case f.Has(FeatureVideoV1):
		return FamilyLegacyVideo
	default:
		return FamilyNone
	}
}

// audioOnlyModel reports Apple speakers that set the video feature bit for
// compatibility but have no screen (HomePod, AirPort Express).
func audioOnlyModel(model string) bool {
	return strings.HasPrefix(model, "AudioAccessory") || strings.HasPrefix(model, "AirPort")
}

// appleModels prefix the model names Apple receivers announce.
var appleModels = []string{"AppleTV", "AudioAccessory", "HomeAccessory", "AirPort", "Mac", "iMac", "iPad", "iPhone"}

// PrefersPTP reports a speaker to time with PTP from the start: a non-Apple
// receiver that announces PTP (shairport-sync, Sonos) refuses NTP or never
// asks for it. Apple receivers keep NTP, which needs no PTP ports.
func (r ReceiverInfo) PrefersPTP() bool {
	return r.Features.Has(FeaturePTP) && r.Model != "" && !appleModel(r.Model)
}

// appleModel reports an Apple receiver. Only Apple receivers hold a session
// SETUP behind an accept prompt; others refuse one they cannot serve.
func appleModel(model string) bool {
	return slices.ContainsFunc(appleModels, func(p string) bool { return strings.HasPrefix(model, p) })
}

// PairingMode says how to authenticate when no stored credentials exist.
func (r ReceiverInfo) PairingMode() PairingMode {
	switch {
	case r.PasswordRequired || r.StatusFlags&FlagPasswordRequired != 0:
		return PairingPassword
	case r.ACL == 1 || r.AccessControlType == 2:
		return PairingUnsupported
	case r.StatusFlags&FlagPINRequired != 0:
		return PairingPIN
	case r.StatusFlags&FlagOneTimePairingRequired != 0 && !audioOnlyModel(r.Model):
		// Apple speakers have no screen for a PIN: HomePods flag a one-time
		// pairing yet take transient pairing (as pyatv streams to them).
		return PairingPIN
	case r.Features.Has(FeatureSystemPairing) || r.Features.Has(FeatureCoreUtilsPairing):
		return PairingTransient
	default:
		return PairingPIN
	}
}

// ParseTXT reads an _airplay._tcp (or _raop._tcp) TXT record. Keys are matched
// case-insensitively; values must already be DNS-unescaped.
func ParseTXT(txt map[string]string) (ReceiverInfo, error) {
	r, err := parseTXT(txt)
	if err != nil {
		return ReceiverInfo{}, fmt.Errorf("ParseTXT: %w", err)
	}
	if r.PairingID == "" {
		return ReceiverInfo{}, fmt.Errorf("ParseTXT: %w", ErrNoReceiverID)
	}
	return r, nil
}

// parseTXT fills what txt has; only bad features are an error.
func parseTXT(txt map[string]string) (ReceiverInfo, error) {
	kv := make(map[string]string, len(txt))
	for k, v := range txt {
		kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	var r ReceiverInfo
	feat := cmp.Or(kv["features"], kv["ft"])
	f, err := ParseFeatures(feat, kv["fex"])
	if err != nil && kv["fex"] != "" {
		// A bad fex only loses bits above the words; keep the receiver.
		f, err = ParseFeatures(feat, "")
	}
	if err != nil {
		return ReceiverInfo{}, err
	}
	r.Features = f

	r.StatusFlags, _ = strconv.ParseUint(cmp.Or(kv["flags"], kv["sf"]), 0, 64)
	r.ACL, _ = strconv.Atoi(kv["acl"])
	r.AccessControlType, _ = strconv.Atoi(kv["act"])
	switch strings.ToLower(kv["pw"]) {
	case "true", "1", "yes":
		r.PasswordRequired = true
	}
	r.DeviceID, r.Model = kv["deviceid"], kv["model"]
	r.PairingID = cmp.Or(kv["psi"], kv["pi"], r.DeviceID)
	return r, nil
}
