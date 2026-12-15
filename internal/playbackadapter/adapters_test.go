package playbackadapter

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/playback"
	"go2tv.app/go2tv/v2/soapcalls"
)

type callbackURL string

func (u callbackURL) CallbackURL() string { return string(u) }

func emitCallback(bridge *CallbackBridge, event playback.DLNACallbackEvent) {
	bridge.mu.RLock()
	stream := bridge.streams[event.Generation]
	bridge.mu.RUnlock()
	if stream != nil {
		stream.deliver(event)
	}
}

func TestScannerMapsPrivateEndpoints(t *testing.T) {
	scanner := Scanner{ScanFunc: func(context.Context, int) ([]devices.Device, error) {
		return []devices.Device{{Name: "TV", Addr: "http://192.0.2.2/device", Type: devices.DeviceTypeDLNA, IsAudioOnly: true}}, nil
	}}
	found, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(found) != 1 || found[0].Name != "TV" || found[0].Endpoint != "http://192.0.2.2/device" || !found[0].AudioOnly {
		t.Fatalf("devices = %#v", found)
	}
	if found[0].ID != "" {
		t.Fatalf("scanner assigned stable ID: %q", found[0].ID)
	}
}

func TestChromecastCancellationInterruptsAndReleasesCall(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	operationDone := make(chan struct{})
	var releaseOnce sync.Once
	cast := &Chromecast{interrupt: func() error {
		releaseOnce.Do(func() { close(release) })
		return nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- cast.call(ctx, func() error {
			close(started)
			<-release
			close(operationDone)
			return nil
		})
	}()
	<-started
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call = %v", err)
	}
	select {
	case <-operationDone:
	default:
		t.Fatal("canceled call returned before operation stopped")
	}
	if err := cast.call(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("next call: %v", err)
	}
}

func TestQueuedChromecastCancellationDoesNotInterruptActiveCall(t *testing.T) {
	activeStarted := make(chan struct{})
	release := make(chan struct{})
	activeResult := make(chan error, 1)
	interrupts := 0
	var mu sync.Mutex
	cast := &Chromecast{interrupt: func() error {
		mu.Lock()
		interrupts++
		mu.Unlock()
		return nil
	}}
	go func() {
		activeResult <- cast.call(context.Background(), func() error {
			close(activeStarted)
			<-release
			return nil
		})
	}()
	<-activeStarted
	ctx, cancel := context.WithCancel(context.Background())
	queuedResult := make(chan error, 1)
	go func() { queuedResult <- cast.call(ctx, func() error { return nil }) }()
	cancel()
	close(release)
	if err := <-activeResult; err != nil {
		t.Fatal(err)
	}
	if err := <-queuedResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued call = %v", err)
	}
	mu.Lock()
	gotInterrupts := interrupts
	mu.Unlock()
	if gotInterrupts != 0 {
		t.Fatalf("queued cancellation interrupted active call %d times", gotInterrupts)
	}
}

func TestChromecastStatusCancellationPreservesConnection(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	operationDone := make(chan struct{})
	interrupts := 0
	var mu sync.Mutex
	cast := &Chromecast{interrupt: func() error {
		mu.Lock()
		interrupts++
		mu.Unlock()
		return nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := cast.statusCall(ctx, func() (playback.CastStatus, error) {
			close(started)
			<-release
			close(operationDone)
			return playback.CastStatus{PlayerState: "PLAYING"}, nil
		})
		result <- err
	}()
	<-started
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("status cancellation = %v", err)
	}
	mu.Lock()
	gotInterrupts := interrupts
	mu.Unlock()
	if gotInterrupts != 0 {
		t.Fatalf("status cancellation interrupted connection %d times", gotInterrupts)
	}

	nextResult := make(chan error, 1)
	go func() { nextResult <- cast.call(context.Background(), func() error { return nil }) }()
	select {
	case err := <-nextResult:
		t.Fatalf("replacement passed in-flight status: %v", err)
	default:
	}
	close(release)
	select {
	case <-operationDone:
	case <-time.After(time.Second):
		t.Fatal("status request did not finish")
	}
	if err := <-nextResult; err != nil {
		t.Fatalf("replacement call: %v", err)
	}
}

func TestCallbackBridgeValidatedDelivery(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()
	if err := bridge.Configure(9, "session", net.ParseIP("192.0.2.10"), "video/mp4", nil); err != nil {
		t.Fatalf("configure: %v", err)
	}
	body := `<propertyset><property><LastChange><Event><InstanceID val="0"><TransportState val="PLAYING"/></InstanceID></Event></LastChange></property></propertyset>`
	req := httptest.NewRequest("NOTIFY", "/callback", strings.NewReader(body))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("SID", "uuid:session")
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("NTS", "upnp:propchange")
	req.Header.Set("SEQ", "1")
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	rec := httptest.NewRecorder()
	bridge.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	select {
	case event := <-bridge.Events(9):
		if event.Generation != 9 || event.TransportState != "PLAYING" {
			t.Fatalf("event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("event timeout")
	}
}

func TestDLNAActivateCallbacksIsGenerationIdempotent(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()
	dlna := &DLNA{
		payload:   &soapcalls.TVPayload{PinnedIP: "192.0.2.10"},
		callbacks: bridge,
		sid:       "session",
		mediaType: "video/mp4",
	}

	if err := dlna.ActivateCallbacks(7); err != nil {
		t.Fatalf("first activation: %v", err)
	}
	bridge.mu.RLock()
	first := bridge.session
	bridge.mu.RUnlock()
	if first == nil {
		t.Fatal("callback session missing")
	}

	if err := dlna.ActivateCallbacks(7); err != nil {
		t.Fatalf("repeated activation: %v", err)
	}
	bridge.mu.RLock()
	repeated := bridge.session
	bridge.mu.RUnlock()
	if repeated != first {
		t.Fatal("same generation replaced callback session")
	}

	if err := dlna.ActivateCallbacks(8); err != nil {
		t.Fatalf("new generation activation: %v", err)
	}
	bridge.mu.RLock()
	reconfigured := bridge.session
	bridge.mu.RUnlock()
	if reconfigured == first {
		t.Fatal("new generation kept callback session")
	}
}

func TestCallbackBridgeGenerationStreamsAndTerminalDelivery(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()

	first := bridge.register(1)
	second := bridge.register(2)
	if first == second {
		t.Fatal("generations share callback stream")
	}
	emitCallback(bridge, playback.DLNACallbackEvent{Generation: 2, TransportState: "PLAYING"})
	select {
	case event := <-bridge.Events(2):
		if event.Generation != 2 || event.TransportState != "PLAYING" {
			t.Fatalf("event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("current generation event missing")
	}
	select {
	case event := <-first.events:
		t.Fatalf("old generation received %#v", event)
	default:
	}
	if err := bridge.Configure(2, "old-session", net.ParseIP("192.0.2.10"), "audio/mpeg", nil); err != nil {
		t.Fatalf("configure old generation: %v", err)
	}
	if err := bridge.Configure(3, "new-session", net.ParseIP("192.0.2.10"), "audio/mpeg", nil); err != nil {
		t.Fatalf("configure new generation: %v", err)
	}
	bridge.mu.RLock()
	currentSession := bridge.session
	bridge.mu.RUnlock()
	bridge.CloseGeneration(2)
	bridge.mu.RLock()
	currentAfterStaleClose := bridge.session
	bridge.mu.RUnlock()
	if currentAfterStaleClose == nil || currentAfterStaleClose != currentSession {
		t.Fatal("stale generation closed current callback session")
	}

	stream := bridge.register(3)
	for range callbackQueueSize {
		stream.events <- playback.DLNACallbackEvent{Generation: 3, TransportState: "PLAYING"}
	}
	delivered := make(chan struct{})
	started := make(chan struct{})
	go func() {
		close(started)
		emitCallback(bridge, playback.DLNACallbackEvent{Generation: 3, TransportState: "STOPPED"})
		close(delivered)
	}()
	<-started
	select {
	case <-delivered:
		t.Fatal("terminal event dropped from full stream")
	case <-time.After(10 * time.Millisecond):
	}
	<-stream.events
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("terminal delivery remained blocked")
	}
	found := false
	for range callbackQueueSize {
		if event := <-stream.events; event.TransportState == "STOPPED" {
			found = true
		}
	}
	if !found {
		t.Fatal("terminal event missing")
	}
}

func TestDLNARegistersCallbacksBeforeSetURIAndRecoversGapState(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()
	callbackReady := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`<root><device><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><controlURL>/transport</controlURL><eventSubURL>/events</eventSubURL></service>
</serviceList></device></root>`))
		case "SUBSCRIBE":
			w.Header().Set("SID", "uuid:session")
			w.Header().Set("TIMEOUT", "Second-300")
			w.WriteHeader(http.StatusOK)
		case "UNSUBSCRIBE":
			w.WriteHeader(http.StatusOK)
		case http.MethodPost:
			action := r.Header.Get("SOAPAction")
			switch {
			case strings.Contains(action, "#SetAVTransportURI"):
				bridge.mu.RLock()
				ready := bridge.hasSession && bridge.sessionGeneration == 11 && bridge.streams[11] != nil
				bridge.mu.RUnlock()
				callbackReady <- ready
			case strings.Contains(action, "#GetTransportInfo"):
				_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>STOPPED</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			}
		}
	}))
	defer server.Close()

	dlna, err := NewDLNA(context.Background(), DLNAConfig{
		Endpoint:    server.URL,
		CallbackURL: callbackURL(server.URL + "/callback"),
		Callbacks:   bridge,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = dlna.Stop(context.Background())
		_ = dlna.Close(context.Background())
	}()

	if err := dlna.ActivateCallbacks(11); err != nil {
		t.Fatalf("register callbacks: %v", err)
	}
	if bridge.Events(11) == nil {
		t.Fatal("generation stream not registered")
	}
	if err := dlna.Load(context.Background(), playback.LoadRequest{MediaURL: "http://127.0.0.1/media.mp3", MediaType: "audio/mpeg"}); err != nil {
		t.Fatalf("load: %v", err)
	}
	select {
	case ready := <-callbackReady:
		if !ready {
			t.Fatal("callbacks configured after SetAVTransportURI")
		}
	case <-time.After(time.Second):
		t.Fatal("SetAVTransportURI missing")
	}

	dlna.CallbackGap(context.Background(), "session", 1, 3)
	select {
	case event := <-bridge.Events(11):
		if event.Generation != 11 || event.TransportState != "STOPPED" {
			t.Fatalf("recovered event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("recovered STOPPED missing")
	}
}

func TestDLNAGaplessQueuesAndReadsNextURI(t *testing.T) {
	var setNextBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`<root><device><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><controlURL>/transport</controlURL><eventSubURL>/events</eventSubURL></service>
</serviceList></device></root>`))
		case http.MethodPost:
			action := r.Header.Get("SOAPAction")
			switch {
			case strings.Contains(action, "#SetNextAVTransportURI"):
				body, _ := io.ReadAll(r.Body)
				setNextBody = string(body)
			case strings.Contains(action, "#GetMediaInfo"):
				_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetMediaInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><NextURI>http://127.0.0.1/next.mp3</NextURI></u:GetMediaInfoResponse></s:Body></s:Envelope>`))
			}
		}
	}))
	defer server.Close()
	dlna, err := NewDLNA(context.Background(), DLNAConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	request := playback.LoadRequest{
		MediaURL: "http://127.0.0.1/next.mp3", MediaType: "audio/mpeg",
		Duration: 100, Transcode: true,
	}
	request.Metadata.Title = "Next track"
	if err := dlna.SetNext(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(setNextBody, "<NextURI>http://127.0.0.1/next.mp3</NextURI>") ||
		!strings.Contains(setNextBody, "Next track") ||
		!strings.Contains(setNextBody, "DLNA.ORG_CI=1") ||
		!strings.Contains(setNextBody, "duration=&#34;00:01:40&#34;") {
		t.Fatalf("SetNextAVTransportURI body = %q", setNextBody)
	}
	nextURI, err := dlna.NextURI(context.Background())
	if err != nil || nextURI != request.MediaURL {
		t.Fatalf("NextURI = %q, %v", nextURI, err)
	}
}

func TestDLNALoadFreshStreamSuppressesReloadDoubleStop(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()
	subscriptions := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`<root><device><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><controlURL>/transport</controlURL><eventSubURL>/events</eventSubURL></service>
</serviceList></device></root>`))
		case "SUBSCRIBE":
			subscriptions++
			w.Header().Set("SID", "uuid:session-"+strconv.Itoa(subscriptions))
			w.Header().Set("TIMEOUT", "Second-300")
			w.WriteHeader(http.StatusOK)
		case "UNSUBSCRIBE", http.MethodPost:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	dlna, err := NewDLNA(context.Background(), DLNAConfig{
		Endpoint:    server.URL,
		CallbackURL: callbackURL(server.URL + "/callback"),
		Callbacks:   bridge,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dlna.Close(context.Background()) }()
	if err := dlna.ActivateCallbacks(7); err != nil {
		t.Fatal(err)
	}
	registered := bridge.currentStream(7)
	request := playback.LoadRequest{MediaURL: "http://127.0.0.1/media.mp3", MediaType: "audio/mpeg"}
	if err := dlna.Load(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	first := bridge.currentStream(7)
	if first == nil || first == registered {
		t.Fatal("first load reused callback stream")
	}
	if err := dlna.SuppressCallbackStops(7, true); err != nil {
		t.Fatal(err)
	}
	emitCallback(bridge, playback.DLNACallbackEvent{Generation: 7, TransportState: "STOPPED"})
	select {
	case event := <-first.events:
		t.Fatalf("intentional STOPPED delivered: %#v", event)
	default:
	}
	if err := dlna.Load(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	second := bridge.currentStream(7)
	if second == nil || second == first {
		t.Fatal("reload reused callback stream")
	}
	if !second.suppressStops.Load() {
		t.Fatal("reload lost STOPPED suppression")
	}
	emitCallback(bridge, playback.DLNACallbackEvent{Generation: 7, TransportState: "STOPPED"})
	select {
	case event := <-second.events:
		t.Fatalf("reload delivered intentional STOPPED: %#v", event)
	default:
	}
	if err := dlna.SuppressCallbackStops(7, false); err != nil {
		t.Fatal(err)
	}
	emitCallback(bridge, playback.DLNACallbackEvent{Generation: 7, TransportState: "STOPPED"})
	select {
	case event := <-second.events:
		if event.TransportState != "STOPPED" {
			t.Fatalf("reload event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("reload STOPPED missing")
	}
	if dlna.sid != "session-2" {
		t.Fatalf("callback SID = %q", dlna.sid)
	}
}

func TestDLNACallbackGapCannotInjectIntoReloadStream(t *testing.T) {
	bridge := NewCallbackBridge()
	defer bridge.Close()
	subscriptions := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`<root><device><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><controlURL>/transport</controlURL><eventSubURL>/events</eventSubURL></service>
</serviceList></device></root>`))
		case "SUBSCRIBE":
			subscriptions++
			w.Header().Set("SID", "uuid:session-"+strconv.Itoa(subscriptions))
			w.Header().Set("TIMEOUT", "Second-300")
			w.WriteHeader(http.StatusOK)
		case "UNSUBSCRIBE":
			w.WriteHeader(http.StatusOK)
		case http.MethodPost:
			if strings.Contains(r.Header.Get("SOAPAction"), "#GetTransportInfo") {
				_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>STOPPED</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	dlna, err := NewDLNA(context.Background(), DLNAConfig{
		Endpoint: server.URL, CallbackURL: callbackURL(server.URL + "/callback"), Callbacks: bridge,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dlna.Close(context.Background()) }()
	if err := dlna.ActivateCallbacks(12); err != nil {
		t.Fatal(err)
	}
	request := playback.LoadRequest{MediaURL: "http://127.0.0.1/media.mp3", MediaType: "audio/mpeg"}
	if err := dlna.Load(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	old := callbackGapRecovery{
		dlna: dlna, generation: 12, sid: dlna.sid,
		epoch: dlna.callbackEpoch, stream: bridge.currentStream(12),
	}
	if err := dlna.Load(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	current := bridge.currentStream(12)
	old.CallbackGap(context.Background(), old.sid, 1, 3)
	select {
	case event := <-current.events:
		t.Fatalf("stale gap injected %#v", event)
	default:
	}
	if subscriptions != 2 {
		t.Fatalf("stale gap renewed subscription: %d", subscriptions)
	}
}

func TestDLNAReadsRendererState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`<root><device><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType><serviceId>urn:upnp-org:serviceId:RenderingControl</serviceId><controlURL>/rendering</controlURL></service>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><controlURL>/transport</controlURL><eventSubURL>/events</eventSubURL></service>
</serviceList></device></root>`))
			return
		}
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		action := r.Header.Get("SOAPAction")
		switch {
		case r.URL.Path == "/rendering" && strings.Contains(action, "#GetVolume"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetVolumeResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"><CurrentVolume>37</CurrentVolume></u:GetVolumeResponse></s:Body></s:Envelope>`))
		case r.URL.Path == "/transport" && strings.Contains(action, "#GetPositionInfo"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><TrackDuration>01:02:03.75</TrackDuration><RelTime>00:01:05.20</RelTime></u:GetPositionInfoResponse></s:Body></s:Envelope>`))
		default:
			t.Errorf("unexpected request path=%q action=%q", r.URL.Path, action)
		}
	}))
	defer server.Close()
	transport, err := NewDLNA(context.Background(), DLNAConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	volume, err := transport.Volume(context.Background())
	if err != nil || volume != 37 {
		t.Fatalf("volume = %d, err = %v", volume, err)
	}
	position, err := transport.Position(context.Background())
	if err != nil || position.Duration != 3723 || position.Current != 65 {
		t.Fatalf("position = %#v, err = %v", position, err)
	}
}

// apSession fakes one AirPlay receiver session.
type apSession struct {
	mu        sync.Mutex
	st        airplay.Status
	waitErr   error
	waitBlock bool
	volErr    error
	volStall  bool          // SetVolume waits for ctx, as a request in a dropout
	infoGate  chan struct{} // PlaybackInfo blocks until closed, when set
	played    chan struct{}
	plays     []airplay.PlayOptions
	subs      []int
	resumes   int
	done      chan struct{}
	closeOnce sync.Once
}

func newAPSession() *apSession {
	return &apSession{
		st:     airplay.Status{State: "playing", Rate: 1, Started: true, Duration: time.Minute},
		played: make(chan struct{}, 8),
		done:   make(chan struct{}),
	}
}

func (s *apSession) Play(_ context.Context, _ string, po airplay.PlayOptions) error {
	s.mu.Lock()
	s.plays = append(s.plays, po)
	s.mu.Unlock()
	s.played <- struct{}{}
	return nil
}
func (s *apSession) Clear(context.Context) error { return nil }

func (s *apSession) WaitStarted(ctx context.Context) error {
	s.mu.Lock()
	block, err := s.waitBlock, s.waitErr
	s.mu.Unlock()
	if !block {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return airplay.ErrClosed
	}
}

func (s *apSession) Pause(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Rate = 0
	return nil
}

func (s *apSession) Resume(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumes++
	s.st.Rate = 1
	return nil
}

func (s *apSession) Seek(context.Context, time.Duration) error { return nil }

func (s *apSession) SetVolume(ctx context.Context, _ float64) error {
	s.mu.Lock()
	stall := s.volStall
	s.mu.Unlock()
	if stall {
		<-ctx.Done()
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.volErr
}

// ReadVolumeDB reads a muted receiver.
func (s *apSession) ReadVolumeDB(context.Context) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return airplay.VolumeDB(0), s.volErr
}

func (s *apSession) SelectSubtitle(_ context.Context, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append(s.subs, id)
	return nil
}

func (s *apSession) PlaybackInfo(ctx context.Context) (airplay.Status, error) {
	s.mu.Lock()
	gate := s.infoGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return airplay.Status{}, ctx.Err()
		}
	}
	return s.Status(), nil
}

func (s *apSession) Status() airplay.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *apSession) Info() airplay.ReceiverInfo { return airplay.ReceiverInfo{} }
func (s *apSession) Done() <-chan struct{}      { return s.done }
func (s *apSession) Err() error                 { return nil }

func (s *apSession) Close() error {
	s.closeOnce.Do(func() { close(s.done) })
	return nil
}

func (s *apSession) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

var (
	apTransientInfo = airplay.ReceiverInfo{Features: airplay.Features{1 << airplay.FeatureCoreUtilsPairing}}
	apDevice        = playback.Device{Name: "Mac", Protocol: devices.DeviceTypeAirPlay, Endpoint: "http://192.0.2.10:7000", PairingID: "test-psi"}
)

// openTestAirPlay opens a transient receiver whose every dial yields sess.
func openTestAirPlay(t *testing.T, sess *apSession) *AirPlay {
	t.Helper()
	f := &Factory{
		airplayProbe: func(context.Context, string) (airplay.ReceiverInfo, error) { return apTransientInfo, nil },
		airplayDial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
			return sess, nil
		},
	}
	transport, err := f.Open(t.Context(), apDevice)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ap, ok := transport.(*AirPlay)
	if !ok {
		t.Fatalf("transport = %T", transport)
	}
	t.Cleanup(func() { _ = ap.Close(context.Background()) })
	return ap
}

// Server mode finds stored pairings by this id.
func TestScannerCarriesAirPlayPairingID(t *testing.T) {
	scanner := Scanner{ScanFunc: func(context.Context, int) ([]devices.Device, error) {
		return []devices.Device{{Name: "R", Addr: "http://192.0.2.3:7000", Type: devices.DeviceTypeAirPlay, ID: "aa-psi"}}, nil
	}}
	found, err := scanner.Scan(t.Context())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(found) != 1 || found[0].PairingID != "aa-psi" {
		t.Fatalf("devices = %#v, want pairing id aa-psi", found)
	}
}

// Server mode dials with the pairing the GUI or CLI saved for the receiver.
func TestAirPlayFactoryOpen(t *testing.T) {
	creds := airplay.Credentials{ReceiverKey: make(ed25519.PublicKey, ed25519.PublicKeySize), Seed: make([]byte, ed25519.SeedSize), ReceiverID: []byte(apDevice.PairingID), ClientID: []byte("go2tv")}
	pinInfo := airplay.ReceiverInfo{StatusFlags: airplay.FlagPINRequired}
	passwordInfo := airplay.ReceiverInfo{PasswordRequired: true}
	tt := []struct {
		name      string
		info      airplay.ReceiverInfo
		stored    *airplaycreds.Record
		dialErr   error
		wantErr   error
		wantDials int
		wantAuth  airplay.Auth
	}{
		{name: "pin receiver without pairing", info: pinInfo, wantErr: playback.ErrPairingRequired},
		{name: "transient refused needs pin", info: apTransientInfo, dialErr: airplay.ErrPairingRejected, wantErr: playback.ErrPairingRequired, wantDials: 1},
		{name: "password receiver without password needs pairing", info: passwordInfo, wantErr: playback.ErrPairingRequired},
		{name: "transient accepted", info: apTransientInfo, wantDials: 1, wantAuth: airplay.Auth{Transient: true}},
		{name: "mac accept prompt unanswered", info: apTransientInfo, dialErr: airplay.ErrNotAccepted, wantErr: playback.ErrNotAccepted, wantDials: 1},
		{
			name: "pin receiver uses stored pairing", info: pinInfo,
			stored:    &airplaycreds.Record{ReceiverID: apDevice.PairingID, Credentials: creds.String()},
			wantDials: 1, wantAuth: airplay.Auth{Creds: &creds},
		},
		{
			name: "password receiver uses stored password", info: passwordInfo,
			stored:    &airplaycreds.Record{ReceiverID: apDevice.PairingID, Password: "la la"},
			wantDials: 1, wantAuth: airplay.Auth{Transient: true, Password: "la la"},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			store := airplaycreds.NewFileStore(filepath.Join(t.TempDir(), "airplay-pairings.json"))
			if tc.stored != nil {
				if err := store.Save(*tc.stored); err != nil {
					t.Fatalf("save: %v", err)
				}
			}
			var dials int
			var auth airplay.Auth
			f := &Factory{
				AirPlayStore: store,
				airplayProbe: func(context.Context, string) (airplay.ReceiverInfo, error) { return tc.info, nil },
				airplayDial: func(_ context.Context, _ string, a airplay.Auth, _ airplay.Options) (airplaycast.Session, error) {
					dials++
					auth = a
					if tc.dialErr != nil {
						return nil, tc.dialErr
					}
					return newAPSession(), nil
				},
			}
			transport, err := f.Open(t.Context(), apDevice)
			if transport != nil {
				t.Cleanup(func() { _ = transport.Close(context.Background()) })
			}
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("open: %v", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("open err = %v, want %v", err, tc.wantErr)
			case tc.wantErr != nil && transport != nil:
				t.Fatalf("failed open returned transport %T", transport)
			}
			if dials != tc.wantDials {
				t.Fatalf("dials = %d, want %d", dials, tc.wantDials)
			}
			if tc.wantErr == nil && (auth.Transient != tc.wantAuth.Transient || auth.Password != tc.wantAuth.Password ||
				(auth.Creds == nil) != (tc.wantAuth.Creds == nil) || (auth.Creds != nil && auth.Creds.String() != tc.wantAuth.Creds.String())) {
				t.Fatalf("dial auth = transient %v password %t creds %t, want %+v", auth.Transient, auth.Password != "", auth.Creds != nil, tc.wantAuth)
			}
		})
	}
}

func TestAirPlayLoadQueuesMediaForm(t *testing.T) {
	const hlsType = "application/vnd.apple.mpegurl"
	tt := []struct {
		name     string
		req      playback.LoadRequest
		wantType airplay.MediaType
		wantLive bool
		wantSubs []int
	}{
		{
			name:     "server hls plays as file with subtitle rendition",
			req:      playback.LoadRequest{MediaURL: "http://h/hls/master.m3u8", MediaType: hlsType, SubtitleURL: "http://h/hls/subs.m3u8", Start: 30},
			wantType: airplay.MediaTypeFile, wantSubs: []int{0},
		},
		{
			name:     "live hls station streams",
			req:      playback.LoadRequest{MediaURL: "http://radio/live.m3u8", MediaType: hlsType, Live: true},
			wantType: airplay.MediaTypeStreaming, wantLive: true,
		},
		{
			name:     "direct mp4 selects no subtitle",
			req:      playback.LoadRequest{MediaURL: "http://h/movie.mp4", MediaType: "video/mp4", SubtitleURL: "http://h/movie.srt"},
			wantType: airplay.MediaTypeFile,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := newAPSession()
			ap := openTestAirPlay(t, sess)
			if err := ap.Load(t.Context(), tc.req); err != nil {
				t.Fatalf("load: %v", err)
			}
			sess.mu.Lock()
			defer sess.mu.Unlock()
			if len(sess.plays) != 1 {
				t.Fatalf("plays = %d", len(sess.plays))
			}
			po := sess.plays[0]
			if po.MediaType != tc.wantType || po.Live != tc.wantLive || po.Start != time.Duration(tc.req.Start)*time.Second {
				t.Fatalf("play options = %+v, want type %v live %v start %ds", po, tc.wantType, tc.wantLive, tc.req.Start)
			}
			if !slices.Equal(sess.subs, tc.wantSubs) {
				t.Fatalf("subtitle selections = %v, want %v", sess.subs, tc.wantSubs)
			}
		})
	}
}

func TestAirPlayLoadVerdict(t *testing.T) {
	tt := []struct {
		name        string
		waitErr     error
		notStarted  bool
		wantWrapped error
	}{
		{"start timeout is unplayable", fmt.Errorf("%w: %w", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout), true, airplay.ErrStartTimeout},
		// A transcode retry cannot fix an unreachable media server.
		{"receiver cannot fetch is no codec verdict", airplay.ErrCannotFetch, false, playback.ErrAirPlayCannotFetch},
		// A verdict on the item: the session stays for the next load.
		{"refused item is no codec verdict", airplay.ErrRefused, false, playback.ErrAirPlayFailed},
		// The Web UI must say the speaker is unsupported, not that the media is.
		{"PTP-only speaker is unsupported", airplay.ErrNeedsPTP, false, playback.ErrUnsupported},
		// Fixable on this computer: the Web UI must name the ports, not "unsupported".
		{"PTP ports taken", fmt.Errorf("usePTP: %w", airplay.ErrPTPPorts), false, playback.ErrAirPlayPTPPorts},
		{"PTP speaker silent", fmt.Errorf("WaitStarted: %w", airplay.ErrNoPTPReply), false, playback.ErrAirPlayNoPTPReply},
		// The Web UI must explain the refusal, not show raw text.
		{"setup refused", fmt.Errorf("setupRequest: %w", airplay.ErrSetupRefused), false, playback.ErrAirPlaySetupRefused},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := newAPSession()
			sess.waitErr = tc.waitErr
			ap := openTestAirPlay(t, sess)
			err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/movie.mp4", MediaType: "video/mp4"})
			if errors.Is(err, playback.ErrAirPlayNotStarted) != tc.notStarted || !errors.Is(err, tc.wantWrapped) {
				t.Fatalf("load err = %v, want not-started %v wrapping %v", err, tc.notStarted, tc.wantWrapped)
			}
		})
	}
}

func TestAirPlayCancelledLoadInterruptsAndReleasesCall(t *testing.T) {
	sess := newAPSession()
	sess.waitBlock = true
	ap := openTestAirPlay(t, sess)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		result <- ap.Load(ctx, playback.LoadRequest{MediaURL: "http://h/movie.mp4", MediaType: "video/mp4"})
	}()
	<-sess.played
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled load = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled load did not return")
	}
	if !sess.closed() {
		t.Fatal("cancelled load left the receiver session open")
	}
	next := make(chan error, 1)
	go func() { next <- ap.Pause(t.Context()) }()
	select {
	case <-next:
	case <-time.After(2 * time.Second):
		t.Fatal("call after cancelled load stayed blocked")
	}
}

// A control the receiver leaves unanswered until the operation deadline, as
// in a network dropout, fails alone: the cast goes on.
func TestAirPlayUnansweredControlKeepsSession(t *testing.T) {
	sess := newAPSession()
	ap := openTestAirPlay(t, sess)
	if err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/song.mp3", MediaType: "audio/mpeg"}); err != nil {
		t.Fatalf("load: %v", err)
	}
	sess.mu.Lock()
	sess.volStall = true
	sess.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := ap.SetVolume(ctx, 40); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unanswered volume = %v", err)
	}
	if sess.closed() {
		t.Fatal("unanswered volume closed the receiver session")
	}
	if err := ap.Pause(t.Context()); err != nil {
		t.Fatalf("pause after unanswered volume: %v", err)
	}
}

func TestAirPlayCancelledStatusKeepsSession(t *testing.T) {
	sess := newAPSession()
	gate := make(chan struct{})
	ap := openTestAirPlay(t, sess)
	if err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/movie.mp4", MediaType: "video/mp4"}); err != nil {
		t.Fatalf("load: %v", err)
	}
	sess.mu.Lock()
	sess.infoGate = gate
	sess.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := ap.Status(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled status = %v", err)
	}
	if sess.closed() {
		t.Fatal("cancelled status poll closed the receiver session")
	}
	close(gate)
	status, err := ap.Status(t.Context())
	if err != nil || status.PlayerState != airplaycast.StatePlaying || status.Duration != 60 {
		t.Fatalf("status after cancelled poll = %+v, %v", status, err)
	}
}

func TestAirPlayPlayResumesOnlyPausedItem(t *testing.T) {
	tt := []struct {
		name        string
		pause       bool
		wantResumes int
	}{
		{"playing item is left alone", false, 0},
		{"paused item resumes", true, 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := newAPSession()
			ap := openTestAirPlay(t, sess)
			ctx := t.Context()
			if err := ap.Load(ctx, playback.LoadRequest{MediaURL: "http://h/movie.mp4", MediaType: "video/mp4"}); err != nil {
				t.Fatalf("load: %v", err)
			}
			if tc.pause {
				if err := ap.Pause(ctx); err != nil {
					t.Fatalf("pause: %v", err)
				}
			}
			if err := ap.Play(ctx); err != nil {
				t.Fatalf("play: %v", err)
			}
			sess.mu.Lock()
			defer sess.mu.Unlock()
			if sess.resumes != tc.wantResumes {
				t.Fatalf("resumes = %d, want %d", sess.resumes, tc.wantResumes)
			}
		})
	}
}

func TestAirPlayVolumeUnsupported(t *testing.T) {
	tt := []struct {
		name string
		op   func(context.Context, *AirPlay) error
	}{
		{"set volume", func(ctx context.Context, ap *AirPlay) error { return ap.SetVolume(ctx, 40) }},
		{"mute", func(ctx context.Context, ap *AirPlay) error { return ap.SetMute(ctx, true) }},
		{"read volume", func(ctx context.Context, ap *AirPlay) error { _, err := ap.Volume(ctx); return err }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := newAPSession()
			sess.volErr = fmt.Errorf("%w: 400", airplay.ErrVolumeUnsupported)
			ap := openTestAirPlay(t, sess)
			if err := tc.op(t.Context(), ap); !errors.Is(err, playback.ErrUnsupported) {
				t.Fatalf("err = %v, want playback.ErrUnsupported", err)
			}
		})
	}
}

// A receiver an earlier session left muted (lowest level) reports Muted, so
// the Web UI shows it.
func TestAirPlayStatusReportsReceiverMute(t *testing.T) {
	sess := newAPSession() // Volume reads 0: muted
	ap := openTestAirPlay(t, sess)
	if err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/song.mp3", MediaType: "audio/mpeg"}); err != nil {
		t.Fatalf("load: %v", err)
	}
	// The level is read in the background once the item plays.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := ap.Status(t.Context())
		if err == nil && st.VolumeKnown && st.Muted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %+v, %v; want known and muted", st, err)
		}
		time.Sleep(time.Millisecond)
	}
}

type apClock struct{ tick chan time.Time }

func (c apClock) NewTicker(time.Duration) playback.Ticker { return apTicker(c) }
func (apClock) NewTimer(time.Duration) playback.Timer     { return apTimer{} }

type apTicker apClock

func (t apTicker) C() <-chan time.Time { return t.tick }
func (apTicker) Stop()                 {}

type apTimer struct{}

func (apTimer) C() <-chan time.Time { return nil }
func (apTimer) Stop() bool          { return true }

type apSink chan playback.MonitorEvent

func (s apSink) HandleMonitorEvent(_ context.Context, e playback.MonitorEvent) { s <- e }

func TestRunMonitorDrivesAirPlay(t *testing.T) {
	tt := []struct {
		name      string
		mediaType string
		want      playback.MonitorEvent
	}{
		{"video played to end finishes", "video/mp4", playback.MonitorEvent{Terminal: playback.TerminalFinished}},
		{"image end only marks it shown", "image/png", playback.MonitorEvent{ImageReady: true}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := newAPSession()
			ap := openTestAirPlay(t, sess)
			if err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/item.mp4", MediaType: tc.mediaType}); err != nil {
				t.Fatalf("load: %v", err)
			}
			sess.mu.Lock()
			sess.st = airplay.Status{State: "stopped", Reason: "ended", Started: true}
			sess.mu.Unlock()
			clock := apClock{tick: make(chan time.Time, 1)}
			sink := make(apSink, 8)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				RunMonitor(ctx, playback.MonitorConfig{Generation: 7, Clock: clock, Sink: sink}, apDevice, ap)
				close(done)
			}()
			defer func() { cancel(); <-done }()
			clock.tick <- time.Now()
			select {
			case got := <-sink:
				if got.Terminal != tc.want.Terminal || got.ImageReady != tc.want.ImageReady || got.Err != nil {
					t.Fatalf("event = %+v, want terminal %q image ready %v", got, tc.want.Terminal, tc.want.ImageReady)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no monitor event")
			}
		})
	}
}

func TestRunMonitorAirPlayStartup(t *testing.T) {
	tt := []struct {
		name  string
		state string
	}{
		{"buffering", "loading"},
		{"idle before start", "stopped"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sess := newAPSession()
				ap := openTestAirPlay(t, sess)
				if err := ap.Load(t.Context(), playback.LoadRequest{MediaURL: "http://h/item.m3u8"}); err != nil {
					t.Fatalf("load: %v", err)
				}
				sess.mu.Lock()
				sess.st = airplay.Status{State: tc.state}
				sess.mu.Unlock()

				const limit = playback.AirPlayStartupTicks
				clock := apClock{tick: make(chan time.Time, limit)}
				sink := make(apSink, 1)
				running := true
				go RunMonitor(t.Context(), playback.MonitorConfig{
					Clock: clock, Sink: sink, AirPlayTranscoding: func() bool { return running },
				}, apDevice, ap)
				poll := func(n int) {
					for range n {
						clock.tick <- time.Now()
					}
					synctest.Wait()
				}
				poll(limit)
				running = false
				poll(limit - 1)
				select {
				case event := <-sink:
					t.Fatalf("startup ended early: %+v", event)
				default:
				}
				poll(1)
				select {
				case event := <-sink:
					if event.Terminal != playback.TerminalError || !errors.Is(event.Err, playback.ErrAirPlayNotStarted) {
						t.Fatalf("event = %+v, want ErrAirPlayNotStarted", event)
					}
				default:
					t.Fatalf("no startup failure after %d polls with producer done", limit)
				}
			})
		})
	}
}

// A GUI-managed child has no mDNS registry: the mode the parent announced
// must reach the facade so a transient receiver is not treated as PIN.
func TestAirPlayPairingModeFromManagedParent(t *testing.T) {
	tt := []airplay.PairingMode{airplay.PairingPIN, airplay.PairingTransient, airplay.PairingPassword, airplay.PairingUnsupported}
	for _, mode := range tt {
		t.Run(mode.String(), func(t *testing.T) {
			device := playback.Device{Protocol: devices.DeviceTypeAirPlay, Endpoint: "http://192.0.2.200:7000", PairingID: "child-only", PairingMode: mode.String()}
			if _, got := airplayReceiver(device); got != mode {
				t.Fatalf("mode = %v, want %v", got, mode)
			}
		})
	}
}
