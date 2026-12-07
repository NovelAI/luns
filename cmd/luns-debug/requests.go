package main

import (
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/NovelAI/luns/core"
)

// reqTracker reports the API requests of a Core step by step. A step counts
// the requests that started in it, and the bytes every request received in
// it, so a watch that stays open counts its later bytes in later steps.
type reqTracker struct {
	c     *core.Core
	out   io.Writer
	seen  map[uint64][2]int64 // bytes (wire, decoded) at the last step end
	last  uint64
	steps []stepSum
	all   []core.RequestRecord
	// verbose prints every request of a step.
	verbose bool
}

type stepSum struct {
	name                string
	requests            int
	wire, decoded       int64
	total, slowest      time.Duration
	slowestReq          string
	byOp                map[string]*opSum
	conns               map[string]bool
	newConns            int
	streams, inFlight   int
	statusErrs, netErrs int
}

type opSum struct {
	requests      int
	kinds         map[string]int
	wire, decoded int64
	total         time.Duration
	slowest       time.Duration
}

func newReqTracker(c *core.Core, out io.Writer, verbose bool) *reqTracker {
	return &reqTracker{c: c, out: out, seen: map[uint64][2]int64{}, verbose: verbose}
}

// reqKind classifies a request as list, watch, get, log, log follow, or its method.
func reqKind(r core.RequestRecord) string {
	q, _ := url.ParseQuery(r.Query)
	switch {
	case q.Get("watch") == "1" || q.Get("watch") == "true":
		return "watch"
	case strings.HasSuffix(r.Path, "/log") && q.Get("follow") == "true":
		return "log follow"
	case strings.HasSuffix(r.Path, "/log"):
		return "log"
	case r.Method != "GET":
		return strings.ToLower(r.Method)
	case q.Has("limit") || q.Has("labelSelector") || q.Has("fieldSelector"):
		return "list"
	}
	return "get"
}

// reqTime is the time a request took: until its body ended, or until its
// headers for a watch or a followed log.
func reqTime(r core.RequestRecord) time.Duration {
	if r.Streaming() {
		return r.Header
	}
	return r.Duration
}

// quiet waits until no request started for gap, counting from the call, and
// none that does not stream is in flight, or until maxWait passed.
func (t *reqTracker) quiet(gap, maxWait time.Duration) {
	start := time.Now()
	deadline := start.Add(maxWait)
	for time.Now().Before(deadline) {
		recs, _ := t.c.APIRequests(t.last)
		latest := start
		busy := false
		for _, r := range recs {
			if !r.Done && !r.Streaming() {
				busy = true
			}
			if r.Start.After(latest) {
				latest = r.Start
			}
		}
		if !busy && time.Since(latest) >= gap {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// step closes the current step under name and prints its summary.
func (t *reqTracker) step(name string) stepSum {
	recs, top := t.c.APIRequests(0)
	s := stepSum{name: name, byOp: map[string]*opSum{}, conns: map[string]bool{}}
	for _, r := range recs {
		prev, had := t.seen[r.Seq]
		if had && r.Done && prev[0] == r.WireBytes && prev[1] == r.DecodedBytes {
			continue
		}
		dw, dd := r.WireBytes-prev[0], r.DecodedBytes-prev[1]
		s.wire += dw
		s.decoded += dd
		op := s.byOp[r.Op]
		if op == nil {
			op = &opSum{kinds: map[string]int{}}
			s.byOp[r.Op] = op
		}
		op.wire += dw
		op.decoded += dd
		t.seen[r.Seq] = [2]int64{r.WireBytes, r.DecodedBytes}
		if r.Seq <= t.last {
			continue
		}
		// A request that started in this step.
		t.all = append(t.all, r)
		s.requests++
		op.requests++
		op.kinds[reqKind(r)]++
		d := reqTime(r)
		s.total += d
		op.total += d
		op.slowest = max(op.slowest, d)
		if d > s.slowest {
			s.slowest = d
			s.slowestReq = r.Method + " " + r.Path + " " + reqKind(r)
		}
		if r.Conn != "" {
			s.conns[r.Conn] = true
			if !r.Reused {
				s.newConns++
			}
		}
		if r.Streaming() {
			s.streams++
		}
		if !r.Done && !r.Streaming() {
			s.inFlight++
		}
		if r.Status >= 400 {
			s.statusErrs++
		}
		if r.Err != "" {
			s.netErrs++
		}
		if t.verbose {
			fmt.Fprintf(t.out, "      #%d %s %s %s?%s -> %d %s %s wire %s decoded %s header %s total %s conn %s reused %v %s\n",
				r.Seq, r.Op, r.Method, r.Path, abbrevQuery(r.Query), r.Status, r.Proto, r.ContentType,
				bytesStr(r.WireBytes), bytesStr(r.DecodedBytes), r.Header.Round(time.Millisecond), r.Duration.Round(time.Millisecond), r.Conn, r.Reused, r.Err)
		}
	}
	t.last = top
	t.steps = append(t.steps, s)
	fmt.Fprintf(t.out, "  [requests] %s: %d requests (%d streaming), wire %s, decoded %s, time %s, slowest %s (%s), connections %d (%d new)",
		name, s.requests, s.streams, bytesStr(s.wire), bytesStr(s.decoded), s.total.Round(time.Millisecond), s.slowest.Round(time.Millisecond), s.slowestReq, len(s.conns), s.newConns)
	if s.statusErrs+s.netErrs > 0 {
		fmt.Fprintf(t.out, ", %d error statuses, %d failed", s.statusErrs, s.netErrs)
	}
	fmt.Fprintln(t.out)
	for _, op := range sortedKeys(s.byOp) {
		o := s.byOp[op]
		fmt.Fprintf(t.out, "      %-44s %3d req %-28s wire %9s decoded %9s time %8s slowest %s\n",
			op, o.requests, kindsStr(o.kinds), bytesStr(o.wire), bytesStr(o.decoded), o.total.Round(time.Millisecond), o.slowest.Round(time.Millisecond))
	}
	return s
}

// summary prints the requests of the whole run per operation, and the
// connections, protocols, and content types of the requests still recorded.
func (t *reqTracker) summary() {
	recs, _ := t.c.APIRequests(0)
	kinds := map[string]map[string]int{}
	conns := map[string]bool{}
	protos := map[string]int{}
	types := map[string]int{}
	enc := map[string]int{}
	for _, r := range recs {
		if kinds[r.Op] == nil {
			kinds[r.Op] = map[string]int{}
		}
		kinds[r.Op][reqKind(r)]++
		if r.Conn != "" {
			conns[r.Conn] = true
		}
		protos[r.Proto]++
		ct, _, _ := strings.Cut(r.ContentType, ";")
		types[ct]++
		if r.Encoding != "" {
			enc[r.Encoding]++
		}
	}
	stats := t.c.APIRequestStats()
	sort.Slice(stats, func(i, j int) bool { return stats[i].Op < stats[j].Op })
	n := 0
	for _, st := range stats {
		n += st.Requests
	}
	fmt.Fprintf(t.out, "\nrequests per operation over the run: %d requests; of the last %d, %d connections, protocols %v, types %v, encodings %v\n",
		n, len(recs), len(conns), protos, types, enc)
	var tw, td int64
	for _, st := range stats {
		tw += st.WireBytes
		td += st.DecodedBytes
		fmt.Fprintf(t.out, "  %-44s %5d req %-30s wire %9s decoded %9s time %8s slowest %s\n",
			st.Op, st.Requests, kindsStr(kinds[st.Op]), bytesStr(st.WireBytes), bytesStr(st.DecodedBytes), st.Total.Round(time.Millisecond), st.Slowest.Round(time.Millisecond))
	}
	fmt.Fprintf(t.out, "  total wire %s, decoded %s\n", bytesStr(tw), bytesStr(td))
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func kindsStr(m map[string]int) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

func bytesStr(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.2fMiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// abbrevQuery shortens continue tokens in a query string.
func abbrevQuery(q string) string {
	v, err := url.ParseQuery(q)
	if err != nil {
		return q
	}
	if c := v.Get("continue"); len(c) > 12 {
		v.Set("continue", c[:12]+"...")
	}
	s, _ := url.QueryUnescape(v.Encode())
	return s
}
