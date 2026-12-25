package castprotocol

import "go2tv.app/go2tv/v3/metadata"

// LoadRequest describes one media load, including protocol-neutral metadata.
type LoadRequest struct {
	MediaURL           string
	ContentType        string
	Metadata           metadata.Media
	StartTime          int
	Duration           float64
	SubtitleURL        string
	TorrentSubtitleURL string
	Live               bool
	// HLSSegmentFormat and HLSVideoSegmentFormat tell the receiver the
	// segment container of an HLS MediaURL ("fmp4"; "ts" and "mpeg2_ts").
	// Empty lets it assume MPEG-TS.
	HLSSegmentFormat      string
	HLSVideoSegmentFormat string
}

const (
	hlsContentType = "application/vnd.apple.mpegurl"
	hlsFMP4        = "fmp4"
)

// WithHLS points the request at a VOD HLS playlist of fMP4 segments. The
// receiver reads the duration from the playlist. An empty URL leaves the
// request unchanged (progressive fallback).
func (r LoadRequest) WithHLS(playlistURL string) LoadRequest {
	if playlistURL == "" {
		return r
	}
	r.MediaURL, r.ContentType, r.Duration = playlistURL, hlsContentType, 0
	r.HLSSegmentFormat, r.HLSVideoSegmentFormat = hlsFMP4, hlsFMP4
	return r
}

// MediaTrack represents a media track (audio, video, or text/subtitles).
// For subtitles, use Type="TEXT" and SubType="SUBTITLES".
type MediaTrack struct {
	TrackId     int    `json:"trackId"`
	Type        string `json:"type"`             // "TEXT", "AUDIO", "VIDEO"
	SubType     string `json:"subtype"`          // "SUBTITLES", "CAPTIONS", etc.
	ContentId   string `json:"trackContentId"`   // URL to the track content (e.g., WebVTT file)
	ContentType string `json:"trackContentType"` // MIME type (e.g., "text/vtt")
	Name        string `json:"name"`             // Display name (e.g., "English Subtitles")
	Language    string `json:"language"`         // Language code (e.g., "en")
}

// MediaItemWithTracks extends MediaItem with tracks support for subtitles.
type MediaItemWithTracks struct {
	ContentId      string           `json:"contentId"`
	ContentType    string           `json:"contentType"`
	StreamType     string           `json:"streamType"`
	Duration       float32          `json:"duration,omitempty"`
	Metadata       *MediaMeta       `json:"metadata,omitempty"`
	Tracks         []MediaTrack     `json:"tracks,omitempty"`
	TextTrackStyle *TextTrackStyle  `json:"textTrackStyle,omitempty"`
	CustomData     *MediaCustomData `json:"customData,omitempty"`
	// HLS segment containers; the receiver assumes MPEG-TS without them.
	HlsSegmentFormat      string `json:"hlsSegmentFormat,omitempty"`
	HlsVideoSegmentFormat string `json:"hlsVideoSegmentFormat,omitempty"`
}

type MediaCustomData struct {
	TorrentSubtitleURL string `json:"go2tvTorrentSubtitleURL,omitempty"`
}

// MediaMeta contains metadata about the media.
type MediaMeta struct {
	MetadataType int          `json:"metadataType"`
	Title        string       `json:"title,omitempty"`
	Artist       string       `json:"artist,omitempty"`
	AlbumName    string       `json:"albumName,omitempty"`
	AlbumArtist  string       `json:"albumArtist,omitempty"`
	Images       []MediaImage `json:"images,omitempty"`
}

// MediaImage is a Chromecast metadata image.
type MediaImage struct {
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// NewSubtitleTrack creates a MediaTrack configured for WebVTT subtitles.
func NewSubtitleTrack(trackId int, url, name, language string) MediaTrack {
	return MediaTrack{
		TrackId:     trackId,
		Type:        "TEXT",
		SubType:     "SUBTITLES",
		ContentId:   url,
		ContentType: "text/vtt",
		Name:        name,
		Language:    language,
	}
}
