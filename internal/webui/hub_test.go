package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go2tv.app/go2tv/v2/internal/controller"
	"go2tv.app/go2tv/v2/internal/playback"
)

type countingSnapshotController struct {
	calls atomic.Int32
}

func (c *countingSnapshotController) Snapshot(context.Context) (controller.Snapshot, error) {
	c.calls.Add(1)
	return controller.Snapshot{}, nil
}

func TestHubDoesNotSnapshotWithoutClients(t *testing.T) {
	control := &countingSnapshotController{}
	h := newHubWithConfig(control, nil, hubConfig{snapshotEvery: time.Millisecond})
	t.Cleanup(h.close)
	time.Sleep(20 * time.Millisecond)
	if calls := control.calls.Load(); calls != 0 {
		t.Fatalf("idle snapshot calls = %d, want 0", calls)
	}
}

type wsReply struct {
	Type    string         `json:"type"`
	ID      string         `json:"id"`
	Payload map[string]any `json:"payload"`
}

// readReply returns the next frame of one of the wanted types.
func readReply(t *testing.T, conn *websocket.Conn, types ...string) wsReply {
	t.Helper()
	if len(types) == 0 {
		types = []string{"ack", "error"}
	}
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read %v: %v", types, err)
		}
		var reply wsReply
		if err := json.Unmarshal(data, &reply); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if slices.Contains(types, reply.Type) {
			return reply
		}
	}
}

func dialHub(t *testing.T, h *hub) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return conn
}

// A Stop from the same tab must reach the controller while an AirPlay start
// waits on the receiver's accept prompt.
func TestHubStopNotBlockedByPendingAirPlayStart(t *testing.T) {
	release := make(chan struct{})
	command := func(ctx context.Context, message envelope) (controller.Result, map[string]any) {
		if message.Type == "player.play" {
			select {
			case <-release:
			case <-ctx.Done():
				return controller.Result{RequestID: message.ID, Code: controller.CodeDeadline}, nil
			}
		}
		return controller.Result{RequestID: message.ID, Revision: 4}, nil
	}
	snapshot := fixedSnapshot{Revision: 3, SelectedDeviceID: "ap", Devices: []playback.Device{{ID: "ap", Protocol: "AirPlay"}}}
	h := newHubWithConfig(snapshot, command, defaultHubConfig())
	t.Cleanup(h.close)
	conn := dialHub(t, h)
	send := func(kind, id string) {
		if err := conn.WriteJSON(map[string]any{"protocol_version": ProtocolVersion, "type": kind, "id": id, "payload": map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	send("player.play", "play")
	send("player.play", "again")
	send("player.stop", "stop")
	tt := []struct {
		id, kind, code string
	}{
		{id: "again", kind: "error", code: string(controller.CodeBusy)},
		{id: "stop", kind: "ack"},
	}
	for _, want := range tt {
		reply := readReply(t, conn)
		if reply.ID != want.id || reply.Type != want.kind || want.code != "" && reply.Payload["code"] != want.code {
			t.Fatalf("reply = %+v, want %s %s %s", reply, want.id, want.kind, want.code)
		}
		if reply.Payload["revision"] == float64(0) {
			t.Fatalf("reply %s reset the client revision: %+v", reply.ID, reply)
		}
	}
	close(release)
	if reply := readReply(t, conn); reply.ID != "play" || reply.Type != "ack" {
		t.Fatalf("play reply = %+v", reply)
	}
}

// A request refused before the controller (an invalid payload) still
// carries the current revision: the browser adopts it, and a zero makes its
// next command conflict.
func TestHubRefusedRequestKeepsRevision(t *testing.T) {
	command := func(_ context.Context, message envelope) (controller.Result, map[string]any) {
		return controller.Result{RequestID: message.ID, Code: controller.CodeInvalid, Message: "invalid request"}, nil
	}
	h := newHubWithConfig(fixedSnapshot{Revision: 7}, command, defaultHubConfig())
	t.Cleanup(h.close)
	conn := dialHub(t, h)
	if err := conn.WriteJSON(map[string]any{"protocol_version": ProtocolVersion, "type": "player.seek", "id": "bad", "payload": map[string]any{"seconds": -5}}); err != nil {
		t.Fatal(err)
	}
	reply := readReply(t, conn)
	if reply.Type != "error" || reply.Payload["code"] != string(controller.CodeInvalid) || reply.Payload["revision"] != float64(7) {
		t.Fatalf("reply = %+v, want invalid at revision 7", reply)
	}
}
