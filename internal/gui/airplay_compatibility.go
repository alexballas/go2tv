package gui

import (
	"context"
	"path/filepath"
	"strings"

	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/utils"
)

// airplayCompatKey identifies an AirPlay probe result.
type airplayCompatKey struct {
	path, ffmpeg string
}

type airplayCompatProbe struct {
	key    airplayCompatKey
	cancel context.CancelFunc
}

// airplayExtractedSubtitle stands for the file an embedded text track is
// extracted to once a cast starts (airplayNoteInput).
const airplayExtractedSubtitle = "embedded.srt"

// airplayCompatStreams probes a file; a test seam.
var airplayCompatStreams = utils.GetMediaStreamsContext

// airplayCompatibilityPending reports a running probe of the selected media
// for AirPlay, which only the readiness note waits for. Called on the UI
// thread.
func (s *FyneScreen) airplayCompatibilityPending() bool {
	if s.selectedDeviceType != devices.DeviceTypeAirPlay {
		return false
	}
	key := airplayCompatKey{airplayCompatMediaKey(s), s.ffmpegPath}
	rt := airplayRT(s)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.compatProbe != nil && rt.compatProbe.key == key
}

// checkAirPlayCompatibility probes path in the background for the readiness
// note on how AirPlay will play it. It leaves Transcode alone: casts decide per
// file, and a ticked box would also re-encode later files that only need a
// remux. Results are cached per file, without the user's choices: the note
// adds those.
func checkAirPlayCompatibility(screen *FyneScreen, path string) {
	fyne.Do(func() {
		ffmpeg, deviceType := screen.ffmpegPath, screen.selectedDeviceType
		if deviceType != devices.DeviceTypeAirPlay || path == "" || strings.Contains(path, "://") || screen.selectedDevice.isAudioOnly {
			// Speakers play what go2tv decodes: no remux or transcode.
			return
		}
		kind := mediamodel.KindForPath(path)
		switch kind {
		case mediamodel.MediaKindVideo, mediamodel.MediaKindAudio:
		default:
			// Images always render a still; nothing to probe.
			return
		}
		key := airplayCompatKey{path, ffmpeg}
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
		ctx, cancel, done, ok := screen.workers.begin(screen.torrent.ctx)
		if !ok {
			rt.mu.Unlock()
			return
		}
		probe := &airplayCompatProbe{key: key, cancel: cancel}
		rt.compatProbe = probe
		rt.mu.Unlock()
		setPlayPauseView("", screen)

		go func() {
			defer done()
			// FFmpeg and missing torrent pieces stay off the UI thread.
			streams, err := airplayCompatStreams(ctx, ffmpeg, path)
			in := utils.AirPlayDecisionInput{
				Streams: streams,
				Ext:     filepath.Ext(path),
				Kind:    string(kind),
			}
			d := utils.AirPlayDecide(in)
			in.LateBFrames = utils.AirPlayCheckCopy(ctx, ffmpeg, path, in, d).Mode != d.Mode
			if err == nil {
				err = ctx.Err()
			}
			rt.mu.Lock()
			current := rt.compatProbe == probe
			if current {
				rt.compatProbe = nil
				if err == nil {
					if rt.compat == nil {
						rt.compat = make(map[airplayCompatKey]utils.AirPlayDecisionInput)
					}
					rt.compat[key] = in
				}
			}
			rt.mu.Unlock()
			cancel()
			if !current {
				return
			}
			fyne.Do(func() { setPlayPauseView("", screen) })
		}()
	})
}

// airplayCompatibilityNote says how AirPlay will play the selected media,
// for the readiness label; "" when it plays as-is or is unknown. Called on
// the UI thread.
func airplayCompatibilityNote(screen *FyneScreen) string {
	if screen.selectedDeviceType != devices.DeviceTypeAirPlay || screen.selectedDevice.isAudioOnly {
		return ""
	}
	if screen.airplayCompatibilityPending() {
		return lang.L("Checking media compatibility…")
	}
	key := airplayCompatKey{airplayCompatMediaKey(screen), screen.ffmpegPath}
	rt := airplayRT(screen)
	rt.mu.Lock()
	probed, ok := rt.compat[key]
	rt.mu.Unlock()
	if !ok {
		return ""
	}
	in := airplayNoteInput(screen, probed.Streams)
	in.Burn = fyne.CurrentApp().Preferences().Bool(chromecastBurnSubtitlesPref)
	switch d := airplaymedia.Expect(airplayBaseRequest(screen, in), probed); {
	case d.Mode == utils.AirPlayRemux, d.Mode == utils.AirPlayAudioFile && d.AudioCopy:
		return lang.L("Will remux for AirPlay")
	case d.Mode == utils.AirPlayTranscode:
		return lang.L("Will transcode for AirPlay")
	case d.Mode == utils.AirPlayAudioFile:
		return lang.L("Will convert audio for AirPlay")
	}
	return ""
}
