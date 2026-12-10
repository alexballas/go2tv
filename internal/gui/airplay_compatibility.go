package gui

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/mediamodel"
	"go2tv.app/go2tv/v2/utils"
)

// airplayCompatKey identifies a probe result. The device type keeps a
// Chromecast check of the same file from standing in for AirPlay.
type airplayCompatKey struct {
	path, deviceType, ffmpeg string
}

type airplayCompatProbe struct {
	key    airplayCompatKey
	cancel context.CancelFunc
}

// airplayCompatStreams probes a file; a test seam.
var airplayCompatStreams = utils.GetMediaStreamsContext

// airplayCompatibilityPending reports a running probe of the selected media
// for AirPlay; Cast waits for it. Called on the UI thread.
func (s *FyneScreen) airplayCompatibilityPending() bool {
	if s.selectedDeviceType != devices.DeviceTypeAirPlay {
		return false
	}
	key := airplayCompatKey{airplayCompatMediaKey(s), devices.DeviceTypeAirPlay, s.ffmpegPath}
	rt := airplayRT(s)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.compatProbe != nil && rt.compatProbe.key == key
}

// checkAirPlayCompatibility probes path in the background and decides how
// AirPlay plays it. Only a transcode ticks Transcode (a remux is automatic
// and cheap); a user's later choice is kept. Results are cached per file.
func checkAirPlayCompatibility(screen *FyneScreen, path string) {
	fyne.Do(func() {
		ffmpeg, deviceType := screen.ffmpegPath, screen.selectedDeviceType
		if deviceType != devices.DeviceTypeAirPlay || path == "" || strings.Contains(path, "://") {
			return
		}
		kind := mediamodel.KindForPath(path)
		switch kind {
		case mediamodel.MediaKindVideo, mediamodel.MediaKindAudio:
		default:
			// Images always render a still; nothing to probe.
			return
		}
		key := airplayCompatKey{path, deviceType, ffmpeg}
		rt := airplayRT(screen)
		rt.mu.Lock()
		if _, done := rt.compat[key]; done || (rt.compatProbe != nil && rt.compatProbe.key == key) {
			rt.mu.Unlock()
			return
		}
		if old := rt.compatProbe; old != nil {
			old.cancel()
			rt.compatProbe = nil
		}
		parent := screen.torrent.ctx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel, done, ok := screen.workers.begin(parent)
		if !ok {
			rt.mu.Unlock()
			return
		}
		probe := &airplayCompatProbe{key: key, cancel: cancel}
		rt.compatProbe = probe
		rt.mu.Unlock()
		transcode := screen.Transcode
		setPlayPauseView("", screen)

		go func() {
			defer done()
			// FFmpeg and missing torrent pieces stay off the UI thread.
			streams, err := airplayCompatStreams(ctx, ffmpeg, path)
			d := utils.AirPlayDecide(utils.AirPlayDecisionInput{
				Streams: streams,
				Ext:     filepath.Ext(path),
				Kind:    string(kind),
			})
			if err == nil {
				err = ctx.Err()
			}
			rt.mu.Lock()
			current := rt.compatProbe == probe
			if current {
				rt.compatProbe = nil
				if err == nil {
					if rt.compat == nil {
						rt.compat = make(map[airplayCompatKey]utils.AirPlayDecision)
					}
					rt.compat[key] = d
				}
			}
			rt.mu.Unlock()
			cancel()
			if !current {
				return
			}
			fyne.Do(func() {
				defer setPlayPauseView("", screen)
				if err != nil || airplayCompatMediaKey(screen) != path ||
					screen.selectedDeviceType != deviceType || screen.ffmpegPath != ffmpeg {
					return
				}
				if d.Mode == utils.AirPlayTranscode && !screen.Transcode && screen.Transcode == transcode &&
					screen.TranscodeCheckBox != nil {
					screen.TranscodeCheckBox.SetChecked(true)
					screen.Transcode = true
				}
			})
		}()
	})
}

// airplayCompatibilityNote says how AirPlay will play the selected media,
// for the readiness label; "" when it plays as-is or is unknown. Called on
// the UI thread.
func airplayCompatibilityNote(screen *FyneScreen) string {
	if screen.selectedDeviceType != devices.DeviceTypeAirPlay {
		return ""
	}
	if screen.airplayCompatibilityPending() {
		return lang.L("Checking media compatibility…")
	}
	key := airplayCompatKey{airplayCompatMediaKey(screen), devices.DeviceTypeAirPlay, screen.ffmpegPath}
	rt := airplayRT(screen)
	rt.mu.Lock()
	d, ok := rt.compat[key]
	rt.mu.Unlock()
	if !ok {
		return ""
	}
	switch d.Mode {
	case utils.AirPlayRemux:
		return lang.L("Will remux for AirPlay")
	case utils.AirPlayTranscode:
		return lang.L("Will transcode for AirPlay")
	case utils.AirPlayAudioFile:
		return lang.L("Will convert audio for AirPlay")
	}
	return ""
}
