//go:build !(android || ios)

package gui

import (
	ttwidget "github.com/alexballas/fyne-tooltip/widget"
	"github.com/alexballas/refyne/v2"
)

// hotkeySelect is a Select that keeps window hotkeys working once clicked.
// A clicked Select keeps focus, and Fyne sends keys only to the focused widget.
type hotkeySelect struct {
	ttwidget.Select
	screen *FyneScreen
}

func newHotkeySelect(s *FyneScreen, options []string, changed func(string)) *hotkeySelect {
	sel := &hotkeySelect{screen: s}
	sel.Options = options
	sel.OnChanged = changed
	sel.ExtendBaseWidget(sel)
	return sel
}

// TypedKey keeps Up/Down to open the list; other keys go to the hotkeys.
func (h *hotkeySelect) TypedKey(k *fyne.KeyEvent) {
	switch k.Name {
	case fyne.KeyUp, fyne.KeyDown:
		h.Select.TypedKey(k)
	default:
		if h.screen != nil && h.screen.hotkeys != nil {
			h.screen.hotkeys(k)
		}
	}
}
