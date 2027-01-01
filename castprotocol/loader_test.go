package castprotocol

import (
	"encoding/json"
	"testing"

	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	castproto "go2tv.app/go2tv/v3/castprotocol/v2/cast/proto"
	"go2tv.app/go2tv/v3/metadata"
)

type payloadCaptureConn struct {
	payload       string
	destinationID string
	namespace     string
}

func (c *payloadCaptureConn) Start(string, int) error              { return nil }
func (c *payloadCaptureConn) MsgChan() chan *castproto.CastMessage { return nil }
func (c *payloadCaptureConn) Close() error                         { return nil }
func (c *payloadCaptureConn) SetDebug(bool)                        {}
func (c *payloadCaptureConn) LocalAddr() (string, error)           { return "", nil }
func (c *payloadCaptureConn) RemoteAddr() (string, error)          { return "", nil }
func (c *payloadCaptureConn) RemotePort() (string, error)          { return "", nil }

func (c *payloadCaptureConn) Send(_ int, payload cast.Payload, _ string, destinationID string, namespace string) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.payload = string(data)
	c.destinationID = destinationID
	c.namespace = namespace
	return nil
}

func TestLoadMediaPayloadExact(t *testing.T) {
	tests := []struct {
		name     string
		req      LoadRequest
		autoplay bool
		want     string
	}{
		{
			name: "audio artwork subtitles",
			req: LoadRequest{
				MediaURL:    "http://host/track.mp3",
				ContentType: "audio/mpeg",
				Metadata: metadata.Media{
					Title:       "Track",
					Artist:      "Artist",
					Album:       "Album",
					AlbumArtist: "Album Artist",
					Artwork: &metadata.Artwork{
						URL:    "http://host/artwork/hash.jpg",
						Width:  600,
						Height: 400,
					},
				},
				StartTime:   5,
				Duration:    120,
				SubtitleURL: "http://host/track.vtt",
			},
			autoplay: true,
			want:     `{"type":"LOAD","requestId":1,"media":{"contentId":"http://host/track.mp3","contentType":"audio/mpeg","streamType":"BUFFERED","duration":120,"metadata":{"metadataType":3,"title":"Track","artist":"Artist","albumName":"Album","albumArtist":"Album Artist","images":[{"url":"http://host/artwork/hash.jpg","width":600,"height":400}]},"tracks":[{"trackId":1,"type":"TEXT","subtype":"SUBTITLES","trackContentId":"http://host/track.vtt","trackContentType":"text/vtt","name":"Subtitles","language":"en"}],"textTrackStyle":{"backgroundColor":"#00000000","foregroundColor":"#FFFFFFFF","edgeType":"OUTLINE","edgeColor":"#000000FF","fontScale":1}},"currentTime":5,"autoplay":true,"activeTrackIds":[1]}`,
		},
		{
			name: "audio without artwork",
			req: LoadRequest{
				MediaURL:    "http://host/track.mp3",
				ContentType: "audio/mpeg",
				Metadata:    metadata.Media{Title: "Track"},
			},
			want: `{"type":"LOAD","requestId":1,"media":{"contentId":"http://host/track.mp3","contentType":"audio/mpeg","streamType":"BUFFERED","metadata":{"metadataType":3,"title":"Track"},"textTrackStyle":{"backgroundColor":"#00000000","foregroundColor":"#FFFFFFFF","edgeType":"OUTLINE","edgeColor":"#000000FF","fontScale":1}},"currentTime":0,"autoplay":false}`,
		},
		{
			// The receiver assumes MPEG-TS segments unless told otherwise.
			name: "fmp4 hls with resume position",
			req: LoadRequest{
				MediaURL:    "http://host/film.mkv",
				ContentType: "video/mp4",
				StartTime:   90,
				Duration:    5400,
			}.WithHLS("http://host/cchls/1/master.m3u8"),
			autoplay: true,
			want:     `{"type":"LOAD","requestId":1,"media":{"contentId":"http://host/cchls/1/master.m3u8","contentType":"application/vnd.apple.mpegurl","streamType":"BUFFERED","textTrackStyle":{"backgroundColor":"#00000000","foregroundColor":"#FFFFFFFF","edgeType":"OUTLINE","edgeColor":"#000000FF","fontScale":1},"hlsSegmentFormat":"fmp4","hlsVideoSegmentFormat":"fmp4"},"currentTime":90,"autoplay":true}`,
		},
		{
			// No HLS job (progressive fallback): the stream request is sent as is.
			name: "empty hls url keeps progressive",
			req: LoadRequest{
				MediaURL:    "http://host/film.mkv",
				ContentType: "video/mp4",
				Duration:    5400,
			}.WithHLS(""),
			want: `{"type":"LOAD","requestId":1,"media":{"contentId":"http://host/film.mkv","contentType":"video/mp4","streamType":"BUFFERED","duration":5400,"textTrackStyle":{"backgroundColor":"#00000000","foregroundColor":"#FFFFFFFF","edgeType":"OUTLINE","edgeColor":"#000000FF","fontScale":1}},"currentTime":0,"autoplay":false}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestIDCounter.Store(0)
			conn := &payloadCaptureConn{}
			if err := loadMedia(conn, "transport-1", tt.req, tt.autoplay); err != nil {
				t.Fatalf("loadMedia() error = %v", err)
			}
			if conn.payload != tt.want {
				t.Fatalf("payload = %s, want %s", conn.payload, tt.want)
			}
			if conn.destinationID != "transport-1" {
				t.Fatalf("destination = %q", conn.destinationID)
			}
			if conn.namespace != "urn:x-cast:com.google.cast.media" {
				t.Fatalf("namespace = %q", conn.namespace)
			}
		})
	}
}

func TestNewMediaMetaNonAudioAndOptionalDimensions(t *testing.T) {
	got, err := json.Marshal(newMediaMeta("video/mp4", metadata.Media{
		Title: "Clip",
		Artwork: &metadata.Artwork{
			URL: "http://host/artwork/hash.jpg",
		},
	}))
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	want := `{"metadataType":0,"title":"Clip","images":[{"url":"http://host/artwork/hash.jpg"}]}`
	if string(got) != want {
		t.Fatalf("metadata = %s, want %s", got, want)
	}
}

func TestNewMediaMetaStripsBidiControls(t *testing.T) {
	got, err := json.Marshal(newMediaMeta("audio/mpeg", metadata.Media{
		Title:       "song\u202Egpj.exe",
		Artist:      "\u2067שלום\u2069",
		Album:       "a\u202Db",
		AlbumArtist: "c\u200Ed",
	}))
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	want := `{"metadataType":3,"title":"songgpj.exe","artist":"שלום","albumName":"ab","albumArtist":"cd"}`
	if string(got) != want {
		t.Fatalf("metadata = %s, want %s", got, want)
	}
}

func TestRequiresCustomLoadArtworkOnly(t *testing.T) {
	if requiresCustomLoad(LoadRequest{}) {
		t.Fatal("empty request should not require custom LOAD")
	}
	if !requiresCustomLoad(LoadRequest{
		Metadata: metadata.Media{Artwork: &metadata.Artwork{URL: "http://host/artwork/hash.jpg"}},
	}) {
		t.Fatal("artwork should require custom LOAD")
	}
}

func TestTorrentSubtitleReceiverConfiguration(t *testing.T) {
	req := LoadRequest{MediaURL: "http://host/movie.mkv", ContentType: "video/x-matroska", TorrentSubtitleURL: "http://host/torrent-subtitles.json"}
	if !requiresCustomLoad(req) {
		t.Fatal("progressive subtitles require custom receiver LOAD")
	}
	conn := &payloadCaptureConn{}
	if err := loadMedia(conn, "transport-1", req, true); err != nil {
		t.Fatal(err)
	}
	var payload CustomLoadPayload
	if err := json.Unmarshal([]byte(conn.payload), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Media.CustomData == nil || payload.Media.CustomData.TorrentSubtitleURL != req.TorrentSubtitleURL || len(payload.Media.Tracks) != 0 || len(payload.ActiveTrackIds) != 0 {
		t.Fatalf("progressive subtitles advertised as static track: %+v", payload)
	}
}
