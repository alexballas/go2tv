//go:build !android && !ios

package gui

import (
	"testing"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/widget"
)

func TestHotkeysSuspend(t *testing.T) {
	t.Run("nil_screen_no_panic", func(t *testing.T) {
		resume := suspendHotkeys(nil)
		resume()
	})

	t.Run("single_suspend", func(t *testing.T) {
		s := &FyneScreen{Hotkeys: true}

		if s.hotkeysSuspended() {
			t.Fatalf("expected not suspended")
		}

		resume := suspendHotkeys(s)
		if !s.hotkeysSuspended() {
			t.Fatalf("expected suspended")
		}

		resume()
		if s.hotkeysSuspended() {
			t.Fatalf("expected not suspended after resume")
		}
	})

	t.Run("nested_suspend", func(t *testing.T) {
		s := &FyneScreen{Hotkeys: true}

		resume1 := suspendHotkeys(s)
		resume2 := suspendHotkeys(s)

		if !s.hotkeysSuspended() {
			t.Fatalf("expected suspended")
		}

		resume1()
		if !s.hotkeysSuspended() {
			t.Fatalf("expected still suspended after one resume")
		}

		resume2()
		if s.hotkeysSuspended() {
			t.Fatalf("expected not suspended after both resumes")
		}
	})

	t.Run("resume_more_than_once", func(t *testing.T) {
		s := &FyneScreen{Hotkeys: true}
		resume := suspendHotkeys(s)

		resume()
		resume()

		if s.hotkeysSuspended() {
			t.Fatalf("expected not suspended")
		}
	})
}

func TestDeviceListForwardsHotkeys(t *testing.T) {
	dd := []devType{{name: "TV", addr: "a"}, {name: "Speaker", addr: "b"}}
	list := newDeviceList(&FyneScreen{}, &dd)
	var got []fyne.KeyName
	list.onHotkey = func(k *fyne.KeyEvent) { got = append(got, k.Name) }
	selected := -1
	list.OnSelected = func(id widget.ListItemID) { selected = id }

	tt := []struct {
		key     fyne.KeyName
		hotkey  bool
		wantSel int
	}{
		{fyne.KeySpace, true, -1},
		{fyne.KeyP, true, -1},
		{fyne.KeyRight, true, -1},
		{fyne.KeyDown, false, -1},
		{fyne.KeyReturn, false, 1},
	}
	for _, tc := range tt {
		t.Run(string(tc.key), func(t *testing.T) {
			got = nil
			list.TypedKey(&fyne.KeyEvent{Name: tc.key})
			if forwarded := len(got) == 1; forwarded != tc.hotkey {
				t.Fatalf("key %s forwarded=%v, want %v", tc.key, forwarded, tc.hotkey)
			}
			if selected != tc.wantSel {
				t.Fatalf("key %s selected=%d, want %d", tc.key, selected, tc.wantSel)
			}
		})
	}
}
