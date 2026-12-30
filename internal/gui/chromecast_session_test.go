//go:build !(android || ios)

package gui

import (
	"reflect"
	"testing"
	"unsafe"

	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	"go2tv.app/go2tv/v3/devices"
)

// Session tests model a healthy client without opening a renderer socket.
type sessionTestConn struct{ cast.Conn }

func newConnectedCastClientForTest(t *testing.T, deviceAddr string) *castprotocol.CastClient {
	t.Helper()

	client, err := castprotocol.NewCastClient(deviceAddr)
	if err != nil {
		t.Fatalf("NewCastClient() error = %v", err)
	}

	client.Close(false)
	connField := reflectNewAtField(reflectValueElem(t, client).FieldByName("conn"))
	conn := connField.Interface().(cast.Conn)
	connField.Set(reflect.ValueOf(&sessionTestConn{Conn: conn}))
	clientConnectedFieldSet(t, client, true)
	return client
}

func clientConnectedFieldSet(t *testing.T, client *castprotocol.CastClient, connected bool) {
	t.Helper()

	clientValue := reflectValueElem(t, client)
	field := clientValue.FieldByName("connected")
	if !field.IsValid() {
		t.Fatal("connected field not found")
	}
	if !field.CanSet() {
		field = reflectNewAtField(field)
	}
	field.SetBool(connected)
}

func reflectValueElem(t *testing.T, value any) reflect.Value {
	t.Helper()

	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		t.Fatal("expected non-nil pointer")
	}
	return v.Elem()
}

func reflectNewAtField(field reflect.Value) reflect.Value {
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
}

func TestChromecastSessionClientUsesActiveDevice(t *testing.T) {
	client := newConnectedCastClientForTest(t, "http://living-room:8009")

	screen := &FyneScreen{
		chromecastClient: client,
		activeDevice:     devType{name: "Living Room", addr: "http://living-room:8009", deviceType: devices.DeviceTypeChromecast},
	}

	if got := screen.chromecastSessionClient(); got != client {
		t.Fatal("expected session client for active Chromecast device")
	}

	screen.activeDevice = devType{name: "Bedroom", addr: "http://bedroom:8009", deviceType: devices.DeviceTypeChromecast}
	if got := screen.chromecastSessionClient(); got != nil {
		t.Fatal("expected nil for mismatched active Chromecast device")
	}

	screen.activeDevice = devType{name: "Bedroom DLNA", addr: "http://bedroom-dlna", deviceType: devices.DeviceTypeDLNA}
	if got := screen.chromecastSessionClient(); got != nil {
		t.Fatal("expected nil for non-Chromecast active device")
	}
}

func TestActiveChromecastPlaybackClientRequiresPlayingOrPaused(t *testing.T) {
	client := newConnectedCastClientForTest(t, "http://living-room:8009")

	screen := &FyneScreen{
		chromecastClient: client,
		activeDevice:     devType{name: "Living Room", addr: "http://living-room:8009", deviceType: devices.DeviceTypeChromecast},
		State:            "Playing",
	}

	if got := screen.activeChromecastPlaybackClient(); got != client {
		t.Fatal("expected playback client while playing")
	}

	screen.State = "Paused"
	if got := screen.activeChromecastPlaybackClient(); got != client {
		t.Fatal("expected playback client while paused")
	}

	screen.State = "Stopped"
	if got := screen.activeChromecastPlaybackClient(); got != nil {
		t.Fatal("expected no playback client while stopped")
	}

	screen.State = "Waiting"
	if got := screen.activeChromecastPlaybackClient(); got != nil {
		t.Fatal("expected no playback client while waiting")
	}
}

func TestReusableChromecastClientForSelectedDeviceRequiresSameDevice(t *testing.T) {
	client := newConnectedCastClientForTest(t, "http://living-room:8009")

	screen := &FyneScreen{
		chromecastClient: client,
		selectedDevice:   devType{name: "Living Room", addr: "http://living-room:8009", deviceType: devices.DeviceTypeChromecast},
	}

	if got := screen.reusableChromecastClientForSelectedDevice(); got != client {
		t.Fatal("expected reusable client for selected Chromecast device")
	}

	screen.selectedDevice = devType{name: "Bedroom", addr: "http://bedroom:8009", deviceType: devices.DeviceTypeChromecast}
	if got := screen.reusableChromecastClientForSelectedDevice(); got != nil {
		t.Fatal("expected no reusable client for different selected Chromecast device")
	}

	screen.selectedDevice = devType{name: "Bedroom DLNA", addr: "http://bedroom-dlna", deviceType: devices.DeviceTypeDLNA}
	if got := screen.reusableChromecastClientForSelectedDevice(); got != nil {
		t.Fatal("expected no reusable client for non-Chromecast selection")
	}
}

func TestChromecastSelectionKeepsStartupClient(t *testing.T) {
	client := newConnectedCastClientForTest(t, "http://living-room:8009")
	screen := &FyneScreen{
		chromecastClient: client,
		activeDevice:     devType{name: "Living Room", addr: "http://living-room:8009", deviceType: devices.DeviceTypeChromecast},
		State:            "Stopped",
	}

	if screen.shouldCloseChromecastClientOnSelectionChange() {
		t.Fatal("selection would close a Chromecast client while its cast is starting")
	}

	screen.clearActiveDevice()
	if !screen.shouldCloseChromecastClientOnSelectionChange() {
		t.Fatal("selection should close an idle client after playback ends")
	}
}

// A speaker and the groups it leads share a host: a cast to one must not go to
// the other over a connection still open.
func TestChromecastClientOwnsDeviceAddress(t *testing.T) {
	tt := []struct {
		name   string
		client string
		device string
		want   bool
	}{
		{name: "same address", client: "http://192.0.2.10:8009", device: "http://192.0.2.10:8009", want: true},
		{name: "group on the speaker's host", client: "http://192.0.2.10:8009", device: "http://192.0.2.10:32187"},
		{name: "speaker on the group's host", client: "http://192.0.2.10:32187", device: "http://192.0.2.10:8009"},
		{name: "default port", client: "http://192.0.2.10", device: "http://192.0.2.10:8009", want: true},
		{name: "no port in the device's address", client: "http://192.0.2.10:8009", device: "http://192.0.2.10", want: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			client := newConnectedCastClientForTest(t, tc.client)
			device := devType{addr: tc.device, deviceType: devices.DeviceTypeChromecast}
			if got := chromecastClientOwnsDevice(client, device); got != tc.want {
				t.Fatalf("owns %s = %v, want %v", tc.device, got, tc.want)
			}
		})
	}
}
