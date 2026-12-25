//go:build !(android || ios)

package gui

import (
	"path/filepath"
	"strings"

	ttwidget "github.com/alexballas/fyne-tooltip/widget"
	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/driver/desktop"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/metadata"
)

// Keep the status on one line; reveal the filename only when truncated.
type playbackStatusLabel struct {
	ttwidget.Label
	filename string
}

func newPlaybackStatusLabel(text string) *playbackStatusLabel {
	label := &playbackStatusLabel{}
	label.Text = text
	label.ExtendBaseWidget(label)
	return label
}

func (l *playbackStatusLabel) MouseIn(e *desktop.MouseEvent) {
	l.SetToolTip("")
	available := l.Size().Width - 2*theme.SizeForWidget(theme.SizeNameInnerPadding, l)
	width := fyne.MeasureText(l.Text, theme.SizeForWidget(theme.SizeNameText, l), l.TextStyle).Width
	if l.filename != "" && available > 0 && width > available {
		l.SetToolTip(l.filename)
	}
	l.Label.MouseIn(e)
}

// Called on the UI thread; keep all playback slots present in every state.
func (s *FyneScreen) refreshPlaybackReadiness() {
	if s.SlideBar != nil {
		s.SlideBar.Enable()
	}
	if s.playbackStatus == nil {
		return
	}
	state := s.getScreenState()
	active := state == "Playing" || state == "Paused"
	status := lang.L("Ready to cast")
	toolTip := ""
	airplayHint := s.airplayStatusText()
	switch {
	case airplayHint != "":
		// Connecting, approval on the receiver, pairing or loading an item;
		// each hint already names the device.
		status = airplayHint
		toolTip = status
	case active:
		status = lang.L(state)
	case s.playbackStartupPending() || s.torrentPlaybackPending() || s.dlnaPlaybackPending():
		status = lang.L("Loading media…")
		toolTip = status
	case s.selectedDevice.addr == "":
		status = lang.L("Select a device")
		toolTip = status
		s.PlayPause.Disable()
	case s.chromecastCompatibilityPending():
		status = lang.L("Checking media compatibility…")
		toolTip = status
	case s.airplayCompatibilityPending():
		// Cast waits for the AirPlay decision (it may tick Transcode).
		status = lang.L("Checking media compatibility…")
		toolTip = status
		s.PlayPause.Disable()
	case s.mediafile == "" && s.MediaText.Text == "" && !s.Screencast && !(s.rtmpServerCheck != nil && s.rtmpServerCheck.Checked):
		status = lang.L("Choose media to cast")
		toolTip = status
		s.PlayPause.Disable()
	default:
		if note := airplayCompatibilityNote(s); note != "" {
			status = note
		}
	}
	if s.playPauseToolTip != nil {
		s.playPauseToolTip.SetToolTip(toolTip)
	}
	device := s.selectedDevice
	if active {
		if playingDevice := s.getActiveDevice(); playingDevice.addr != "" {
			device = playingDevice
		}
	}
	if device.addr != "" && airplayHint == "" {
		status += " · " + device.name
	}
	s.playbackStatus.filename = ""
	s.playbackStatus.SetToolTip("")
	if mediaPath := s.nowPlayingPath(); mediaPath != "" {
		s.playbackStatus.filename = metadata.StripBidiControls(filepath.Base(mediaPath))
		if station, song, _, selected := s.radioNowPlaying(mediaPath); selected {
			s.playbackStatus.filename = station.Name
			if song != "" {
				s.playbackStatus.filename = song
			}
		}
		status += " · " + s.playbackStatus.filename
	}
	s.playbackStatus.SetText(status)
	if !s.renderGate.remoteLeaseHeld() && s.Stop != nil {
		if active || s.getActiveDevice().addr != "" || s.playbackStartupPending() || s.torrentPlaybackPending() || strings.HasPrefix(s.castingMediaType, "image/") || s.Screencast || s.rtmpServer != nil ||
			s.airplayOwnsProgress() {
			s.Stop.Enable()
		} else {
			s.Stop.Disable()
		}
	}
	if !s.renderGate.remoteLeaseHeld() {
		// A receiver without AirPlay volume control keeps its buttons off.
		volume := s.selectedDeviceType != devices.DeviceTypeAirPlay || !s.airplayVolumeIsUnsupported()
		for _, button := range []*widget.Button{s.VolumeUp, s.VolumeDown, s.MuteUnmute} {
			switch {
			case button == nil:
			case volume:
				button.Enable()
			default:
				button.Disable()
			}
		}
	}
	if s.mpris != nil {
		s.mpris.refresh()
	}
}

func (s *FyneScreen) progressSeekingAllowed() bool {
	return !strings.HasPrefix(s.castingMediaType, "image/") && !s.Screencast && s.rtmpServer == nil && !s.renderGate.remoteLeaseHeld()
}
