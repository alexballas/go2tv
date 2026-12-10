//go:build !(android || ios)

package gui

import (
	"github.com/alexballas/refyne/v2"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// newAirPlayCredentialStore shares pairings with the CLI, server mode and the
// Web UI child through the config-dir file; app prefs only when that fails.
func newAirPlayCredentialStore() airplaycreds.Store {
	if path, err := airplaycreds.DefaultPath(); err == nil {
		return airplaycreds.NewFileStore(path)
	}
	if a := fyne.CurrentApp(); a != nil {
		return airplaycreds.NewPrefsStore(a.Preferences(), airplaycreds.DefaultPrefsKey)
	}
	return nil
}
