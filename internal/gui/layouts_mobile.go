//go:build android || ios

package gui

import (
	"image/color"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/canvas"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/layout"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
)

// spreadRowLayout spreads items edge to edge with equal gaps when they fit on
// one row, and falls back to row wrapping when the screen is too narrow.
type spreadRowLayout struct {
	wrap fyne.Layout
}

func newSpreadRowLayout() *spreadRowLayout {
	return &spreadRowLayout{wrap: layout.NewRowWrapLayout()}
}

func (l *spreadRowLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	return l.wrap.MinSize(objects)
}

func (l *spreadRowLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	// Always wrap first: it also caches the min size the parent relies on.
	l.wrap.Layout(objects, size)

	var visible []fyne.CanvasObject
	var used, h float32
	for _, o := range objects {
		if !o.Visible() {
			continue
		}
		visible = append(visible, o)
		used += o.MinSize().Width
		h = max(h, o.MinSize().Height)
	}
	if len(visible) < 2 || l.wrap.MinSize(objects).Height > h {
		return
	}

	gap := (size.Width - used) / float32(len(visible)-1)
	var x float32
	for _, o := range visible {
		o.Move(fyne.NewPos(x, 0))
		x += o.MinSize().Width + gap
	}
}

// playerButtonsLayout gives Play a pill filling the free width, followed by
// round icon buttons. The player bar theme turns square buttons into circles.
// On a narrow row with a long Play label ("Image Casting") the circles shrink,
// down to playerRoundMinSize, and then Play does: nothing leaves the row.
type playerButtonsLayout struct{}

const (
	playerButtonMinHeight = 52
	playerRoundMinSize    = 40
)

func (*playerButtonsLayout) height(objects []fyne.CanvasObject) float32 {
	h := float32(playerButtonMinHeight)
	for _, o := range objects {
		h = max(h, o.MinSize().Height)
	}
	return h
}

func (l *playerButtonsLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	h := l.height(objects)
	gap := theme.Padding()
	w := objects[0].MinSize().Width
	for range objects[1:] {
		w += gap + min(h, playerRoundMinSize)
	}
	return fyne.NewSize(w, h)
}

func (l *playerButtonsLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	h := l.height(objects)
	gap := theme.Padding()
	n := float32(len(objects) - 1)
	d := h
	if n > 0 {
		fit := (size.Width-objects[0].MinSize().Width)/n - gap
		d = max(min(h, fit), min(h, playerRoundMinSize))
	}
	play := max(0, size.Width-n*(d+gap))
	objects[0].Move(fyne.NewPos(0, 0))
	objects[0].Resize(fyne.NewSize(play, h))
	x, y := play+gap, (h-d)/2
	for _, o := range objects[1:] {
		o.Move(fyne.NewPos(x, y))
		o.Resize(fyne.NewSquareSize(d))
		x += d + gap
	}
}

// newSeekTimeline flanks the seek slider with the skip buttons and puts the
// elapsed/total times under the track ends, so the slider gets the row's
// width instead of sharing it with both times on narrow phones.
func newSeekTimeline(slider fyne.CanvasObject, elapsed, total binding.String, back, forward *widget.Button) fyne.CanvasObject {
	timeLabel := func(text binding.String, align fyne.TextAlign) fyne.CanvasObject {
		l := widget.NewLabelWithData(text)
		l.Alignment = align
		return l
	}
	// Zero label insets let the times tuck under the slider's bottom padding.
	times := container.NewThemeOverride(
		container.NewGridWithColumns(2, timeLabel(elapsed, fyne.TextAlignLeading), timeLabel(total, fyne.TextAlignTrailing)),
		liveTheme{sizes: map[fyne.ThemeSizeName]float32{theme.SizeNameInnerPadding: 0}},
	)
	return container.NewBorder(nil, nil,
		container.NewThemeOverride(back, seekTheme), container.NewThemeOverride(forward, seekTheme),
		container.New(&sliderTimesLayout{}, container.NewThemeOverride(slider, seekSliderTheme), times))
}

// sliderTimesLayout stacks the slider over its times row, inset to line the
// times up with the thumb's end positions.
type sliderTimesLayout struct{}

func (*sliderTimesLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	slider, times := objects[0].MinSize(), objects[1].MinSize()
	pad := theme.InnerPadding()
	return fyne.NewSize(max(slider.Width, times.Width+2*pad), slider.Height-pad+times.Height)
}

func (*sliderTimesLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	slider, times := objects[0], objects[1]
	pad := theme.InnerPadding()
	sliderHeight := slider.MinSize().Height
	timesHeight := times.MinSize().Height
	top := max(0, (size.Height-(sliderHeight-pad+timesHeight))/2)
	slider.Move(fyne.NewPos(0, top))
	slider.Resize(fyne.NewSize(size.Width, sliderHeight))
	times.Move(fyne.NewPos(pad, top+sliderHeight-pad))
	times.Resize(fyne.NewSize(max(0, size.Width-2*pad), timesHeight))
}

// newRadioRow shows the live station's song over its detail line. Tight label
// insets keep the two lines close to one row's height.
func newRadioRow(song, detail fyne.CanvasObject) fyne.CanvasObject {
	return container.NewThemeOverride(container.New(layout.NewCustomPaddedVBoxLayout(0), song, detail),
		liveTheme{sizes: map[fyne.ThemeSizeName]float32{theme.SizeNameInnerPadding: 2}})
}

// newPlayerRows overlays the player bar's alternative top rows (timeline,
// status, radio song); the caller shows one at a time.
func newPlayerRows(rows ...fyne.CanvasObject) fyne.CanvasObject {
	return container.New(&playerRowsLayout{}, rows...)
}

// playerRowsLayout reserves the tallest row's size, hidden rows included, so
// swapping rows never resizes the bar. Each row is centered at its own height.
type playerRowsLayout struct{}

func (*playerRowsLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	var size fyne.Size
	for _, o := range objects {
		size = size.Max(o.MinSize())
	}
	return size
}

func (*playerRowsLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	for _, o := range objects {
		h := min(o.MinSize().Height, size.Height)
		o.Move(fyne.NewPos(0, (size.Height-h)/2))
		o.Resize(fyne.NewSize(size.Width, h))
	}
}

// playButton is a Button whose icon and label are centered on the visible
// glyph, not the icon box: the play/pause glyphs leave blank space on their
// left, pushing the content visibly right of the pill's center.
type playButton struct{ widget.Button }

func newPlayButton(label string, icon fyne.Resource, tapped func()) *playButton {
	b := &playButton{}
	b.Text, b.Icon, b.OnTapped = label, icon, tapped
	b.ExtendBaseWidget(b)
	return b
}

func (b *playButton) CreateRenderer() fyne.WidgetRenderer {
	return &playButtonRenderer{WidgetRenderer: b.Button.CreateRenderer(), button: b}
}

type playButtonRenderer struct {
	fyne.WidgetRenderer
	button *playButton
}

func (r *playButtonRenderer) Layout(size fyne.Size) {
	r.WidgetRenderer.Layout(size)
	r.center()
}

func (r *playButtonRenderer) Refresh() {
	r.WidgetRenderer.Refresh() // Lays out again.
	r.center()
}

// center shifts icon and label left by half the glyph's blank left margin.
func (r *playButtonRenderer) center() {
	if r.button.Icon == nil || r.button.Text == "" {
		return
	}
	dx := iconLeftBlank(r.button.Icon) * r.button.Theme().Size(theme.SizeNameInlineIcon) / 2
	if dx == 0 {
		return
	}
	for _, o := range r.Objects() {
		switch o.(type) {
		case *widget.RichText, *canvas.Image:
			o.Move(o.Position().SubtractXY(dx, 0))
		}
	}
}

// iconLeftBlank is the blank share left of the glyph in its 24-unit box.
func iconLeftBlank(icon fyne.Resource) float32 {
	switch icon.Name() {
	case theme.MediaPlayIcon().Name(): // M8 5v14l11-7z
		return 8.0 / 24
	case theme.MediaPauseIcon().Name(): // M6 19h4V5H6v14z...
		return 6.0 / 24
	}
	return 0
}

// playerBar is the rounded card holding the timeline and player buttons.
type playerBar struct {
	widget.BaseWidget
	content fyne.CanvasObject
}

const (
	playerBarRadius = 24
	pillRadius      = 999 // Clamped to half the height by the painter.
)

func newPlayerBar(content fyne.CanvasObject) fyne.CanvasObject {
	bar := &playerBar{content: content}
	bar.ExtendBaseWidget(bar)
	return container.NewThemeOverride(bar, pillTheme)
}

func (b *playerBar) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(nil)
	bg.CornerRadius = playerBarRadius
	r := &playerBarRenderer{bar: b, bg: bg}
	r.Refresh()
	return r
}

type playerBarRenderer struct {
	bar *playerBar
	bg  *canvas.Rectangle
}

func (r *playerBarRenderer) inset() float32 { return theme.InnerPadding() }

func (r *playerBarRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	in := r.inset()
	r.bar.content.Move(fyne.NewPos(in, in))
	r.bar.content.Resize(size.SubtractWidthHeight(2*in, 2*in))
}

func (r *playerBarRenderer) MinSize() fyne.Size {
	return r.bar.content.MinSize().AddWidthHeight(2*r.inset(), 2*r.inset())
}

func (r *playerBarRenderer) Refresh() {
	th := r.bar.Theme()
	r.bg.FillColor = th.Color(theme.ColorNameInputBackground, fyne.CurrentApp().Settings().ThemeVariant())
	r.bg.Refresh()
	r.bar.content.Refresh()
}

func (r *playerBarRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.bg, r.bar.content}
}

func (*playerBarRenderer) Destroy() {}

// liveTheme follows the app theme live, remapping selected colors and sizes.
type liveTheme struct {
	colors map[fyne.ThemeColorName]fyne.ThemeColorName
	sizes  map[fyne.ThemeSizeName]float32
}

// pillTheme rounds buttons into pills/circles. Disabled buttons keep the
// regular button fill so their shape stays visible on the input-colored card,
// with clearly dimmed content.
var pillTheme = playerTheme{liveTheme{
	colors: map[fyne.ThemeColorName]fyne.ThemeColorName{theme.ColorNameDisabledButton: theme.ColorNameButton},
	sizes:  map[fyne.ThemeSizeName]float32{theme.SizeNameInputRadius: pillRadius},
}}

// seekTheme is pillTheme with larger icons for the seek buttons flanking the
// timeline.
var seekTheme = playerTheme{liveTheme{
	colors: pillTheme.colors,
	sizes: map[fyne.ThemeSizeName]float32{
		theme.SizeNameInputRadius: pillRadius,
		theme.SizeNameInlineIcon:  28,
	},
}}

// seekSliderTheme draws the unplayed track like the bar's buttons; the default
// input color matches the card and hides how far the track reaches.
var seekSliderTheme = playerTheme{liveTheme{
	colors: map[fyne.ThemeColorName]fyne.ThemeColorName{theme.ColorNameInputBackground: theme.ColorNameButton},
}}

type playerTheme struct{ liveTheme }

const disabledContentAlpha = 0x66

func (t playerTheme) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	if n == theme.ColorNameDisabled {
		r, g, b, _ := t.current().Color(theme.ColorNameForeground, v).RGBA()
		return color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: disabledContentAlpha}
	}
	return t.liveTheme.Color(n, v)
}

func (liveTheme) current() fyne.Theme { return fyne.CurrentApp().Settings().Theme() }

func (t liveTheme) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	if alias, ok := t.colors[n]; ok {
		n = alias
	}
	return t.current().Color(n, v)
}

func (t liveTheme) Font(s fyne.TextStyle) fyne.Resource { return t.current().Font(s) }

func (t liveTheme) Icon(n fyne.ThemeIconName) fyne.Resource { return t.current().Icon(n) }

func (t liveTheme) Size(n fyne.ThemeSizeName) float32 {
	if size, ok := t.sizes[n]; ok {
		return size
	}
	return t.current().Size(n)
}

// valueField shows a read-only value in a rounded field. Long names truncate
// with an ellipsis, an empty value shows a dim placeholder, and tapping runs
// OnTapped (e.g. a picker).
type valueField struct {
	widget.BaseWidget
	label    *widget.Label
	heading  *widget.Label
	chevron  *widget.Icon
	OnTapped func()
}

func newValueField(onTapped func()) *valueField {
	label := widget.NewLabel("")
	label.Truncation = fyne.TextTruncateEllipsis
	f := &valueField{label: label, OnTapped: onTapped}
	f.ExtendBaseWidget(f)
	return f
}

// A navigation summary separates its bold heading from regular selections.
func newTrackSummary(onTapped func()) *valueField {
	f := newValueField(onTapped)
	f.heading = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	f.heading.Truncation = fyne.TextTruncateEllipsis
	f.chevron = widget.NewIcon(theme.NavigateNextIcon())
	return f
}

// Set shows value, or placeholder at low importance when value is empty.
func (f *valueField) Set(value, placeholder string) {
	f.label.Importance = widget.MediumImportance
	if value == "" {
		value = placeholder
		f.label.Importance = widget.LowImportance
	}
	f.label.SetText(value)
}

func (f *valueField) Tapped(*fyne.PointEvent) {
	if f.OnTapped != nil {
		f.OnTapped()
	}
}

func (f *valueField) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(nil)
	bg.StrokeWidth = 1
	var content fyne.CanvasObject = f.label
	if f.heading != nil {
		text := container.NewThemeOverride(
			container.New(layout.NewCustomPaddedVBoxLayout(0), f.heading, f.label),
			liveTheme{sizes: map[fyne.ThemeSizeName]float32{theme.SizeNameInnerPadding: 0}},
		)
		padding := theme.InnerPadding()
		content = container.New(layout.NewCustomPaddedLayout(padding, padding, padding, padding),
			container.NewBorder(nil, nil, nil, container.NewCenter(f.chevron), text))
	}
	r := &valueFieldRenderer{field: f, bg: bg, content: content}
	r.Refresh()
	return r
}

type valueFieldRenderer struct {
	field   *valueField
	bg      *canvas.Rectangle
	content fyne.CanvasObject
}

func (r *valueFieldRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.content.Resize(size)
}

func (r *valueFieldRenderer) MinSize() fyne.Size {
	// Match an Entry's height so swapping with the URL entry keeps the row.
	size := r.content.MinSize()
	return fyne.NewSize(size.Width, max(size.Height, widget.NewEntry().MinSize().Height))
}

func (r *valueFieldRenderer) Refresh() {
	th := r.field.Theme()
	v := fyne.CurrentApp().Settings().ThemeVariant()
	r.bg.FillColor = th.Color(theme.ColorNameInputBackground, v)
	r.bg.StrokeColor = th.Color(theme.ColorNameInputBorder, v)
	r.bg.CornerRadius = th.Size(theme.SizeNameInputRadius)
	r.bg.Refresh()
	r.content.Refresh()
}

func (r *valueFieldRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.bg, r.content}
}

func (*valueFieldRenderer) Destroy() {}

// mobileMainLayout orders source, devices, player. Portrait stacks them with
// the player pinned to the bottom and the device list taking the slack.
// Landscape puts devices in a full-height right column.
type mobileMainLayout struct {
	source *container.Scroll
}

// Portrait share of free height kept for devices before the source scrolls.
const mobileDeviceMinShare = 0.35

func (l *mobileMainLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	devices, player := objects[1], objects[2]
	width := max(l.source.Content.MinSize().Width, devices.MinSize().Width, player.MinSize().Width)
	// The source scrolls, so it never forces the screen taller.
	return fyne.NewSize(width, devices.MinSize().Height+player.MinSize().Height+2*theme.Padding())
}

func (l *mobileMainLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	source, devices, player := objects[0], objects[1], objects[2]
	gap := theme.Padding()
	playerHeight := player.MinSize().Height

	if size.Width > size.Height {
		left := (size.Width - gap) * 0.55
		source.Move(fyne.NewPos(0, 0))
		source.Resize(fyne.NewSize(left, max(0, size.Height-playerHeight-gap)))
		player.Move(fyne.NewPos(0, size.Height-playerHeight))
		player.Resize(fyne.NewSize(left, playerHeight))
		devices.Move(fyne.NewPos(left+gap, 0))
		devices.Resize(fyne.NewSize(size.Width-left-gap, size.Height))
		return
	}

	free := max(0, size.Height-playerHeight-2*gap)
	sourceHeight := min(l.source.Content.MinSize().Height, free*(1-mobileDeviceMinShare))
	source.Move(fyne.NewPos(0, 0))
	source.Resize(fyne.NewSize(size.Width, sourceHeight))
	// Wrapping rows only learn their height once laid out at this width; the
	// first pass can see them fully wrapped. Settle on the measured height.
	if settled := min(l.source.Content.MinSize().Height, free*(1-mobileDeviceMinShare)); settled != sourceHeight {
		sourceHeight = settled
		source.Resize(fyne.NewSize(size.Width, sourceHeight))
	}
	devices.Move(fyne.NewPos(0, sourceHeight+gap))
	devices.Resize(fyne.NewSize(size.Width, free-sourceHeight))
	player.Move(fyne.NewPos(0, size.Height-playerHeight))
	player.Resize(fyne.NewSize(size.Width, playerHeight))
}

// contentSized reports its scroll content's size as MinSize. Scroll MinSize
// never changes, so without this the parent layout would not rerun when the
// content grows, e.g. when the radio "Now playing" line appears.
type contentSized struct {
	widget.BaseWidget
	scroll *container.Scroll
}

func newContentSized(scroll *container.Scroll) *contentSized {
	c := &contentSized{scroll: scroll}
	c.ExtendBaseWidget(c)
	return c
}

func (c *contentSized) MinSize() fyne.Size { return c.scroll.Content.MinSize() }

func (c *contentSized) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(c.scroll)
}
