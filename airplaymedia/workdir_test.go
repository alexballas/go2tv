package airplaymedia

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A crashed process leaves its remux behind; live dirs of a concurrent
// go2tv (GUI beside server mode, two CLI casts) must survive the sweep.
func TestSweepWorkDirs(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	tt := []struct {
		name     string
		dir      string
		modTime  time.Time
		live     bool
		wantKeep bool
	}{
		{name: "orphan of a dead process is removed", dir: "go2tv-airplay-111", modTime: old},
		{name: "dir held by a live owner is kept", dir: "go2tv-airplay-222", modTime: old, live: true, wantKeep: true},
		{name: "dir not yet locked by its creator is kept", dir: "go2tv-airplay-333", modTime: now, wantKeep: true},
		{name: "foreign dir is kept", dir: "other-555", modTime: old, wantKeep: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, tc.dir)
			if err := os.MkdirAll(filepath.Join(dir, "hls"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "hls", "seg_00000.m4s"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.live {
				lock, err := lockWorkDir(dir)
				if err != nil {
					t.Fatalf("lockWorkDir: %v", err)
				}
				t.Cleanup(func() { _ = lock.Close() })
			}
			if err := os.Chtimes(dir, tc.modTime, tc.modTime); err != nil {
				t.Fatal(err)
			}
			sweepWorkDirs(root, now)
			_, err := os.Stat(dir)
			if kept := err == nil; kept != tc.wantKeep {
				t.Fatalf("kept = %v (%v), want %v", kept, err, tc.wantKeep)
			}
		})
	}
}

// The default root must not be tmpfs /tmp, which a movie copy fills.
func TestPrepareDefaultWorkRootIsUserCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache)
	t.Setenv("LocalAppData", cache)
	e := fakeEnv{have: true, streams: h264AAC("matroska")}
	e.install(t)
	p, err := Prepare(t.Context(), Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	defer p.Cleanup()
	root := DefaultWorkRoot()
	if rel, err := filepath.Rel(root, e.job.Dir()); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("job dir %s outside %s", e.job.Dir(), root)
	}
	if rel, err := filepath.Rel(cache, root); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("DefaultWorkRoot() = %s, want inside the user cache %s", root, cache)
	}
}
