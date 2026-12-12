package utils

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// endlessStreamTimeout bounds the header request of IsEndlessStream.
const endlessStreamTimeout = 10 * time.Second

// IsEndlessStream reports an Icecast/Shoutcast-style station behind an
// audio URL of Content-Type mediaType: no Content-Length or ICY headers.
// AirPlay then plays it live, without seek and ignoring the bogus duration
// the receiver reports. HLS and non-audio types report false without a
// request; request failures report false.
func IsEndlessStream(ctx context.Context, mediaURL, mediaType string) bool {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if IsHLSStream(mediaURL, mediaType) || (!strings.HasPrefix(mt, "audio/") && !strings.HasPrefix(mt, "application/ogg")) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, endlessStreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Icy-MetaData", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	// Only headers matter: closing stops an endless body.
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false
	}
	return resp.ContentLength < 0 || resp.Header.Get("icy-metaint") != "" || resp.Header.Get("icy-name") != ""
}
