// Package workdir creates per-item scratch directories for encoder output
// (AirPlay remuxes, HLS segments) that survive neither a clean exit nor a
// crash: the owner holds a lock file, and the next process sweeps
// directories nobody holds.
package workdir

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/internal/filelock"
)

const (
	// lockName is held by the owning process while the dir is in use.
	lockName = ".lock"
	// staleAge spares dirs another process created but has not locked yet.
	staleAge = time.Minute
)

// swept remembers the root and prefix pairs swept by this process.
var swept sync.Map

// Root is the directory for name under the user cache dir, disk-backed
// unlike a tmpfs /tmp, which encoder output would fill. Falls back to
// os.TempDir().
func Root(name string) string {
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		return os.TempDir()
	}
	return filepath.Join(cache, "go2tv", name)
}

// New creates a locked dir named prefix* under root. remove unlocks it and
// deletes it with its contents; until then the sweep of other go2tv
// processes leaves it alone. The first call per root and prefix removes dirs
// left by crashed or killed processes.
func New(root, prefix string) (dir string, remove func(), err error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, err
	}
	if _, done := swept.LoadOrStore(root+"\x00"+prefix, true); !done {
		sweep(root, prefix, time.Now())
	}
	dir, err = os.MkdirTemp(root, prefix+"*")
	if err != nil {
		return "", nil, err
	}
	held, err := lock(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, sync.OnceFunc(func() {
		// Unlock first: Windows cannot remove an open file.
		_ = held.Close()
		_ = os.RemoveAll(dir)
	}), nil
}

// sweep removes prefix* dirs under root that no live process holds. Dirs
// younger than staleAge may still be getting their lock.
func sweep(root, prefix string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < staleAge {
			continue
		}
		dir := filepath.Join(root, name)
		held, err := lock(dir)
		if err != nil {
			continue
		}
		// Unlock first: Windows cannot remove an open file.
		_ = held.Close()
		_ = os.RemoveAll(dir)
	}
}

// lock takes the exclusive lock of dir without blocking.
func lock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
