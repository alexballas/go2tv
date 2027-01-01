//go:build darwin && !ios

package gui

/*
#cgo LDFLAGS: -framework CoreGraphics
#include <CoreGraphics/CoreGraphics.h>
*/
import "C"

func osScreenCaptureDenied() bool { return !bool(C.CGPreflightScreenCaptureAccess()) }
