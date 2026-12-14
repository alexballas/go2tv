package airplay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeReceiver answers requests read from the receiver end of a pipe. handle
// gets the request number (from 0) and writes whatever reply it wants.
type fakeReceiver struct {
	seen atomic.Int32
}

func newFakeReceiver(t *testing.T, handle func(i int, req *message, w net.Conn)) (*rtspConn, *fakeReceiver) {
	t.Helper()
	client, f := fakePipe(t, handle)
	return newRTSPConn(client), f
}

// fakePipe returns the sender end of a pipe served by a fakeReceiver.
func fakePipe(t *testing.T, handle func(i int, req *message, w net.Conn)) (net.Conn, *fakeReceiver) {
	t.Helper()
	client, server := net.Pipe()
	f := &fakeReceiver{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		br := bufio.NewReader(server)
		for i := 0; ; i++ {
			req, err := readMessage(br)
			if err != nil {
				return
			}
			f.seen.Add(1)
			handle(i, req, server)
		}
	}()
	t.Cleanup(func() {
		client.Close()
		server.Close()
		<-done
	})
	return client, f
}

func replyOK(w net.Conn, cseq string) {
	_, _ = fmt.Fprintf(w, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n", cseq)
}

func echo(_ int, req *message, w net.Conn) { replyOK(w, req.headers.Get("CSeq")) }

func testReq() request {
	return request{method: "POST", uri: "/feedback", proto: protoRTSP}
}

func TestRTSPConnPoisonsOnDesync(t *testing.T) {
	tt := []struct {
		name   string
		handle func(i int, req *message, w net.Conn)
		ctx    func() (context.Context, context.CancelFunc)
	}{
		{
			name: "deadline mid reply",
			handle: func(i int, req *message, w net.Conn) {
				_, _ = fmt.Fprintf(w, "RTSP/1.0 200 OK\r\nCSe")
				time.Sleep(150 * time.Millisecond)
				_, _ = fmt.Fprintf(w, "q: %s\r\n\r\n", req.headers.Get("CSeq"))
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 30*time.Millisecond)
			},
		},
		{
			name:   "reply cseq mismatch",
			handle: func(i int, req *message, w net.Conn) { replyOK(w, "99") },
			ctx:    func() (context.Context, context.CancelFunc) { return context.Background(), func() {} },
		},
		{
			name: "reply cut mid header",
			handle: func(i int, req *message, w net.Conn) {
				_, _ = fmt.Fprintf(w, "RTSP/1.0 200 OK\r\nCSe")
				w.Close()
			},
			ctx: func() (context.Context, context.CancelFunc) { return context.Background(), func() {} },
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newFakeReceiver(t, tc.handle)
			ctx, cancel := tc.ctx()
			_, err := c.do(ctx, testReq())
			cancel()
			if !errors.Is(err, ErrConnectionLost) {
				t.Fatalf("first do: err = %v, want ErrConnectionLost", err)
			}
			// A late reply must never be taken as the answer to the next request.
			time.Sleep(200 * time.Millisecond)
			resp, err := c.do(context.Background(), testReq())
			if !errors.Is(err, ErrConnectionLost) {
				t.Fatalf("next do: resp = %v, err = %v, want ErrConnectionLost", resp, err)
			}
			if n := f.seen.Load(); n != 1 {
				t.Fatalf("receiver saw %d requests, want 1", n)
			}
		})
	}
}

// A dropout holds a reply past its request's deadline. The connection stays,
// and the late reply never answers a later request.
func TestRTSPConnLateReplyKeepsConnection(t *testing.T) {
	tt := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		timeout time.Duration
	}{
		{
			name: "ctx deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 30*time.Millisecond)
			},
		},
		{
			name:    "default timeout",
			ctx:     func() (context.Context, context.CancelFunc) { return context.Background(), func() {} },
			timeout: 30 * time.Millisecond,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			answered := make(chan struct{})
			c, f := newFakeReceiver(t, func(i int, req *message, w net.Conn) {
				answer := func() {
					_, _ = fmt.Fprintf(w, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nX-Req: %d\r\nContent-Length: 0\r\n\r\n", req.headers.Get("CSeq"), i)
				}
				if i == 0 {
					// The reply arrives after the next request went out.
					go func() {
						time.Sleep(150 * time.Millisecond)
						answer()
						close(answered)
					}()
					return
				}
				<-answered
				answer()
			})
			if tc.timeout > 0 {
				c.defaultTimeout = tc.timeout
			}
			ctx, cancel := tc.ctx()
			_, err := c.do(ctx, testReq())
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrConnectionLost) {
				t.Fatalf("first do: err = %v, want DeadlineExceeded only", err)
			}
			ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel2()
			resp, err := c.do(ctx2, testReq())
			if err != nil {
				t.Fatalf("next do: %v", err)
			}
			if got := resp.headers.Get("X-Req"); got != "1" {
				t.Fatalf("next do got the reply to request %s, want 1", got)
			}
			if n := f.seen.Load(); n != 2 {
				t.Fatalf("receiver saw %d requests, want 2", n)
			}
		})
	}
}

// A request waiting behind one held up by a dropout gives up at its own
// deadline and leaves the connection usable.
func TestRTSPConnWaitHonoursCtx(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{})
	c, _ := newFakeReceiver(t, func(i int, req *message, w net.Conn) {
		if i == 0 {
			close(arrived)
			<-release
		}
		replyOK(w, req.headers.Get("CSeq"))
	})
	first := make(chan error, 1)
	go func() {
		_, err := c.do(context.Background(), testReq())
		first <- err
	}()
	<-arrived

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.do(ctx, testReq()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrConnectionLost) {
		t.Fatalf("queued do: err = %v, want DeadlineExceeded only", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("queued do returned after %v, want at its deadline", d)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("held do: %v", err)
	}
	if _, err := c.do(context.Background(), testReq()); err != nil {
		t.Fatalf("next do: %v", err)
	}
}

func TestRTSPConnCancelledBeforeSendKeepsConnection(t *testing.T) {
	c, f := newFakeReceiver(t, echo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.do(ctx, testReq()); !errors.Is(err, context.Canceled) || errors.Is(err, ErrConnectionLost) {
		t.Fatalf("cancelled do: err = %v, want context.Canceled only", err)
	}
	if _, err := c.do(context.Background(), testReq()); err != nil {
		t.Fatalf("next do: %v", err)
	}
	if n := f.seen.Load(); n != 1 {
		t.Fatalf("receiver saw %d requests, want 1", n)
	}
}

func TestRTSPConnCSeqFollowsWireOrder(t *testing.T) {
	const n = 20
	var mu sync.Mutex
	var got []string
	c, _ := newFakeReceiver(t, func(i int, req *message, w net.Conn) {
		mu.Lock()
		got = append(got, req.headers.Values("CSeq")...)
		mu.Unlock()
		replyOK(w, req.headers.Get("CSeq"))
	})

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			req := testReq()
			// Callers' own CSeq (assigned before taking the lock) must not leak.
			req.headers = []header{{"CSeq", strconv.Itoa(n - i)}}
			if _, err := c.do(context.Background(), req); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("do: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("receiver saw %d CSeq headers, want %d (one per request)", len(got), n)
	}
	prev := -1
	for _, v := range got {
		cur, err := strconv.Atoi(v)
		if err != nil || cur <= prev {
			t.Fatalf("CSeq not strictly increasing in wire order: %v", got)
		}
		prev = cur
	}
}

func TestRTSPConnTryDoSkipsWhileBusy(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	c, f := newFakeReceiver(t, func(i int, req *message, w net.Conn) {
		if i == 0 {
			close(arrived)
			<-release
		}
		replyOK(w, req.headers.Get("CSeq"))
	})

	first := make(chan error, 1)
	go func() {
		_, err := c.do(context.Background(), testReq())
		first <- err
	}()
	<-arrived

	if _, ok, err := c.tryDo(context.Background(), testReq()); ok || err != nil {
		t.Fatalf("tryDo while busy: ok = %v, err = %v, want skipped", ok, err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("blocked do: %v", err)
	}
	if _, ok, err := c.tryDo(context.Background(), testReq()); !ok || err != nil {
		t.Fatalf("tryDo when idle: ok = %v, err = %v", ok, err)
	}
	if n := f.seen.Load(); n != 2 {
		t.Fatalf("receiver saw %d requests, want 2", n)
	}
}

// lateHookConn delays deadlines set in the past, as when the ctx cancel hook
// is scheduled late.
type lateHookConn struct {
	net.Conn
	delay time.Duration
}

func (c lateHookConn) SetDeadline(t time.Time) error {
	if !t.IsZero() && t.Before(time.Now()) {
		time.Sleep(c.delay)
	}
	return c.Conn.SetDeadline(t)
}

func TestRTSPConnCancelAfterReplyLeavesNextExchange(t *testing.T) {
	const hookDelay = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, _ := fakePipe(t, func(i int, req *message, w net.Conn) {
		switch i {
		case 0:
			// The reply wins the race against the cancel hook.
			cancel()
		case 1:
			// Answer after a stale hook would have clobbered the deadline.
			time.Sleep(2 * hookDelay)
		}
		replyOK(w, req.headers.Get("CSeq"))
	})
	c := newRTSPConn(lateHookConn{Conn: client, delay: hookDelay})

	if _, err := c.do(ctx, testReq()); err != nil {
		t.Fatalf("do cancelled after reply: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if _, err := c.do(ctx2, testReq()); err != nil {
		t.Fatalf("next do: %v", err)
	}
}

func TestTimingServerBindsIPv6LinkLocal(t *testing.T) {
	local := linkLocalAddr(t)
	ts, err := listenTiming(local)
	if err != nil {
		t.Fatalf("listenTiming(%v): %v", local, err)
	}
	defer ts.Close()

	srv := &net.UDPAddr{IP: local.IP, Zone: local.Zone, Port: ts.port()}
	conn, err := net.DialUDP("udp", nil, srv)
	if err != nil {
		t.Fatalf("dial %v: %v", srv, err)
	}
	defer conn.Close()
	req := make([]byte, timingPacketLen)
	copy(req[24:], "sendtime")
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp := make([]byte, 64)
	n, err := conn.Read(resp)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if n != timingPacketLen || string(resp[8:16]) != "sendtime" {
		t.Fatalf("bad timing reply %x", resp[:n])
	}
}

// linkLocalAddr returns an IPv6 link-local address with its zone, or skips.
func linkLocalAddr(t *testing.T) *net.TCPAddr {
	t.Helper()
	ifs, err := net.Interfaces()
	if err != nil {
		t.Skipf("interfaces: %v", err)
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagRunning == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if ok && ipn.IP.To4() == nil && ipn.IP.IsLinkLocalUnicast() {
				return &net.TCPAddr{IP: ipn.IP, Zone: ifc.Name}
			}
		}
	}
	t.Skip("no IPv6 link-local interface")
	return nil
}
