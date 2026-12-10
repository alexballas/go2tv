//go:build !windows

package airplaymedia

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes an flock. It belongs to the open file description, so a
// second open in this process conflicts too; the kernel drops it on exit.
func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errWorkDirBusy
	}
	if err != nil {
		return fmt.Errorf("lockFile: %w", err)
	}
	return nil
}
