package gui

import "go2tv.app/go2tv/v3/devices"

// playbackTarget is a device with what it takes to cast to it. A cast's target
// need not be the selected device.
type playbackTarget struct {
	device               devType
	controlURL           string
	eventURL             string
	renderingControlURL  string
	connectionManagerURL string
	pinnedIP             string
}

func activeSessionPlaybackTarget(screen *FyneScreen) (playbackTarget, bool) {
	activeDevice := screen.getActiveDevice()
	if activeDevice.addr == "" {
		return playbackTarget{}, false
	}

	target := playbackTarget{device: activeDevice}
	if activeDevice.deviceType == devices.DeviceTypeDLNA && screen.tvdata != nil {
		target.controlURL = screen.tvdata.ControlURL
		target.eventURL = screen.tvdata.EventURL
		target.renderingControlURL = screen.tvdata.RenderingControlURL
		target.connectionManagerURL = screen.tvdata.ConnectionManagerURL
		target.pinnedIP = screen.tvdata.PinnedIP
	}

	return target, true
}

func autoPlayPlaybackTarget(screen *FyneScreen) playbackTarget {
	if target, ok := activeSessionPlaybackTarget(screen); ok {
		return target
	}

	return selectedPlaybackTarget(screen)
}
