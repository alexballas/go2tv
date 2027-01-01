package gui

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"

	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/radiobrowser"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/utils"
)

// subtitleKindForInput classifies typed media input (URL, file name or
// radio stream) for subtitle availability. Radio is always audio, whatever
// its URL looks like; URL queries don't hide the extension.
func (s *FyneScreen) subtitleKindForInput(input string) mediamodel.MediaKind {
	input = strings.TrimSpace(input)
	if _, radio := s.radioStationForURL(input); radio {
		return mediamodel.MediaKindAudio
	}
	if strings.Contains(input, "://") {
		if u, err := url.Parse(input); err == nil {
			input = u.Path
		}
	}
	return mediamodel.KindForPath(input)
}

// radioStationForURL prevents stale radio metadata affecting a pasted URL/file.
func (s *FyneScreen) radioStationForURL(mediaURL string) (radiobrowser.Station, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	station := s.radioSelected
	return station, station.UUID != "" && station.StreamURL() == strings.TrimSpace(mediaURL)
}

// radioCountry is the ISO code of the selected station's country, if known.
func (s *FyneScreen) radioCountry(mediaURL string) string {
	station, _ := s.radioStationForURL(mediaURL)
	return station.CountryCode
}

func (s *FyneScreen) radioMediaType(mediaURL, inferred string, transcode bool) string {
	station, ok := s.radioStationForURL(mediaURL)
	if !ok {
		return inferred
	}
	if !transcode && (station.HLS == 1 || utils.IsHLSStream(mediaURL, inferred)) {
		return "application/vnd.apple.mpegurl"
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(inferred)), "audio/") {
		return inferred
	}
	return station.MediaType()
}

func (s *FyneScreen) radioTitle(mediaURL string) string {
	station, ok := s.radioStationForURL(mediaURL)
	if !ok {
		return ""
	}
	return station.Name
}

func (s *FyneScreen) radioMediaMetadata(mediaURL, fallbackTitle, listenAddress string, asset *metadata.ArtworkAsset) metadata.Media {
	station, selected := s.radioStationForURL(mediaURL)
	if selected {
		fallbackTitle = station.Name
	}
	mediaMetadata := guiMediaMetadata(fallbackTitle, listenAddress, asset)
	mediaMetadata.AudioOnly = selected
	return mediaMetadata
}

func (s *FyneScreen) radioDirectHLSURL(mediaURL, mediaType string, transcode bool) string {
	station, selected := s.radioStationForURL(mediaURL)
	if !selected || transcode || !utils.IsHLSStream(mediaURL, mediaType) {
		return ""
	}
	// Preserve the origin for relative playlists and segment URLs.
	return station.StreamURL()
}

// radioStartError names the likely cause when a selected station fails to open.
func (s *FyneScreen) radioStartError(mediaURL string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := s.radioStationForURL(mediaURL); !ok {
		// Not the device: without this, a dead URL reads as "check the TV".
		return withUserMessage(lang.L("Could not open the media URL. Check the address and your connection."), err)
	}
	return withUserMessage(lang.L("Station offline or unreachable"), err)
}

// radioStationPlaying marks the station currently cast in the list.
func (s *FyneScreen) radioStationPlaying(uuid string) bool {
	state := s.getScreenState()
	if uuid == "" || s.MediaText == nil || state != "Playing" && state != "Paused" {
		return false
	}
	station, ok := s.radioStationForURL(s.MediaText.Text)
	return ok && station.UUID == uuid
}

func (s *FyneScreen) reportRadioPlayback(mediaURL string) {
	s.startRadioSongMonitor(mediaURL)
	station, ok := s.radioStationForURL(mediaURL)
	if !ok || s.radio == nil {
		return
	}
	fyne.Do(func() { s.radio.recordRecent(station) })
	go func() {
		ctx, cancel := context.WithTimeout(s.radio.parentCtx, 8*time.Second)
		defer cancel()
		s.logRadioError("click", s.radio.client.Click(ctx, station.UUID))
	}()
}

func (r *radioView) useRadioStation() {
	if r.selected < 0 || r.selected >= len(r.stations) || r.selectPending {
		return
	}
	station := r.stations[r.selected]
	if station.StreamURL() == "" {
		r.status.SetText(lang.L("Invalid station URL"))
		return
	}
	if err := r.screen.validateRadioSelection(); err != nil {
		r.status.SetText(err.Error())
		return
	}
	// Switching stations mid-cast continues on the new one; otherwise the
	// station only becomes the source, since no device may be selected yet.
	resume := r.screen.getScreenState() == "Playing" && r.screen.selectedDevice.addr != ""
	r.screen.cancelQueuedRadioPlayback()
	r.selectPending = true
	r.refreshRadioSelection()
	r.status.SetText(lang.L("Selecting station…"))
	ctx := r.ctx
	// Saved entries can outlive a station's stream URL or artwork.
	refreshFavorite := r.mode != radioModeSearch || r.isFavorite(station.UUID)
	asset, _, cached := r.artwork.lookup(station.Icon())
	cached = cached && asset != nil
	previous, sameRadio := r.screen.radioStationForURL(r.screen.MediaText.Text)
	go func() {
		if refreshFavorite {
			refreshCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			refreshed, err := r.client.Station(refreshCtx, station.UUID)
			cancel()
			if err == nil {
				if refreshed.Icon() != station.Icon() {
					cached = false
					asset = nil
				}
				station = refreshed
			} else if ctx.Err() == nil {
				r.screen.logRadioError("refresh favorite", err)
			}
		}
		if ctx.Err() != nil {
			return
		}
		switching := !sameRadio || previous.UUID != station.UUID || previous.StreamURL() != station.StreamURL()
		replace := false
		if switching {
			// Validate before stopping so a refused selection keeps playback.
			var err error
			fyne.DoAndWait(func() { err = r.screen.validateRadioSelection() })
			if err != nil {
				fyne.Do(func() {
					if r.ctx != ctx {
						return
					}
					r.selectPending = false
					r.status.SetText(err.Error())
					r.refreshRadioSelection()
				})
				return
			}
			// Chromecast swaps stations with one LOAD on the running receiver;
			// AirPlay loads the new station on its client.
			replace = resume && sameRadio && (r.screen.chromecastRadioReplaceable() || r.screen.airplayRadioReplaceable())
			if !replace {
				stopActionSync(r.screen)
			}
		}
		fyne.Do(func() {
			if ctx.Err() != nil || r.ctx != ctx {
				return
			}
			r.selectPending = false
			if err := r.screen.validateRadioSelection(); err != nil {
				r.status.SetText(err.Error())
				r.refreshRadioSelection()
				return
			}
			r.screen.selectRadioStation(station)
			if cached {
				r.screen.setSelectedRadioArtwork(station, asset)
			} else {
				r.screen.previewRadioArtwork(nil)
			}
			if r.modal != nil {
				r.modal.Hide()
			}
			if !cached && !station.Icon().Empty() {
				r.screen.loadSelectedRadioArtwork(r.parentCtx, station)
			}
			switch {
			case replace:
				r.screen.replaceRadioStation()
			case switching && resume:
				r.screen.playRadioStation()
			}
		})
	}()
}

// airplayRadioReplaceable reports a playing AirPlay cast on the selected
// receiver whose client the next station can reuse (no redial, no macOS
// accept prompt).
func (s *FyneScreen) airplayRadioReplaceable() bool {
	if done := s.cancelPlaybackStartup(); done != nil {
		<-done
	}
	if s.getScreenState() != "Playing" {
		return false
	}
	return airplayClientOwnsDevice(s.activeAirPlayClient(), s.selectedDevice)
}

func (s *FyneScreen) resetRadioSelection(station radiobrowser.Station) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.radioSelected = station
	s.radioArtworkResolved = station.Icon().Empty()
	s.radioArtwork = nil
	s.currentArtworkIdentity = radioArtworkIdentity(station)
	s.currentArtwork = nil
}

func (s *FyneScreen) logRadioError(action string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || s.Debug == nil {
		return
	}
	_, _ = fmt.Fprintf(s.Debug, "radio %s: %v\n", action, err)
}
