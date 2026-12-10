package airplay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	protoRTSP = "RTSP/1.0"
	protoHTTP = "HTTP/1.1"

	contentBplist = "application/x-apple-binary-plist"
	contentOctet  = "application/octet-stream"
)

// ErrBadMessage reports an RTSP/HTTP message that could not be parsed.
var ErrBadMessage = errors.New("malformed rtsp/http message")

// maxBody caps message bodies read from the receiver.
const maxBody = 8 << 20

type header struct{ key, value string }

type request struct {
	method, uri, proto string
	headers            []header
	body               []byte
}

type message struct {
	// For responses: proto, status code and reason. For requests: method, uri, proto.
	first   [3]string
	code    int
	headers textproto.MIMEHeader
	body    []byte
}

func writeRequest(w io.Writer, req request) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %s\r\n", req.method, req.uri, req.proto)
	for _, h := range req.headers {
		fmt.Fprintf(&b, "%s: %s\r\n", h.key, h.value)
	}
	if len(req.body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(req.body))
	}
	b.WriteString("\r\n")
	b.Write(req.body)
	_, err := w.Write(b.Bytes())
	return err
}

// readMessage reads one request or response with an optional Content-Length body.
func readMessage(br *bufio.Reader) (*message, error) {
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("readMessage %q: %w", line, ErrBadMessage)
	}
	m := &message{}
	copy(m.first[:], parts)
	if strings.HasPrefix(parts[0], "RTSP/") || strings.HasPrefix(parts[0], "HTTP/") {
		if m.code, err = strconv.Atoi(parts[1]); err != nil {
			return nil, fmt.Errorf("readMessage %q: %w", line, ErrBadMessage)
		}
	}
	if m.headers, err = tp.ReadMIMEHeader(); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("readMessage: %w", err)
	}
	if cl := m.headers.Get("Content-Length"); cl != "" {
		n, err := strconv.Atoi(cl)
		if err != nil || n < 0 || n > maxBody {
			return nil, fmt.Errorf("readMessage content-length %q: %w", cl, ErrBadMessage)
		}
		m.body = make([]byte, n)
		if _, err := io.ReadFull(br, m.body); err != nil {
			return nil, fmt.Errorf("readMessage body: %w", err)
		}
	}
	return m, nil
}

// defaultRequestTimeout bounds an exchange whose ctx has no deadline.
const defaultRequestTimeout = 10 * time.Second

// ErrConnectionLost reports a control connection that failed mid exchange.
// The request/reply stream may be out of sync, so the connection is closed
// and every later exchange fails with this error.
var ErrConnectionLost = errors.New("airplay connection lost")

// rtspConn serialises request/response exchanges on one connection and
// numbers them with CSeq in wire order.
type rtspConn struct {
	mu             sync.Mutex
	raw            net.Conn
	conn           net.Conn
	br             *bufio.Reader
	cseq           uint64
	broken         error
	defaultTimeout time.Duration
}

func newRTSPConn(c net.Conn) *rtspConn {
	return &rtspConn{raw: c, conn: c, br: bufio.NewReader(c), defaultTimeout: defaultRequestTimeout}
}

// encrypt switches the connection to HAP framing. Call between exchanges only.
func (c *rtspConn) encrypt(outKey, inKey []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken != nil {
		return c.broken
	}
	h, err := newHAPConn(c.raw, outKey, inKey)
	if err != nil {
		return fmt.Errorf("encrypt: %w", err)
	}
	c.conn = h
	c.br = bufio.NewReader(h)
	return nil
}

// do sends req and returns the reply. Any CSeq header in req is replaced.
// Without a ctx deadline the exchange is bounded by c.defaultTimeout.
func (c *rtspConn) do(ctx context.Context, req request) (*message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.roundTrip(ctx, req)
}

// tryDo is do without queueing: ok is false when another exchange is in flight.
func (c *rtspConn) tryDo(ctx context.Context, req request) (resp *message, ok bool, err error) {
	if !c.mu.TryLock() {
		return nil, false, nil
	}
	defer c.mu.Unlock()
	resp, err = c.roundTrip(ctx, req)
	return resp, true, err
}

// roundTrip runs one exchange. The caller holds c.mu.
func (c *rtspConn) roundTrip(ctx context.Context, req request) (*message, error) {
	if c.broken != nil {
		return nil, c.broken
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("do %s %s: %w", req.method, req.uri, err)
	}
	cseq := strconv.FormatUint(c.cseq, 10)
	c.cseq++
	req.headers = withCSeq(req.headers, cseq)

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.defaultTimeout)
	}
	if err := c.raw.SetDeadline(deadline); err != nil {
		return nil, c.lose(ctx, req, err)
	}
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.raw.SetDeadline(time.Unix(1, 0))
		close(fired)
	})
	resp, err := c.writeRead(req)
	if !stop() {
		// The cancel hook is running; it must not move the next exchange's deadline.
		<-fired
	}
	if err == nil {
		err = c.raw.SetDeadline(time.Time{})
	}
	if err != nil {
		return nil, c.lose(ctx, req, err)
	}
	if got := resp.headers.Get("CSeq"); got != "" && got != cseq {
		return nil, c.lose(ctx, req, fmt.Errorf("reply CSeq %s, want %s: %w", got, cseq, ErrBadMessage))
	}
	return resp, nil
}

func (c *rtspConn) writeRead(req request) (*message, error) {
	if err := writeRequest(c.conn, req); err != nil {
		return nil, err
	}
	return readMessage(c.br)
}

// lose poisons the connection after a failure that may have left a request or
// reply half on the wire. The returned error also wraps ctx's error, if any.
func (c *rtspConn) lose(ctx context.Context, req request, err error) error {
	c.broken = fmt.Errorf("do %s %s: %w: %w", req.method, req.uri, ErrConnectionLost, err)
	_ = c.raw.Close()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w: %w", c.broken, ctxErr)
	}
	// Conn deadline == ctx deadline: the read can time out before ctx.Err is set.
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return fmt.Errorf("%w: %w", c.broken, context.DeadlineExceeded)
	}
	return c.broken
}

// withCSeq returns hdrs with cseq first and any other CSeq dropped.
func withCSeq(hdrs []header, cseq string) []header {
	out := make([]header, 0, len(hdrs)+1)
	out = append(out, header{"CSeq", cseq})
	for _, h := range hdrs {
		if !strings.EqualFold(h.key, "CSeq") {
			out = append(out, h)
		}
	}
	return out
}

func (c *rtspConn) Close() error { return c.raw.Close() }

// localAddr is our end of the connection, IPv6 zone included; nil when not TCP.
func (c *rtspConn) localAddr() *net.TCPAddr {
	a, _ := c.raw.LocalAddr().(*net.TCPAddr)
	return a
}

// remoteAddr is the receiver's end, IPv6 zone included; nil when not TCP.
func (c *rtspConn) remoteAddr() *net.TCPAddr {
	a, _ := c.raw.RemoteAddr().(*net.TCPAddr)
	return a
}

func (c *rtspConn) localIP() net.IP {
	if a := c.localAddr(); a != nil {
		return a.IP
	}
	return nil
}

func (c *rtspConn) remoteIP() net.IP {
	if a := c.remoteAddr(); a != nil {
		return a.IP
	}
	return nil
}

// StatusError reports a non 2xx reply from the receiver.
type StatusError struct {
	Method, URI string
	Code        int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("airplay %s %s: status %d", e.Method, e.URI, e.Code)
}

func checkStatus(req request, resp *message) error {
	if resp.code < 200 || resp.code > 299 {
		return &StatusError{Method: req.method, URI: req.uri, Code: resp.code}
	}
	return nil
}
