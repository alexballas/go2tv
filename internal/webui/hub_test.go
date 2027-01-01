package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go2tv.app/go2tv/v3/internal/controller"
	"go2tv.app/go2tv/v3/internal/playback"
)

type countingSnapshotController struct {
	calls atomic.Int32
}

func (c *countingSnapshotController) Snapshot(context.Context) (controller.Snapshot, error) {
	c.calls.Add(1)
	return controller.Snapshot{}, nil
}

func (*countingSnapshotController) StartTimeout(string) time.Duration { return 0 }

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

// A Stop from the same tab must reach the controller while AirPlay starts
// wait on the receiver's accept prompt; a newer start is passed on too (the
// controller replaces the older one).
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
	cfg := defaultHubConfig()
	cfg.acceptWait = 50 * time.Millisecond
	h := newHubWithConfig(snapshot, command, cfg)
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
	if reply := readReply(t, conn); reply.ID != "stop" || reply.Type != "ack" || reply.Payload["revision"] == float64(0) {
		t.Fatalf("first reply = %+v, want stop ack", reply)
	}
	close(release)
	got := map[string]string{}
	for range 2 {
		reply := readReply(t, conn)
		got[reply.ID] = reply.Type
	}
	if got["play"] != "ack" || got["again"] != "ack" {
		t.Fatalf("start replies = %v, want both passed on", got)
	}
}

// A command that waits for a load in progress must not hold up later ones
// from the same tab, and their order into the controller stays as sent.
func TestHubWaitingCommandKeepsOrderAndReader(t *testing.T) {
	var mu sync.Mutex
	var order []string
	release := make(chan struct{})
	releasePause := sync.OnceFunc(func() { close(release) })
	command := func(ctx context.Context, message envelope) (controller.Result, map[string]any) {
		mu.Lock()
		order = append(order, message.Type)
		mu.Unlock()
		if fn := controller.AcceptedFunc(ctx); fn != nil {
			fn()
		}
		if message.Type == "player.pause" {
			<-release // waits for the load, as the controller parks it
		}
		return controller.Result{RequestID: message.ID, Revision: 4}, nil
	}
	h := newHubWithConfig(fixedSnapshot{Revision: 3}, command, defaultHubConfig())
	t.Cleanup(h.close)
	t.Cleanup(releasePause) // runs before h.close, which waits for pause
	conn := dialHub(t, h)
	for _, m := range []struct{ kind, id string }{{"player.pause", "pause"}, {"player.mute", "mute"}, {"player.stop", "stop"}} {
		if err := conn.WriteJSON(map[string]any{"protocol_version": ProtocolVersion, "type": m.kind, "id": m.id, "payload": map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	// Commands start in order, but their replies may arrive in any order.
	got := map[string]string{}
	for range 2 {
		reply := readReply(t, conn)
		got[reply.ID] = reply.Type
	}
	if got["mute"] != "ack" || got["stop"] != "ack" {
		t.Fatalf("replies = %v, want mute and stop acks while pause waits", got)
	}
	releasePause()
	if reply := readReply(t, conn); reply.ID != "pause" {
		t.Fatalf("reply = %+v, want pause", reply)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(order, []string{"player.pause", "player.mute", "player.stop"}) {
		t.Fatalf("controller order = %v", order)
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
