package httphandlers

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSentBytesCountsWhatReceiversTake(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), sentChunk/8) // two chunks
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewServer("127.0.0.1:0")
	s.AddHandler("/movie.mp4", nil, nil, path)
	server := httptest.NewServer(s.ServeMediaHandler())
	defer server.Close()

	want := int64(0)
	tt := []struct {
		name, ranges string
		body         []byte
	}{
		{"whole file", "", data},
		{"across a chunk", "bytes=100-300000", data[100:300001]},
		{"tail", "bytes=-7", data[len(data)-7:]},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, server.URL+"/movie.mp4", nil)
			if tc.ranges != "" {
				req.Header.Set("Range", tc.ranges)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(body, tc.body) {
				t.Fatalf("got %d bytes, %v; want %d", len(body), err, len(tc.body))
			}
			want += int64(len(tc.body))
			s.requests.Wait() // the count follows the last write
			if got := s.SentBytes(); got != want {
				t.Fatalf("SentBytes = %d, want %d", got, want)
			}
		})
	}
}
