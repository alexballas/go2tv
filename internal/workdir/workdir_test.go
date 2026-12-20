package workdir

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
				held, err := lock(dir)
				if err != nil {
					t.Fatalf("lock: %v", err)
				}
				t.Cleanup(func() { _ = held.Close() })
			}
			if err := os.Chtimes(dir, tc.modTime, tc.modTime); err != nil {
				t.Fatal(err)
			}
			sweep(root, "go2tv-airplay-", now)
			_, err := os.Stat(dir)
			if kept := err == nil; kept != tc.wantKeep {
				t.Fatalf("kept = %v (%v), want %v", kept, err, tc.wantKeep)
			}
		})
	}
}
