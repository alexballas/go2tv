//go:build !(android || ios)

package gui

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/soapcalls"
)

func TestSoundControlsFollowSelectedDLNADevice(t *testing.T) {
	tt := []struct {
		name   string
		press  func(*FyneScreen)
		action string
		value  string
	}{
		{"volume up", func(s *FyneScreen) { volumeAction(s, true) }, "SetVolume", "<DesiredVolume>21<"},
		{"volume down", func(s *FyneScreen) { volumeAction(s, false) }, "SetVolume", "<DesiredVolume>19<"},
		{"mute", muteAction, "SetMute", "<DesiredMute>1<"},
		{"unmute", unmuteAction, "SetMute", "<DesiredMute>0<"},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			app := test.NewApp()
			t.Cleanup(app.Quit)

			type call struct{ device, action, body string }
			calls := make(chan call, 10)
			renderer := func(name string) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
					calls <- call{name, action, string(body)}
					fmt.Fprint(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetVolumeResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"><CurrentVolume>20</CurrentVolume></u:GetVolumeResponse></s:Body></s:Envelope>`)
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			}

			// A cast plays elsewhere; its payload must not capture the controls.
			s := &FyneScreen{
				State:              "Playing",
				MuteUnmute:         widget.NewButton("", nil),
				tvdata:             &soapcalls.TVPayload{RenderingControlURL: renderer("tv")},
				selectedDevice:     devType{name: "Pi", addr: "http://pi", deviceType: devices.DeviceTypeDLNA},
				selectedDeviceType: devices.DeviceTypeDLNA,
				// The name does not resolve: commands must dial the pinned address.
				renderingControlURL: strings.Replace(renderer("pi"), "127.0.0.1", "pi.invalid", 1),
				pinnedIP:            "127.0.0.1",
			}
			tc.press(s)
			// The press still updates the UI after the call under test.
			t.Cleanup(func() {
				waitUI(t, 5*time.Second, func() bool {
					s.renderGate.mu.Lock()
					defer s.renderGate.mu.Unlock()
					return s.renderGate.permits == 0
				})
			})

			for {
				select {
				case got := <-calls:
					if got.device != "pi" {
						t.Fatalf("%s sent to %s, want selected pi", got.action, got.device)
					}
					if got.action != tc.action {
						continue
					}
					if !strings.Contains(got.body, tc.value) {
						t.Fatalf("%s body = %s, want %s", got.action, got.body, tc.value)
					}
					return
				case <-time.After(5 * time.Second):
					t.Fatalf("no %s sent to selected device", tc.action)
				}
			}
		})
	}
}
