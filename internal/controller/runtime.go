package controller

import (
	"context"
	"io"
	"time"

	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/playback"
	"go2tv.app/go2tv/v2/internal/playbackadapter"
	"go2tv.app/go2tv/v2/utils"
)

// RuntimeConfig composes production protocol adapters without server/UI wiring.
type RuntimeConfig struct {
	ParentContext     context.Context
	MediaServer       playback.MediaServer
	Callbacks         *playbackadapter.CallbackBridge
	LogOutput         io.Writer
	DLNADelay         int
	DiscoveryInterval time.Duration
	OperationTimeout  time.Duration
	Logger            EventLogger
	Artwork           *ArtworkCache
	DurationProbe     func(context.Context, playback.SourceOpener) (float64, error)
	AudioTracksProbe  func(context.Context, playback.SourceOpener) ([]utils.AudioTrack, error)
	// Discovery overrides the default scanner-backed discovery service when
	// non-nil. GUI-managed children inject a pipe-fed discovery here; nil
	// keeps the standalone SSDP/mDNS construction.
	Discovery playback.Discovery
	// AirPlayStore holds AirPlay pairings shared with the GUI and CLI; nil
	// means receivers that need a PIN fail with ErrPairingRequired.
	AirPlayStore airplaycreds.Store
	// FFmpegPath decodes AirPlay speaker audio; empty is the platform default.
	FFmpegPath string
}

// NewRuntimeConfig builds a Config backed by production discovery, transport,
// and monitor adapters. It does not start them; New does.
func NewRuntimeConfig(cfg RuntimeConfig) Config {
	discovery := cfg.Discovery
	if discovery == nil {
		discovery = playback.NewDiscoveryService(playbackadapter.Scanner{DLNADelay: cfg.DLNADelay}, nil, nil, cfg.DiscoveryInterval)
	}
	factory := &playbackadapter.Factory{LogOutput: cfg.LogOutput, CallbackURL: callbackURLProvider(cfg.MediaServer), Callbacks: cfg.Callbacks, AirPlayStore: cfg.AirPlayStore, FFmpegPath: cfg.FFmpegPath}
	if logger := cfg.Logger; logger != nil {
		factory.AirPlayAcceptPrompt = func(device playback.Device) {
			logger.Info("Accept the AirPlay request on " + device.Name)
		}
	}
	return Config{ParentContext: cfg.ParentContext, Discovery: discovery, TransportFactory: factory, MediaServer: cfg.MediaServer, Artwork: cfg.Artwork, RunMonitor: playbackadapter.RunMonitor, DurationProbe: cfg.DurationProbe, AudioTracksProbe: cfg.AudioTracksProbe, OperationTimeout: cfg.OperationTimeout, Logger: cfg.Logger}
}

func callbackURLProvider(server playback.MediaServer) playbackadapter.CallbackURLProvider {
	provider, _ := server.(playbackadapter.CallbackURLProvider)
	return provider
}
