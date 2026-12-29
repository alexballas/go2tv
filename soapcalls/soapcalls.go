package soapcalls

import (
	"context"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/utils"
)

type Options struct {
	LogOutput              io.Writer
	Ctx                    context.Context
	DMR                    string
	Media                  string
	Subs                   string
	Mtype                  string
	ListenAddr             string
	FFmpegPath             string
	FFmpegSubsPath         string
	FFmpegEmbeddedSubtitle *utils.EmbeddedSubtitle
	// FFmpegAudioTrack is a one-based source audio stream; zero keeps the default.
	FFmpegAudioTrack int
	Transcode        bool
	Seek             bool
	FFmpegSeek       int
	Metadata         metadata.Media
	TorrentSource    mediasource.Source
}

// NewTVPayload creates a new TVPayload based on the provided options.
// It initializes the context if not already set, extracts UPnP service URLs,
// generates a random callback path, and determines the listen address.
// It returns a pointer to the created TVPayload or an error if any step fails.
func NewTVPayload(o *Options) (*TVPayload, error) {
	ctx := o.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	upnpServicesURLs, err := DMRextractor(ctx, o.DMR)
	if err != nil {
		return nil, err
	}

	callbackPath, err := utils.RandomString()
	if err != nil {
		return nil, err
	}

	listenAddress, err := PinnedListenAddress(upnpServicesURLs.PinnedIP)
	if err != nil {
		return nil, err
	}

	baseURL := utils.ListenBaseURL(listenAddress)

	return &TVPayload{
		ctx:                         ctx,
		listenAddress:               listenAddress,
		ControlURL:                  upnpServicesURLs.AvtransportControlURL,
		EventURL:                    upnpServicesURLs.AvtransportEventSubURL,
		RenderingControlURL:         upnpServicesURLs.RenderingControlURL,
		ConnectionManagerURL:        upnpServicesURLs.ConnectionManagerURL,
		PinnedIP:                    upnpServicesURLs.PinnedIP,
		CallbackURL:                 baseURL + "/" + callbackPath,
		MediaURL:                    baseURL + "/" + utils.ConvertFilename(o.Media),
		SubtitlesURL:                baseURL + "/" + utils.ConvertFilename(o.Subs),
		MediaType:                   o.Mtype,
		MediaPath:                   o.Media,
		CurrentTimers:               make(map[string]*time.Timer),
		MediaRenderersStates:        make(map[string]*States),
		InitialMediaRenderersStates: make(map[string]bool),
		Transcode:                   o.Transcode,
		FFmpegPath:                  o.FFmpegPath,
		FFmpegSubsPath:              o.FFmpegSubsPath,
		FFmpegEmbeddedSubtitle:      copyEmbeddedSubtitle(o.FFmpegEmbeddedSubtitle),
		TorrentSource:               o.TorrentSource,
		FFmpegAudioTrack:            o.FFmpegAudioTrack,
		FFmpegSeek:                  o.FFmpegSeek,
		Seekable:                    o.Seek,
		LogOutput:                   o.LogOutput,
		Metadata:                    o.Metadata,
	}, nil
}

// ListenAddress returns the address to serve media from. NewTVPayload sets it,
// with the zone a link-local IPv6 address needs; otherwise it's the host of
// MediaURL, which has no zone.
func (p *TVPayload) ListenAddress() string {
	if p.listenAddress != "" {
		return p.listenAddress
	}
	mediaUrl, _ := url.Parse(p.MediaURL)
	return mediaUrl.Host
}

func (p *TVPayload) SetContext(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctx = ctx
}

// Context returns the current playback context for subtitle preparation.
func (p *TVPayload) Context() context.Context {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.ctx == nil {
		return context.Background()
	}
	return p.ctx
}

// SetAVTransportURI invokes the fallback-preserving URI load path.
func (p *TVPayload) SetAVTransportURI() error { return p.setAVTransportSoapCall() }

// SetNextAVTransportURI invokes the existing next-URI compatibility path.
func (p *TVPayload) SetNextAVTransportURI(clear bool) error {
	return p.setNextAVTransportSoapCall(clear)
}

// SubscriptionIDs returns a snapshot of active renderer subscription IDs.
func (p *TVPayload) SubscriptionIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	ids := make([]string, 0, len(p.MediaRenderersStates))
	for id := range p.MediaRenderersStates {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// SetTranscodeSeek publishes one coherent seek/caption configuration. Callers
// must use this method instead of changing FFmpeg fields during playback.
func (p *TVPayload) SetTranscodeSeek(seconds int, subsPath string, embedded *utils.EmbeddedSubtitle) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.FFmpegSeek = seconds
	p.FFmpegSubsPath = subsPath
	p.FFmpegEmbeddedSubtitle = copyEmbeddedSubtitle(embedded)
}

// TranscodeOptionsSnapshot returns independent options for one HTTP request.
// Existing streams retain their configuration while a seek publishes new options.
func (p *TVPayload) TranscodeOptionsSnapshot() *utils.TranscodeOptions {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return &utils.TranscodeOptions{
		FFmpegPath: p.FFmpegPath, SubsPath: p.FFmpegSubsPath,
		AudioOnly:   strings.HasPrefix(p.MediaType, "audio/"),
		SeekSeconds: p.FFmpegSeek, SubtitleSize: utils.SubtitleSizeMedium,
		TorrentSource: p.TorrentSource, LogOutput: p.LogOutput,
		EmbeddedSubtitle: copyEmbeddedSubtitle(p.FFmpegEmbeddedSubtitle),
		AudioTrack:       p.FFmpegAudioTrack,
	}
}

func copyEmbeddedSubtitle(embedded *utils.EmbeddedSubtitle) *utils.EmbeddedSubtitle {
	if embedded == nil {
		return nil
	}
	copied := *embedded
	return &copied
}

// SetAVTransportURIContext loads a URI without changing playback lifetime.
func (p *TVPayload) SetAVTransportURIContext(ctx context.Context) error {
	return p.setAVTransportSoapCallContext(ctx)
}

func (p *TVPayload) SetNextAVTransportURIContext(ctx context.Context, clear bool) error {
	return p.setNextAVTransportSoapCallContext(ctx, clear)
}
