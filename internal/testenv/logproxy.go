package testenv

import (
	"bufio"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// tsLayout is the timestamp the fake log endpoint writes, the kubelet's
// RFC 3339 format with nanoseconds, kept at a fixed width.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

// LogProxy is an HTTPS reverse proxy in front of the API server that serves
// pod logs itself, because envtest runs no kubelet. Every other request goes
// to the API server with the admin credentials. A log is a list of
// timestamped lines per namespace, pod, and container; requests honour
// tailLines, sinceTime, sinceSeconds, and follow.
//
// Hold makes requests that do not follow wait until Release lets them
// through, so a test controls when history arrives. The proxy also records
// the path of every request and can delay requests, see Requests and Slow.
type LogProxy struct {
	srv *httptest.Server

	mu      sync.Mutex
	logs    map[string]*fakeLog
	hold    bool
	tokens  chan struct{}
	held    int
	maxHeld int
	tails   []int
	paths   []string
	slow    map[string]time.Duration
}

type fakeLog struct {
	ts    []time.Time
	lines []string
	wake  chan struct{}
}

// NewLogProxy starts a log proxy and stops it at cleanup.
func (e *Env) NewLogProxy(t testing.TB) *LogProxy {
	t.Helper()
	target, err := url.Parse(e.ServerURL())
	if err != nil {
		t.Fatal(err)
	}
	tr, err := rest.TransportFor(e.Config)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = tr
	// Watches stream; pass every chunk on at once.
	rp.FlushInterval = -1
	p := &LogProxy{logs: map[string]*fakeLog{}, tokens: make(chan struct{}, 1<<16)}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.paths = append(p.paths, r.URL.Path)
		var delay time.Duration
		target := r.URL.Path
		if q, err := url.QueryUnescape(r.URL.RawQuery); err == nil && q != "" {
			target += "?" + q
		}
		for sub, d := range p.slow {
			if strings.Contains(target, sub) {
				delay = max(delay, d)
			}
		}
		p.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if ns, pod, ok := logPath(r.URL.Path); ok {
			p.serveLog(w, r, ns, pod)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		p.srv.CloseClientConnections()
		p.srv.Close()
	})
	return p
}

// URL is the proxy's https URL.
func (p *LogProxy) URL() string { return p.srv.URL }

// CAData is the PEM certificate a client trusts to reach the proxy.
func (p *LogProxy) CAData() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.srv.Certificate().Raw})
}

// logPath parses /api/v1/namespaces/<ns>/pods/<pod>/log.
func logPath(path string) (ns, pod string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) != 7 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "namespaces" || parts[4] != "pods" || parts[6] != "log" {
		return "", "", false
	}
	return parts[3], parts[5], true
}

func (p *LogProxy) logLocked(ns, pod, container string) *fakeLog {
	k := ns + "/" + pod + "/" + container
	l := p.logs[k]
	if l == nil {
		l = &fakeLog{wake: make(chan struct{})}
		p.logs[k] = l
	}
	return l
}

// Write appends lines to a container's log with timestamps from start, one
// microsecond apart.
func (p *LogProxy) Write(ns, pod, container string, start time.Time, lines ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.logLocked(ns, pod, container)
	for i, s := range lines {
		l.ts = append(l.ts, start.Add(time.Duration(i)*time.Microsecond).UTC())
		l.lines = append(l.lines, s)
	}
	close(l.wake)
	l.wake = make(chan struct{})
}

// Slow delays every request whose path, or path and unescaped query, contains
// substr by d. A watch on one object matches "metadata.name=<name>".
func (p *LogProxy) Slow(substr string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slow == nil {
		p.slow = map[string]time.Duration{}
	}
	p.slow[substr] = d
}

// Requests returns the paths of the requests so far that start with prefix, in order.
func (p *LogProxy) Requests(prefix string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, s := range p.paths {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	return out
}

// Hold makes log requests that do not follow wait for Release.
func (p *LogProxy) Hold() {
	p.mu.Lock()
	p.hold = true
	p.mu.Unlock()
}

// Release lets n held log requests through, now or when they arrive.
func (p *LogProxy) Release(n int) {
	for range n {
		p.tokens <- struct{}{}
	}
}

// Held returns how many log requests wait now, and the most that waited at once.
func (p *LogProxy) Held() (now, most int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held, p.maxHeld
}

// Tails returns the tailLines of every log request that did not follow, -1 for none.
func (p *LogProxy) Tails() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.tails...)
}

func (p *LogProxy) serveLog(w http.ResponseWriter, r *http.Request, ns, pod string) {
	q := r.URL.Query()
	follow := q.Get("follow") == "true"
	tail := -1
	if v := q.Get("tailLines"); v != "" {
		tail, _ = strconv.Atoi(v)
	}
	var since time.Time
	if v := q.Get("sinceTime"); v != "" {
		since, _ = time.Parse(time.RFC3339, v)
	}
	if v := q.Get("sinceSeconds"); v != "" {
		n, _ := strconv.Atoi(v)
		since = time.Now().Add(-time.Duration(n) * time.Second)
	}
	if !follow {
		p.mu.Lock()
		p.tails = append(p.tails, tail)
		hold := p.hold
		if hold {
			p.held++
			p.maxHeld = max(p.maxHeld, p.held)
		}
		p.mu.Unlock()
		if hold {
			select {
			case <-p.tokens:
			case <-r.Context().Done():
			}
			p.mu.Lock()
			p.held--
			p.mu.Unlock()
			if r.Context().Err() != nil {
				return
			}
		}
	}
	p.mu.Lock()
	l := p.logLocked(ns, pod, q.Get("container"))
	start := 0
	for start < len(l.ts) && !since.IsZero() && l.ts[start].Before(since) {
		start++
	}
	if tail >= 0 && len(l.ts)-tail > start {
		start = len(l.ts) - tail
	}
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriter(w)
	flusher, _ := w.(http.Flusher)
	for {
		p.mu.Lock()
		end := len(l.lines)
		for i := start; i < end; i++ {
			fmt.Fprintf(bw, "%s %s\n", l.ts[i].Format(tsLayout), l.lines[i])
		}
		wake := l.wake
		p.mu.Unlock()
		start = end
		if bw.Flush() != nil || !follow {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return
		}
	}
}

// AdminVia adds a context with system:masters client certificates that
// reaches the API server through a log proxy.
func (k *Kubeconfig) AdminVia(name string, p *LogProxy) *Kubeconfig {
	k.Admin(name, p.URL())
	c := k.cfg.Clusters[name]
	c.CertificateAuthority = ""
	c.CertificateAuthorityData = p.CAData()
	return k
}
