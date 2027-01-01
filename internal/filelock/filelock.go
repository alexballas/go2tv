// Package filelock takes exclusive advisory locks on open files, shared by
// go2tv processes. The OS drops a lock when its file is closed or the
// process dies.
package filelock

import "errors"

// ErrLocked reports a lock another open file holds (TryLock).
var ErrLocked = errors.New("file is locked")
