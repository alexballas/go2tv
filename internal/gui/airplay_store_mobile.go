//go:build android || ios

package gui

import (
	"github.com/alexballas/refyne/v2"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// newAirPlayCredentialStore keeps pairings in the app-private preferences.
func newAirPlayCredentialStore() airplaycreds.Store {
	a := fyne.CurrentApp()
	if a == nil {
		return nil
	}
	return airplaycreds.NewPrefsStore(a.Preferences(), airplaycreds.DefaultPrefsKey)
}
