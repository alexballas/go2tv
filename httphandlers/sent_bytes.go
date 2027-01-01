package httphandlers

import (
	"io"
	"net/http"
	"sync/atomic"
)

// sentChunk bounds one sendfile call, so SentBytes advances while a whole
// file is served.
const sentChunk = 256 << 10

// SentBytes counts the body bytes receivers took from the server so far.
func (s *HTTPserver) SentBytes() int64 {
	if s == nil {
		return 0
	}
	return s.sent.Load()
}

// sentWriter counts body bytes. ReadFrom keeps net/http's sendfile path.
type sentWriter struct {
	http.ResponseWriter
	sent *atomic.Int64
}

// Unwrap serves http.ResponseController.
func (w *sentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sentWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.sent.Add(int64(n))
	return n, err
}

func (w *sentWriter) ReadFrom(r io.Reader) (int64, error) {
	// http.ServeContent limits the file to the range asked for. sendfile sees
	// through one LimitedReader only, so chunks replace that one.
	limit, limited := r.(*io.LimitedReader)
	to, ok := w.ResponseWriter.(io.ReaderFrom)
	if !limited || !ok {
		return io.Copy(struct{ io.Writer }{w}, r)
	}
	var total int64
	for limit.N > 0 {
		chunk := &io.LimitedReader{R: limit.R, N: min(limit.N, sentChunk)}
		n, err := to.ReadFrom(chunk)
		limit.N -= n
		total += n
		w.sent.Add(n)
		if err != nil || n == 0 {
			return total, err
		}
	}
	return total, nil
}
