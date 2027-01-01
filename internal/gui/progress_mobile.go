//go:build android || ios

package gui

import (
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/soapcalls"
)

func (s *FyneScreen) progressSeekingAllowed() bool {
	return !s.castingImage()
}

func (s *FyneScreen) rendererPermit(bool) (func(), bool) {
	return func() {}, true
}

func (s *FyneScreen) chromecastSessionClient() *castprotocol.CastClient {
	client := s.installedChromecastClient()
	if client == nil || !client.IsConnected() {
		return nil
	}
	if !chromecastClientOwnsDevice(client, s.getActiveDevice()) {
		return nil
	}
	return client
}

func (s *FyneScreen) activeChromecastPlaybackClient() *castprotocol.CastClient {
	switch s.getScreenState() {
	case "Playing", "Paused":
		return s.chromecastSessionClient()
	default:
		return nil
	}
}

func (s *FyneScreen) dlnaProgressMonitored(*soapcalls.TVPayload) bool { return false }

func (s *FyneScreen) beginDLNASeek(*soapcalls.TVPayload) func() { return func() {} }

func (s *FyneScreen) noteDLNASeek(*soapcalls.TVPayload, int, int) {}

func (s *FyneScreen) dlnaKnownDuration(*soapcalls.TVPayload) (int, bool) { return 0, false }
