package core

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NovelAI/luns/core/api"
)

// view is the row set for one tab: sources, columns, sort, namespace filter, and search.
// Frontends read it by range. A view never returns rows before its sources completed
// their first full list.
type view struct {
	c    *Core
	id   api.ViewID
	ctx  context.Context
	stop context.CancelFunc
	// context is the view's context. It never changes, so it is read without v.mu; UpdateView
	// replaces v.spec under v.mu, and reading v.context unlocked raced with it.
	context string
	// rowsReady is true once the rows were rebuilt from sources that were all synced. Until then the
	// view reports Loading, so a frontend never sees Synced with rows that are not built yet.
	rowsReady bool

	mu         sync.Mutex
	spec       api.ViewSpec
	kind       api.ResourceKind
	sources    []*source
	subIDs     []int
	sorted     []*api.Row
	version    uint64
	lastStatus api.ViewStatus
	lastSent   string
	searchRe   *regexp.Regexp
	cluster    *cluster
	forbidden  *api.Error
	missing    *api.Error
	dirty      chan struct{}
	// metricsCl is the cluster whose pod metrics poller counts this view as an open Pods view.
	metricsCl *cluster
}

// OpenView opens a view and starts loading it. Status and change events follow.
func (c *Core) OpenView(spec api.ViewSpec) (api.ViewID, error) {
	cl, err := c.cluster(spec.Context)
	if err != nil {
		return "", err
	}
	if err := validateSearch(spec.Search); err != nil {
		return "", err
	}
	ctx, stop := context.WithCancel(c.ctx)
	v := &view{
		c: c, id: api.ViewID(c.newID("v")), ctx: ctx, stop: stop,
		spec: spec, context: spec.Context, cluster: cl, dirty: make(chan struct{}, 1),
	}
	v.compileSearch()
	c.mu.Lock()
	c.views[v.id] = v
	c.mu.Unlock()
	go v.run()
	return v.id, nil
}

// CloseView closes a view. Its sources stop after the grace period.
func (c *Core) CloseView(id api.ViewID) {
	c.mu.Lock()
	v := c.views[id]
	delete(c.views, id)
	c.mu.Unlock()
	if v != nil {
		v.close()
	}
}

// UpdateView changes a view's sort, search, namespace filter, or label and field selectors.
func (c *Core) UpdateView(id api.ViewID, spec api.ViewSpec) error {
	v := c.getView(id)
	if v == nil {
		return &api.Error{Kind: api.ErrNotFound, Message: "no such view"}
	}
	if err := validateSearch(spec.Search); err != nil {
		return err
	}
	v.mu.Lock()
	old := v.spec
	spec.Context, spec.GVR = old.Context, old.GVR
	v.spec = spec
	v.compileSearchLocked()
	resubscribe := spec.LabelSelector != old.LabelSelector || spec.FieldSelector != old.FieldSelector || spec.OwnerUID != old.OwnerUID ||
		((v.forbidden != nil || scopedSpec(spec) || scopedSpec(old)) && !slices.Equal(spec.Namespaces, old.Namespaces))
	v.mu.Unlock()
	if resubscribe {
		v.mu.Lock()
		v.forbidden = nil
		v.mu.Unlock()
		v.attachSources()
	}
	v.markDirty()
	return nil
}

// ViewStatus returns the current status of a view.
func (c *Core) ViewStatus(id api.ViewID) (api.ViewStatus, error) {
	v := c.getView(id)
	if v == nil {
		return api.ViewStatus{}, &api.Error{Kind: api.ErrNotFound, Message: "no such view"}
	}
	return v.status(), nil
}

// Window returns rows [offset, offset+limit) of a view.
func (c *Core) Window(id api.ViewID, offset, limit int) (api.Window, error) {
	v := c.getView(id)
	if v == nil {
		return api.Window{}, &api.Error{Kind: api.ErrNotFound, Message: "no such view"}
	}
	v.mu.Lock()
	total := len(v.sorted)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := min(offset+max(limit, 0), total)
	rows := make([]api.Row, 0, end-offset)
	cfg := c.cfg.get()
	for _, r := range v.sorted[offset:end] {
		row := *r
		row.Highlight = matchHighlight(cfg.Highlight, v.context, r.Ref.Namespace)
		rows = append(rows, row)
	}
	w := api.Window{ID: id, Version: v.version, Total: total, Offset: offset, Rows: rows}
	v.mu.Unlock()
	return w, nil
}

func (c *Core) getView(id api.ViewID) *view {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.views[id]
}

func validateSearch(s api.SearchSpec) error {
	if s.Regex && s.Query != "" {
		if _, err := regexp.Compile(s.Query); err != nil {
			return &api.Error{Kind: api.ErrInvalid, Message: "invalid regex: " + err.Error()}
		}
	}
	return nil
}

func (v *view) compileSearch() {
	v.mu.Lock()
	v.compileSearchLocked()
	v.mu.Unlock()
}

func (v *view) compileSearchLocked() {
	v.searchRe = nil
	s := v.spec.Search
	if s.Query == "" {
		return
	}
	pat := s.Query
	if !s.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	if !s.CaseSensitive {
		pat = "(?i)" + pat
	}
	v.searchRe, _ = regexp.Compile(pat)
}

func (v *view) close() {
	v.stop()
	v.detachSources()
	v.trackPodMetrics(nil)
}

// trackPodMetrics registers the view as an open Pods view of cl, moving the
// registration from a previous cluster object, or drops it when cl is nil. A
// closed view never registers. v.mu is held across the calls so that a close
// racing an attach cannot leave the registration behind.
func (v *view) trackPodMetrics(cl *cluster) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if cl != nil && v.ctx.Err() != nil {
		cl = nil
	}
	prev := v.metricsCl
	if prev == cl {
		return
	}
	v.metricsCl = cl
	if prev != nil {
		prev.podViewClosed(v)
	}
	if cl != nil {
		cl.podViewOpened(v)
	}
}

func (v *view) markDirty() {
	select {
	case v.dirty <- struct{}{}:
	default:
	}
}

// clusterStateChanged is called when a cluster's state or discovery data changes.
func (c *Core) clusterStateChanged(cl *cluster) {
	c.mu.Lock()
	views := make([]*view, 0)
	for _, v := range c.views {
		if v.context == cl.name {
			views = append(views, v)
		}
	}
	c.mu.Unlock()
	for _, v := range views {
		v.markDirty()
	}
}

func (v *view) clusterGone() {
	v.detachSources()
	v.markDirty()
}

func (v *view) configChanged() {
	// Highlight info is applied at read time; a version bump makes frontends re-read.
	v.mu.Lock()
	v.version++
	ev := api.ViewChanged{ID: v.id, Version: v.version, Total: len(v.sorted)}
	v.mu.Unlock()
	v.c.publish(api.Event{Type: api.EvViewChanged, ViewChanged: &ev})
	if v.forbiddenWithConfig() {
		v.attachSources()
	}
}

func (v *view) forbiddenWithConfig() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.forbidden != nil && len(v.c.accessibleNamespaces(v.context)) > 0
}

// run waits for discovery, attaches sources, and rebuilds rows on change,
// emitting at most one ViewChanged per coalesce interval.
func (v *view) run() {
	// A view of a connected cluster attaches and builds its rows before its first status,
	// so a reopened view reports Synced with rows instead of Connecting until the first tick.
	v.tryAttach()
	if v.hasSources() {
		v.rebuild()
	} else {
		v.publishStatus()
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var lastEmit time.Time
	pending := false
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-v.dirty:
			if !v.hasSources() {
				v.tryAttach()
			}
			wait := v.c.opts.ViewCoalesce - time.Since(lastEmit)
			if wait <= 0 {
				v.rebuild()
				lastEmit = time.Now()
				continue
			}
			if !pending {
				pending = true
				timer.Reset(wait)
			}
		case <-timer.C:
			pending = false
			v.rebuild()
			lastEmit = time.Now()
		case <-ticker.C:
			// Keeps status current, for example retry times and AuthWaiting.
			if !v.hasSources() {
				v.tryAttach()
			}
			v.publishStatus()
		}
	}
}

func (v *view) hasSources() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.sources) > 0
}

// tryAttach attaches sources once the cluster is connected and the kind is known.
func (v *view) tryAttach() {
	cl := v.c.existingCluster(v.context)
	if cl == nil {
		return
	}
	v.mu.Lock()
	v.cluster = cl
	gvr := v.spec.GVR
	v.mu.Unlock()
	cl.mu.Lock()
	ready := cl.base == api.ClusterReady && cl.resources != nil
	cl.mu.Unlock()
	if !ready {
		return
	}
	kind, ok := cl.resolve(gvr)
	if !ok {
		v.mu.Lock()
		v.missing = &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("resource %s not found in context %s", gvr, v.context)}
		v.mu.Unlock()
		v.publishStatus()
		return
	}
	v.mu.Lock()
	v.missing = nil
	v.kind = kind
	v.spec.GVR = kind.GVR
	v.mu.Unlock()
	v.attachSources()
}

// accessibleNamespaces returns the namespaces a view lists one by one when a
// cluster-wide list is forbidden: the configured accessibleNamespaces of the
// context, plus the namespace the kubeconfig context sets. A context without
// a namespace adds nothing, rather than "default", which a restricted user
// usually cannot list either.
func (c *Core) accessibleNamespaces(context string) []string {
	nss := slices.Clone(c.cfg.get().AccessibleNamespaces[context])
	if ns := c.kube.describe(context).Namespace; ns != "" && !slices.Contains(nss, ns) {
		nss = append(nss, ns)
	}
	return nss
}

// scopedSpec reports whether a view lists a few objects in the namespaces it
// names, as the related lists of an overview do: it filters on namespaces and
// on a selector or an owner. Such a view lists those namespaces only, unless
// a synced cluster-wide source for the same selectors exists already.
func scopedSpec(spec api.ViewSpec) bool {
	return len(spec.Namespaces) > 0 && (spec.OwnerUID != "" || spec.LabelSelector != "" || spec.FieldSelector != "")
}

// attachSources picks sources for the view. It starts with a cluster-wide
// source; when that is forbidden, it uses per-namespace sources from the
// config's accessibleNamespaces or from the view's namespace filter. A scoped
// view (see scopedSpec) uses per-namespace sources from the start, so that the
// ReplicaSets of one Deployment do not wait on a list of every ReplicaSet in
// the cluster.
func (v *view) attachSources() {
	v.mu.Lock()
	cl := v.cluster
	kind := v.kind
	spec := v.spec
	forbidden := v.forbidden
	v.mu.Unlock()
	if cl == nil || kind.GVR.Resource == "" {
		return
	}
	v.detachSources()
	var keys []sourceKey
	wide := sourceKey{gvr: kind.GVR, selector: spec.LabelSelector, fields: spec.FieldSelector}
	switch {
	case kind.Namespaced && forbidden == nil && scopedSpec(spec) && !cl.syncedSource(wide):
		for _, n := range spec.Namespaces {
			keys = append(keys, sourceKey{gvr: kind.GVR, namespace: n, selector: spec.LabelSelector, fields: spec.FieldSelector})
		}
	case !kind.Namespaced || forbidden == nil:
		keys = []sourceKey{wide}
	default:
		nss := v.c.accessibleNamespaces(spec.Context)
		if len(spec.Namespaces) > 0 {
			if len(nss) > 0 {
				var both []string
				for _, n := range spec.Namespaces {
					if slices.Contains(nss, n) {
						both = append(both, n)
					}
				}
				nss = both
			} else {
				nss = spec.Namespaces
			}
		}
		if len(nss) == 0 {
			v.publishStatus()
			return
		}
		for _, n := range nss {
			keys = append(keys, sourceKey{gvr: kind.GVR, namespace: n, selector: spec.LabelSelector, fields: spec.FieldSelector})
		}
	}
	srcs := make([]*source, 0, len(keys))
	ids := make([]int, 0, len(keys))
	for _, k := range keys {
		s := cl.acquireSource(k, kind)
		ids = append(ids, s.subscribe(v.onSourceChange))
		srcs = append(srcs, s)
	}
	v.mu.Lock()
	v.sources, v.subIDs = srcs, ids
	v.rowsReady = false
	v.mu.Unlock()
	if kind.GVR == gvrPods {
		v.trackPodMetrics(cl)
	}
	v.markDirty()
}

func (v *view) detachSources() {
	v.mu.Lock()
	srcs, ids, cl := v.sources, v.subIDs, v.cluster
	v.sources, v.subIDs = nil, nil
	v.mu.Unlock()
	for i, s := range srcs {
		s.unsubscribe(ids[i])
		if cl != nil {
			cl.releaseSource(s)
		}
	}
}

func (v *view) onSourceChange() { v.markDirty() }

// rebuild recomputes the sorted, filtered rows and publishes changes.
func (v *view) rebuild() {
	v.mu.Lock()
	srcs := slices.Clone(v.sources)
	v.mu.Unlock()
	// A retired source was replaced, for example when discovery gained or
	// lost the metrics API; attaching again picks up its replacement.
	if slices.ContainsFunc(srcs, (*source).isRetired) {
		v.attachSources()
		return
	}

	snaps := make([]sourceSnapshot, len(srcs))
	allSynced := len(srcs) > 0
	for i, s := range srcs {
		snaps[i] = s.snapshot(true)
		if !snaps[i].synced {
			allSynced = false
		}
	}
	// A cluster-wide source that is forbidden switches the view to per-namespace sources.
	if len(srcs) == 1 && srcs[0].key.namespace == "" && !snaps[0].synced && snaps[0].err != nil && snaps[0].err.Kind == api.ErrForbidden {
		v.mu.Lock()
		v.forbidden = snaps[0].err
		ns := len(v.spec.Namespaces) > 0 || len(v.c.accessibleNamespaces(v.context)) > 0
		namespaced := v.kind.Namespaced
		v.mu.Unlock()
		if ns && namespaced {
			v.attachSources()
			return
		}
	}

	var rows []*api.Row
	if allSynced {
		v.mu.Lock()
		spec := v.spec
		re := v.searchRe
		v.mu.Unlock()
		var cols []api.Column
		for _, sn := range snaps {
			if cols == nil {
				cols = sn.columns
			}
		}
		seen := map[string]bool{}
		for _, sn := range snaps {
			for _, r := range sn.rows {
				if seen[r.Key] {
					continue
				}
				seen[r.Key] = true
				if len(spec.Namespaces) > 0 && r.Ref.Namespace != "" && !slices.Contains(spec.Namespaces, r.Ref.Namespace) {
					continue
				}
				if spec.OwnerUID != "" && !slices.Contains(r.OwnerUIDs, spec.OwnerUID) {
					continue
				}
				if re != nil && rowMatches(r, cols, re) == spec.Search.Inverse {
					continue
				}
				if spec.Faults && !rowFaulty(r) {
					continue
				}
				rows = append(rows, r)
			}
		}
		sortRows(rows, cols, effectiveSort(spec.GVR, spec.Sort))
	}

	v.mu.Lock()
	changed := !sameRows(v.sorted, rows)
	if changed {
		v.sorted = rows
		v.version++
	}
	v.rowsReady = allSynced
	ev := api.ViewChanged{ID: v.id, Version: v.version, Total: len(v.sorted)}
	v.mu.Unlock()
	// Status goes first, so a frontend sees Synced before the first rows.
	v.publishStatus()
	if changed {
		v.c.publish(api.Event{Type: api.EvViewChanged, ViewChanged: &ev})
	}
}

func sameRows(a, b []*api.Row) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func rowMatches(r *api.Row, cols []api.Column, re *regexp.Regexp) bool {
	for i, c := range r.Cells {
		if i < len(cols) && cols[i].Wide {
			continue
		}
		switch c.Kind {
		case api.CellAge:
			continue
		case api.CellContainers:
			for _, cs := range c.Containers {
				if re.MatchString(cs.Name) {
					return true
				}
			}
			continue
		}
		if re.MatchString(c.Text) {
			return true
		}
	}
	return false
}

// rowFaulty reports whether a row has a cell or container state in the warn or error class.
func rowFaulty(r *api.Row) bool {
	bad := func(c api.StatusClass) bool { return c == api.StatusWarn || c == api.StatusError }
	for _, c := range r.Cells {
		if bad(c.Class) {
			return true
		}
		for _, cs := range c.Containers {
			if bad(cs.Class) {
				return true
			}
		}
	}
	return false
}

// effectiveSort returns the sort a view applies. An empty column selects the
// kind's default: core Events by Last Seen, every other kind by Age, both
// newest first, which Age cells give in ascending order.
func effectiveSort(gvr api.GVR, s api.SortSpec) api.SortSpec {
	if s.Column != "" {
		s.Default = false
		return s
	}
	if gvr.Group == "" && gvr.Resource == "events" {
		return api.SortSpec{Column: "Last Seen", Default: true}
	}
	return api.SortSpec{Column: "Age", Default: true}
}

func sortRows(rows []*api.Row, cols []api.Column, s api.SortSpec) {
	col := 0
	name := s.Column
	if name == "" {
		name = "Name"
	}
	for i, c := range cols {
		if c.Name == name {
			col = i
			break
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		c := compareCells(cell(rows[i], col), cell(rows[j], col))
		if c == 0 && s.Default {
			// Default sorts break ties by name in natural order, then by namespace.
			if c = naturalCompare(rows[i].Ref.Name, rows[j].Ref.Name); c == 0 {
				c = strings.Compare(rows[i].Ref.Namespace, rows[j].Ref.Namespace)
			}
		}
		if c == 0 {
			c = strings.Compare(rows[i].Ref.Namespace+"/"+rows[i].Ref.Name, rows[j].Ref.Namespace+"/"+rows[j].Ref.Name)
		}
		if s.Desc {
			return c > 0
		}
		return c < 0
	})
}

func cell(r *api.Row, i int) api.Cell {
	if i < len(r.Cells) {
		return r.Cells[i]
	}
	return api.Cell{}
}

// compareCells orders cells by kind. Age sorts youngest first in ascending order.
func compareCells(a, b api.Cell) int {
	switch a.Kind {
	case api.CellNumber, api.CellContainers, api.CellQuantity:
		switch {
		case a.Number < b.Number:
			return -1
		case a.Number > b.Number:
			return 1
		}
		return 0
	case api.CellAge:
		switch {
		case a.Time == nil && b.Time == nil:
			return 0
		case a.Time == nil:
			return 1
		case b.Time == nil:
			return -1
		}
		return b.Time.Compare(*a.Time)
	}
	return naturalCompare(a.Text, b.Text)
}

// naturalCompare compares strings with embedded numbers in numeric order.
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		ca, cb := a[0], b[0]
		if isDigit(ca) && isDigit(cb) {
			ia, ib := 0, 0
			for ia < len(a) && isDigit(a[ia]) {
				ia++
			}
			for ib < len(b) && isDigit(b[ib]) {
				ib++
			}
			na, nb := strings.TrimLeft(a[:ia], "0"), strings.TrimLeft(b[:ib], "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			a, b = a[ia:], b[ib:]
			continue
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		a, b = a[1:], b[1:]
	}
	return len(a) - len(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// status computes the view state from its cluster and sources.
func (v *view) status() api.ViewStatus {
	v.mu.Lock()
	// The number is taken with the sources it describes, so a later number never describes older state.
	seq := v.c.nextSeq()
	srcs := slices.Clone(v.sources)
	rowsReady := v.rowsReady
	cl := v.cluster
	forbidden := v.forbidden
	missing := v.missing
	id := v.id
	v.mu.Unlock()
	v.mu.Lock()
	sortSpec := effectiveSort(v.spec.GVR, v.spec.Sort)
	v.mu.Unlock()
	st := api.ViewStatus{ID: id, Seq: seq, State: api.ViewConnecting, Sort: sortSpec}
	if cl == nil || v.c.existingCluster(v.context) != cl {
		st.State = api.ViewFailed
		st.Error = &api.Error{Kind: api.ErrUnreachable, Message: "context " + v.context + " is disconnected"}
		return st
	}
	if len(srcs) == 0 {
		if missing != nil {
			forbidden = missing
		}
		if forbidden != nil {
			st.State = api.ViewFailed
			st.Error = forbidden
			return st
		}
		cst, cerr := cl.state()
		switch cst {
		case api.ClusterAuthWaiting:
			st.State = api.ViewAuthWaiting
		case api.ClusterFailed:
			st.State = api.ViewFailed
			st.Error = cerr
		}
		return st
	}
	var progress api.Progress
	allSynced := true
	totalKnown := true
	var failErr, staleErr *api.Error
	var staleSince *time.Time
	for _, s := range srcs {
		sn := s.snapshot(false)
		if st.Columns == nil {
			st.Columns = sn.columns
		}
		progress.Loaded += sn.progress.Loaded
		if sn.progress.Total == 0 && !sn.synced {
			totalKnown = false
		}
		progress.Total += sn.progress.Total
		if !sn.synced {
			allSynced = false
		}
		switch sn.state {
		case api.ViewFailed:
			failErr = sn.err
		case api.ViewStale:
			staleErr = sn.err
			if staleSince == nil || (sn.staleSince != nil && sn.staleSince.Before(*staleSince)) {
				staleSince = sn.staleSince
			}
		}
	}
	if !totalKnown {
		progress.Total = 0
	}
	st.Progress = progress
	switch {
	case !allSynced && failErr != nil:
		st.State, st.Error = api.ViewFailed, failErr
	case !allSynced || !rowsReady:
		st.State = api.ViewLoading
		if cst, _ := cl.state(); cst == api.ClusterAuthWaiting {
			st.State = api.ViewAuthWaiting
		}
	case failErr != nil:
		st.State, st.Error = api.ViewFailed, failErr
	case staleErr != nil:
		st.State, st.Error, st.StaleSince = api.ViewStale, staleErr, staleSince
	default:
		st.State = api.ViewSynced
	}
	return st
}

func (v *view) publishStatus() {
	st := v.status()
	key := fmt.Sprintf("%s|%d|%d|%v|%v|%d|%v", st.State, st.Progress.Loaded, st.Progress.Total, st.Error, st.StaleSince, len(st.Columns), st.Sort)
	v.mu.Lock()
	same := key == v.lastSent
	v.lastSent = key
	v.lastStatus = st
	v.mu.Unlock()
	if same {
		return
	}
	v.c.publish(api.Event{Type: api.EvViewStatus, ViewStatus: &st})
}
