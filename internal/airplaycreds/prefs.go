package airplaycreds

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

// DefaultPrefsKey is the preferences key used by NewPrefsStore when key is "".
const DefaultPrefsKey = "AirPlayPairings"

// Preferences is the subset of fyne.Preferences the store needs.
type Preferences interface {
	String(key string) string
	SetString(key, value string)
}

// PrefsStore keeps pairings in app preferences (Android/iOS).
type PrefsStore struct {
	p   Preferences
	key string
	mu  sync.Mutex
}

var _ Store = (*PrefsStore)(nil)

// NewPrefsStore returns a store under key ("" = DefaultPrefsKey).
func NewPrefsStore(p Preferences, key string) *PrefsStore {
	if key == "" {
		key = DefaultPrefsKey
	}
	return &PrefsStore{p: p, key: key}
}

// Lookup implements Store.
func (s *PrefsStore) Lookup(k Key) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := decode([]byte(s.p.String(s.key)))
	if err != nil {
		return Record{}, false, fmt.Errorf("PrefsStore.Lookup: %w", err)
	}
	r, ok := lookup(recs, k)
	return r, ok, nil
}

// List implements Store.
func (s *PrefsStore) List() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := decode([]byte(s.p.String(s.key)))
	if err != nil {
		return nil, fmt.Errorf("PrefsStore.List: %w", err)
	}
	return slices.Clone(recs), nil
}

// Save implements Store. Unlike FileStore, a corrupt value is replaced:
// app-private prefs cannot be repaired by hand, so re-pairing must fix it.
func (s *PrefsStore) Save(r Record) error {
	r, err := prepare(r)
	if err != nil {
		return fmt.Errorf("PrefsStore.Save: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.loadForWrite()
	if err != nil {
		return fmt.Errorf("PrefsStore.Save: %w", err)
	}
	if err := s.store(upsert(recs, r)); err != nil {
		return fmt.Errorf("PrefsStore.Save: %w", err)
	}
	return nil
}

// Forget implements Store. Unknown ids are not an error.
func (s *PrefsStore) Forget(receiverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.loadForWrite()
	if err != nil {
		return fmt.Errorf("PrefsStore.Forget: %w", err)
	}
	recs, changed := remove(recs, receiverID)
	if !changed {
		return nil
	}
	if err := s.store(recs); err != nil {
		return fmt.Errorf("PrefsStore.Forget: %w", err)
	}
	return nil
}

func (s *PrefsStore) loadForWrite() ([]Record, error) {
	recs, err := decode([]byte(s.p.String(s.key)))
	if errors.Is(err, ErrCorrupt) {
		return nil, nil
	}
	return recs, err
}

func (s *PrefsStore) store(recs []Record) error {
	b, err := encode(recs)
	if err != nil {
		return err
	}
	s.p.SetString(s.key, string(b))
	return nil
}
