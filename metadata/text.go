package metadata

import (
	"strings"
	"unicode"
)

// StripBidiControls removes explicit bidirectional formatting characters
// (LRE/RLE/PDF/LRO/RLO, LRI/RLI/FSI/PDI, LRM/RLM/ALM). Filenames and tags
// can use them to spoof a displayed name, e.g. "evil\u202Egpj.exe". RTL
// letters (Arabic, Hebrew) are not controls and are kept.
func StripBidiControls(s string) string {
	if !strings.ContainsFunc(s, isBidiControl) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isBidiControl(r) {
			return -1
		}
		return r
	}, s)
}

func isBidiControl(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) }

// Sanitized returns m with bidi controls stripped from its text fields.
func (m Media) Sanitized() Media {
	m.Title = StripBidiControls(m.Title)
	m.Artist = StripBidiControls(m.Artist)
	m.Album = StripBidiControls(m.Album)
	m.AlbumArtist = StripBidiControls(m.AlbumArtist)
	return m
}
