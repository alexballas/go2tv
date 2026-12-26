//go:build !(darwin || android)

package gui

// Linux asks through the desktop portal; Windows needs no permission.
func osScreenCaptureDenied() bool { return false }
