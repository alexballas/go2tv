package webui

import (
	"context"
	"encoding/json"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/controller"
	"go2tv.app/go2tv/v2/internal/library"
)

const ProtocolVersion = 1

type Config struct {
	Version            string
	Controller         *controller.Controller
	Library            *library.Library
	Artwork            *controller.ArtworkCache
	FFmpegPath         string
	TranscodeAvailable bool
	Logger             controller.EventLogger
	// ManagedByGUI marks a GUI-managed remote session so the browser can
	// disclose that device availability comes from the desktop app.
	ManagedByGUI bool
	// RelaxedDiscovery shows a read-only notice that relaxed DLNA discovery is
	// on; it is set at startup and cannot be changed from the browser.
	RelaxedDiscovery bool
	// Radio overrides the Radio Browser directory, mainly for tests.
	Radio RadioDirectory
	// RadioStorePath persists radio favorites and recent stations. Empty
	// keeps them in memory for the lifetime of the handler.
	RadioStorePath string
	// AirPlayStore holds AirPlay pairings shared with the GUI and CLI. Nil
	// turns Web UI pairing off.
	AirPlayStore airplaycreds.Store
	// AirPlayPair runs one pairing; airplaycast.Pair by default (test seam).
	AirPlayPair func(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error)
	// AirPlayReceiver returns what a receiver announces;
	// devices.AirPlayReceiver by default (test seam).
	AirPlayReceiver func(addrOrID string) (airplay.ReceiverInfo, bool)
}

type envelope struct {
	ProtocolVersion int             `json:"protocol_version"`
	Type            string          `json:"type"`
	ID              string          `json:"id,omitempty"`
	Payload         json.RawMessage `json:"payload,omitempty"`
}

type rootDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type entryDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	MediaKind    string `json:"media_kind,omitempty"`
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
	ArtworkURL   string `json:"artwork_url,omitempty"`
}

type bootstrapDTO struct {
	ServerVersion   string          `json:"server_version"`
	ProtocolVersion int             `json:"protocol_version"`
	AssetsHash      string          `json:"assets_hash"`
	InstanceID      string          `json:"instance_id"`
	ManagedByGUI    bool            `json:"managed_by_gui"`
	Snapshot        snapshotDTO     `json:"snapshot"`
	Roots           []rootDTO       `json:"roots"`
	Limits          map[string]int  `json:"limits"`
	Features        map[string]bool `json:"features"`
	Torrent         torrentDTO      `json:"torrent"`
	Radio           radioLibraryDTO `json:"radio"`
	AirPlayPairing  airplayPairDTO  `json:"airplay_pairing"`
}

type deviceDTO struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Protocol     string   `json:"protocol"`
	Capabilities []string `json:"capabilities,omitempty"`
}
type queueDTO struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Parent   string `json:"parent,omitempty"`
	Kind     string `json:"kind"`
	Selected bool   `json:"selected"`
	Active   bool   `json:"active"`
}
type snapshotDTO struct {
	Revision             uint64            `json:"revision"`
	Devices              []deviceDTO       `json:"devices"`
	SelectedDeviceID     string            `json:"selected_device_id,omitempty"`
	ActiveDeviceID       string            `json:"active_device_id,omitempty"`
	SelectedMedia        bool              `json:"selected_media"`
	SelectedMediaName    string            `json:"selected_media_name,omitempty"`
	ActiveMediaName      string            `json:"active_media_name,omitempty"`
	SelectedSubtitle     bool              `json:"selected_subtitle"`
	SelectedSubtitleName string            `json:"selected_subtitle_name,omitempty"`
	Queue                []queueDTO        `json:"queue"`
	Transcode            bool              `json:"transcode"`
	HasSession           bool              `json:"has_session"`
	PlaybackState        string            `json:"playback_state"`
	Position             int               `json:"position"`
	Duration             int               `json:"duration"`
	Volume               int               `json:"volume"`
	Muted                bool              `json:"muted"`
	MediaType            string            `json:"media_type,omitempty"`
	ArtworkID            string            `json:"artwork_id"`
	Policy               controller.Policy `json:"policy"`
	SelectedLive         bool              `json:"selected_live"`
	ActiveLive           bool              `json:"active_live"`
	StreamTitle          string            `json:"stream_title,omitempty"`
	SelectedStation      string            `json:"selected_station,omitempty"`
	ActiveStation        string            `json:"active_station,omitempty"`
	AudioTracks          []audioTrackDTO   `json:"audio_tracks"`
	AudioTrack           int               `json:"audio_track"`
}

// audioTrackDTO is one selectable audio stream of the selected video.
type audioTrackDTO struct {
	Number  int    `json:"number"`
	Label   string `json:"label"`
	Default bool   `json:"default,omitempty"`
}
