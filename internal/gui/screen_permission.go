//go:build !(android || ios)

package gui

import "github.com/alexballas/refyne/v2/lang"

// screenCaptureDenied reports a missing OS permission; a test seam.
var screenCaptureDenied = osScreenCaptureDenied

// screencastStartError explains a capture that failed to start for lack of
// the macOS screen recording permission, which the capture error doesn't name.
func screencastStartError(err error) error {
	if err == nil || !screenCaptureDenied() {
		return err
	}
	return withUserMessage(lang.L("Go2TV is not allowed to record the screen. Allow it in System Settings → Privacy & Security → Screen & System Audio Recording, then restart Go2TV."), err)
}
