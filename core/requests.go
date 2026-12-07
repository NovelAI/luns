package core

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RequestRecord describes one request to a Kubernetes API server. Streaming
// requests, such as watches and followed logs, stay in flight (Done false)
// while their body is open; their byte counts grow as they read.
type RequestRecord struct {
	Seq     uint64
	Context string
	// Op names what caused the request, such as "source pods" or "detail deployments".
	Op     string
	Method string
	Path   string
	Query  string
	Status int
	// Proto is the HTTP version, such as "HTTP/2.0".
	Proto       string
	ContentType string
	// Encoding is the response Content-Encoding, such as "gzip".
	Encoding string
	// WireBytes counts body bytes as received; DecodedBytes counts them after
	// decompression. They are equal for uncompressed responses.
	WireBytes    int64
	DecodedBytes int64
	Start        time.Time
	// Header is the time until the response headers arrived.
	Header time.Duration
	// Duration is the time until the body was closed, or until now while in flight.
	Duration time.Duration
	Done     bool
	Err      string
	// Conn identifies the connection the request used, and Reused whether it
	// was in use before.
	Conn   string
	Reused bool
}

// Streaming reports whether the request is a watch or a followed log.
func (r RequestRecord) Streaming() bool {
	return strings.Contains(r.Query, "watch=1") || strings.Contains(r.Query, "watch=true") || strings.Contains(r.Query, "follow=true")
}

// OpStats sums the requests of one operation.
type OpStats struct {
	Context      string
	Op           string
	Requests     int
	Errors       int
	WireBytes    int64
	DecodedBytes int64
	// Total sums the times of finished requests, until the end of the body,
	// or until the headers for streaming requests; Slowest is the longest.
	Total   time.Duration
	Slowest time.Duration
}

// requestLogSize bounds the records kept for APIRequests.
const requestLogSize = 4096

type liveRequest struct {
	rec     RequestRecord // fields set at start and finish, under requestLog.mu
	wire    atomic.Int64
	decoded atomic.Int64
}

// requestLog records every API request of a Core. Records are kept in a ring
// of requestLogSize entries; per-operation sums are kept without bound.
type requestLog struct {
	c    *Core
	mu   sync.Mutex
	seq  uint64
	ring []*liveRequest
	ops  map[[2]string]*OpStats
}

func newRequestLog(c *Core) *requestLog {
	return &requestLog{c: c, ring: make([]*liveRequest, 0, 64), ops: map[[2]string]*OpStats{}}
}

func (l *requestLog) start(rec RequestRecord) *liveRequest {
	lr := &liveRequest{rec: rec}
	l.mu.Lock()
	l.seq++
	lr.rec.Seq = l.seq
	if len(l.ring) < requestLogSize {
		l.ring = append(l.ring, lr)
	} else {
		l.ring[(l.seq-1)%requestLogSize] = lr
	}
	k := [2]string{rec.Context, rec.Op}
	st := l.ops[k]
	if st == nil {
		st = &OpStats{Context: rec.Context, Op: rec.Op}
		l.ops[k] = st
	}
	st.Requests++
	l.mu.Unlock()
	return lr
}

func (l *requestLog) finish(lr *liveRequest, err error) {
	l.mu.Lock()
	if lr.rec.Done {
		l.mu.Unlock()
		return
	}
	lr.rec.Done = true
	lr.rec.Duration = time.Since(lr.rec.Start)
	if err != nil && lr.rec.Err == "" && !errors.Is(err, context.Canceled) {
		lr.rec.Err = err.Error()
	}
	st := l.ops[[2]string{lr.rec.Context, lr.rec.Op}]
	wire, dec := lr.wire.Load(), lr.decoded.Load()
	st.WireBytes += wire
	st.DecodedBytes += dec
	d := lr.rec.Duration
	if lr.rec.Streaming() {
		d = lr.rec.Header
	}
	st.Total += d
	st.Slowest = max(st.Slowest, d)
	if lr.rec.Err != "" || lr.rec.Status >= 400 {
		st.Errors++
	}
	rec := lr.rec
	l.mu.Unlock()
	l.c.log.Debug("api request", "context", rec.Context, "op", rec.Op, "method", rec.Method, "path", rec.Path,
		"query", rec.Query, "status", rec.Status, "type", rec.ContentType, "encoding", rec.Encoding,
		"wire", wire, "decoded", dec, "header", rec.Header, "duration", rec.Duration, "err", rec.Err)
}

func (l *requestLog) snapshot(lr *liveRequest) RequestRecord {
	r := lr.rec
	r.WireBytes, r.DecodedBytes = lr.wire.Load(), lr.decoded.Load()
	if !r.Done {
		r.Duration = time.Since(r.Start)
	}
	return r
}

// APIRequests returns the recorded requests with a sequence number above
// since, oldest first, and the highest sequence number recorded. Only the
// last 4096 requests are kept.
func (c *Core) APIRequests(since uint64) ([]RequestRecord, uint64) {
	l := c.reqs
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []RequestRecord{}
	for _, lr := range l.ring {
		if lr.rec.Seq > since {
			out = append(out, l.snapshot(lr))
		}
	}
	// The ring wraps, so sort by sequence number.
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, l.seq
}

// APIRequestStats returns the sums per context and operation since the Core started.
// Requests still in flight count, but their bytes and time do not.
func (c *Core) APIRequestStats() []OpStats {
	l := c.reqs
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]OpStats, 0, len(l.ops))
	for _, st := range l.ops {
		out = append(out, *st)
	}
	return out
}

type opKey struct{}

// withOp labels the requests made with ctx as caused by op. An inner label
// replaces an outer one.
func withOp(ctx context.Context, op string) context.Context {
	return context.WithValue(ctx, opKey{}, op)
}

func opFrom(ctx context.Context) string {
	if op, ok := ctx.Value(opKey{}).(string); ok {
		return op
	}
	return ""
}

// recordingTransport records each request in the Core's request log. It is
// the outermost transport of a cluster's HTTP client. It asks for gzip itself
// and decompresses, so that it can count the bytes on the wire.
type recordingTransport struct {
	log     *requestLog
	cluster string
	next    http.RoundTripper
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	op := opFrom(req.Context())
	if op == "" {
		op = "other"
	}
	lr := t.log.start(RequestRecord{
		Context: t.cluster, Op: op, Method: req.Method, Path: req.URL.Path, Query: req.URL.RawQuery, Start: time.Now(),
	})
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		t.log.mu.Lock()
		lr.rec.Conn = fmt.Sprintf("%p", info.Conn)
		lr.rec.Reused = info.Reused
		t.log.mu.Unlock()
	}}
	r2 := req.Clone(httptrace.WithClientTrace(req.Context(), trace))
	ownGzip := false
	if r2.Header.Get("Accept-Encoding") == "" && r2.Header.Get("Range") == "" {
		r2.Header.Set("Accept-Encoding", "gzip")
		ownGzip = true
	}
	resp, err := t.next.RoundTrip(r2)
	if err != nil {
		t.log.finish(lr, err)
		return nil, err
	}
	t.log.mu.Lock()
	lr.rec.Header = time.Since(lr.rec.Start)
	lr.rec.Status = resp.StatusCode
	lr.rec.Proto = resp.Proto
	lr.rec.ContentType = resp.Header.Get("Content-Type")
	lr.rec.Encoding = resp.Header.Get("Content-Encoding")
	t.log.mu.Unlock()
	body := &countingBody{log: t.log, lr: lr, rc: resp.Body}
	if ownGzip && strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		resp.Uncompressed = true
		body.gzip = true
	}
	resp.Body = body
	return resp, nil
}

// countingBody counts the bytes read from a response body, decompresses gzip
// when asked to, and finishes the record on close or at the end of the body.
type countingBody struct {
	log  *requestLog
	lr   *liveRequest
	rc   io.ReadCloser
	gzip bool
	zr   *gzip.Reader
	zerr error
}

type wireCounter struct {
	lr *liveRequest
	r  io.Reader
}

func (w *wireCounter) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	w.lr.wire.Add(int64(n))
	return n, err
}

func (b *countingBody) Read(p []byte) (int, error) {
	if !b.gzip {
		n, err := b.rc.Read(p)
		b.lr.wire.Add(int64(n))
		b.lr.decoded.Add(int64(n))
		if err != nil {
			b.log.finish(b.lr, nonEOF(err))
		}
		return n, err
	}
	if b.zr == nil && b.zerr == nil {
		b.zr, b.zerr = gzip.NewReader(&wireCounter{lr: b.lr, r: b.rc})
	}
	if b.zerr != nil {
		b.log.finish(b.lr, b.zerr)
		return 0, b.zerr
	}
	n, err := b.zr.Read(p)
	b.lr.decoded.Add(int64(n))
	if err != nil {
		b.log.finish(b.lr, nonEOF(err))
	}
	return n, err
}

func (b *countingBody) Close() error {
	err := b.rc.Close()
	b.log.finish(b.lr, nil)
	return err
}

func nonEOF(err error) error {
	if err == io.EOF {
		return nil
	}
	return err
}

// opTransport labels requests that carry no operation with op.
type opTransport struct {
	op   string
	next http.RoundTripper
}

func (t opTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if opFrom(req.Context()) == "" {
		req = req.WithContext(withOp(req.Context(), t.op))
	}
	return t.next.RoundTrip(req)
}
