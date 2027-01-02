package utils

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// A Chromecast refuses HLS variants whose RESOLUTION exceeds its HDMI output,
// even the only one, though it plays and downscales the same video. The output
// may be 720p (the "Automatic" setting can pick it) and is unknown to the
// sender. Shaka, the receiver's player, only checks sizes above 1280x720
// (canCastDisplayType_ in lib/polyfill/media_capabilities.js), so go2tv's
// single variant never advertises more than that. The picture sent is not
// scaled.
const (
	chromecastMaxAdvertisedWidth  = 1280
	chromecastMaxAdvertisedHeight = 720
	// The screencast capture is H.264 Main and AAC LC.
	screencastVideoCodec = "avc1.4D4028"
	screencastAudioCodec = "mp4a.40.2"
)

// chromecastAdvertisedResolution fits width x height in 1280x720, keeping the
// aspect ratio; "" without a size.
func chromecastAdvertisedResolution(width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	if width > chromecastMaxAdvertisedWidth {
		width, height = chromecastMaxAdvertisedWidth, max(height*chromecastMaxAdvertisedWidth/width, 1)
	}
	if height > chromecastMaxAdvertisedHeight {
		width, height = max(width*chromecastMaxAdvertisedHeight/height, 1), chromecastMaxAdvertisedHeight
	}
	return fmt.Sprintf("%dx%d", width, height)
}

// WriteChromecastScreencastMaster writes, next to the live playlist of a
// screencast in dir, the master playlist a Chromecast must LOAD instead of it.
// It returns its name. The size comes from the capture: the receiver
// stretches the picture to the advertised aspect ratio.
func WriteChromecastScreencastMaster(ctx context.Context, ffmpegPath, dir, playlist string) (string, error) {
	live, err := readMediaPlaylist(filepath.Join(dir, playlist))
	if err != nil {
		return "", fmt.Errorf("WriteChromecastScreencastMaster: %w", err)
	}
	if len(live.segments) == 0 {
		return "", fmt.Errorf("WriteChromecastScreencastMaster: no segments: %w", ErrInvalidInput)
	}
	streams, err := GetMediaStreamsContext(ctx, ffmpegPath, filepath.Join(dir, live.segments[0].uri))
	if err != nil {
		return "", fmt.Errorf("WriteChromecastScreencastMaster: %w", err)
	}
	if streams.Video == nil || streams.Video.Width <= 0 || streams.Video.Height <= 0 {
		return "", fmt.Errorf("WriteChromecastScreencastMaster: no video size: %w", ErrInvalidInput)
	}
	codecs := screencastVideoCodec
	if len(streams.Audio) > 0 {
		codecs += "," + screencastAudioCodec
	}
	master := masterPlaylist(hlsVariant{
		uri:        playlist,
		codecs:     codecs,
		bandwidth:  chromecastHLSBandwidth,
		resolution: chromecastAdvertisedResolution(streams.Video.Width, streams.Video.Height),
	}, nil)
	if err := os.WriteFile(filepath.Join(dir, ChromecastHLSPlaylist), master, 0o600); err != nil {
		return "", fmt.Errorf("WriteChromecastScreencastMaster: %w", err)
	}
	return ChromecastHLSPlaylist, nil
}
