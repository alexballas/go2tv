//go:build android || ios

package gui

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/castprotocol/v2/application"
	"go2tv.app/go2tv/v3/castprotocol/v2/cast"
	pb "go2tv.app/go2tv/v3/castprotocol/v2/cast/proto"
	"go2tv.app/go2tv/v3/devices"
)

// mobileCastConn is a Chromecast in state, PLAYING or PAUSED. onCommand runs
// when it is told to pause or resume.
type mobileCastConn struct {
	messages  chan *pb.CastMessage
	state     string
	onCommand func()
}

func (c *mobileCastConn) Start(string, int) error       { return nil }
func (c *mobileCastConn) SetDebug(bool)                 {}
func (c *mobileCastConn) MsgChan() chan *pb.CastMessage { return c.messages }
func (c *mobileCastConn) LocalAddr() (string, error)    { return "127.0.0.1", nil }
func (c *mobileCastConn) RemoteAddr() (string, error)   { return "127.0.0.1", nil }
func (c *mobileCastConn) RemotePort() (string, error)   { return "8009", nil }
func (c *mobileCastConn) Close() error                  { return nil }
func (c *mobileCastConn) IsConnected() bool             { return true }
func (c *mobileCastConn) Send(id int, payload cast.Payload, source, destination, namespace string) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var command struct{ Type string }
	if err := json.Unmarshal(data, &command); err != nil {
		return err
	}
	response := map[string]any{"type": "RECEIVER_STATUS", "requestId": id, "status": map[string]any{
		"applications": []any{map[string]any{"appId": cast.DefaultMediaReceiverAppID, "transportId": "app", "sessionId": "app"}},
		"volume":       map[string]any{"level": 0.5},
	}}
	switch command.Type {
	case "PAUSE", "PLAY":
		c.onCommand()
	case "GET_STATUS":
	default:
		return nil
	}
	if strings.HasSuffix(namespace, ".media") {
		response = map[string]any{"type": "MEDIA_STATUS", "requestId": id, "status": []any{
			map[string]any{"mediaSessionId": 1, "playerState": c.state, "media": map[string]any{"contentId": "movie.mp4"}},
		}}
	}
	body, err := json.Marshal(response)
	if err != nil {
		return err
	}
	message := string(body)
	c.messages <- &pb.CastMessage{PayloadUtf8: &message, Namespace: &namespace, SourceId: &destination, DestinationId: &source}
	return nil
}

// Stop is final: a pause or resume still under way to the Chromecast must not
// show its cast again.
func TestMobileStopDuringChromecastCommandStaysStopped(t *testing.T) {
	for _, state := range []string{"PLAYING", "PAUSED"} {
		t.Run(state, func(t *testing.T) {
			s := newMobileTorrentTestScreen(t)
			device := devType{addr: "http://127.0.0.1:8009", deviceType: devices.DeviceTypeChromecast}
			s.selectedDevice, s.selectedDeviceType = device, device.deviceType
			stopped := false
			conn := &mobileCastConn{messages: make(chan *pb.CastMessage, 8), state: state, onCommand: func() {
				if !stopped {
					stopped = true
					stopAction(s)
				}
			}}
			app := application.NewApplication(application.WithConnection(conn), application.WithConnectionRetries(1))
			t.Cleanup(func() { _ = app.Close(false) })
			client, err := castprotocol.NewCastClient(device.addr)
			if err != nil {
				t.Fatal(err)
			}
			client.Close(false)
			value := reflect.ValueOf(client).Elem()
			for name, set := range map[string]any{"conn": conn, "app": app, "connected": true} {
				field := value.FieldByName(name)
				reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(set))
			}
			s.chromecastClient = client
			chromecastPlayAction(s, s.nextChromecastActionID(), t.Context(), false)
			if !stopped {
				t.Fatal("no command reached the Chromecast")
			}
			if got := s.getScreenState(); got != "Stopped" {
				t.Fatalf("stopped cast shows as %s", got)
			}
		})
	}
}
