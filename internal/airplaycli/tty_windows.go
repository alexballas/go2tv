//go:build windows

package airplaycli

import "os"

// openConsole opens the console input buffer.
func openConsole() (*os.File, error) {
	return os.OpenFile("CONIN$", os.O_RDWR, 0)
}
