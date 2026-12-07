package core

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/NovelAI/luns/core/api"
)

// podUsage is the CPU and memory usage of one pod, summed over its containers.
type podUsage struct {
	cpuMilli int64
	memBytes int64
}

// podKey identifies a pod by namespace and name. PodMetrics carry the pod's
// name, not its UID.
type podKey struct{ namespace, name string }

// podMetricsPoller lists PodMetrics for one cluster while any Pods view of the
// cluster is open, and feeds the CPU and MEM cells of its pod sources.
type podMetricsPoller struct {
	views  map[*view]struct{}
	cancel context.CancelFunc
	// gen numbers poller runs, so a stopped run that finishes a poll late does not store it.
	gen int
	// usage is replaced as a whole on each poll and never modified, so readers may keep it.
	usage map[podKey]podUsage
	polls int
	// kick asks a running poller to check its scope at once, after a Pods view opened.
	kick chan struct{}
}

// podMetricsGVRLocked returns the PodMetrics resource when discovery lists it. cl.mu must be held.
func (cl *cluster) podMetricsGVRLocked() (api.GVR, bool) {
	for _, r := range cl.resources {
		if r.GVR.Group == gvrPodMetrics.Group && r.GVR.Resource == gvrPodMetrics.Resource {
			return r.GVR, true
		}
	}
	return api.GVR{}, false
}

func (cl *cluster) podMetricsGVR() (api.GVR, bool) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cl.podMetricsGVRLocked()
}

// podUsageFor returns the last sampled usage of a pod.
func (cl *cluster) podUsageFor(ns, name string) (podUsage, bool) {
	cl.metricsMu.Lock()
	u, ok := cl.metrics.usage[podKey{ns, name}]
	cl.metricsMu.Unlock()
	return u, ok
}

// podViewOpened registers an open Pods view and starts the poller with the
// first one, when the cluster serves the metrics API. Views register on a
// cluster without it as well, so that the poller can start when discovery
// gains the API.
func (cl *cluster) podViewOpened(v *view) {
	_, ok := cl.podMetricsGVR()
	cl.metricsMu.Lock()
	defer cl.metricsMu.Unlock()
	p := &cl.metrics
	if p.views == nil {
		p.views = map[*view]struct{}{}
	}
	p.views[v] = struct{}{}
	if ok {
		cl.startPollerLocked()
		// A running poller may not cover the new view's namespaces yet.
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
}

// startPollerLocked starts the poller unless it runs. cl.metricsMu must be held.
func (cl *cluster) startPollerLocked() {
	p := &cl.metrics
	if p.cancel == nil {
		ctx, cancel := context.WithCancel(withOp(cl.ctx, "pod metrics"))
		p.cancel = cancel
		p.gen++
		p.kick = make(chan struct{}, 1)
		go cl.pollPodMetrics(ctx, p.gen, p.kick)
	}
}

// stopPollerLocked stops the poller and drops its samples. cl.metricsMu must be held.
func (cl *cluster) stopPollerLocked() {
	p := &cl.metrics
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
		p.usage = nil
	}
}

// podMetricsChanged runs when discovery gains or loses the PodMetrics
// resource. It starts or stops the poller, and replaces every pod source
// whose columns no longer match with a new source that has the right
// columns. The new source starts with the old rows, converted, so views keep
// their rows while it lists; the views move to it on their next rebuild,
// because the old source is retired and notifies them.
func (cl *cluster) podMetricsChanged(available bool) {
	cl.c.log.Info("pod metrics API changed", "context", cl.name, "available", available)
	cl.metricsMu.Lock()
	if available && len(cl.metrics.views) > 0 {
		cl.startPollerLocked()
	} else if !available {
		cl.stopPollerLocked()
	}
	cl.metricsMu.Unlock()

	var retired []*source
	cl.mu.Lock()
	for k, s := range cl.sources {
		if k.gvr != gvrPods || (s.metricsCol >= 0) == available {
			continue
		}
		s.mu.Lock()
		s.retired = true
		refs := s.refs
		s.mu.Unlock()
		retired = append(retired, s)
		if refs <= 0 {
			// No view uses it; it was waiting out the grace period.
			delete(cl.sources, k)
			continue
		}
		ns := newSource(cl, k, s.kind)
		ns.seed(s)
		cl.sources[k] = ns
		go ns.run()
	}
	cl.mu.Unlock()
	for _, s := range retired {
		s.notify()
	}
}

// seed copies the rows and state of a synced source that n replaces,
// adding or removing the CPU and MEM cells. n lists again from scratch and
// replaces the rows once that list completes. old is read before n is
// locked, so the two locks are never held together.
func (n *source) seed(old *source) {
	old.mu.RLock()
	synced, state, oldCol := old.synced, old.state, old.metricsCol
	rows := make([]*api.Row, 0, len(old.rows))
	for _, r := range old.rows {
		rows = append(rows, r)
	}
	old.mu.RUnlock()
	if !synced {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, r := range rows {
		nr := *r
		switch {
		case oldCol >= 0 && n.metricsCol < 0 && oldCol+2 <= len(r.Cells):
			nr.Cells = slices.Delete(slices.Clone(r.Cells), oldCol, oldCol+2)
		case oldCol < 0 && n.metricsCol >= 0 && n.metricsCol <= len(r.Cells):
			cpu, mem := usageCells(n.cl.podUsageFor(r.Ref.Namespace, r.Ref.Name))
			nr.Cells = slices.Insert(slices.Clone(r.Cells), n.metricsCol, cpu, mem)
		}
		n.rows[nr.Key] = &nr
	}
	n.synced, n.state = true, state
	n.progress = api.Progress{Loaded: len(n.rows), Total: len(n.rows)}
	n.gen++
}

// podViewClosed drops a Pods view and stops the poller with the last one. The
// rows of sources that outlive the view keep their last values.
func (cl *cluster) podViewClosed(v *view) {
	cl.metricsMu.Lock()
	defer cl.metricsMu.Unlock()
	p := &cl.metrics
	delete(p.views, v)
	if len(p.views) == 0 {
		cl.stopPollerLocked()
	}
}

// podMetricsPolls reports whether the poller runs and how many polls it started.
func (cl *cluster) podMetricsPolls() (bool, int) {
	cl.metricsMu.Lock()
	defer cl.metricsMu.Unlock()
	return cl.metrics.cancel != nil, cl.metrics.polls
}

// pollPodMetrics polls at once, then every PodMetricsInterval, and when a
// Pods view opens whose namespaces the last poll did not cover.
func (cl *cluster) pollPodMetrics(ctx context.Context, gen int, kick chan struct{}) {
	cl.c.log.Info("pod metrics poller started", "context", cl.name)
	defer cl.c.log.Info("pod metrics poller stopped", "context", cl.name)
	// forbidden is set once a cluster-wide list returns 403; later polls list per namespace.
	forbidden := false
	last := cl.pollPodMetricsOnce(ctx, gen, &forbidden)
	timer := time.NewTimer(cl.c.opts.PodMetricsInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			if last.covers(cl.podMetricsScope()) {
				continue
			}
		case <-timer.C:
		}
		last = cl.pollPodMetricsOnce(ctx, gen, &forbidden)
		timer.Reset(cl.c.opts.PodMetricsInterval)
	}
}

// metricsScope is what a poll lists: every namespace, or the namespaces named.
type metricsScope struct {
	clusterWide bool
	namespaces  []string
}

// covers reports whether a poll of s lists every namespace that o lists.
func (s metricsScope) covers(o metricsScope) bool {
	if s.clusterWide {
		return true
	}
	if o.clusterWide {
		return false
	}
	for _, ns := range o.namespaces {
		if !slices.Contains(s.namespaces, ns) {
			return false
		}
	}
	return true
}

// podMetricsScope returns the namespaces the open Pods views show: every
// namespace when a view spans them all, else the namespaces the views filter
// on or list one by one, such as the related pods of a workload.
func (cl *cluster) podMetricsScope() metricsScope {
	cl.metricsMu.Lock()
	views := make([]*view, 0, len(cl.metrics.views))
	for v := range cl.metrics.views {
		views = append(views, v)
	}
	cl.metricsMu.Unlock()
	set := map[string]bool{}
	for _, v := range views {
		v.mu.Lock()
		scoped := len(v.spec.Namespaces) > 0
		for _, ns := range v.spec.Namespaces {
			set[ns] = true
		}
		if !scoped && len(v.sources) > 0 {
			scoped = true
			for _, s := range v.sources {
				scoped = scoped && s.key.namespace != ""
				set[s.key.namespace] = true
			}
		}
		v.mu.Unlock()
		if !scoped {
			return metricsScope{clusterWide: true}
		}
	}
	delete(set, "")
	return metricsScope{namespaces: slices.Sorted(maps.Keys(set))}
}

// pollPodMetricsOnce lists PodMetrics for the scope of the open Pods views
// and updates the pod sources. A cluster-wide scope lists cluster-wide, or
// per namespace when that is forbidden. A failed list keeps the last values.
// It returns the scope it listed.
func (cl *cluster) pollPodMetricsOnce(ctx context.Context, gen int, forbidden *bool) metricsScope {
	scope := cl.podMetricsScope()
	gvr, ok := cl.podMetricsGVR()
	if !ok {
		return scope
	}
	cl.metricsMu.Lock()
	if cl.metrics.gen != gen {
		cl.metricsMu.Unlock()
		return scope
	}
	cl.metrics.polls++
	prev := cl.metrics.usage
	cl.metricsMu.Unlock()

	began := time.Now()
	var next map[podKey]podUsage
	switch {
	case !scope.clusterWide:
		next = cl.listPodMetricsIn(ctx, gvr, scope.namespaces, prev)
	case !*forbidden:
		m, err := cl.listPodMetrics(ctx, gvr, "")
		switch {
		case err == nil:
			next = m
		case httpCode(err) == http.StatusForbidden:
			*forbidden = true
		case httpCode(err) == http.StatusNotFound:
			// The metrics API went away; discovery drops it and the columns go.
			cl.c.log.Info("pod metrics API not found", "context", cl.name)
			go cl.refreshDiscovery()
			return scope
		default:
			if ctx.Err() == nil {
				cl.c.log.Info("pod metrics poll failed", "context", cl.name, "err", classify(err))
			}
			return scope
		}
	}
	if scope.clusterWide && *forbidden {
		next = cl.listPodMetricsIn(ctx, gvr, cl.podMetricsNamespaces(), prev)
	}
	where := "cluster"
	if !scope.clusterWide {
		where = strings.Join(scope.namespaces, ",")
	} else if *forbidden {
		where = "cluster, per namespace"
	}
	cl.c.log.Debug("pod metrics polled", "context", cl.name, "scope", where, "pods", len(next), "took", time.Since(began).Round(time.Millisecond))
	cl.metricsMu.Lock()
	if cl.metrics.gen != gen || ctx.Err() != nil {
		cl.metricsMu.Unlock()
		return scope
	}
	cl.metrics.usage = next
	cl.metricsMu.Unlock()

	cl.mu.Lock()
	var srcs []*source
	for _, s := range cl.sources {
		if s.metricsCol >= 0 {
			srcs = append(srcs, s)
		}
	}
	cl.mu.Unlock()
	for _, s := range srcs {
		s.applyUsage(next)
	}
	return scope
}

// listPodMetricsIn lists PodMetrics in each namespace, 8 at a time. A
// namespace whose list fails keeps its values from prev.
func (cl *cluster) listPodMetricsIn(ctx context.Context, gvr api.GVR, namespaces []string, prev map[podKey]podUsage) map[podKey]podUsage {
	lists := make([]map[podKey]podUsage, len(namespaces))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, ns := range namespaces {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			m, err := cl.listPodMetrics(ctx, gvr, ns)
			if err != nil {
				if ctx.Err() == nil {
					cl.c.log.Info("pod metrics poll failed", "context", cl.name, "namespace", ns, "err", classify(err))
				}
				m = map[podKey]podUsage{}
				for k, u := range prev {
					if k.namespace == ns {
						m[k] = u
					}
				}
			}
			lists[i] = m
		})
	}
	wg.Wait()
	next := map[podKey]podUsage{}
	for _, m := range lists {
		maps.Copy(next, m)
	}
	return next
}

// podMetricsNamespaces returns the namespaces to list one by one when a
// cluster-wide list is forbidden: the accessible namespaces of the context and
// the namespaces the open Pods views list or filter on.
func (cl *cluster) podMetricsNamespaces() []string {
	cl.metricsMu.Lock()
	views := make([]*view, 0, len(cl.metrics.views))
	for v := range cl.metrics.views {
		views = append(views, v)
	}
	cl.metricsMu.Unlock()
	set := map[string]bool{}
	for _, ns := range cl.c.accessibleNamespaces(cl.name) {
		set[ns] = true
	}
	for _, v := range views {
		v.mu.Lock()
		for _, s := range v.sources {
			if s.key.namespace != "" {
				set[s.key.namespace] = true
			}
		}
		for _, ns := range v.spec.Namespaces {
			set[ns] = true
		}
		v.mu.Unlock()
	}
	out := make([]string, 0, len(set))
	for ns := range set {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

func (cl *cluster) listPodMetrics(ctx context.Context, gvr api.GVR, ns string) (map[podKey]podUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Containers []struct {
				Usage corev1.ResourceList `json:"usage"`
			} `json:"containers"`
		} `json:"items"`
	}
	if err := cl.getJSON(ctx, resourcePath(gvr, ns), nil, &list); err != nil {
		return nil, err
	}
	out := make(map[podKey]podUsage, len(list.Items))
	for _, it := range list.Items {
		var u podUsage
		for _, ct := range it.Containers {
			if q, ok := ct.Usage[corev1.ResourceCPU]; ok {
				u.cpuMilli += q.MilliValue()
			}
			if q, ok := ct.Usage[corev1.ResourceMemory]; ok {
				u.memBytes += q.Value()
			}
		}
		out[podKey{it.Metadata.Namespace, it.Metadata.Name}] = u
	}
	return out, nil
}

// withPodMetricsColumns inserts CPU and MEM after Restarts, where k9s shows
// them. It returns the columns and the index of CPU.
func withPodMetricsColumns(cols []api.Column) ([]api.Column, int) {
	i := slices.IndexFunc(cols, func(c api.Column) bool { return c.Name == "Restarts" }) + 1
	return slices.Insert(slices.Clone(cols), i,
		api.Column{Name: "CPU", Kind: api.CellQuantity, Width: 7},
		api.Column{Name: "MEM", Kind: api.CellQuantity, Width: 8},
	), i
}

// usageCells returns the CPU and MEM cells of a pod. A pod without a sample
// gets empty cells that sort below zero usage.
func usageCells(u podUsage, ok bool) (api.Cell, api.Cell) {
	if !ok {
		empty := api.Cell{Kind: api.CellQuantity, Number: -1}
		return empty, empty
	}
	return api.Cell{Kind: api.CellQuantity, Number: u.cpuMilli, Text: formatCPU(u.cpuMilli)},
		api.Cell{Kind: api.CellQuantity, Number: u.memBytes, Text: formatMemory(u.memBytes)}
}

// applyUsage replaces the rows whose CPU or MEM cells changed. Rows are
// immutable once stored, so a changed row is copied.
func (s *source) applyUsage(m map[podKey]podUsage) {
	i := s.metricsCol
	changed := false
	s.mu.Lock()
	for k, r := range s.rows {
		if i+1 >= len(r.Cells) {
			continue
		}
		u, ok := m[podKey{r.Ref.Namespace, r.Ref.Name}]
		cpu, mem := usageCells(u, ok)
		if sameQuantity(r.Cells[i], cpu) && sameQuantity(r.Cells[i+1], mem) {
			continue
		}
		nr := *r
		nr.Cells = slices.Clone(r.Cells)
		nr.Cells[i], nr.Cells[i+1] = cpu, mem
		s.rows[k] = &nr
		changed = true
	}
	if changed {
		s.gen++
	}
	s.mu.Unlock()
	if changed {
		s.notify()
	}
}

func sameQuantity(a, b api.Cell) bool { return a.Number == b.Number && a.Text == b.Text }

// formatCPU shows millicores below one core and cores with one decimal above.
func formatCPU(milli int64) string {
	if milli < 1000 {
		return strconv.FormatInt(milli, 10) + "m"
	}
	return strconv.FormatFloat(math.Round(float64(milli)/100)/10, 'f', -1, 64)
}

// formatMemory shows bytes in binary units, with one decimal below 10.
func formatMemory(b int64) string {
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi"}
	if b < 1024 {
		return strconv.FormatInt(b, 10)
	}
	v := float64(b)
	unit := ""
	for _, u := range units {
		if v < 1024 {
			break
		}
		v /= 1024
		unit = u
	}
	if v < 10 {
		return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) + unit
	}
	return fmt.Sprintf("%.0f%s", v, unit)
}

// podMetricsPolls reports whether the pod metrics poller of a context runs and
// how many polls it started. Tests use it to check that polling stops.
func (c *Core) podMetricsPolls(context string) (bool, int) {
	cl := c.existingCluster(context)
	if cl == nil {
		return false, 0
	}
	return cl.podMetricsPolls()
}
