package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

// sourceKey identifies a source within a cluster.
type sourceKey struct {
	gvr       api.GVR
	namespace string // "" lists across all namespaces
	selector  string
	fields    string
}

// op labels the requests of a source.
func (k sourceKey) op() string {
	op := "source " + k.gvr.Resource
	if k.gvr.Group != "" {
		op += "." + k.gvr.Group
	}
	if k.namespace != "" {
		op += " ns=" + k.namespace
	}
	if k.selector != "" || k.fields != "" {
		op += " selected"
	}
	return op
}

// source lists and watches one resource collection and keeps its rows.
// Curated kinds decode full objects into hand-written rows; every other kind
// uses the server-side Table format. Rows are immutable once stored.
//
// A source never shows partial data: list results replace the row set only
// when the full list completes, and a failed or interrupted load never clears
// existing rows.
type source struct {
	cl      *cluster
	key     sourceKey
	kind    api.ResourceKind
	curated *curated
	// metricsCol is the index of the CPU column, followed by MEM, or -1 when
	// the source has no usage columns. It never changes; when discovery gains
	// or loses the metrics API, podMetricsChanged replaces the source.
	metricsCol int
	ctx        context.Context
	cancel     context.CancelFunc

	mu         sync.RWMutex
	rows       map[string]*api.Row
	columns    []api.Column
	synced     bool
	state      api.ViewState
	progress   api.Progress
	err        *api.Error
	staleSince *time.Time
	gen        uint64
	listeners  map[int]func()
	nextL      int
	refs       int
	stopTimer  *time.Timer
	// retired is set when another source replaced this one in cl.sources.
	// Views that still use it attach again on their next rebuild.
	retired bool
}

// newSource creates a source. cl.mu must be held. Pod sources of a cluster
// whose discovery lists PodMetrics get CPU and MEM columns.
func newSource(cl *cluster, key sourceKey, kind api.ResourceKind) *source {
	ctx, cancel := context.WithCancel(withOp(cl.ctx, key.op()))
	s := &source{
		cl: cl, key: key, kind: kind, ctx: ctx, cancel: cancel,
		curated:    curatedFor(key.gvr),
		metricsCol: -1,
		rows:       map[string]*api.Row{},
		state:      api.ViewLoading,
		listeners:  map[int]func(){},
	}
	if s.curated != nil {
		s.columns = s.curated.columnsFor(kind.Namespaced)
		if key.gvr == gvrPods {
			if _, ok := cl.podMetricsGVRLocked(); ok {
				s.columns, s.metricsCol = withPodMetricsColumns(s.columns)
			}
		}
	}
	return s
}

func (s *source) acquire() {
	s.mu.Lock()
	s.refs++
	if s.stopTimer != nil {
		s.stopTimer.Stop()
		s.stopTimer = nil
	}
	s.mu.Unlock()
}

func (s *source) stop() { s.cancel() }

func (s *source) isRetired() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retired
}

func (s *source) subscribe(fn func()) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextL
	s.nextL++
	s.listeners[id] = fn
	return id
}

func (s *source) unsubscribe(id int) {
	s.mu.Lock()
	delete(s.listeners, id)
	s.mu.Unlock()
}

// notify calls listeners. It must be called without s.mu held.
func (s *source) notify() {
	s.mu.RLock()
	fns := make([]func(), 0, len(s.listeners))
	for _, fn := range s.listeners {
		fns = append(fns, fn)
	}
	s.mu.RUnlock()
	for _, fn := range fns {
		fn()
	}
}

type sourceSnapshot struct {
	rows       []*api.Row
	columns    []api.Column
	synced     bool
	state      api.ViewState
	progress   api.Progress
	err        *api.Error
	staleSince *time.Time
	gen        uint64
}

func (s *source) snapshot(withRows bool) sourceSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := sourceSnapshot{
		columns: s.columns, synced: s.synced, state: s.state, progress: s.progress,
		err: s.err, staleSince: s.staleSince, gen: s.gen,
	}
	if withRows && s.synced {
		snap.rows = make([]*api.Row, 0, len(s.rows))
		for _, r := range s.rows {
			snap.rows = append(snap.rows, r)
		}
	}
	return snap
}

var errGone = errors.New("resource version too old")

// pollInterval is the relist interval for resources that do not support watch.
const pollInterval = 15 * time.Second

func (s *source) run() {
	attempt := 0
	rv := ""
	needList := true
	for s.ctx.Err() == nil {
		if needList {
			rows, cols, newRV, err := s.list()
			if s.ctx.Err() != nil {
				return
			}
			if err != nil {
				s.fail(err)
				if !s.sleep(s.cl.backoff(attempt)) {
					return
				}
				attempt++
				continue
			}
			s.replace(rows, cols)
			rv, needList, attempt = newRV, false, 0
		}
		if !slices.Contains(s.kind.Verbs, "watch") {
			// Some aggregated resources, such as metrics, support list only. Poll them.
			if !s.sleep(pollInterval) {
				return
			}
			needList = true
			continue
		}
		connected, err := s.watch(&rv)
		if s.ctx.Err() != nil {
			return
		}
		if connected {
			attempt = 0
		}
		if errors.Is(err, errGone) {
			needList = true
			continue
		}
		if err == nil {
			continue
		}
		s.fail(err)
		if !s.sleep(s.cl.backoff(attempt)) {
			return
		}
		attempt++
	}
}

func (s *source) sleep(d time.Duration) bool {
	select {
	case <-s.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *source) accept() string {
	if s.curated != nil {
		if s.cl.c.opts.DisableProtobuf {
			return "application/json"
		}
		return pbAccept
	}
	return "application/json;as=Table;v=v1;g=meta.k8s.io,application/json"
}

// tableQuery asks Table responses to carry each row's object metadata, which
// holds the UID, the creation time, and the owner references. Metadata is the
// server default; it is set explicitly because rows depend on it.
func (s *source) tableQuery(q url.Values) {
	if s.curated == nil {
		q.Set("includeObject", "Metadata")
	}
}

// list performs a paginated LIST and returns the complete row set.
func (s *source) list() (map[string]*api.Row, []api.Column, string, error) {
	path := resourcePath(s.key.gvr, s.key.namespace)
	rows := map[string]*api.Row{}
	var cols []api.Column
	cont := ""
	total := 0
	for page := 0; ; page++ {
		q := url.Values{"limit": {strconv.Itoa(s.cl.c.opts.PageSize)}}
		if cont != "" {
			q.Set("continue", cont)
		}
		if s.key.selector != "" {
			q.Set("labelSelector", s.key.selector)
		}
		if s.key.fields != "" {
			q.Set("fieldSelector", s.key.fields)
		}
		s.tableQuery(q)
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		resp, err := s.cl.do(ctx, http.MethodGet, path, q, s.accept(), nil)
		if err != nil {
			cancel()
			if httpCode(err) == http.StatusGone && cont != "" {
				// The continue token expired. Start the list again.
				rows, cont, total, page = map[string]*api.Row{}, "", 0, -1
				continue
			}
			return nil, nil, "", err
		}
		var meta metav1.ListMeta
		if s.curated != nil {
			meta, err = s.decodeObjectPage(resp.Body, isProtobuf(resp.Header.Get("Content-Type")), rows)
		} else {
			var pageCols []api.Column
			meta, pageCols, err = s.decodeTablePage(resp.Body, rows, cols == nil)
			if cols == nil {
				cols = pageCols
			}
		}
		resp.Body.Close()
		cancel()
		if err != nil {
			return nil, nil, "", err
		}
		if page == 0 && meta.RemainingItemCount != nil {
			total = len(rows) + int(*meta.RemainingItemCount)
		}
		if meta.Continue == "" {
			total = len(rows)
		}
		s.setProgress(api.Progress{Loaded: len(rows), Total: total})
		if meta.Continue == "" {
			if s.curated != nil {
				cols = s.columns
			}
			return rows, cols, meta.ResourceVersion, nil
		}
		cont = meta.Continue
	}
}

// decodeObjectPage decodes a page of full objects, in protobuf or JSON, and
// builds a row from each item as it arrives.
func (s *source) decodeObjectPage(body io.Reader, pb bool, rows map[string]*api.Row) (metav1.ListMeta, error) {
	rc := s.rowCtx()
	item := func(raw []byte) error {
		row, _, err := s.curated.build(rc, raw, pb)
		if err != nil {
			s.cl.c.log.Warn("row build failed", "gvr", s.key.gvr, "err", err)
			return nil
		}
		rows[row.Key] = row
		return nil
	}
	if pb {
		return decodePBList(body, item)
	}
	return decodeJSONList(body, nil, item)
}

type tableRow struct {
	Cells  []any           `json:"cells"`
	Object json.RawMessage `json:"object"`
}

type tablePage struct {
	Metadata          metav1.ListMeta                `json:"metadata"`
	ColumnDefinitions []metav1.TableColumnDefinition `json:"columnDefinitions"`
	Rows              []tableRow                     `json:"rows"`
}

// decodeTablePage decodes a Table page and builds a row from each row as it arrives.
func (s *source) decodeTablePage(body io.Reader, rows map[string]*api.Row, wantCols bool) (metav1.ListMeta, []api.Column, error) {
	var defs []metav1.TableColumnDefinition
	var cols []api.Column
	colsDone := false
	rc := s.rowCtx()
	setCols := func() {
		colsDone = true
		if wantCols || len(defs) > 0 {
			s.mu.Lock()
			s.columns = tableColumns(defs, s.kind.Namespaced)
			cols = s.columns
			s.mu.Unlock()
		}
	}
	meta, err := decodeJSONList(body, &defs, func(raw []byte) error {
		if !colsDone {
			setCols()
		}
		var tr tableRow
		if err := json.Unmarshal(raw, &tr); err != nil {
			return nil
		}
		row, _, err := tableRowToRow(rc, defs, tr)
		if err != nil {
			return nil
		}
		rows[row.Key] = row
		return nil
	})
	if err != nil {
		return meta, nil, err
	}
	if !colsDone {
		setCols()
	}
	return meta, cols, nil
}

func (s *source) rowCtx() *rowCtx {
	return &rowCtx{cl: s.cl, context: s.cl.name, gvr: s.key.gvr, namespaced: s.kind.Namespaced, metrics: s.metricsCol >= 0}
}

// watch streams changes from rv. It returns nil when the server ends the watch
// normally, errGone when rv is too old, and any other error on failure.
// connected reports whether the watch was established.
func (s *source) watch(rv *string) (connected bool, err error) {
	path := resourcePath(s.key.gvr, s.key.namespace)
	q := url.Values{
		"watch":               {"1"},
		"resourceVersion":     {*rv},
		"allowWatchBookmarks": {"true"},
		"timeoutSeconds":      {strconv.Itoa(300 + rand.IntN(300))},
	}
	if s.key.selector != "" {
		q.Set("labelSelector", s.key.selector)
	}
	if s.key.fields != "" {
		q.Set("fieldSelector", s.key.fields)
	}
	s.tableQuery(q)
	resp, err := s.cl.do(s.ctx, http.MethodGet, path, q, s.accept(), nil)
	if err != nil {
		if httpCode(err) == http.StatusGone {
			return false, errGone
		}
		return false, err
	}
	defer resp.Body.Close()
	s.markHealthy()
	dec := newWatchDecoder(resp.Body, resp.Header.Get("Content-Type"))
	rc := s.rowCtx()
	var tableDefs []metav1.TableColumnDefinition
	for {
		ev, err := dec.next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return true, err
		}
		switch ev.Type {
		case "ERROR":
			st := ev.status()
			if st.Code == http.StatusGone {
				return true, errGone
			}
			return true, &statusErr{code: int(st.Code), e: &api.Error{Kind: kindForCode(int(st.Code)), Message: st.Message}}
		case "BOOKMARK":
			if v := ev.rv(); v != "" {
				*rv = v
			}
			continue
		case "ADDED", "MODIFIED", "DELETED":
		default:
			continue
		}
		if s.curated != nil {
			row, v, err := s.curated.build(rc, ev.Object, ev.PB)
			if err != nil {
				continue
			}
			s.apply(ev.Type, row)
			if v != "" {
				*rv = v
			}
			continue
		}
		var tbl tablePage
		if err := json.Unmarshal(ev.Object, &tbl); err != nil {
			continue
		}
		if len(tbl.ColumnDefinitions) > 0 {
			tableDefs = tbl.ColumnDefinitions
		}
		defs := tableDefs
		if defs == nil {
			defs = s.tableDefsFromColumns()
		}
		for _, tr := range tbl.Rows {
			row, v, err := tableRowToRow(rc, defs, tr)
			if err != nil {
				continue
			}
			s.apply(ev.Type, row)
			if v != "" {
				*rv = v
			}
		}
	}
}

// tableDefsFromColumns rebuilds minimal column definitions for watch events
// that omit them. Only names and types matter for cell conversion.
func (s *source) tableDefsFromColumns() []metav1.TableColumnDefinition {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var defs []metav1.TableColumnDefinition
	for _, c := range s.columns {
		if c.Name == "Namespace" && s.kind.Namespaced {
			continue
		}
		if c.Name == "Age" {
			defs = append(defs, metav1.TableColumnDefinition{Name: "Age", Type: "date"})
			continue
		}
		t := "string"
		if c.Kind == api.CellNumber {
			t = "integer"
		}
		def := metav1.TableColumnDefinition{Name: c.Name, Type: t}
		if c.Wide {
			def.Priority = 1
		}
		defs = append(defs, def)
	}
	return defs
}

func extractRV(raw json.RawMessage) string {
	var obj struct {
		Kind     string `json:"kind"`
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Metadata.ResourceVersion
}

func (s *source) apply(typ string, row *api.Row) {
	s.mu.Lock()
	if typ == "DELETED" {
		delete(s.rows, row.Key)
	} else {
		s.rows[row.Key] = row
	}
	s.gen++
	s.mu.Unlock()
	s.notify()
}

func (s *source) replace(rows map[string]*api.Row, cols []api.Column) {
	s.mu.Lock()
	s.rows = rows
	if cols != nil {
		s.columns = cols
	}
	s.synced = true
	s.state = api.ViewSynced
	s.err = nil
	s.staleSince = nil
	s.progress = api.Progress{Loaded: len(rows), Total: len(rows)}
	s.gen++
	s.mu.Unlock()
	s.cl.setSourceHealth(s, nil)
	s.notify()
}

func (s *source) setProgress(p api.Progress) {
	s.mu.Lock()
	if s.synced {
		// Relists after a 410 keep showing the synced rows; progress is not shown.
		s.mu.Unlock()
		return
	}
	s.progress = p
	s.state = api.ViewLoading
	s.err = nil
	s.gen++
	s.mu.Unlock()
	s.notify()
}

func (s *source) markHealthy() {
	s.mu.Lock()
	changed := s.synced && s.state != api.ViewSynced
	if s.synced {
		s.state = api.ViewSynced
		s.err = nil
		s.staleSince = nil
	}
	if changed {
		s.gen++
	}
	s.mu.Unlock()
	if s.synced {
		s.cl.setSourceHealth(s, nil)
	}
	if changed {
		s.notify()
	}
}

func (s *source) fail(err error) {
	ae := classify(err)
	s.mu.Lock()
	switch {
	case !s.synced:
		s.state = api.ViewFailed
	case ae.Kind == api.ErrUnreachable || ae.Kind == api.ErrServer:
		s.state = api.ViewStale
		if s.staleSince == nil {
			now := time.Now()
			s.staleSince = &now
		}
	default:
		s.state = api.ViewFailed
	}
	s.err = ae
	s.gen++
	s.mu.Unlock()
	s.cl.c.log.Info("source failed", "context", s.cl.name, "gvr", s.key.gvr, "ns", s.key.namespace, "err", ae)
	s.cl.setSourceHealth(s, ae)
	if ae.Kind == api.ErrNotFound {
		go s.cl.refreshDiscovery()
	}
	s.notify()
}
