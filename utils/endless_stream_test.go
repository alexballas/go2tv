package utils

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestIsEndlessStream(t *testing.T) {
	tt := []struct {
		name      string
		mediaType string
		path      string
		handler   http.HandlerFunc
		want      bool
		wantHit   bool
	}{
		{
			name:      "icecast station without length is endless",
			mediaType: "audio/mpeg",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("icy-name", "Radio")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			},
			want: true, wantHit: true,
		},
		{
			name:      "audio file with a length stays seekable",
			mediaType: "audio/mpeg",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("ID3 file"))
			},
			wantHit: true,
		},
		{
			name:      "missing station is not live",
			mediaType: "audio/ogg",
			handler:   func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
			wantHit:   true,
		},
		{
			name:      "video is never requested",
			mediaType: "video/mp4",
		},
		{
			name:      "hls is never requested",
			mediaType: "audio/mpegurl",
			path:      "/live.m3u8",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if tc.handler != nil {
					tc.handler(w, r)
				}
			}))
			defer srv.Close()
			if got := IsEndlessStream(t.Context(), srv.URL+tc.path, tc.mediaType); got != tc.want {
				t.Fatalf("IsEndlessStream() = %v, want %v", got, tc.want)
			}
			if hit := hits.Load() > 0; hit != tc.wantHit {
				t.Fatalf("requested = %v, want %v", hit, tc.wantHit)
			}
		})
	}
}
