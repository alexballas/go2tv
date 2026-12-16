package airplaycreds

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"go2tv.app/go2tv/v2/internal/filelock"
)

const fileName = "airplay-pairings.json"

// DefaultPath is os.UserConfigDir()/go2tv/airplay-pairings.json.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("DefaultPath: %w", err)
	}
	return filepath.Join(dir, "go2tv", fileName), nil
}

// FileStore is a JSON file shared between go2tv processes. Each call
// reloads the file when it changed on disk.
type FileStore struct {
	path string

	mu   sync.Mutex
	recs []Record
	info fs.FileInfo // stat of the loaded file; nil when absent
	err  error       // decode error of the loaded file
}

var _ Store = (*FileStore)(nil)

// NewFileStore returns a store backed by path. Nothing is read until used.
func NewFileStore(path string) *FileStore {
	return &FileStore{path: path}
}

// Path returns the backing file path.
func (s *FileStore) Path() string { return s.path }

// Lookup implements Store.
func (s *FileStore) Lookup(k Key) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return Record{}, false, fmt.Errorf("FileStore.Lookup: %w", err)
	}
	r, ok := lookup(s.recs, k)
	return r, ok, nil
}

// List implements Store.
func (s *FileStore) List() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, fmt.Errorf("FileStore.List: %w", err)
	}
	return slices.Clone(s.recs), nil
}

// Save implements Store. A corrupt file is left untouched and reported.
func (s *FileStore) Save(r Record) error {
	r, err := prepare(r)
	if err != nil {
		return fmt.Errorf("FileStore.Save: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.update(func(recs []Record) ([]Record, bool) {
		return upsert(recs, r), true
	})
	if err != nil {
		return fmt.Errorf("FileStore.Save: %w", err)
	}
	return nil
}

// Forget implements Store. Unknown ids are not an error.
func (s *FileStore) Forget(receiverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.update(func(recs []Record) ([]Record, bool) {
		return remove(recs, receiverID)
	})
	if err != nil {
		return fmt.Errorf("FileStore.Forget: %w", err)
	}
	return nil
}

// update is a read-modify-write under a lock on a sidecar file, so a change
// from another go2tv process (GUI, Web UI server, CLI) sharing the file is
// not lost. modify reports whether it changed recs. Callers hold s.mu.
func (s *FileStore) update(modify func(recs []Record) ([]Record, bool)) (err error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	// The lock file stays: removing it would let two processes lock
	// different inodes.
	lf, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}
	defer lf.Close()
	if err := filelock.Lock(lf); err != nil {
		return fmt.Errorf("update: lock: %w", err)
	}
	defer func() {
		if uerr := filelock.Unlock(lf); uerr != nil && err == nil {
			err = fmt.Errorf("update: unlock: %w", uerr)
		}
	}()

	// Reread whatever the stat cache says: mtime granularity and inode reuse
	// can hide another process's rename.
	s.info = nil
	if err := s.load(); err != nil {
		return err
	}
	recs, changed := modify(s.recs)
	if !changed {
		return nil
	}
	return s.write(recs)
}

// load refreshes the cache when the file was replaced, resized or touched.
func (s *FileStore) load() error {
	info, err := os.Stat(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.recs, s.info, s.err = nil, nil, nil
		return nil
	case err != nil:
		return fmt.Errorf("load: %w", err)
	case s.info != nil && unchanged(s.info, info):
		return s.err
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	recs, err := decode(b)
	s.recs, s.info, s.err = recs, info, err
	if err != nil {
		s.recs = nil
	}
	return err
}

func unchanged(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// write atomically replaces the file: temp file, fsync, rename.
func (s *FileStore) write(recs []Record) error {
	b, err := encode(recs)
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+fileName+"-*.tmp")
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	if err := writeSync(tmp, b); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	syncDir(dir)

	info, err := os.Stat(s.path)
	if err != nil {
		// Written; force a reload next call.
		s.info = nil
		return nil
	}
	s.recs, s.info, s.err = recs, info, nil
	return nil
}

func writeSync(f *os.File, b []byte) error {
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return err
		}
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir persists the rename; best effort (unsupported on windows).
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
