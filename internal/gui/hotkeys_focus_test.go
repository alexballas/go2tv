//go:build !(android || ios)

package gui

import (
	"testing"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
)

// Clicked device lists and selects keep focus; window hotkeys must still fire.
func TestFocusedWidgetsForwardHotkeys(t *testing.T) {
	app := test.NewApp()
	defer app.Quit()

	newList := func(s *FyneScreen) (fyne.Focusable, func() bool) {
		dd := []devType{{name: "TV", addr: "a"}, {name: "Speaker", addr: "b"}}
		l := newDeviceList(s, &dd)
		l.onHotkey = s.hotkeys
		selected := false
		l.OnSelected = func(widget.ListItemID) { selected = true }
		return l, func() bool { return selected }
	}
	newSelect := func(s *FyneScreen) (fyne.Focusable, func() bool) {
		sel := newHotkeySelect(s, []string{"Local File", "URL"}, nil)
		sel.SetSelectedIndex(0)
		w := app.NewWindow("select")
		t.Cleanup(w.Close)
		w.SetContent(sel)
		return sel, func() bool { return w.Canvas().Overlays().Top() != nil }
	}

	tt := []struct {
		name    string
		widget  func(*FyneScreen) (fyne.Focusable, func() bool)
		key     fyne.KeyName
		hotkey  bool
		reacted bool // list selected / select popup opened
	}{
		{"list space plays", newList, fyne.KeySpace, true, false},
		{"list return selects", newList, fyne.KeyReturn, false, true},
		{"select space plays", newSelect, fyne.KeySpace, true, false},
		{"select right seeks", newSelect, fyne.KeyRight, true, false},
		{"select down opens", newSelect, fyne.KeyDown, false, true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var got []fyne.KeyName
			s := &FyneScreen{}
			s.hotkeys = func(k *fyne.KeyEvent) { got = append(got, k.Name) }
			w, reacted := tc.widget(s)
			w.TypedKey(&fyne.KeyEvent{Name: tc.key})
			if forwarded := len(got) == 1; forwarded != tc.hotkey {
				t.Fatalf("hotkey forwarded=%v, want %v", forwarded, tc.hotkey)
			}
			if reacted() != tc.reacted {
				t.Fatalf("widget reacted=%v, want %v", reacted(), tc.reacted)
			}
		})
	}
}
