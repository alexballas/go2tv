//go:build !android && !windows

package main

import (
	"os"
	"testing"
)

// Piped stdin (pipe, service manager) is the media only for -v - or when no
// other source is given; otherwise -u blocks forever reading stdin.
func TestStdinMedia(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	origStdin, origMedia, origURL := os.Stdin, *mediaArg, *urlArg
	t.Cleanup(func() { os.Stdin, *mediaArg, *urlArg = origStdin, origMedia, origURL })
	os.Stdin = r

	tt := []struct {
		name, media, url string
		want             bool
	}{
		{name: "no source", want: true},
		{name: "dash", media: "-", want: true},
		{name: "url", url: "http://192.0.2.1/a.mp4"},
		{name: "file", media: "movie.mp4"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			*mediaArg, *urlArg = tc.media, tc.url
			if got := stdinMedia(); got != tc.want {
				t.Fatalf("stdinMedia() = %v, want %v", got, tc.want)
			}
		})
	}
}
