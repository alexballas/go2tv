package gui

import (
	"image/color"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/theme"
)

type go2tvTheme struct {
	Theme string
}

var _ fyne.Theme = go2tvTheme{}

func (m go2tvTheme) Color(name fyne.ThemeColorName, variant fyne.ThemeVariant) color.Color {
	switch {
	case m.Theme == "Dark" || (m.Theme == "System Default" && variant == theme.VariantDark):
		variant = theme.VariantDark
		switch name {
		case theme.ColorNameDisabled:
			return color.NRGBA{R: 0x55, G: 0x55, B: 0x55, A: 0xff}
		case theme.ColorNameBackground:
			return color.NRGBA{R: 0x30, G: 0x30, B: 0x30, A: 0xff}
		case theme.ColorNameButton:
			return color.NRGBA{R: 0x44, G: 0x44, B: 0x44, A: 0xff}
		case theme.ColorNameDisabledButton:
			return color.NRGBA{R: 0x26, G: 0x26, B: 0x26, A: 0xff}
		case theme.ColorNameSeparator:
			return color.NRGBA{R: 0x26, G: 0x26, B: 0x26, A: 0xff}
		case theme.ColorNameOverlayBackground:
			return color.NRGBA{R: 0x30, G: 0x30, B: 0x30, A: 0xff}
		case theme.ColorNameMenuBackground:
			return color.NRGBA{R: 0x30, G: 0x30, B: 0x30, A: 0xff}
		}

	case m.Theme == "Light" || (m.Theme == "System Default" && variant == theme.VariantLight):
		variant = theme.VariantLight
		switch name {
		case theme.ColorNameDisabled:
			return color.NRGBA{R: 0xab, G: 0xab, B: 0xab, A: 0xff}
		case theme.ColorNameInputBorder:
			return color.NRGBA{R: 0xd0, G: 0xd0, B: 0xd0, A: 0xff}
		case theme.ColorNameInputBackground:
			return color.NRGBA{R: 0xe8, G: 0xe8, B: 0xe8, A: 0xff}
		case theme.ColorNameDisabledButton:
			return color.NRGBA{R: 0xe5, G: 0xe5, B: 0xe5, A: 0xff}
		}
	}

	if c, ok := brandColor(name, variant); ok {
		return c
	}

	theme.InnerPadding()
	return theme.DefaultTheme().Color(name, variant)
}

// Accent colours taken from the logo. Light mode uses the logo's own purple,
// the midpoint of its magenta-to-cyan gradient, with white text on it. No
// purple can carry white text and also stand out on the dark background, so
// dark mode uses a lighter lavender with dark text instead. Links take the
// logo's cyan end, darkened in light mode so they stay readable.
type brandPalette struct {
	primary, onPrimary, hyperlink color.NRGBA
	selectionAlpha, focusAlpha    uint8
}

var (
	brandLight = brandPalette{
		primary:        color.NRGBA{R: 0x9b, G: 0x3b, B: 0xdd, A: 0xff},
		onPrimary:      color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff},
		hyperlink:      color.NRGBA{R: 0x0a, G: 0x7f, B: 0x8c, A: 0xff},
		selectionAlpha: 0x38,
		focusAlpha:     0x1f,
	}
	brandDark = brandPalette{
		primary:        color.NRGBA{R: 0xbb, G: 0x7c, B: 0xf2, A: 0xff},
		onPrimary:      color.NRGBA{R: 0x1a, G: 0x0b, B: 0x2e, A: 0xff},
		hyperlink:      color.NRGBA{R: 0x4d, G: 0xd8, B: 0xde, A: 0xff},
		selectionAlpha: 0x40,
		focusAlpha:     0x26,
	}
)

// brandColor returns go2tv's accent for the colour names derived from the
// primary colour. Selection and focus are translucent primary, as in refyne.
func brandColor(name fyne.ThemeColorName, variant fyne.ThemeVariant) (color.Color, bool) {
	p := brandLight
	if variant == theme.VariantDark {
		p = brandDark
	}

	switch name {
	case theme.ColorNamePrimary:
		return p.primary, true
	case theme.ColorNameForegroundOnPrimary:
		return p.onPrimary, true
	case theme.ColorNameHyperlink:
		return p.hyperlink, true
	case theme.ColorNameSelection:
		c := p.primary
		c.A = p.selectionAlpha
		return c, true
	case theme.ColorNameFocus:
		c := p.primary
		c.A = p.focusAlpha
		return c, true
	}
	return nil, false
}

func (m go2tvTheme) Icon(name fyne.ThemeIconName) fyne.Resource {
	return theme.DefaultTheme().Icon(name)
}

func (m go2tvTheme) Font(style fyne.TextStyle) fyne.Resource {
	return theme.DefaultTheme().Font(style)
}

func (m go2tvTheme) Size(name fyne.ThemeSizeName) float32 {
	if size, ok := platformThemeSize(name); ok {
		return size
	}
	return theme.DefaultTheme().Size(name)
}

// Material "cast" icon on the 24px grid, matching padding of theme icons.
var castIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24"><path fill="#000000" d="M21 3H3c-1.1 0-2 .9-2 2v3h2V5h18v14h-7v2h7c1.1 0 2-.9 2-2V5c0-1.1-.9-2-2-2zM1 18v3h3c0-1.66-1.34-3-3-3zm0-4v2c2.76 0 5 2.24 5 5h2c0-3.87-3.13-7-7-7zm0-4v2c4.97 0 9 4.03 9 9h2c0-6.08-4.93-11-11-11z"/></svg>`)

// Material "play_arrow" shifted left so its edge lines up with castIcon in device rows.
var playingIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24"><path fill="#000000" d="M2 5v14l11-7z"/></svg>`)

func playingIcon() fyne.Resource {
	return theme.NewThemedResource(
		fyne.NewStaticResource("playing.svg", playingIconSVG),
	)
}

func castIcon() fyne.Resource {
	return theme.NewThemedResource(
		fyne.NewStaticResource("cast.svg", castIconSVG),
	)
}

// Material replay/forward rings with filled digits: themed icons recolor
// fills only, so the numbers are shapes rather than text.
var skipBackIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24"><path fill="#000000" d="M12 5V1L7 6l5 5V7c3.31 0 6 2.69 6 6s-2.69 6-6 6-6-2.69-6-6H4c0 4.42 3.58 8 8 8s8-3.58 8-8-3.58-8-8-8z"/><path fill="#000000" d="M10.15 11.2h1.05v5.2h-1.05v-3.9l-1.1.6v-1.1z"/><path fill="#000000" d="M12 11.2h3v5.2h-3zM13.05 12.25v3.1h.9v-3.1z"/></svg>`)

var skipForwardIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24"><path fill="#000000" d="M12 5V1l5 5-5 5V7c-3.31 0-6 2.69-6 6s2.69 6 6 6 6-2.69 6-6h2c0 4.42-3.58 8-8 8s-8-3.58-8-8 3.58-8 8-8z"/><path fill="#000000" d="M8.6 11.2h3v5.2h-3v-1.05h1.95v-1.05H9v-1h1.55v-1.05H8.6z"/><path fill="#000000" d="M12.4 11.2h3v5.2h-3zM13.45 12.25v3.1h.9v-3.1z"/></svg>`)

func skipBackIcon() fyne.Resource {
	return theme.NewThemedResource(fyne.NewStaticResource("skip-back-10.svg", skipBackIconSVG))
}

func skipForwardIcon() fyne.Resource {
	return theme.NewThemedResource(fyne.NewStaticResource("skip-forward-30.svg", skipForwardIconSVG))
}
