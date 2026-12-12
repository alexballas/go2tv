//go:build android || ios

package gui

import (
	"testing"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
)

// newPhoneTimeline renders the player bar's timeline in a window width dp wide.
func newPhoneTimeline(t *testing.T, width float32) (*widget.Slider, fyne.CanvasObject) {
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
	timeline := newSeekTimeline(slider, elapsed, total, back, forward)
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
