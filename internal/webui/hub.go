package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/controller"
)

const (
	// maxMessageBytes fits a queue.add_many payload of MaxQueueItems signed
	// entry tokens at typical relative-path lengths.
	maxMessageBytes = 256 << 10
	maxClients      = 16
	maxClientsPerIP = 4
	outboundSize    = 32
	requestIDs      = 256
	writeWait       = 15 * time.Second
	pongWait        = 60 * time.Second
	pingEvery       = 25 * time.Second
	snapshotEvery   = 250 * time.Millisecond
	// deviceRecheckEvery bounds how stale pairing capabilities can get.
	deviceRecheckEvery = time.Second
	// commandWait bounds one browser command.
	commandWait = 15 * time.Second
	// airplayCommandWait covers an AirPlay start: the macOS accept prompt, the
	// receiver's start verdict and FFmpeg start-up. The controller gives up
	// at 90s, so its verdict arrives first.
	airplayCommandWait = 95 * time.Second
)

type commandFunc func(context.Context, envelope) (controller.Result, map[string]any)
type snapshotController interface {
	Snapshot(context.Context) (controller.Snapshot, error)
}
type hubConfig struct {
	writeWait     time.Duration
	pongWait      time.Duration
	pingEvery     time.Duration
	snapshotEvery time.Duration
	writerGate    <-chan struct{}
	// project turns a controller snapshot into its DTO; safeSnapshot if nil.
	project func(controller.Snapshot) snapshotDTO
	// greet returns handler-owned state for a newly connected client.
	greet func() []outbound
	// acceptWait bounds how long the reader holds the next command behind an
	// AirPlay start that has not reached the controller yet.
	acceptWait time.Duration
}

func defaultHubConfig() hubConfig {
	return hubConfig{writeWait: writeWait, pongWait: pongWait, pingEvery: pingEvery, snapshotEvery: snapshotEvery, acceptWait: acceptWait}
}

type hub struct {
	controller snapshotController
	command    commandFunc
	cfg        hubConfig
	mu         sync.Mutex
	clients    map[*client]struct{}
	byIP       map[string]int
	admitted   int // slots taken: reserved before the upgrade plus registered clients
	closed     bool
	stop       chan struct{}
	done       chan struct{}
	wg         sync.WaitGroup
	// forceDevices re-projects devices without a revision change.
	forceDevices atomic.Bool
}
type outbound struct {
	kind        string
	data        []byte
	closeCode   int
	closeReason string
}
type client struct {
	hub    *hub
	conn   *websocket.Conn
	ip     string
	send   chan outbound
	sendMu sync.Mutex
	done   chan struct{}
	once   sync.Once
	ids    map[string]struct{}
	order  []string
	// running counts commands running off the reader.
	running atomic.Int32
}

func newHubWithConfig(c snapshotController, command commandFunc, cfg hubConfig) *hub {
	if cfg.snapshotEvery <= 0 {
		cfg.snapshotEvery = snapshotEvery
	}
	if cfg.project == nil {
		cfg.project = safeSnapshot
	}
	h := &hub{controller: c, command: command, cfg: cfg, clients: make(map[*client]struct{}), byIP: make(map[string]int), stop: make(chan struct{}), done: make(chan struct{})}
	go h.snapshots()
	return h
}

// refreshDevices republishes device capabilities on the next tick, for state
// that lives outside the controller such as AirPlay pairings.
func (h *hub) refreshDevices() {
	h.forceDevices.Store(true)
}

// broadcast sends handler-owned state that has no controller revision.
func (h *hub) broadcast(kind string, payload any) {
	data := mustEnvelope(kind, "", payload)
	h.mu.Lock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		c.enqueue(kind, data)
	}
}

func (h *hub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.stop)
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		c.shutdown()
	}
	<-h.done
	h.wg.Wait()
}

var upgrader = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: func(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, r.Host)
}}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		apiError(w, 403, "request_not_allowed")
		return
	}
	// Take the slot before upgrading. The upgrade completes the handshake, so a
	// client whose Dial returned is already counted and the next one over the
	// limit gets a 503 rather than an upgrade followed by a silent close.
	h.mu.Lock()
	if h.closed || h.admitted >= maxClients || h.byIP[ip] >= maxClientsPerIP {
		h.mu.Unlock()
		apiError(w, http.StatusServiceUnavailable, "client_limit")
		return
	}
	h.admitted++
	h.byIP[ip]++
	h.mu.Unlock()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.releaseSlot(ip)
		return
	}
	c := &client{hub: h, conn: conn, ip: ip, send: make(chan outbound, outboundSize), done: make(chan struct{}), ids: make(map[string]struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.releaseSlot(ip)
		_ = conn.Close()
		return
	}
	h.clients[c] = struct{}{}
	h.wg.Add(2)
	h.mu.Unlock()
	if snapshot, err := h.controller.Snapshot(r.Context()); err == nil {
		c.enqueue("state.snapshot", mustEnvelope("state.snapshot", "", h.cfg.project(snapshot)))
	}
	if h.cfg.greet != nil {
		for _, message := range h.cfg.greet() {
			c.enqueue(message.kind, message.data)
		}
	}
	go func() { defer h.wg.Done(); c.writer() }()
	go func() { defer h.wg.Done(); c.reader() }()
}

// releaseSlot gives back a slot taken by serve for a connection that never made
// it into h.clients.
func (h *hub) releaseSlot(ip string) {
	h.mu.Lock()
	h.releaseSlotLocked(ip)
	h.mu.Unlock()
}

func (h *hub) releaseSlotLocked(ip string) {
	h.admitted--
	h.byIP[ip]--
	if h.byIP[ip] <= 0 {
		delete(h.byIP, ip)
	}
}

func (h *hub) remove(c *client) {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
		h.mu.Lock()
		if _, ok := h.clients[c]; ok {
			delete(h.clients, c)
			h.releaseSlotLocked(c.ip)
		}
		h.mu.Unlock()
	})
}
func (c *client) close(code int, reason string) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	message := outbound{kind: "close", closeCode: code, closeReason: reason}
	select {
	case c.send <- message:
		return
	default:
	}
	select {
	case <-c.send:
	default:
	}
	select {
	case c.send <- message:
	default:
		c.hub.remove(c)
	}
}
func (c *client) shutdown() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	for {
		select {
		case <-c.send:
		default:
			c.send <- outbound{kind: "server.shutdown", data: mustEnvelope("server.shutdown", "", map[string]any{})}
			c.send <- outbound{kind: "close", closeCode: websocket.CloseGoingAway, closeReason: "server shutdown"}
			return
		}
	}
}
func (c *client) enqueue(kind string, data []byte) bool {
	c.sendMu.Lock()
	select {
	case c.send <- outbound{kind: kind, data: data}:
		c.sendMu.Unlock()
		return true
	default:
	}
	if strings.HasPrefix(kind, "state.") {
		queued := make([]outbound, 0, outboundSize)
		for len(queued) < outboundSize {
			select {
			case old := <-c.send:
				queued = append(queued, old)
			default:
				goto drained
			}
		}
	drained:
		replaced := false
		for _, old := range queued {
			if old.kind == kind {
				if !replaced {
					c.send <- outbound{kind: kind, data: data}
					replaced = true
				}
				continue
			}
			c.send <- old
		}
		if replaced {
			c.sendMu.Unlock()
			return true
		}
	}
	c.sendMu.Unlock()
	c.close(websocket.ClosePolicyViolation, "slow client")
	return false
}
func (c *client) writer() {
	defer c.hub.remove(c)
	if c.hub.cfg.writerGate != nil {
		select {
		case <-c.hub.cfg.writerGate:
		case <-c.done:
			return
		}
	}
	ticker := time.NewTicker(c.hub.cfg.pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(c.hub.cfg.writeWait))
			if msg.closeCode != 0 {
				_ = c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(msg.closeCode, msg.closeReason))
				return
			}
			if c.conn.WriteMessage(websocket.TextMessage, msg.data) != nil {
				c.hub.remove(c)
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(c.hub.cfg.writeWait))
			if c.conn.WriteMessage(websocket.PingMessage, nil) != nil {
				c.hub.remove(c)
				return
			}
		}
	}
}
func (c *client) reader() {
	c.conn.SetReadLimit(maxMessageBytes)
	_ = c.conn.SetReadDeadline(time.Now().Add(c.hub.cfg.pongWait))
	c.conn.SetPongHandler(func(string) error { return c.conn.SetReadDeadline(time.Now().Add(c.hub.cfg.pongWait)) })
	for {
		kind, data, err := c.conn.ReadMessage()
		if err != nil {
			c.hub.remove(c)
			return
		}
		if kind != websocket.TextMessage {
			c.close(websocket.CloseUnsupportedData, "text only")
			return
		}
		message, err := decodeEnvelope(data)
		if err != nil {
			c.enqueue("error", mustEnvelope("error", "", map[string]any{"code": "invalid_message"}))
			continue
		}
		if message.ProtocolVersion != ProtocolVersion {
			c.enqueue("error", mustEnvelope("error", message.ID, map[string]any{"code": "incompatible_protocol", "protocol_version": ProtocolVersion}))
			continue
		}
		if message.ID == "" || len(message.ID) > 128 {
			c.enqueue("error", mustEnvelope("error", message.ID, map[string]any{"code": "invalid_message"}))
			continue
		}
		if c.duplicate(message.ID) {
			c.enqueue("error", mustEnvelope("error", message.ID, map[string]any{"code": "duplicate_request"}))
			continue
		}
		c.enqueue("pending", mustEnvelope("pending", message.ID, map[string]any{}))
		c.dispatch(message, c.hub.commandWait(message.Type))
	}
}

func (c *client) run(ctx context.Context, message envelope, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	result, extra := c.hub.command(ctx, message)
	if !result.OK() && result.Revision == 0 {
		// Requests refused before reaching the controller (invalid payloads)
		// carry no revision; the browser adopts it and its next command
		// would conflict.
		if snapshot, err := c.hub.controller.Snapshot(context.Background()); err == nil {
			result.Revision = snapshot.Revision
		}
	}
	c.enqueueResult(result, extra)
}

// maxRunning bounds the commands one client has running at once.
const maxRunning = 16

// acceptWait is hubConfig.acceptWait's default.
const acceptWait = 2 * time.Second

// dispatch runs a command off the reader, so a command waiting for a load
// (or an AirPlay start waiting for the receiver) never holds up a Stop sent
// after it. The reader moves on once the controller takes the command in
// turn, keeping this client's commands in order.
func (c *client) dispatch(message envelope, wait time.Duration) {
	if c.running.Add(1) > maxRunning {
		c.running.Add(-1)
		c.enqueueResult(c.hub.fail(message.ID, controller.ErrBusy), nil)
		return
	}
	if !c.hub.track() {
		c.running.Add(-1)
		c.enqueueResult(c.hub.fail(message.ID, controller.ErrClosed), nil)
		return
	}
	accepted, done := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ctx := controller.WithAccepted(context.Background(), func() { once.Do(func() { close(accepted) }) })
	go func() {
		defer c.hub.wg.Done()
		defer c.running.Add(-1)
		defer close(done)
		c.run(ctx, message, wait)
	}()
	var bound <-chan time.Time
	if wait > commandWait {
		t := time.NewTimer(c.hub.cfg.acceptWait)
		defer t.Stop()
		bound = t.C
	}
	select {
	case <-accepted:
	case <-done:
	case <-bound:
	}
}

// track registers a command goroutine unless the hub is closing, so close
// never races wg.Add with wg.Wait.
func (h *hub) track() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.wg.Add(1)
	return true
}

// fail builds a failed result at the current revision; a zero revision would
// make the browser's next command conflict.
func (h *hub) fail(id string, err error) controller.Result {
	result := controller.Result{RequestID: id, Code: controller.ErrorCodeOf(err), Message: err.Error()}
	if snapshot, snapErr := h.controller.Snapshot(context.Background()); snapErr == nil {
		result.Revision = snapshot.Revision
	}
	return result
}

// commandWait gives commands that may start or restart AirPlay playback
// time for the receiver's accept prompt and start verdict.
func (h *hub) commandWait(kind string) time.Duration {
	switch kind {
	case "player.play", "player.seek", "library.play", "library.select_media", "queue.select", "radio.play":
	default:
		return commandWait
	}
	snapshot, err := h.controller.Snapshot(context.Background())
	if err != nil {
		return commandWait
	}
	for _, id := range []string{snapshot.ActiveDeviceID, snapshot.SelectedDeviceID} {
		for _, device := range snapshot.Devices {
			if id != "" && device.ID == id && device.Protocol == devices.DeviceTypeAirPlay {
				return airplayCommandWait
			}
		}
	}
	return commandWait
}

func (c *client) enqueueResult(result controller.Result, extra map[string]any) {
	if result.OK() {
		payload := map[string]any{"revision": result.Revision}
		maps.Copy(payload, extra)
		c.enqueue("ack", mustEnvelope("ack", result.RequestID, payload))
		return
	}
	c.enqueue("error", mustEnvelope("error", result.RequestID, map[string]any{"code": result.Code, "message": result.Message, "revision": result.Revision}))
}
func (c *client) duplicate(id string) bool {
	if _, ok := c.ids[id]; ok {
		return true
	}
	c.ids[id] = struct{}{}
	c.order = append(c.order, id)
	if len(c.order) > requestIDs {
		delete(c.ids, c.order[0])
		c.order = c.order[1:]
	}
	return false
}
func decodeEnvelope(data []byte) (envelope, error) {
	if excessiveNesting(data, 16) {
		return envelope{}, errors.New("nesting")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var result envelope
	if err := dec.Decode(&result); err != nil {
		return result, err
	}
	if dec.Decode(&struct{}{}) == io.EOF {
		return result, nil
	}
	return envelope{}, errors.New("trailing")
}
func excessiveNesting(data []byte, max int) bool {
	depth := 0
	quoted := false
	escaped := false
	for _, b := range data {
		if quoted {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				quoted = false
			}
			continue
		}
		if b == '"' {
			quoted = true
			continue
		}
		if b == '{' || b == '[' {
			depth++
			if depth > max {
				return true
			}
		} else if b == '}' || b == ']' {
			depth--
		}
	}
	return depth != 0 || quoted
}
func mustEnvelope(kind, id string, payload any) []byte {
	data, _ := json.Marshal(struct {
		ProtocolVersion int    `json:"protocol_version"`
		Type            string `json:"type"`
		ID              string `json:"id,omitempty"`
		Payload         any    `json:"payload"`
	}{ProtocolVersion, kind, id, payload})
	return data
}

// deviceUpdates returns a state.devices message when the device list changed.
func deviceUpdates(previous, current snapshotDTO) []outbound {
	updates := make([]outbound, 0, 5)
	devicesEqual := slices.EqualFunc(previous.Devices, current.Devices, func(a, b deviceDTO) bool {
		return a.ID == b.ID && a.Label == b.Label && a.Protocol == b.Protocol && slices.Equal(a.Capabilities, b.Capabilities)
	})
	if !devicesEqual {
		updates = append(updates, outbound{kind: "state.devices", data: mustEnvelope("state.devices", "", map[string]any{"revision": current.Revision, "devices": current.Devices})})
	}
	return updates
}

func stateUpdates(previous, current snapshotDTO) []outbound {
	// Active playback identity has no granular protocol message.
	if previous.ActiveDeviceID != current.ActiveDeviceID || previous.ActiveMediaName != current.ActiveMediaName || previous.ActiveStation != current.ActiveStation || previous.ActiveLive != current.ActiveLive {
		return []outbound{{kind: "state.snapshot", data: mustEnvelope("state.snapshot", "", current)}}
	}
	updates := deviceUpdates(previous, current)
	if !slices.Equal(previous.Queue, current.Queue) {
		updates = append(updates, outbound{kind: "state.queue", data: mustEnvelope("state.queue", "", map[string]any{"revision": current.Revision, "queue": current.Queue})})
	}
	if previous.PlaybackState != current.PlaybackState || previous.Position != current.Position || previous.Duration != current.Duration || previous.Volume != current.Volume || previous.Muted != current.Muted || previous.HasSession != current.HasSession || previous.StreamTitle != current.StreamTitle {
		updates = append(updates, outbound{kind: "state.playback", data: mustEnvelope("state.playback", "", map[string]any{"revision": current.Revision, "state": current.PlaybackState, "position": current.Position, "duration": current.Duration, "volume": current.Volume, "muted": current.Muted, "has_session": current.HasSession, "stream_title": current.StreamTitle})})
	}
	if previous.SelectedDeviceID != current.SelectedDeviceID || previous.SelectedMedia != current.SelectedMedia || previous.SelectedMediaName != current.SelectedMediaName || previous.SelectedSubtitle != current.SelectedSubtitle || previous.SelectedSubtitleName != current.SelectedSubtitleName || previous.Transcode != current.Transcode || previous.MediaType != current.MediaType || previous.ArtworkID != current.ArtworkID || previous.SelectedLive != current.SelectedLive || previous.SelectedStation != current.SelectedStation || previous.AudioTrack != current.AudioTrack || !slices.Equal(previous.AudioTracks, current.AudioTracks) {
		updates = append(updates, outbound{kind: "state.selection", data: mustEnvelope("state.selection", "", map[string]any{"revision": current.Revision, "device_id": current.SelectedDeviceID, "media": current.SelectedMedia, "media_name": current.SelectedMediaName, "subtitle": current.SelectedSubtitle, "subtitle_name": current.SelectedSubtitleName, "transcode": current.Transcode, "media_type": current.MediaType, "artwork_id": current.ArtworkID, "live": current.SelectedLive, "station": current.SelectedStation, "audio_tracks": current.AudioTracks, "audio_track": current.AudioTrack})})
	}
	if previous.Policy != current.Policy {
		updates = append(updates, outbound{kind: "state.policy", data: mustEnvelope("state.policy", "", map[string]any{"revision": current.Revision, "policy": current.Policy})})
	}
	// A changed revision outside granular DTO fields needs authoritative state.
	if len(updates) == 0 {
		updates = append(updates, outbound{kind: "state.snapshot", data: mustEnvelope("state.snapshot", "", current)})
	}
	return updates
}

func (h *hub) snapshots() {
	defer close(h.done)
	ticker := time.NewTicker(h.cfg.snapshotEvery)
	defer ticker.Stop()
	var previous snapshotDTO
	var lastDeviceCheck time.Time
	havePrevious := false
	for {
		select {
		case <-h.stop:
			return
		case <-ticker.C:
			h.mu.Lock()
			hasClients := len(h.clients) > 0
			h.mu.Unlock()
			if !hasClients {
				havePrevious = false
				continue
			}
			// Pairings saved by the GUI, CLI or a managed child's parent and
			// receiver info from mDNS change without a revision: re-check.
			force := h.forceDevices.Swap(false) || time.Since(lastDeviceCheck) >= deviceRecheckEvery
			s, err := h.controller.Snapshot(context.Background())
			if err != nil || havePrevious && s.Revision == previous.Revision && !force {
				continue
			}
			lastDeviceCheck = time.Now()
			current := h.cfg.project(s)
			var updates []outbound
			switch {
			case !havePrevious:
				updates = []outbound{{kind: "state.snapshot", data: mustEnvelope("state.snapshot", "", current)}}
			case s.Revision == previous.Revision:
				// Forced: only store- or mDNS-backed capabilities can differ.
				updates = deviceUpdates(previous, current)
			default:
				updates = stateUpdates(previous, current)
			}
			previous, havePrevious = current, true
			h.mu.Lock()
			clients := make([]*client, 0, len(h.clients))
			for c := range h.clients {
				clients = append(clients, c)
			}
			h.mu.Unlock()
			for _, c := range clients {
				for _, update := range updates {
					c.enqueue(update.kind, update.data)
				}
			}
		}
	}
}
