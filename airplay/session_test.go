package airplay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"howett.net/plist"
)

// reply writes an RTSP reply with the request's CSeq.
func reply(w net.Conn, req *message, code int, body string) {
	_, _ = fmt.Fprintf(w, "RTSP/1.0 %d X\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n%s",
		code, req.headers.Get("CSeq"), len(body), body)
}

// recorder keeps the requests a fake receiver saw.
type recorder struct {
	mu   sync.Mutex
	reqs []*message
}

func (r *recorder) add(m *message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, m)
}

func (r *recorder) all() []*message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*message(nil), r.reqs...)
}

// commands decodes the play queue commands posted so far.
func (r *recorder) commands(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range r.all() {
		if m.first[1] != "/command" {
			continue
		}
		cmd, err := decodeEvent(m.body)
		if err != nil {
			t.Fatalf("decode command: %v", err)
		}
		out = append(out, cmd)
	}
	return out
}

// testSession is a plaintext session against a fake receiver; handle answers
// each request (nil answers 200).
func testSession(t *testing.T, opts Options, handle func(req *message, w net.Conn)) (*Session, *recorder) {
	t.Helper()
	rec := &recorder{}
	conn, _ := fakePipe(t, func(_ int, req *message, w net.Conn) {
		rec.add(req)
		if handle != nil {
			handle(req, w)
			return
		}
		reply(w, req, 200, "")
	})
	s := newSession(conn, opts)
	t.Cleanup(func() { s.Close() })
	return s, rec
}

// plistNorm round trips v through a bplist so numbers compare as decoded.
func plistNorm(t *testing.T, v any) any {
	t.Helper()
	var out any
	if _, err := plist.Unmarshal(bplist(t, v), &out); err != nil {
		t.Fatalf("plist: %v", err)
	}
	return out
}

func TestPlayQueuesItemAsMacOSDoes(t *testing.T) {
	macKeys := func(id, url, mediaType string) map[string]any {
		return map[string]any{
			"uuid": id, "Content-Location": url, "mediaType": mediaType,
			"playbackRestrictions": 0, "referenceRestrictions": 3, "supportsIntegratedTimeline": false,
			"allowedCommonMediaClientDataKeys": 0, "snapTimeToPausePlayback": false, "clientBundleID": "app.go2tv",
		}
	}
	with := func(m map[string]any, kv ...any) map[string]any {
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	invalid := map[string]any{"value": 0, "timescale": 0, "flags": 0, "epoch": 0}
	tt := []struct {
		name string
		url  string
		po   PlayOptions
		want func(id, url string) map[string]any
	}{
		{
			name: "file from the start",
			url:  "http://10.0.0.2:3500/movie.mp4",
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "file"), "Start-Position", cmt(0))
			},
		},
		{
			name: "file with start position",
			url:  "http://10.0.0.2:3500/movie.mp4",
			po:   PlayOptions{Start: 90 * time.Second},
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "file"), "Start-Position", cmt(90000))
			},
		},
		{
			name: "auto playlist is streaming without start",
			url:  "http://10.0.0.2:3500/hls/master.M3U8?x=1",
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "streaming"), "timeToPausePlayback", invalid, "timeToPauseBuffering", invalid)
			},
		},
		{
			name: "streaming with start position",
			url:  "http://10.0.0.2:3500/hls/master.m3u8",
			po:   PlayOptions{Start: 5 * time.Second},
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "streaming"), "timeToPausePlayback", invalid,
					"timeToPauseBuffering", invalid, "Start-Position", cmt(5000))
			},
		},
		{
			name: "live radio stays a file from zero",
			url:  "http://radio.example/stream",
			po:   PlayOptions{Live: true, Start: time.Minute},
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "file"), "Start-Position", cmt(0))
			},
		},
		{
			name: "growing playlist forced to file",
			url:  "http://10.0.0.2:3500/hls/index.m3u8",
			po:   PlayOptions{MediaType: MediaTypeFile},
			want: func(id, url string) map[string]any {
				return with(macKeys(id, url, "file"), "Start-Position", cmt(0))
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := testSession(t, Options{}, nil)
			if err := s.Play(context.Background(), tc.url, tc.po); err != nil {
				t.Fatalf("Play: %v", err)
			}
			cmds := rec.commands(t)
			if len(cmds) == 0 || cmds[0]["type"] != "insertPlayQueueItem" {
				t.Fatalf("first command is not insertPlayQueueItem: %v", cmds)
			}
			id := s.Status().ItemID
			got := plistNorm(t, cmds[0]["item"])
			want := plistNorm(t, tc.want(id, tc.url))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("queued item\n got %v\nwant %v", got, want)
			}
		})
	}
}

func TestPlayGuards(t *testing.T) {
	t.Run("only http media", func(t *testing.T) {
		s, rec := testSession(t, Options{}, nil)
		for _, u := range []string{"file:///tmp/a.mp4", "rtsp://cam/stream", "http:///nohost", "::"} {
			if err := s.Play(context.Background(), u, PlayOptions{}); !errors.Is(err, ErrBadURL) {
				t.Fatalf("Play(%q) = %v, want ErrBadURL", u, err)
			}
		}
		if n := len(rec.all()); n != 0 {
			t.Fatalf("receiver got %d requests for rejected URLs", n)
		}
	})
	t.Run("second item while one is queued", func(t *testing.T) {
		s, _ := testSession(t, Options{}, nil)
		ctx := context.Background()
		if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
			t.Fatalf("Play: %v", err)
		}
		if err := s.Play(ctx, "http://h/b.mp4", PlayOptions{}); !errors.Is(err, ErrItemQueued) {
			t.Fatalf("second Play = %v, want ErrItemQueued", err)
		}
		s.handleEvent(map[string]any{"type": "playbackState", "name": "playing"})
		s.handleEvent(map[string]any{"type": "playbackState", "name": "stopped", "reason": "ended"})
		if err := s.Play(ctx, "http://h/b.mp4", PlayOptions{}); err != nil {
			t.Fatalf("Play after the first item ended: %v", err)
		}
	})
	t.Run("rejected insert leaves nothing queued", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		s, _ := testSession(t, Options{}, func(req *message, w net.Conn) {
			code := 200
			if fail.Load() {
				code = 500
			}
			reply(w, req, code, "")
		})
		ctx := context.Background()
		if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err == nil {
			t.Fatalf("Play succeeded on a 500 reply")
		}
		if err := s.SelectSubtitle(ctx, 0); !errors.Is(err, ErrNotPlaying) {
			t.Fatalf("SelectSubtitle after failed Play = %v, want ErrNotPlaying", err)
		}
		fail.Store(false)
		if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
			t.Fatalf("retry Play: %v", err)
		}
	})
}

func TestVolumeDB(t *testing.T) {
	tt := []struct {
		pct, db float64
	}{
		{0, -144},
		{math.NaN(), -144},
		{1, -29.7},
		{50, -15},
		{100, 0},
		{150, 0},
	}
	for _, tc := range tt {
		t.Run(fmt.Sprint(tc.pct), func(t *testing.T) {
			if got := VolumeDB(tc.pct); math.Abs(got-tc.db) > 1e-9 {
				t.Fatalf("VolumeDB(%v) = %v, want %v", tc.pct, got, tc.db)
			}
		})
	}
	for _, pct := range []float64{1, 33, 50, 100} {
		if got := VolumePercent(VolumeDB(pct)); math.Abs(got-pct) > 1e-9 {
			t.Fatalf("VolumePercent(VolumeDB(%v)) = %v", pct, got)
		}
	}
	if got := VolumePercent(-144); got != 0 {
		t.Fatalf("VolumePercent(mute) = %v, want 0", got)
	}
}

func TestVolumeRequests(t *testing.T) {
	tt := []struct {
		name    string
		code    int
		body    string
		set     float64
		wantSet string
		wantGet float64
		wantErr error
	}{
		{name: "set and read back", code: 200, body: "volume: -15.000000\r\n", set: 50, wantSet: "volume: -15.000000\r\n", wantGet: 50},
		{name: "receiver without volume", code: 400, set: 50, wantErr: ErrVolumeUnsupported},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := testSession(t, Options{}, func(req *message, w net.Conn) {
				body := ""
				if req.first[0] == "GET_PARAMETER" {
					body = tc.body
				}
				reply(w, req, tc.code, body)
			})
			ctx := context.Background()
			err := s.SetVolume(ctx, tc.set)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("SetVolume = %v, want %v", err, tc.wantErr)
			}
			got, gerr := s.Volume(ctx)
			if !errors.Is(gerr, tc.wantErr) {
				t.Fatalf("Volume = %v, want %v", gerr, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			req := rec.all()[0]
			if req.first[0] != "SET_PARAMETER" || req.headers.Get("Content-Type") != "text/parameters" || string(req.body) != tc.wantSet {
				t.Fatalf("SET_PARAMETER sent %q %q %q", req.first[0], req.headers.Get("Content-Type"), req.body)
			}
			if math.Abs(got-tc.wantGet) > 1e-6 {
				t.Fatalf("Volume = %v, want %v", got, tc.wantGet)
			}
		})
	}
}

func TestSetupStatusMapping(t *testing.T) {
	tt := []struct {
		code int
		// model is the announced model, "" when unknown.
		model string
		want  error
	}{
		{400, "", ErrNotAccepted},
		{400, "Mac14,3", ErrNotAccepted},
		// No accept prompt to decline: telling the user to accept misleads.
		{400, "ShairportSync", ErrSetupRefused},
		{401, "", ErrPasswordRequired},
		{403, "", ErrDenied},
		{470, "", ErrCredentialsRequired},
	}
	for _, tc := range tt {
		t.Run(fmt.Sprint(tc.code, tc.model), func(t *testing.T) {
			// macOS holds SETUP while its accept prompt is up, then answers.
			s, _ := testSession(t, Options{Model: tc.model}, func(req *message, w net.Conn) {
				time.Sleep(50 * time.Millisecond)
				reply(w, req, tc.code, "")
			})
			prompted := make(chan struct{})
			s.acceptHint = 10 * time.Millisecond
			s.opts.OnAcceptPrompt = func() { close(prompted) }
			err := s.awaitAccept(func() error {
				_, err := s.setupRequest(context.Background(), map[string]any{"deviceID": "x"})
				return err
			})
			if !errors.Is(err, tc.want) || (tc.want == ErrSetupRefused && errors.Is(err, ErrNotAccepted)) {
				t.Fatalf("setup error = %v, want %v", err, tc.want)
			}
			select {
			case <-prompted:
			default:
				t.Fatalf("OnAcceptPrompt not called while SETUP was held")
			}
		})
	}
}

func TestSetupWaitsLongerThanRequestTimeout(t *testing.T) {
	s, _ := testSession(t, Options{RequestTimeout: 50 * time.Millisecond}, func(req *message, w net.Conn) {
		time.Sleep(200 * time.Millisecond) // user answering the accept prompt
		reply(w, req, 200, "")
	})
	if _, err := s.setupRequest(context.Background(), map[string]any{"deviceID": "x"}); err != nil {
		t.Fatalf("SETUP held past RequestTimeout failed: %v", err)
	}
}

func TestFeedbackDetectsLostReceiver(t *testing.T) {
	// A network dropout delays replies; the session waits feedbackWait
	// (here 500 ms) before it gives the receiver up.
	tt := []struct {
		name    string
		handle  func(req *message, w net.Conn)
		wantErr error
	}{
		{"receiver errors", func(req *message, w net.Conn) { reply(w, req, 503, "") }, ErrReceiverGone},
		{"receiver closes", func(_ *message, w net.Conn) { w.Close() }, ErrReceiverClosed},
		{"feedback unsupported", func(req *message, w net.Conn) { reply(w, req, 404, "") }, nil},
		{"reply delayed by a dropout", func(req *message, w net.Conn) {
			time.Sleep(100 * time.Millisecond)
			reply(w, req, 200, "")
		}, nil},
		{"receiver silent", func(*message, net.Conn) {}, context.DeadlineExceeded},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := testSession(t, Options{}, tc.handle)
			s.feedbackEvery, s.feedbackWait = 5*time.Millisecond, 500*time.Millisecond
			// A session that must end gets time to; one that must not is watched
			// across a few feedback rounds.
			watch := 300 * time.Millisecond
			if tc.wantErr != nil {
				watch = 5 * time.Second
			}
			go s.feedbackLoop()
			select {
			case <-s.Done():
				if tc.wantErr == nil {
					t.Fatalf("session ended: %v", s.Err())
				}
				if !errors.Is(s.Err(), tc.wantErr) {
					t.Fatalf("Err = %v, want %v", s.Err(), tc.wantErr)
				}
			case <-time.After(watch):
				if tc.wantErr != nil {
					t.Fatalf("session still up after %d feedback requests", len(rec.all()))
				}
			}
		})
	}
	t.Run("user close is not an error", func(t *testing.T) {
		s, _ := testSession(t, Options{}, nil)
		s.Close()
		if err := s.Err(); err != nil {
			t.Fatalf("Err after Close = %v", err)
		}
	})
}

// The receiver closing the event channel ends the session (it left, or
// another sender took over). A reset, as shairport-sync sends after a
// network dropout while it keeps the session, does not.
func TestEventChannelLoss(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	tt := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "receiver closes", err: io.EOF, wantErr: ErrReceiverClosed},
		{name: "network resets", err: reset},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testSession(t, Options{}, nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.watchEvents(iotest.ErrReader(tc.err), io.Discard)
			}()
			<-done
			select {
			case <-s.Done():
				if tc.wantErr == nil || !errors.Is(s.Err(), tc.wantErr) {
					t.Fatalf("session ended with %v, want %v", s.Err(), tc.wantErr)
				}
			default:
				if tc.wantErr != nil {
					t.Fatal("session still up after the receiver closed the event channel")
				}
			}
		})
	}
}

func TestOnStatusDispatch(t *testing.T) {
	calls := make(chan Status, 100)
	release := make(chan struct{})
	var once sync.Once
	s, _ := testSession(t, Options{OnStatus: func(st Status) {
		once.Do(func() { <-release })
		calls <- st
	}}, nil)
	if err := s.Play(context.Background(), "http://h/a.mp4", PlayOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}

	// A blocked callback must not hold up the event channel.
	done := make(chan struct{})
	go func() {
		for ms := range 50 {
			s.handleEvent(map[string]any{"type": "playbackState", "name": "playing",
				"params": map[string]any{"position": cmt(ms * 1000)}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("events blocked behind a slow OnStatus")
	}
	close(release)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-calls:
			if st.Position == 49*time.Second {
				goto latest
			}
		case <-deadline:
			t.Fatalf("latest status never delivered")
		}
	}
latest:
	s.Close()
	for len(calls) > 0 {
		<-calls
	}
	s.handleEvent(map[string]any{"type": "playbackState", "name": "paused"})
	select {
	case st := <-calls:
		t.Fatalf("OnStatus called after Close with %+v", st)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSeek(t *testing.T) {
	playing := func(params map[string]any) map[string]any {
		return map[string]any{"type": "playbackState", "name": "playing", "params": params}
	}
	seekable := func(startMS, lenMS int) []any {
		return []any{map[string]any{"start": cmt(startMS), "duration": cmt(lenMS)}}
	}
	tt := []struct {
		name    string
		po      PlayOptions
		ev      map[string]any
		to      time.Duration
		want    time.Duration
		wantErr error
	}{
		{name: "inside range", ev: playing(map[string]any{"seekableTimeRanges": seekable(0, 60000)}), to: 30 * time.Second, want: 30 * time.Second},
		{name: "past the end clamps", ev: playing(map[string]any{"seekableTimeRanges": seekable(0, 60000)}), to: 90 * time.Second, want: time.Minute},
		{name: "before a live window clamps", ev: playing(map[string]any{"seekableTimeRanges": seekable(10000, 30000)}), to: 0, want: 10 * time.Second},
		{name: "duration only", ev: playing(map[string]any{"duration": cmt(120000)}), to: time.Minute, want: time.Minute},
		{name: "no range", ev: playing(map[string]any{}), to: time.Second, wantErr: ErrNotSeekable},
		{
			name: "radio with bogus duration", po: PlayOptions{Live: true},
			ev: playing(map[string]any{"duration": cmt(18 * 3600 * 1000), "seekableTimeRanges": seekable(0, 18*3600*1000)}),
			to: time.Minute, wantErr: ErrNotSeekable,
		},
		{
			// A growing EVENT playlist seeks within what was produced so far.
			name: "indefinite duration with range",
			ev: playing(map[string]any{"duration": map[string]any{"value": 0, "timescale": 0, "flags": 17, "epoch": 0},
				"seekableTimeRanges": seekable(0, 30000)}),
			to: time.Minute, want: 30 * time.Second,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := testSession(t, Options{}, nil)
			ctx := context.Background()
			if err := s.Play(ctx, "http://h/a.mp4", tc.po); err != nil {
				t.Fatalf("Play: %v", err)
			}
			s.handleEvent(tc.ev)
			err := s.Seek(ctx, tc.to)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Seek = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if st := s.Status(); st.Live && st.Duration != 0 {
					t.Fatalf("live item reports duration %s", st.Duration)
				}
				return
			}
			cmds := rec.commands(t)
			last := cmds[len(cmds)-1]
			got, _ := parseCMTime(last["time"])
			if last["type"] != "seek" || got != tc.want {
				t.Fatalf("sent %v to %s, want seek to %s", last["type"], got, tc.want)
			}
		})
	}
}

func TestWaitStarted(t *testing.T) {
	tt := []struct {
		name   string
		events []map[string]any
		want   error
		// wantCode is the receiver error code the caller must see.
		wantCode int
	}{
		{name: "playing", events: []map[string]any{{"type": "playbackState", "name": "loading"}, {"type": "playbackState", "name": "playing"}}},
		{name: "paused, then playing", events: []map[string]any{{"type": "playbackState", "name": "paused"}, {"type": "playbackState", "name": "playing"}}},
		// macOS parks HDR HLS it cannot start as paused (verified live).
		{name: "paused before ever playing", events: []map[string]any{{"type": "playbackState", "name": "paused"}}, want: ErrStartTimeout},
		{name: "stopped before start", events: []map[string]any{{"type": "playbackState", "name": "stopped"}}, want: ErrRefused},
		{name: "error event", events: []map[string]any{{"type": "error", "error": map[string]any{"code": -12847, "domain": "AVFoundationErrorDomain"}}}, want: ErrCouldNotPlay, wantCode: -12847},
		{name: "failed to play to end", events: []map[string]any{{"type": "notification", "name": "itemFailedToPlayToEnd"}}, want: ErrCouldNotPlay},
		{name: "removed before start", events: []map[string]any{{"type": "notification", "name": "itemRemoved"}}, want: ErrRefused},
		{
			name: "content key request is not a refusal",
			events: []map[string]any{
				{"type": "unhandledURL", "request": map[string]any{"FCUP_Response_IsContentKeyRequest": true}},
				{"type": "playbackState", "name": "playing"},
			},
		},
		{name: "no answer (unsupported media)", events: []map[string]any{{"type": "playbackState", "name": "loading"}}, want: ErrStartTimeout},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testSession(t, Options{StartTimeout: 100 * time.Millisecond}, nil)
			if err := s.Play(context.Background(), "http://h/a.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			for _, ev := range tc.events {
				s.handleEvent(ev)
			}
			err := s.WaitStarted(context.Background())
			if !errors.Is(err, tc.want) {
				t.Fatalf("WaitStarted = %v, want %v", err, tc.want)
			}
			var re *ReceiverError
			if errors.As(err, &re); tc.wantCode != 0 && (re == nil || re.Code != tc.wantCode) {
				t.Fatalf("WaitStarted = %v, want receiver code %d", err, tc.wantCode)
			}
			if errors.Is(tc.want, ErrStartTimeout) && !errors.Is(err, ErrCouldNotPlay) {
				t.Fatalf("timeout %v does not read as ErrCouldNotPlay", err)
			}
		})
	}
	t.Run("per-item timeout lets a slow transcode start", func(t *testing.T) {
		s, _ := testSession(t, Options{StartTimeout: 50 * time.Millisecond}, nil)
		if err := s.Play(context.Background(), "http://h/a.m3u8", PlayOptions{StartTimeout: 5 * time.Second}); err != nil {
			t.Fatalf("Play: %v", err)
		}
		time.AfterFunc(200*time.Millisecond, func() { s.handleEvent(map[string]any{"type": "playbackState", "name": "playing"}) })
		if err := s.WaitStarted(context.Background()); err != nil {
			t.Fatalf("WaitStarted = %v, want nil once the item plays", err)
		}
	})
	t.Run("paused before playing is resumed once", func(t *testing.T) {
		old := startPoll
		startPoll = 20 * time.Millisecond
		t.Cleanup(func() { startPoll = old })
		tt := []struct {
			name string
			// starts: the receiver plays after the resume.
			starts bool
			want   error
		}{
			{name: "receiver that dropped the first setRate starts", starts: true},
			{name: "receiver that cannot start stays paused", want: ErrStartTimeout},
		}
		for _, tc := range tt {
			t.Run(tc.name, func(t *testing.T) {
				var s *Session
				var mu sync.Mutex
				rates := 0
				s, _ = testSession(t, Options{StartTimeout: time.Second}, func(req *message, w net.Conn) {
					reply(w, req, 200, "")
					if req.first[1] != "/command" {
						return
					}
					cmd, err := decodeEvent(req.body)
					if err != nil {
						return
					}
					mu.Lock()
					defer mu.Unlock()
					switch cmd["type"] {
					case "setRate":
						rates++
					case "playbackInfo":
						state := "paused"
						if rates == 2 && tc.starts {
							state = "playing"
						}
						go s.handleEvent(map[string]any{"kind": "response", "messageID": cmd["messageID"], "info": map[string]any{"playbackState": state}})
					}
				})
				if err := s.Play(context.Background(), "http://h/a.m3u8", PlayOptions{}); err != nil {
					t.Fatalf("Play: %v", err)
				}
				s.handleEvent(map[string]any{"type": "playbackState", "name": "paused"})
				if err := s.WaitStarted(context.Background()); !errors.Is(err, tc.want) {
					t.Fatalf("WaitStarted = %v, want %v", err, tc.want)
				}
				mu.Lock()
				defer mu.Unlock()
				if rates != 2 {
					t.Fatalf("setRate sent %d times, want Play's and one resume", rates)
				}
			})
		}
	})
	t.Run("close unblocks", func(t *testing.T) {
		s, _ := testSession(t, Options{}, nil)
		if err := s.Play(context.Background(), "http://h/a.mp4", PlayOptions{}); err != nil {
			t.Fatalf("Play: %v", err)
		}
		time.AfterFunc(20*time.Millisecond, func() { s.Close() })
		start := time.Now()
		if err := s.WaitStarted(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("WaitStarted after Close = %v, want ErrClosed", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Close took %s to unblock WaitStarted", d)
		}
	})
}

// Clear lets the next item (skip, seek restart) replace the queued one on
// the same session: a new session costs a new pairing, which macOS holds
// behind its accept prompt again.
func TestClear(t *testing.T) {
	old := removeAckWait
	removeAckWait = time.Minute
	t.Cleanup(func() { removeAckWait = old })
	tt := []struct {
		name       string
		queued     bool
		removeCode int
		wantErr    bool
	}{
		{name: "playing item removed, next one queues", queued: true, removeCode: 200},
		{name: "nothing queued sends nothing", removeCode: 200},
		{name: "refused removal keeps the item queued", queued: true, removeCode: 501, wantErr: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var sess atomic.Pointer[Session]
			s, rec := testSession(t, Options{}, func(req *message, w net.Conn) {
				cmd, _ := decodeEvent(req.body)
				code := 200
				if cmd["type"] == "removePlayQueueItem" {
					code = tc.removeCode
				}
				reply(w, req, code, "")
				if code == 200 {
					ackRemovals(&sess, cmd)
				}
			})
			sess.Store(s)
			ctx := context.Background()
			var first string
			if tc.queued {
				if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
					t.Fatalf("Play: %v", err)
				}
				first = s.Status().ItemID
				s.handleEvent(map[string]any{"type": "playbackState", "name": "playing", "item": map[string]any{"uuid": first}})
			}
			sent := len(rec.all())
			err := s.Clear(ctx)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Clear = %v, want error %v", err, tc.wantErr)
			}
			cmds := rec.commands(t)
			switch {
			case !tc.queued:
				if n := len(rec.all()); n != sent {
					t.Fatalf("Clear with nothing queued sent %d requests", n-sent)
				}
			case len(cmds) == 0 || cmds[len(cmds)-1]["type"] != "removePlayQueueItem":
				t.Fatalf("Clear sent %v, want removePlayQueueItem", cmds)
			default:
				item, _ := cmds[len(cmds)-1]["item"].(map[string]any)
				if item["uuid"] != first {
					t.Fatalf("removed %v, want %s", item, first)
				}
			}
			err = s.Play(ctx, "http://h/b.mp4", PlayOptions{})
			if tc.wantErr {
				if !errors.Is(err, ErrItemQueued) {
					t.Fatalf("Play after refused Clear = %v, want ErrItemQueued", err)
				}
				return
			}
			if err != nil || s.Status().ItemID == first {
				t.Fatalf("Play after Clear = %v, item %s (first %s)", err, s.Status().ItemID, first)
			}
		})
	}
}

// ackRemovals reports removals as macOS does: the removed item named as left.
func ackRemovals(sess *atomic.Pointer[Session], cmd map[string]any) {
	if cmd["type"] != "removePlayQueueItem" {
		return
	}
	item, _ := cmd["item"].(map[string]any)
	go sess.Load().handleEvent(map[string]any{"type": "notification", "name": "currentItemChanged",
		"reason": "ReasonRemoveFromPlayqueue", "itemBefore": map[string]any{"uuid": item["uuid"]}})
}

// A receiver may answer a removal 200 without reporting it, and keep
// playing the item: Play would queue behind it. Clear then asks what plays.
func TestClearChecksUnreportedRemoval(t *testing.T) {
	old := removeAckWait
	removeAckWait = 10 * time.Millisecond
	t.Cleanup(func() { removeAckWait = old })
	tt := []struct {
		name string
		info func(removed string) map[string]any
		want error
	}{
		{name: "still current", info: func(removed string) map[string]any {
			return map[string]any{"playbackState": "playing", "item": map[string]any{"uuid": removed}}
		}, want: ErrNotRemoved},
		{name: "unnamed item still playing", info: func(string) map[string]any {
			return map[string]any{"playbackState": "playing", "rate": 1.0}
		}, want: ErrNotRemoved},
		{name: "queue empty", info: func(string) map[string]any {
			return map[string]any{"playbackState": "stopped"}
		}},
		{name: "another item current", info: func(string) map[string]any {
			return map[string]any{"playbackState": "playing", "item": map[string]any{"uuid": "OTHER"}}
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var sess atomic.Pointer[Session]
			var removed atomic.Value
			s, _ := testSession(t, Options{}, func(req *message, w net.Conn) {
				reply(w, req, 200, "")
				cmd, _ := decodeEvent(req.body)
				if cmd["type"] == "playbackInfo" {
					go sess.Load().handleEvent(map[string]any{"kind": "response", "messageID": cmd["messageID"],
						"info": tc.info(removed.Load().(string))})
				}
			})
			sess.Store(s)
			ctx := context.Background()
			if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			removed.Store(s.Status().ItemID)
			err := s.Clear(ctx)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("Clear = %v, want %v", err, tc.want)
			}
			// A kept item stays queued: no second item behind it.
			if err := s.Play(ctx, "http://h/b.mp4", PlayOptions{}); (tc.want != nil) != errors.Is(err, ErrItemQueued) {
				t.Fatalf("Play after Clear = %v, want queued %v", err, tc.want != nil)
			}
		})
	}
}

// Clear returns once the receiver reports the removal, so the removed
// item's events arrive before the next item is queued.
func TestClearWaitsForRemoval(t *testing.T) {
	old := removeAckWait
	removeAckWait = time.Minute
	t.Cleanup(func() { removeAckWait = old })
	tt := []struct {
		name string
		acks func(removed string) []map[string]any
	}{
		{name: "macOS names the removed item as left", acks: func(removed string) []map[string]any {
			return []map[string]any{
				{"type": "playbackState", "name": "loading"},
				{"type": "notification", "name": "currentItemChanged", "reason": "ReasonRemoveFromPlayqueue",
					"itemBefore": map[string]any{"uuid": removed}},
			}
		}},
		{name: "LG style item removed", acks: func(removed string) []map[string]any {
			return []map[string]any{{"type": "notification", "name": "itemRemoved", "item": map[string]any{"uuid": removed}}}
		}},
		{name: "unnamed stop", acks: func(string) []map[string]any {
			return []map[string]any{{"type": "playbackState", "name": "stopped"}}
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var sess atomic.Pointer[Session]
			s, _ := testSession(t, Options{}, func(req *message, w net.Conn) {
				reply(w, req, 200, "")
				if cmd, err := decodeEvent(req.body); err == nil && cmd["type"] == "removePlayQueueItem" {
					item, _ := cmd["item"].(map[string]any)
					removed, _ := item["uuid"].(string)
					go func() {
						for _, ev := range tc.acks(removed) {
							sess.Load().handleEvent(ev)
						}
					}()
				}
			})
			sess.Store(s)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			if err := s.Clear(ctx); err != nil {
				t.Fatalf("Clear = %v, want it to return on the removal report", err)
			}
		})
	}
}

// A receiver that names no item lets a replacing item start through
// playbackInfo replies to requests sent after it was queued.
func TestInfoReplyNamesReplacingItem(t *testing.T) {
	oldPoll, oldAck := startPoll, removeAckWait
	startPoll, removeAckWait = 10*time.Millisecond, time.Minute
	t.Cleanup(func() { startPoll, removeAckWait = oldPoll, oldAck })
	tt := []struct {
		state string
		want  error
	}{
		{state: "playing"},
		{state: "stopped", want: ErrStartTimeout},
	}
	for _, tc := range tt {
		t.Run(tc.state, func(t *testing.T) {
			var sess atomic.Pointer[Session]
			s, _ := testSession(t, Options{StartTimeout: 300 * time.Millisecond}, func(req *message, w net.Conn) {
				reply(w, req, 200, "")
				cmd, _ := decodeEvent(req.body)
				ackRemovals(&sess, cmd)
				if cmd["type"] == "playbackInfo" {
					go sess.Load().handleEvent(map[string]any{"kind": "response", "messageID": cmd["messageID"],
						"info": map[string]any{"playbackState": tc.state, "rate": 1.0}})
				}
			})
			sess.Store(s)
			ctx := context.Background()
			if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			s.handleEvent(map[string]any{"type": "playbackState", "name": "playing"})
			if err := s.Clear(ctx); err != nil {
				t.Fatalf("Clear: %v", err)
			}
			if err := s.Play(ctx, "http://h/b.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			if err := s.WaitStarted(ctx); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("WaitStarted = %v, want %v", err, tc.want)
			}
		})
	}
}

// Receivers send some events without an item (LG: the stop). Those of a
// removed item may still arrive after the next is queued: until an event
// names the new item, unnamed ones do not count for it.
func TestUnnamedEventsAfterClear(t *testing.T) {
	old := removeAckWait
	removeAckWait = 10 * time.Millisecond
	t.Cleanup(func() { removeAckWait = old })
	var prev string // the removed item
	stop := map[string]any{"type": "playbackState", "name": "stopped"}
	playing := map[string]any{"type": "playbackState", "name": "playing"}
	info := map[string]any{"kind": "response", "info": map[string]any{"playbackState": "playing", "rate": 1.0}}
	named := func(id string) map[string]any {
		return map[string]any{"type": "notification", "name": "currentItemChanged", "itemCurrent": map[string]any{"uuid": id}}
	}
	tt := []struct {
		name string
		// events after the next item is queued; "" is its uuid.
		events  func(next string) []map[string]any
		want    error // WaitStarted
		started bool
	}{
		{name: "late stop of the removed item", events: func(next string) []map[string]any {
			return []map[string]any{stop, named(next), playing}
		}, started: true},
		{name: "late end of the removed item, macOS uuid map", events: func(next string) []map[string]any {
			return []map[string]any{named(next), playing,
				{"type": "notification", "name": "itemPlayedToEnd", "uuid": map[string]any{"uuid": prev}}}
		}, started: true},
		{name: "late playing of the removed item is no start", events: func(string) []map[string]any {
			return []map[string]any{playing, info}
		}, want: ErrStartTimeout},
		{name: "stop once the item is named ends it", events: func(next string) []map[string]any {
			return []map[string]any{named(next), stop}
		}, want: ErrRefused},
		{name: "fetch failure of its own URL", events: func(string) []map[string]any {
			return []map[string]any{{"type": "unhandledURL", "request": map[string]any{"FCUP_Response_URL": "http://h/b.m3u8"}}}
		}, want: ErrCannotFetch},
		{name: "fetch failure of another URL", events: func(string) []map[string]any {
			return []map[string]any{{"type": "unhandledURL", "request": map[string]any{"FCUP_Response_URL": "http://h/a.m3u8"}}}
		}, want: ErrStartTimeout},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var sess atomic.Pointer[Session]
			s, _ := testSession(t, Options{StartTimeout: 100 * time.Millisecond}, func(req *message, w net.Conn) {
				reply(w, req, 200, "")
				cmd, _ := decodeEvent(req.body)
				ackRemovals(&sess, cmd)
			})
			sess.Store(s)
			ctx := context.Background()
			if err := s.Play(ctx, "http://h/a.m3u8", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			s.handleEvent(playing)
			prev = s.Status().ItemID
			if err := s.Clear(ctx); err != nil {
				t.Fatalf("Clear: %v", err)
			}
			if err := s.Play(ctx, "http://h/b.m3u8", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			for _, ev := range tc.events(s.Status().ItemID) {
				s.handleEvent(ev)
			}
			err := s.WaitStarted(ctx)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("WaitStarted = %v, want %v", err, tc.want)
			}
			if st := s.Status(); st.Started != tc.started || (tc.started && st.Ended()) {
				t.Fatalf("status = %+v, want started %v and playing", st, tc.started)
			}
		})
	}
}

func TestStaleItemEventsIgnored(t *testing.T) {
	s, _ := testSession(t, Options{}, nil)
	ctx := context.Background()
	if err := s.Play(ctx, "http://h/a.mp4", PlayOptions{}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	first := s.Status().ItemID
	s.handleEvent(map[string]any{"type": "playbackState", "name": "playing", "item": map[string]any{"uuid": first}})
	s.handleEvent(map[string]any{"type": "notification", "name": "itemPlayedToEnd", "item": map[string]any{"uuid": first}})
	if err := s.Play(ctx, "http://h/b.mp4", PlayOptions{}); err != nil {
		t.Fatalf("second Play: %v", err)
	}
	second := s.Status().ItemID
	for _, ev := range []map[string]any{
		{"type": "playbackState", "name": "stopped", "reason": "ended", "item": map[string]any{"uuid": first}},
		{"type": "notification", "name": "itemRemoved", "item": map[string]any{"uuid": first}},
		{"type": "error", "error": map[string]any{"code": -1}, "uuid": first},
	} {
		s.handleEvent(ev)
	}
	if st := s.Status(); st.ItemID != second || st.Ended() || st.State != "loading" {
		t.Fatalf("old item's events changed the new item: %+v", st)
	}
	s.handleEvent(map[string]any{"type": "playbackState", "name": "playing", "item": map[string]any{"uuid": second}})
	if err := s.WaitStarted(ctx); err != nil {
		t.Fatalf("WaitStarted for the new item: %v", err)
	}
}

// A refused item stays on its session for the retry. Receivers drop it
// without reporting the removal, so its late events reach the session after
// the retry is queued: they must not end the retry.
func TestRetryAfterRefusalIgnoresRefusedItemEvents(t *testing.T) {
	old := removeAckWait
	removeAckWait = time.Minute // a wait for an unreported removal would hang
	t.Cleanup(func() { removeAckWait = old })
	stop := map[string]any{"type": "playbackState", "name": "stopped"}
	tt := []struct {
		name   string
		events func(refused string) []map[string]any
	}{
		{name: "unnamed stop and error", events: func(string) []map[string]any {
			return []map[string]any{stop, {"type": "error", "error": map[string]any{"code": -11850}}}
		}},
		{name: "named removal and failure", events: func(refused string) []map[string]any {
			return []map[string]any{
				{"type": "notification", "name": "itemRemoved", "item": map[string]any{"uuid": refused}},
				{"type": "notification", "name": "itemFailedToPlayToEnd", "item": map[string]any{"uuid": refused}},
			}
		}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testSession(t, Options{StartTimeout: time.Second}, func(req *message, w net.Conn) {
				reply(w, req, 200, "")
			})
			ctx := context.Background()
			if err := s.Play(ctx, "http://h/hdr.mp4", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			refused := s.Status().ItemID
			s.handleEvent(map[string]any{"type": "error", "error": map[string]any{"code": -11850, "domain": "AVFoundationErrorDomain"},
				"item": map[string]any{"uuid": refused}})
			if err := s.WaitStarted(ctx); !errors.Is(err, ErrCouldNotPlay) {
				t.Fatalf("WaitStarted = %v, want ErrCouldNotPlay", err)
			}
			cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err := s.Clear(cctx); err != nil {
				t.Fatalf("Clear of the refused item: %v", err)
			}
			if err := s.Play(ctx, "http://h/sdr.m3u8", PlayOptions{}); err != nil {
				t.Fatalf("retry Play: %v", err)
			}
			retry := s.Status().ItemID
			for _, ev := range tc.events(refused) {
				s.handleEvent(ev)
			}
			if st := s.Status(); st.ItemID != retry || st.Ended() {
				t.Fatalf("refused item's events ended the retry: %+v", st)
			}
			s.handleEvent(map[string]any{"type": "playbackState", "name": "playing", "item": map[string]any{"uuid": retry}})
			if err := s.WaitStarted(ctx); err != nil {
				t.Fatalf("WaitStarted for the retry: %v", err)
			}
		})
	}
}

// A request left unanswered, as in a network dropout, may still reach the
// receiver. One that changes the play queue or starts playback must end the
// session: the receiver would play an item the session dropped. Volume and
// pause are reported back by events, so the session stays.
func TestUnansweredRequestDuringDropout(t *testing.T) {
	tt := []struct {
		name      string
		silent    string // request left unanswered: method or command type
		playing   bool   // an item plays first
		act       func(ctx context.Context, s *Session) error
		wantEnded bool
	}{
		{
			name:      "queue item",
			silent:    "insertPlayQueueItem",
			act:       func(ctx context.Context, s *Session) error { return s.Play(ctx, "http://h/b.mp4", PlayOptions{}) },
			wantEnded: true,
		},
		{
			name:      "start playback",
			silent:    "setRate",
			act:       func(ctx context.Context, s *Session) error { return s.Play(ctx, "http://h/b.mp4", PlayOptions{}) },
			wantEnded: true,
		},
		{
			name:      "remove item",
			silent:    "removePlayQueueItem",
			playing:   true,
			act:       func(ctx context.Context, s *Session) error { return s.Clear(ctx) },
			wantEnded: true,
		},
		{
			name:    "volume",
			silent:  "SET_PARAMETER",
			playing: true,
			act:     func(ctx context.Context, s *Session) error { return s.SetVolume(ctx, 40) },
		},
		{
			name:    "pause",
			silent:  "setRate",
			playing: true,
			act:     func(ctx context.Context, s *Session) error { return s.Pause(ctx) },
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var silence atomic.Bool
			s, _ := testSession(t, Options{}, func(req *message, w net.Conn) {
				name := req.first[0]
				if req.first[1] == "/command" {
					cmd, _ := decodeEvent(req.body)
					name, _ = cmd["type"].(string)
				}
				if silence.Load() && name == tc.silent {
					return
				}
				reply(w, req, 200, "")
			})
			if tc.playing {
				if err := s.Play(context.Background(), "http://h/a.mp4", PlayOptions{}); err != nil {
					t.Fatalf("Play: %v", err)
				}
			}
			silence.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			err := tc.act(ctx, s)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unanswered: err = %v, want DeadlineExceeded", err)
			}
			select {
			case <-s.Done():
				if !tc.wantEnded {
					t.Fatalf("session ended: %v", s.Err())
				}
				if !errors.Is(s.Err(), ErrConnectionLost) {
					t.Fatalf("session Err = %v, want ErrConnectionLost", s.Err())
				}
			default:
				if tc.wantEnded {
					t.Fatal("session kept after an unanswered queue change")
				}
				silence.Store(false)
				if err := s.Resume(context.Background()); err != nil {
					t.Fatalf("Resume after unanswered request: %v", err)
				}
			}
		})
	}
}
