//go:build android || ios

package gui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"

	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/soapcalls"
)

// A skip pressed just before Stop must not move the next cast.
func TestMobileSkipEndsWithItsCast(t *testing.T) {
	seeks := make(chan struct{}, 8)
	renderer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("SOAPAction"), "#Seek\"") {
			seeks <- struct{}{}
		}
	}))
	t.Cleanup(renderer.Close)
	s := newMobileTorrentTestScreen(t)
	app := fyne.CurrentApp()
	fyne.SetCurrentApp(&queuedUIApp{App: app, driver: &serialUIDriver{Driver: app.Driver()}})
	s.SlideBar = newTappableSlider(s)
	cast := func() {
		s.tvdata, s.State = &soapcalls.TVPayload{ControlURL: renderer.URL, Seekable: true}, "Playing"
		s.setActiveDevice(devType{addr: renderer.URL, deviceType: devices.DeviceTypeDLNA})
		s.SlideBar.setDLNADuration(s.tvdata, 120)
	}
	fyne.DoAndWait(func() {
		cast()
		skipAction(s, 30)
		if !s.skips.pending {
			t.Error("skip refused")
		}
		stopAction(s)
		cast()
	})
	select {
	case <-seeks:
		t.Fatal("skip moved the next cast")
	case <-time.After(skipSettle + 300*time.Millisecond):
	}
}
