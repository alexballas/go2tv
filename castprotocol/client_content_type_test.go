package castprotocol

import (
	"errors"
	"testing"
)

// The receiver silently drops a LOAD with a malformed type, so the user
// would see nothing; the load must fail before reaching the device.
func TestLoadRejectsUndetectedContentType(t *testing.T) {
	tt := []struct {
		name        string
		contentType string
		wantUnknown bool
	}{
		{name: "undetected sniff", contentType: "/", wantUnknown: true},
		{name: "missing subtype", contentType: "video/", wantUnknown: true},
		{name: "missing type", contentType: "/mp4", wantUnknown: true},
		{name: "video", contentType: "video/mp4"},
		{name: "hls", contentType: "application/vnd.apple.mpegurl"},
		{name: "unset lets receiver infer", contentType: ""},
		// Worked before the check: the receiver ignores parameters.
		{name: "codec parameters", contentType: "video/mp4; codecs=avc1.42E01E, mp4a.40.2"},
		{name: "repeated header", contentType: "audio/mpeg, audio/mpeg"},
	}

	loaders := []struct {
		name string
		load func(*CastClient, LoadRequest) error
	}{
		{name: "LoadMedia", load: (*CastClient).LoadMedia},
		{name: "LoadMediaOnExisting", load: (*CastClient).LoadMediaOnExisting},
	}

	for _, tc := range tt {
		for _, l := range loaders {
			t.Run(l.name+"/"+tc.name, func(t *testing.T) {
				// No connection or app: anything past the type check fails differently.
				err := l.load(&CastClient{}, LoadRequest{MediaURL: "http://127.0.0.1/media", ContentType: tc.contentType})
				if got := errors.Is(err, ErrUnknownContentType); got != tc.wantUnknown {
					t.Fatalf("%s(%q) error = %v, want ErrUnknownContentType %v", l.name, tc.contentType, err, tc.wantUnknown)
				}
			})
		}
	}
}
