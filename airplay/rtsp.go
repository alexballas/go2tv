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
	"slices"
	"strconv"
	"strings"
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
	// lateOK marks a request the receiver may still carry out after its
	// timeout without misleading the session: idempotent, or its effect is
	// reported by events (volume, feedback, pause). An unanswered one keeps
	// the connection; any other closes it, as its outcome is unknown.
	lateOK bool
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
	// sem holds the exchange in flight; waiting for it honours ctx.
	sem            chan struct{}
	raw            net.Conn
	conn           net.Conn
	in             *countReader
	br             *bufio.Reader
	cseq           uint64
	broken         error
	defaultTimeout time.Duration
	// orphans are the CSeqs of lateOK requests that went out whole but
	// timed out before any of their reply arrived, as in a network dropout.
	// Their late replies are read and dropped by CSeq before the next
	// exchange's own. Replies come in order, so a later request's reply
	// proves the receiver skipped the orphans still pending.
	orphans []uint64
	// cseqLess is set once the receiver answered without CSeq: its late
	// replies could not be told apart, so a timeout closes the connection.
	cseqLess bool
}

func newRTSPConn(c net.Conn) *rtspConn {
	r := &rtspConn{sem: make(chan struct{}, 1), raw: c, conn: c, defaultTimeout: defaultRequestTimeout}
	r.setReader(c)
	return r
}

// countReader counts the bytes read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (c *rtspConn) setReader(r io.Reader) {
	c.in = &countReader{r: r}
	c.br = bufio.NewReader(c.in)
}

// consumed is how many reply bytes were parsed so far.
func (c *rtspConn) consumed() int64 { return c.in.n - int64(c.br.Buffered()) }

// lock takes the exchange slot, or fails when ctx ends first.
func (c *rtspConn) lock(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *rtspConn) unlock() { <-c.sem }

// encrypt switches the connection to HAP framing. Call between exchanges only.
func (c *rtspConn) encrypt(outKey, inKey []byte) error {
	c.sem <- struct{}{}
	defer c.unlock()
	if c.broken != nil {
		return c.broken
	}
	h, err := newHAPConn(c.raw, outKey, inKey)
	if err != nil {
		return fmt.Errorf("encrypt: %w", err)
	}
	c.conn = h
	c.setReader(h)
	return nil
}

// do sends req and returns the reply. Any CSeq header in req is replaced.
// Without a ctx deadline the exchange is bounded by c.defaultTimeout.
func (c *rtspConn) do(ctx context.Context, req request) (*message, error) {
	if err := c.lock(ctx); err != nil {
		return nil, fmt.Errorf("do %s %s: %w", req.method, req.uri, err)
	}
	defer c.unlock()
	return c.roundTrip(ctx, req)
}

// tryDo is do without queueing: ok is false when another exchange is in flight.
func (c *rtspConn) tryDo(ctx context.Context, req request) (resp *message, ok bool, err error) {
	select {
	case c.sem <- struct{}{}:
	default:
		return nil, false, nil
	}
	defer c.unlock()
	resp, err = c.roundTrip(ctx, req)
	return resp, true, err
}

// roundTrip runs one exchange. The caller holds the exchange slot.
func (c *rtspConn) roundTrip(ctx context.Context, req request) (*message, error) {
	if c.broken != nil {
		return nil, c.broken
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("do %s %s: %w", req.method, req.uri, err)
	}
	seq := c.cseq
	cseq := strconv.FormatUint(seq, 10)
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
	resp, sent, err := c.writeRead(req, seq)
	if !stop() {
		// The cancel hook is running; it must not move the next exchange's deadline.
		<-fired
	}
	if err == nil {
		err = c.raw.SetDeadline(time.Time{})
	}
	if err != nil {
		if sent && isTimeout(err) && req.lateOK && !c.cseqLess && c.inStep() {
			// The request went out whole and no reply byte came: the stream
			// is still in step, so keep it and drop the reply when it comes.
			c.orphans = append(c.orphans, seq)
			return nil, c.timedOut(ctx, req)
		}
		return nil, c.lose(ctx, req, err)
	}
	return resp, nil
}

// writeRead sends req and reads its reply, first dropping the late replies of
// orphaned requests. sent reports that req went out whole and nothing of its
// reply was read.
func (c *rtspConn) writeRead(req request, seq uint64) (resp *message, sent bool, err error) {
	if err := writeRequest(c.conn, req); err != nil {
		return nil, false, err
	}
	for {
		start := c.consumed()
		m, err := readMessage(c.br)
		if err != nil {
			return nil, c.consumed() == start, err
		}
		h := m.headers.Get("CSeq")
		got, err := strconv.ParseUint(h, 10, 64)
		i := slices.Index(c.orphans, got)
		switch {
		case h == "" && len(c.orphans) == 0:
			c.cseqLess = true
			return m, false, nil
		case err == nil && got == seq:
			c.orphans = c.orphans[:0]
			return m, false, nil
		case err == nil && i >= 0:
			c.orphans = c.orphans[i+1:]
		default:
			// Also a reply without CSeq while orphans are pending: it may
			// be theirs.
			return nil, false, fmt.Errorf("reply CSeq %q, want %d: %w", h, seq, ErrBadMessage)
		}
	}
}

// inStep reports that no partial HAP frame was read: a timeout inside one
// leaves the stream undecryptable.
func (c *rtspConn) inStep() bool {
	h, ok := c.conn.(*hapConn)
	return !ok || h.stickyErr() == nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// timedOut reports an exchange that got no reply in time; the connection stays.
func (c *rtspConn) timedOut(ctx context.Context, req request) error {
	err := ctx.Err()
	if err == nil {
		err = context.DeadlineExceeded
	}
	return fmt.Errorf("do %s %s: no reply: %w", req.method, req.uri, err)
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
