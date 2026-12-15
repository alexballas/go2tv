//go:build !windows

package airplaycli

import "os"

// openConsole opens the controlling terminal.
func openConsole() (*os.File, error) {
	return os.Open("/dev/tty")
}
