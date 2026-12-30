package utils

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// wrappedReadSeekCloser mirrors how refyne's URI readers embed the underlying
// reader and expose it via Unwrap.
type wrappedReadSeekCloser struct {
	io.ReadSeekCloser
}

func (w *wrappedReadSeekCloser) Unwrap() io.ReadSeekCloser {
	return w.ReadSeekCloser
}

func TestUnderlyingOSFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "media.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	tests := []struct {
		name  string
		input io.Reader
		want  *os.File
		ok    bool
	}{
		{"bare file", f, f, true},
		{"wrapped file", &wrappedReadSeekCloser{ReadSeekCloser: f}, f, true},
		{"double wrapped file", &wrappedReadSeekCloser{ReadSeekCloser: &wrappedReadSeekCloser{ReadSeekCloser: f}}, f, true},
		{"plain reader", bytes.NewReader(nil), nil, false},
		{"wrapped nil", &wrappedReadSeekCloser{}, nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := underlyingOSFile(tt.input)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("underlyingOSFile() = (%v, %v), want (%v, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// Windows has no path for stdin, so FFmpeg before 6.0 gets the file's own: it
// must never open another file that took the name.
func TestFilePathInputWindows(t *testing.T) {
	tt := []struct {
		name     string
		replaced bool
	}{
		{name: "same file"},
		{name: "replaced file", replaced: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if tc.replaced && runtime.GOOS == "windows" {
				t.Skip("Windows cannot replace an open file")
			}
			path := filepath.Join(t.TempDir(), "media.mp4")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			want := path
			if tc.replaced {
				want = "pipe:0"
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := filePathInput("windows", f); got != want {
				t.Fatalf("filePathInput() = %q, want %q", got, want)
			}
		})
	}
}
