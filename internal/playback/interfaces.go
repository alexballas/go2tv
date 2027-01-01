package playback

import (
	"context"
	"io"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/metadata"
)

// Device is a renderer safe to expose outside discovery. Endpoint is transport-only.
type Device struct {
	ID        string
	Name      string
	Protocol  string
	AudioOnly bool
	Endpoint  string
	// PairingID keys stored AirPlay credentials; empty for other protocols.
	PairingID string
	// PairingMode is the AirPlay pairing mode announced by the discovering
	// process (an AirPlayPairing* value), for a process that runs no
	// discovery of its own; empty when unknown.
	PairingMode string
	// DeviceID and Model are the AirPlay TXT deviceid and model announced
	// by the discovering process, for one that runs no discovery; empty
	// when unknown.
	DeviceID, Model string
}

// AirPlay pairing modes carried in Device.PairingMode, spelled like
// airplay.PairingMode.String().
const (
	AirPlayPairingPIN         = "pin"
	AirPlayPairingTransient   = "transient"
	AirPlayPairingPassword    = "password"
	AirPlayPairingUnsupported = "unsupported"
)

type Discovery interface {
	Start(context.Context)
	Refresh(context.Context) error
	Snapshot() []Device
	Subscribe(int) (<-chan []Device, func())
}

type DiscoveryScanner interface {
	Scan(context.Context) ([]Device, error)
}

type DLNAPositionTransport interface {
	Position(context.Context) (Position, error)
}

type DLNATransport interface {
	Load(context.Context, LoadRequest) error
	Play(context.Context) error
	Stop(context.Context) error
	Seek(context.Context, string) error
	Position(context.Context) (Position, error)
}

// DLNAGaplessTransport is the optional DLNA SetNextAVTransportURI surface.
// NextURI reports the renderer's currently staged URI; an empty URI after a
// successful SetNext marks promotion to that item on compatible renderers.
type DLNAGaplessTransport interface {
	SetNext(context.Context, LoadRequest) error
	NextURI(context.Context) (string, error)
	ClearNext(context.Context) error
}

// DLNAMonitorGuard serializes a poll and its handoff with queue publication.
type DLNAMonitorGuard interface {
	TryMonitorLock() (release func(), acquired bool)
}

// DLNAStartupRetryTransport re-sends a start the renderer acknowledged but
// never began. reload also re-sends SetAVTransportURI for uri first.
type DLNAStartupRetryTransport interface {
	RetryStart(ctx context.Context, uri string, reload bool) error
}

// DLNAStatusTransport provides authoritative state when callbacks are delayed.
type DLNAStatusTransport interface {
	TransportState(context.Context) (string, error)
}

// DLNAMediaInfoTransport retains both URIs from a single GetMediaInfo request.
type DLNAMediaInfoTransport interface {
	MediaInfo(context.Context) (currentURI, nextURI string, err error)
}

type ChromecastTransport interface {
	LoadOnExisting(context.Context, LoadRequest) error
	Seek(context.Context, int) error
	Status(context.Context) (CastStatus, error)
}

// AirPlayTransport is the AirPlay surface used by the monitor and seek engine.
// LoadOnExisting replaces the current item on the open session.
type AirPlayTransport interface {
	LoadOnExisting(context.Context, LoadRequest) error
	Seek(context.Context, int) error
	Status(context.Context) (AirPlayStatus, error)
}

// Transport is the controller-facing common renderer surface.
type Transport interface {
	Load(context.Context, LoadRequest) error
	Play(context.Context) error
	Pause(context.Context) error
	Stop(context.Context) error
	Close(context.Context) error
	Volume(context.Context) (int, error)
	SetVolume(context.Context, int) error
	SetMute(context.Context, bool) error
}

type MediaServer interface {
	Start(context.Context, ServerRequest) (MediaRoute, error)
	Stop(context.Context) error
	Add(context.Context, RouteRequest) (MediaRoute, error)
	Remove(context.Context, string) error
}

// SourceOpener returns a fresh, already-confined handle. Callers must never
// derive filesystem access from renderer routes or display names.
type SourceOpener func(context.Context) (io.ReadSeekCloser, time.Time, error)

type Clock interface {
	NewTicker(time.Duration) Ticker
	NewTimer(time.Duration) Timer
}

type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

type Random interface {
	Read([]byte) (int, error)
}

type Position struct {
	TrackURI string
	Current  int
	Duration int
}

type CastStatus struct {
	PlayerState string
	Current     int
	Duration    int
	ContentType string
	MediaTitle  string
}

// AirPlayStatus uses the Chromecast vocabulary: PlayerState is BUFFERING,
// PLAYING, PAUSED or IDLE; IdleReason is FINISHED, ERROR or CANCELLED.
// Times are whole seconds on the item timeline. ItemID changes per loaded item.
type AirPlayStatus struct {
	PlayerState string
	IdleReason  string
	Current     int
	Duration    int
	SeekableEnd int
	ItemID      uint64
	Live        bool
	// Volume (0..100) and Muted are valid when VolumeKnown; a receiver left
	// at its lowest level reports Muted.
	Volume      int
	VolumeKnown bool
	Muted       bool
}

type LoadRequest struct {
	MediaURL           string
	MediaType          string
	SubtitleURL        string
	TorrentSubtitleURL string
	Start              int
	Duration           float64
	Seekable           bool
	Transcode          bool
	// Live marks an endless stream; Chromecast shows it as LIVE.
	Live bool
	// VODHLS: MediaURL is a server-produced VOD playlist of fMP4 segments
	// (MediaRoute.VODHLS).
	VODHLS      bool
	Metadata    metadata.Media
	ArtworkData []byte
}

type ServerRequest struct {
	Media SourceOpener
	// SourcePath names what Media opens to FFmpeg, which seeks it itself:
	// a local file or a torrent logical path. SourceType is its MIME type,
	// MediaType being that of the served form. Empty for live sources and
	// for a restart (a seek) of a session that began progressive, which
	// keeps that form instead of VOD HLS.
	SourcePath  string
	SourceType  string
	MediaExt    string
	MediaType   string
	Subtitle    SourceOpener
	SubtitleExt string
	Transcode   bool
	// ForceSDR: an AirPlay server tone-maps HDR video to SDR (the retry of
	// HDR output the receiver never started).
	ForceSDR     bool
	SeekOffset   int
	Duration     float64
	BurnSubtitle bool
	// AudioTrack is a one-based source audio stream; zero keeps the default.
	AudioTrack    int
	Target        Device
	TorrentSource mediasource.Source
	// Live relays an endless network stream in place of Media.
	Live *LiveSource
	// ImageDuration is the image auto-skip interval, 0 when off. AirPlay
	// renders stills as video that must outlast it.
	ImageDuration time.Duration
}

// LiveSource is an endless http(s) stream such as internet radio. The media
// server opens it once per renderer request; OnTitle receives ICY track titles
// parsed from that connection.
type LiveSource struct {
	URL     string
	OnTitle func(string)
	// Country is the station's ISO 3166 code, if known.
	Country string
}

type RouteRequest struct {
	ID        string
	Open      SourceOpener
	Extension string
	MediaType string
	Contents  []byte
}

type MediaRoute struct {
	URL                string
	SubtitleURL        string
	ID                 string
	SubtitleID         string
	TorrentSubtitleURL string
	TorrentSubtitleID  string
	// Set when the server changed the media form (e.g. HLS for AirPlay);
	// zero values keep the request's own.
	MediaType string
	Duration  float64
	Seekable  bool
	// Offset: source seconds at receiver position 0 for a server-produced
	// stream (the keyframe a remux restart really begins at, 0 included).
	// Without HasOffset it is the requested SeekOffset.
	Offset    float64
	HasOffset bool
	// Transcoded: the server re-encodes the media while serving it (AirPlay
	// HLS), even when the request did not ask to transcode.
	Transcoded bool
	// HDR: the AirPlay output keeps HDR; a receiver that never starts it
	// may play it with ServerRequest.ForceSDR.
	HDR bool
	// VODHLS: the server serves a Chromecast transcode as a complete VOD
	// playlist of fMP4 segments. The receiver reads the duration from it
	// and seeks natively, so the cast is tracked like direct play.
	VODHLS bool
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTicker(d time.Duration) Ticker { return realTicker{time.NewTicker(d)} }
func (realClock) NewTimer(d time.Duration) Timer   { return realTimer{time.NewTimer(d)} }

type realTicker struct{ *time.Ticker }

func (t realTicker) C() <-chan time.Time { return t.Ticker.C }

type realTimer struct{ *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.Timer.C }
