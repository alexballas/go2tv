package airplaymedia

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	workDirPrefix = "go2tv-airplay-"
	// workLockName is held by the owning process while the dir is in use.
	workLockName = ".lock"
	// staleWorkDirAge spares dirs another process created but has not
	// locked yet.
	staleWorkDirAge = time.Minute
)

// errWorkDirBusy reports a work dir another live owner holds.
var errWorkDirBusy = errors.New("work dir in use")

// sweptRoots remembers the roots swept by this process.
var sweptRoots sync.Map

// DefaultWorkRoot is where Prepare writes remuxes and generated files when
// Request.WorkDir is empty: the user cache dir, disk-backed unlike a tmpfs
// /tmp, which a remuxed movie copy would fill. Falls back to os.TempDir().
func DefaultWorkRoot() string {
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		return os.TempDir()
	}
	return filepath.Join(cache, "go2tv", "airplay")
}

// NewWorkDir creates a locked private dir under DefaultWorkRoot for a
// caller that owns several files per item (server mode). release unlocks it
// and removes it with its contents; until then the sweep of other go2tv
// processes leaves it alone, and after a crash it removes it.
func NewWorkDir() (dir string, release func(), err error) {
	dir, lock, err := newWorkDir(DefaultWorkRoot())
	if err != nil {
		return "", nil, fmt.Errorf("NewWorkDir: %w", err)
	}
	var once sync.Once
	return dir, func() {
		once.Do(func() {
			// Unlock first: Windows cannot remove an open file.
			_ = lock.Close()
			_ = os.RemoveAll(dir)
		})
	}, nil
}

// newWorkDir creates a locked per-item dir under root; closing the returned
// file releases it. The first call per root removes dirs left by crashed or
// killed processes.
func newWorkDir(root string) (string, *os.File, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, err
	}
	if _, swept := sweptRoots.LoadOrStore(root, true); !swept {
		sweepWorkDirs(root, time.Now())
	}
	dir, err := os.MkdirTemp(root, workDirPrefix+"*")
	if err != nil {
		return "", nil, err
	}
	lock, err := lockWorkDir(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, lock, nil
}

// sweepWorkDirs removes item dirs under root that no live process holds.
// Dirs younger than staleWorkDirAge may still be getting their lock.
func sweepWorkDirs(root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, workDirPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < staleWorkDirAge {
			continue
		}
		dir := filepath.Join(root, name)
		lock, err := lockWorkDir(dir)
		if err != nil {
			continue
		}
		// Unlock first: Windows cannot remove an open file.
		_ = lock.Close()
		_ = os.RemoveAll(dir)
	}
}

// lockWorkDir takes the exclusive lock of dir without blocking.
func lockWorkDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, workLockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
