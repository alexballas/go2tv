// Package airplaycreds persists AirPlay pairing credentials so one pairing
// works across the GUI, the Web UI, server mode and the CLI.
package airplaycreds

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

var (
	// ErrCorrupt reports a stored pairing database that cannot be decoded.
	ErrCorrupt = errors.New("airplay pairing store is corrupt")
	// ErrInvalidRecord reports a record without credentials or password, or
	// without identity.
	ErrInvalidRecord = errors.New("airplay pairing record needs credentials or a password, and an id")
)

const (
	storeVersion = 1
	redacted     = "[redacted]"
)

// Record is one paired receiver.
type Record struct {
	// ReceiverID is the id the receiver is looked up by. Apple receivers
	// pair as their TXT psi; shairport-sync pairs as its deviceid and
	// announces an unrelated psi (see pairsAsDevice); Samsung TVs pair as an
	// id they never announce, so theirs is the psi.
	ReceiverID string `json:"receiver_id,omitempty"`
	// DeviceID is the TXT deviceid (MAC-like).
	DeviceID string `json:"device_id,omitempty"`
	// Addr is the host:port last used, a fallback key.
	Addr string `json:"addr,omitempty"`
	Name string `json:"name,omitempty"`
	// Credentials is airplay.Credentials.String(); it holds the private seed.
	Credentials string `json:"credentials,omitempty"`
	// Password is the receiver's AirPlay password, for receivers that
	// require one instead of a pairing (airplay.PairingPassword).
	Password string    `json:"password,omitempty"`
	PairedAt time.Time `json:"paired_at"`
}

// Key returns the lookup key identifying r.
func (r Record) Key() Key {
	return Key{ReceiverID: r.ReceiverID, DeviceID: r.DeviceID, Addr: r.Addr}
}

// LogValue keeps the credentials seed out of logs.
func (r Record) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("receiver_id", r.ReceiverID),
		slog.String("device_id", r.DeviceID),
		slog.String("addr", r.Addr),
		slog.String("name", r.Name),
		slog.String("credentials", redactCreds(r.Credentials)),
		slog.String("password", redactCreds(r.Password)),
		slog.Time("paired_at", r.PairedAt),
	)
}

// String keeps the credentials seed out of fmt output.
func (r Record) String() string {
	return fmt.Sprintf("{ReceiverID:%s DeviceID:%s Addr:%s Name:%q Credentials:%s Password:%s PairedAt:%s}",
		r.ReceiverID, r.DeviceID, r.Addr, r.Name, redactCreds(r.Credentials), redactCreds(r.Password), r.PairedAt.Format(time.RFC3339))
}

// GoString keeps the credentials seed out of %#v output.
func (r Record) GoString() string {
	return "airplaycreds.Record" + r.String()
}

func redactCreds(s string) string {
	if s == "" {
		return ""
	}
	return redacted
}

// Key identifies a receiver; empty fields are ignored.
type Key struct {
	ReceiverID, DeviceID, Addr string
}

// Store persists pairing records.
type Store interface {
	// Lookup finds a record by ReceiverID, then DeviceID, then Addr.
	Lookup(Key) (Record, bool, error)
	// Save replaces any record with the same ReceiverID or DeviceID.
	Save(Record) error
	// Forget removes the records of receiverID.
	Forget(receiverID string) error
	// List returns all records.
	List() ([]Record, error)
}

// document is the persisted form shared by all backends.
type document struct {
	Version  int      `json:"version"`
	Pairings []Record `json:"pairings"`
}

func decode(b []byte) ([]Record, error) {
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil, nil
	}
	var doc document
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("decode: %w: %v", ErrCorrupt, err)
	}
	if doc.Version != storeVersion {
		return nil, fmt.Errorf("decode: %w: unsupported version %d", ErrCorrupt, doc.Version)
	}
	return doc.Pairings, nil
}

func encode(recs []Record) ([]byte, error) {
	if recs == nil {
		recs = []Record{}
	}
	b, err := json.MarshalIndent(document{Version: storeVersion, Pairings: recs}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}
	return append(b, '\n'), nil
}

func validate(r Record) error {
	if (strings.TrimSpace(r.Credentials) == "" && r.Password == "") || (r.ReceiverID == "" && r.DeviceID == "") {
		return ErrInvalidRecord
	}
	return nil
}

func sameID(a, b string) bool {
	return a != "" && b != "" && strings.EqualFold(a, b)
}

func differs(a, b string) bool {
	return a != "" && b != "" && !strings.EqualFold(a, b)
}

// pairsAsDevice reports a receiver whose pairing identity is its deviceid
// (shairport-sync): its ReceiverID says nothing about the psi it announces.
func (r Record) pairsAsDevice() bool {
	return sameID(r.ReceiverID, r.DeviceID)
}

// lookup applies the ReceiverID > DeviceID > Addr precedence. A fallback
// match whose stronger id contradicts k belongs to another receiver (reused
// addr, reset identity) and is skipped; among matches the newest wins. A
// record that pairs as its deviceid matches that deviceid whatever psi k
// has only at its addr: one host may run several receivers sharing the MAC
// (shairport-sync and UxPlay on a Pi, a Mac and shairport-sync).
func lookup(recs []Record, k Key) (Record, bool) {
	match := func(pred func(Record) bool) (Record, bool) {
		var best Record
		found := false
		for _, r := range recs {
			if !pred(r) {
				continue
			}
			if !found || r.PairedAt.After(best.PairedAt) {
				best, found = r, true
			}
		}
		return best, found
	}
	if k.ReceiverID != "" {
		if r, ok := match(func(r Record) bool { return sameID(r.ReceiverID, k.ReceiverID) }); ok {
			return r, true
		}
	}
	if k.DeviceID != "" {
		if r, ok := match(func(r Record) bool {
			if !sameID(r.DeviceID, k.DeviceID) {
				return false
			}
			return !differs(r.ReceiverID, k.ReceiverID) || (r.pairsAsDevice() && k.Addr != "" && r.Addr == k.Addr)
		}); ok {
			return r, true
		}
	}
	if k.Addr != "" {
		if r, ok := match(func(r Record) bool {
			return r.Addr == k.Addr && !differs(r.ReceiverID, k.ReceiverID) && !differs(r.DeviceID, k.DeviceID)
		}); ok {
			return r, true
		}
	}
	return Record{}, false
}

// upsert drops records sharing rec's ReceiverID or DeviceID and appends rec.
func upsert(recs []Record, rec Record) []Record {
	out := slices.DeleteFunc(slices.Clone(recs), func(r Record) bool {
		return sameID(r.ReceiverID, rec.ReceiverID) || sameID(r.DeviceID, rec.DeviceID)
	})
	return append(out, rec)
}

// remove drops records of receiverID; changed is false when none matched.
func remove(recs []Record, receiverID string) (out []Record, changed bool) {
	out = slices.DeleteFunc(slices.Clone(recs), func(r Record) bool {
		return sameID(r.ReceiverID, receiverID)
	})
	return out, len(out) != len(recs)
}

func prepare(r Record) (Record, error) {
	if err := validate(r); err != nil {
		return Record{}, err
	}
	if r.PairedAt.IsZero() {
		r.PairedAt = time.Now()
	}
	r.PairedAt = r.PairedAt.UTC().Round(0)
	return r, nil
}
