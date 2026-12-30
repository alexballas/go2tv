package gui

import "strings"

// SetMediaType Method to implement the screen interface
func (p *FyneScreen) SetMediaType(mediaType string) {
	p.mu.Lock()
	p.castingMediaType = mediaType
	p.mu.Unlock()
}

// castingImage reports whether the current cast shows an image.
func (p *FyneScreen) castingImage() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return strings.HasPrefix(p.castingMediaType, "image/")
}

func (p *FyneScreen) clearActiveDevice() {
	p.setActiveDevice(devType{})
}

// getScreenState returns the current screen state
func (p *FyneScreen) getScreenState() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.State
}

func (p *FyneScreen) nextChromecastActionID() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.chromecastActionID++
	return p.chromecastActionID
}

// castActionID is the newest cast action, for updateCastState once a command to
// its receiver is done. Read it before the client the command goes to.
func (p *FyneScreen) castActionID() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.chromecastActionID
}

// updateCastState is updateScreenState for the cast of actionID. It does nothing
// and reports false once Stop or another cast took over: checked before instead,
// Stop could land in between and leave its cast shown as playing.
func (p *FyneScreen) updateCastState(actionID uint64, a string) bool {
	return p.changeScreenState(a, func() bool { return p.chromecastActionID == actionID })
}

// castPlaying shows the cast of actionID as playing on device, like
// updateCastState.
func (p *FyneScreen) castPlaying(actionID uint64, device devType) bool {
	return p.changeScreenState("Playing", func() bool {
		if p.chromecastActionID != actionID {
			return false
		}
		p.activeDevice = device
		return true
	})
}

// showToggledCast shows the cast of actionID in state after a pause or resume,
// with button for the next press. The press turned the button off, so it is
// refreshed even when Stop, a seek or another cast took over.
func (p *FyneScreen) showToggledCast(actionID uint64, state, button string) {
	if !p.updateCastState(actionID, state) {
		button = ""
	}
	setPlayPauseView(button, p)
}

func (p *FyneScreen) isChromecastActionCurrent(actionID uint64) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.chromecastActionID == actionID
}
