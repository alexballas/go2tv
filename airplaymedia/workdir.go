package airplaymedia

import (
	"fmt"

	"go2tv.app/go2tv/v3/internal/workdir"
)

const workDirPrefix = "go2tv-airplay-"

// DefaultWorkRoot is where Prepare writes remuxes and generated files when
// Request.WorkDir is empty: the user cache dir, disk-backed unlike a tmpfs
// /tmp, which a remuxed movie copy would fill. Falls back to os.TempDir().
func DefaultWorkRoot() string {
	return workdir.Root("airplay")
}

// NewWorkDir creates a locked private dir under DefaultWorkRoot for a
// caller that owns several files per item (server mode). release unlocks it
// and removes it with its contents; until then the sweep of other go2tv
// processes leaves it alone, and after a crash it removes it.
func NewWorkDir() (dir string, release func(), err error) {
	dir, release, err = workdir.New(DefaultWorkRoot(), workDirPrefix)
	if err != nil {
		return "", nil, fmt.Errorf("NewWorkDir: %w", err)
	}
	return dir, release, nil
}
