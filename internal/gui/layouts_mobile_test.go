//go:build android || ios

package gui

import (
	"testing"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
)

// newTestTimeline builds the player bar's timeline under the app theme.
func newTestTimeline(t *testing.T) (*widget.Slider, fyne.CanvasObject) {
	t.Helper()
	app := test.NewTempApp(t)
	app.Settings().SetTheme(go2tvTheme{Theme: "Dark"})
	elapsed, total := binding.NewString(), binding.NewString()
	_ = elapsed.Set("00:04:46")
	_ = total.Set("00:10:00")
	slider := widget.NewSlider(0, 100)
	slider.Value = 47
	back := widget.NewButtonWithIcon("", skipBackIcon(), nil)
	forward := widget.NewButtonWithIcon("", skipForwardIcon(), nil)
	return slider, newSeekTimeline(slider, elapsed, total, back, forward)
}

// newPhoneTimeline renders the player bar's timeline in a window width dp wide.
func newPhoneTimeline(t *testing.T, width float32) (*widget.Slider, fyne.CanvasObject) {
	t.Helper()
	slider, timeline := newTestTimeline(t)
	w := test.NewWindow(newPlayerBar(timeline))
	t.Cleanup(w.Close)
	w.Resize(fyne.NewSize(width, 200))
	return slider, timeline
}

// The seek slider must get most of the row on phones; flanking it with both
// times left it ~40dp wide and nearly impossible to seek with.
func TestMobileSeekSliderSpansPlayerBar(t *testing.T) {
	tt := []struct {
		name  string
		width float32
	}{
		{name: "small phone", width: 320},
		{name: "phone", width: 360},
		{name: "large phone", width: 411},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			slider, timeline := newPhoneTimeline(t, tc.width)
			if need := timeline.MinSize().Width; need > timeline.Size().Width {
				t.Fatalf("timeline needs %v, got %v", need, timeline.Size().Width)
			}
			if got := slider.Size().Width; got < 0.6*timeline.Size().Width {
				t.Fatalf("slider %v wide in a %v row", got, timeline.Size().Width)
			}
		})
	}
}

// The player bar's top row swaps between timeline, status and radio song; the
// bar must keep its height so the buttons below never jump, and no row may be
// squeezed below its own height.
func TestMobilePlayerBarKeepsHeightAcrossRows(t *testing.T) {
	_, timeline := newTestTimeline(t)
	status := widget.NewLabel("Ready to cast · Living Room")
	radio := newRadioRow(widget.NewLabel("Artist - Song"), widget.NewLabel("Station · 128 kbps"))
	rows := []fyne.CanvasObject{timeline, status, radio}
	bar := newPlayerBar(newPlayerRows(rows...))
	w := test.NewWindow(bar)
	t.Cleanup(w.Close)
	w.Resize(fyne.NewSize(360, 200))

	tt := []struct {
		name string
		row  fyne.CanvasObject
	}{
		{name: "timeline", row: timeline},
		{name: "status", row: status},
		{name: "radio", row: radio},
	}
	show := func(row fyne.CanvasObject) {
		for _, r := range rows {
			r.Hide()
		}
		row.Show()
	}
	show(timeline)
	want := bar.MinSize().Height
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			show(tc.row)
			if got := bar.MinSize().Height; got != want {
				t.Fatalf("bar height %v, want %v", got, want)
			}
			if h, need := tc.row.Size().Height, tc.row.MinSize().Height; h < need {
				t.Fatalf("row %v tall, needs %v", h, need)
			}
		})
	}
}

// A long Play label ("Image Casting") pushed the stop/volume buttons past the
// right screen edge on phones.
func TestMobilePlayerButtonsStayOnScreen(t *testing.T) {
	tt := []struct {
		name  string
		label string
		width float32
	}{
		{name: "play small phone", label: "Play", width: 320},
		{name: "image casting phone", label: "Image Casting", width: 360},
		{name: "image casting large phone", label: "Image Casting", width: 411},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewTempApp(t)
			app.Settings().SetTheme(go2tvTheme{Theme: "Dark"})
			play := widget.NewButtonWithIcon(tc.label, theme.FileImageIcon(), nil)
			buttons := []fyne.CanvasObject{play}
			for range 4 {
				buttons = append(buttons, widget.NewButtonWithIcon("", theme.MediaStopIcon(), nil))
			}
			row := container.New(&playerButtonsLayout{}, buttons...)
			w := test.NewWindow(newPlayerBar(row))
			t.Cleanup(w.Close)
			w.Resize(fyne.NewSize(tc.width, 200))
			for i, b := range buttons {
				if right := b.Position().X + b.Size().Width; right > row.Size().Width {
					t.Fatalf("button %d ends at %v in a %v row", i, right, row.Size().Width)
				}
			}
			if got, need := play.Size().Width, play.MinSize().Width; got < need {
				t.Fatalf("play %v wide, label needs %v", got, need)
			}
		})
	}
}
