package metadata

import "testing"

func TestStripBidiControls(t *testing.T) {
	tt := []struct {
		name string
		in   string
		want string
	}{
		{"rlo filename spoof", "invoice\u202Egpj.exe", "invoicegpj.exe"},
		{"embeddings and pdf", "\u202Aa\u202Bb\u202Cc\u202Dd", "abcd"},
		{"isolates", "\u2066x\u2067y\u2068z\u2069", "xyz"},
		{"marks", "a\u200Eb\u200Fc\u061Cd", "abcd"},
		{"hebrew kept", "שלום עולם.mp4", "שלום עולם.mp4"},
		{"arabic kept", "مرحبا.mkv", "مرحبا.mkv"},
		{"zero width joiner kept", "👩\u200D💻.mp3", "👩\u200D💻.mp3"},
		{"plain", "movie.mp4", "movie.mp4"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripBidiControls(tc.in); got != tc.want {
				t.Fatalf("StripBidiControls(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
