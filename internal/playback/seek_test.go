package playback

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type seekDLNA struct {
	calls  []string
	seek   string
	load   LoadRequest
	pos    Position
	posErr error
}

func (m *seekDLNA) Load(_ context.Context, r LoadRequest) error {
	m.calls = append(m.calls, "load")
	m.load = r
	return nil
}
func (m *seekDLNA) Play(context.Context) error { m.calls = append(m.calls, "play"); return nil }
func (m *seekDLNA) Stop(context.Context) error { m.calls = append(m.calls, "stop"); return nil }
func (m *seekDLNA) Seek(_ context.Context, s string) error {
	m.calls = append(m.calls, "seek")
	m.seek = s
	return nil
}
func (m *seekDLNA) Position(context.Context) (Position, error) { return m.pos, m.posErr }

type seekCast struct {
	calls       []string
	seconds     int
	load        LoadRequest
	statuses    []CastStatus
	statusErr   error
	statusIndex int
}

func (m *seekCast) Seek(_ context.Context, s int) error {
	m.calls = append(m.calls, "seek")
	m.seconds = s
	return nil
}
func (m *seekCast) Status(context.Context) (CastStatus, error) {
	if m.statusErr != nil {
		return CastStatus{}, m.statusErr
	}
	if len(m.statuses) == 0 {
		return CastStatus{}, nil
	}
	i := m.statusIndex
	if i >= len(m.statuses) {
		i = len(m.statuses) - 1
	} else {
		m.statusIndex++
	}
	return m.statuses[i], nil
}
func (m *seekCast) LoadOnExisting(_ context.Context, r LoadRequest) error {
	m.calls = append(m.calls, "load-existing")
	m.load = r
	return nil
}

type seekAirPlay struct {
	calls     []string
	seconds   int
	load      LoadRequest
	status    AirPlayStatus
	statusErr error
}

func (m *seekAirPlay) Seek(_ context.Context, s int) error {
	m.calls = append(m.calls, "seek")
	m.seconds = s
	return nil
}
func (m *seekAirPlay) Status(context.Context) (AirPlayStatus, error) { return m.status, m.statusErr }
func (m *seekAirPlay) LoadOnExisting(_ context.Context, r LoadRequest) error {
	m.calls = append(m.calls, "load-existing")
	m.load = r
	return nil
}

type seekServer struct {
	calls   []string
	request ServerRequest
	route   MediaRoute
}

func (m *seekServer) Start(_ context.Context, r ServerRequest) (MediaRoute, error) {
	m.calls = append(m.calls, "start")
	m.request = r
	if m.route.URL == "" {
		return MediaRoute{URL: "http://route"}, nil
	}
	return m.route, nil
}
func (m *seekServer) Stop(context.Context) error                            { m.calls = append(m.calls, "stop"); return nil }
func (m *seekServer) Add(context.Context, RouteRequest) (MediaRoute, error) { return MediaRoute{}, nil }
func (m *seekServer) Remove(context.Context, string) error                  { return nil }

func TestSeekEngineFourPaths(t *testing.T) {
	t.Run("direct DLNA", func(t *testing.T) {
		d := &seekDLNA{}
		e := NewSeekEngine(d, nil, nil)
		if _, err := e.Seek(context.Background(), SeekRequest{Protocol: "DLNA", Seconds: 65, Duration: 100}); err != nil {
			t.Fatal(err)
		}
		if d.seek != "00:01:05" {
			t.Fatalf("seek %q", d.seek)
		}
	})
	t.Run("transcoded DLNA", func(t *testing.T) {
		d, s := &seekDLNA{}, &seekServer{}
		e := NewSeekEngine(d, nil, s)
		if _, err := e.Seek(context.Background(), SeekRequest{Protocol: "DLNA", Transcoded: true, Seconds: 20, Duration: 100}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d.calls, []string{"stop", "load", "play"}) {
			t.Fatalf("calls %v", d.calls)
		}
		if s.request.SeekOffset != 20 || d.load.MediaURL != "http://route" {
			t.Fatalf("restart values %#v %#v", s.request, d.load)
		}
	})
	t.Run("direct Chromecast", func(t *testing.T) {
		c := &seekCast{}
		e := NewSeekEngine(nil, c, nil)
		if _, err := e.Seek(context.Background(), SeekRequest{Protocol: "Chromecast", Seconds: 20, Duration: 100}); err != nil {
			t.Fatal(err)
		}
		if c.seconds != 20 {
			t.Fatalf("seek %d", c.seconds)
		}
	})
	t.Run("transcoded Chromecast", func(t *testing.T) {
		c, s := &seekCast{}, &seekServer{}
		e := NewSeekEngine(nil, c, s)
		if _, err := e.Seek(context.Background(), SeekRequest{Protocol: "Chromecast", Transcoded: true, Seconds: 20, Duration: 100}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c.calls, []string{"load-existing"}) || s.request.SeekOffset != 20 {
			t.Fatalf("calls %v request %#v", c.calls, s.request)
		}
	})
}

func TestValidateSeek(t *testing.T) {
	if !errors.Is(ValidateSeek(-1, 10), ErrSeekNegative) {
		t.Fatal("negative")
	}
	if !errors.Is(ValidateSeek(11, 10), ErrSeekPastDuration) {
		t.Fatal("past duration")
	}
	if err := ValidateSeek(10, 10); err != nil {
		t.Fatal(err)
	}
}

func TestSeekEngineAirPlayRouting(t *testing.T) {
	const hls = "application/vnd.apple.mpegurl"
	tt := []struct {
		name        string
		req         SeekRequest
		status      AirPlayStatus
		statusErr   error
		wantErr     error
		wantCalls   []string
		wantServer  []string
		wantSeek    int
		wantRestart bool
		wantOffset  int
		wantStart   int
		routeOffset float64
		noOffset    bool // the server does not report one
		// routeDuration is the probed source duration the server reports.
		routeDuration float64
	}{
		{
			// Stream copy starts on the keyframe before the target: the
			// receiver starts at the target inside it, not a GOP early.
			name:        "restart starts at the target past the keyframe",
			req:         SeekRequest{Transcoded: true, Seconds: 80, Duration: 100},
			status:      AirPlayStatus{SeekableEnd: 24},
			routeOffset: 73.9,
			wantCalls:   []string{"load-existing"},
			wantServer:  []string{"stop", "start"},
			wantRestart: true, wantOffset: 74, wantStart: 6,
		},
		{
			// The server starts the output 5s before the end (keyframe
			// 93.9): the receiver plays those seconds, not past the end.
			name:          "restart at the end starts the last seconds",
			req:           SeekRequest{Transcoded: true, Seconds: 100, Duration: 100},
			status:        AirPlayStatus{SeekableEnd: 24},
			routeOffset:   93.9,
			routeDuration: 100,
			wantCalls:     []string{"load-existing"},
			wantServer:    []string{"stop", "start"},
			wantRestart:   true, wantOffset: 94, wantStart: 1,
		},
		{
			name:      "direct media seeks natively",
			req:       SeekRequest{Seconds: 70, Duration: 100},
			wantCalls: []string{"seek"}, wantSeek: 70,
		},
		{
			name:      "produced stream inside seekable range seeks on item timeline",
			req:       SeekRequest{Transcoded: true, Seconds: 50, Duration: 100, Server: ServerRequest{SeekOffset: 30}},
			status:    AirPlayStatus{SeekableEnd: 24},
			wantCalls: []string{"seek"}, wantSeek: 20, wantOffset: 30,
		},
		{
			name:        "seek before restart offset restarts",
			req:         SeekRequest{Transcoded: true, Seconds: 10, Duration: 100, Server: ServerRequest{SeekOffset: 30}},
			status:      AirPlayStatus{SeekableEnd: 60},
			wantCalls:   []string{"load-existing"},
			wantServer:  []string{"stop", "start"},
			wantRestart: true, wantOffset: 10, noOffset: true,
		},
		{
			name:        "restart at the first keyframe starts at the target",
			req:         SeekRequest{Transcoded: true, Seconds: 5, Duration: 100, Server: ServerRequest{SeekOffset: 30}},
			status:      AirPlayStatus{SeekableEnd: 60},
			wantCalls:   []string{"load-existing"},
			wantServer:  []string{"stop", "start"},
			wantRestart: true, wantOffset: 0, wantStart: 5,
		},
		{
			name:        "unknown seekable range restarts",
			req:         SeekRequest{Transcoded: true, Seconds: 5, Duration: 100},
			statusErr:   errors.New("status unavailable"),
			wantCalls:   []string{"load-existing"},
			wantServer:  []string{"stop", "start"},
			wantRestart: true, wantOffset: 5, noOffset: true,
		},
		{
			name:    "live stream refuses seek",
			req:     SeekRequest{Seconds: 5, Duration: 64800, Load: LoadRequest{Live: true}},
			wantErr: ErrSeekUnsupported,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			a := &seekAirPlay{status: tc.status, statusErr: tc.statusErr}
			s := &seekServer{route: MediaRoute{URL: "http://route/master.m3u8", MediaType: hls, Offset: tc.routeOffset, HasOffset: !tc.noOffset, Duration: tc.routeDuration}}
			tc.req.Protocol = "AirPlay"
			tc.req.Load.MediaURL, tc.req.Load.Start, tc.req.Load.MediaType = "http://old", 12, "video/mp4"
			result, err := NewSeekEngine(nil, nil, s).WithAirPlay(a).SeekWithResult(context.Background(), tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(a.calls, tc.wantCalls) || !reflect.DeepEqual(s.calls, tc.wantServer) {
				t.Fatalf("airplay calls %v, server calls %v", a.calls, s.calls)
			}
			if result.Restarted != tc.wantRestart || result.SeekOffset != tc.wantOffset {
				t.Fatalf("result = %#v", result)
			}
			switch {
			case tc.wantRestart:
				if s.request.SeekOffset != tc.req.Seconds || a.load.MediaURL != "http://route/master.m3u8" || a.load.Start != tc.wantStart || a.load.MediaType != hls {
					t.Fatalf("restart server %#v load %#v", s.request, a.load)
				}
			case len(tc.wantCalls) > 0:
				if a.seconds != tc.wantSeek {
					t.Fatalf("native seek = %d, want %d", a.seconds, tc.wantSeek)
				}
			}
		})
	}
}
