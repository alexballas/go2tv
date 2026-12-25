//go:build !(android || ios)

package gui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// macOS fails the capture without naming the missing permission: the dialog
// must say how to grant it, and must not blame it for other failures.
func TestScreencastStartErrorNamesMissingPermission(t *testing.T) {
	t.Cleanup(func() { screenCaptureDenied = osScreenCaptureDenied })
	for _, denied := range []bool{true, false} {
		t.Run(fmt.Sprintf("denied=%t", denied), func(t *testing.T) {
			screenCaptureDenied = func() bool { return denied }
			cause := errors.New("failed to initialize Mac ScreenCaptureKit session")
			err := fmt.Errorf("start screencast: %w", screencastStartError(cause))
			if got := strings.Contains(userErrorMessage(err), "System Settings"); got != denied {
				t.Fatalf("dialog = %q, names permission = %t, want %t", userErrorMessage(err), got, denied)
			}
			if !errors.Is(err, cause) {
				t.Fatal("cause lost from the diagnostics log")
			}
		})
	}
}
