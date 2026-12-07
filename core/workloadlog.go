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
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

// A workload log merges the logs of the pods a workload selects, the way
// stern does. The pods are those matching the workload's label selector in
// its namespace; for StatefulSets, DaemonSets, and ReplicaSets they must also
// be controlled by the workload, as the related pods of the overview are.
//
// core lists and watches those pods itself rather than through a view,
// because it needs each pod's containers, phase, and UID, which view rows do
// not carry. Each container of each followed pod is one logSource, and every
// spill line stores its source index after the timestamp.
//
// Every pod is followed, however many the workload has. The pod list is
// reported as soon as it is listed, and every container's followed stream
// starts at once with no history, so new lines show within about a second.
// The recent lines of each container load in the background (loadHistory)
// and merge in by timestamp as prepends. LoadFullLog requests at most 8
// container logs at a time. A pod that joins after the stream opened streams
// its whole log.
//
// While the log follows, the pod watch keeps a trimmed copy of each pod, so
// a container that waits or restarts is checked against that copy instead of
// a GET per container and retry.
type workloadLog struct {
	namespace string
	name      string
	selector  string
	// ownerUID filters pods by their controller for StatefulSets, DaemonSets, and ReplicaSets.
	ownerUID string
	pods     map[string]*logPod // by UID, gone pods included
	// shorts maps short names to pod names, so that two pods never share a short name.
	shorts map[string]string
}

// logPod is one pod of a workload log.
type logPod struct {
	uid        string
	name       string
	short      string
	created    time.Time
	running    bool
	deleting   bool
	containers []string
	followed   bool
	gone       bool
	goneAt     time.Time
	srcs       []*logSource
	err        *api.Error
	cancel     context.CancelFunc
	// obj is the pod as the last list or watch event had it, trimmed to the
	// fields containerWait reads.
	obj *corev1.Pod
}

// goneGrace is how long the sources of a deleted pod may still read before
// they are cancelled. The kubelet closes a log stream when the container
// stops, which happens before the pod object is deleted.
const goneGrace = 2 * time.Second

func newWorkloadLog() *workloadLog {
	return &workloadLog{pods: map[string]*logPod{}, shorts: map[string]string{}}
}

// isWorkloadGVR reports whether OpenLog treats a ref as a workload.
func isWorkloadGVR(g api.GVR) bool {
	switch g.Resource {
	case "deployments", "statefulsets", "daemonsets", "replicasets":
		return g.Group == "apps"
	case "jobs":
		return g.Group == "batch"
	}
	return false
}

func normalizeSourceFilter(f *api.LogSourceFilter) *api.LogSourceFilter {
	if f == nil || (len(f.Pods) == 0 && len(f.Containers) == 0) {
		return nil
	}
	return &api.LogSourceFilter{Pods: slices.Clone(f.Pods), Containers: slices.Clone(f.Containers)}
}

// SetLogSources sets the source filter of a workload log. An empty filter
// removes it. It applies to FilterLog and SearchLog from the next call;
// LogLines still returns every line.
func (c *Core) SetLogSources(id api.LogID, f api.LogSourceFilter) error {
	l, err := c.getLog(id)
	if err != nil {
		return err
	}
	if l.workload == nil {
		return &api.Error{Kind: api.ErrInvalid, Message: "only workload logs have a source filter"}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.srcFilter = normalizeSourceFilter(&f)
	l.filters = nil
	l.dirty = true
	return nil
}

// resolveWorkload reads the workload behind ref and fills in the namespace,
// the selector, and the owner filter of w.
func (c *Core) resolveWorkload(ctx context.Context, ref api.ObjectRef, w *workloadLog) error {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if !selectorKinds[ref.GVR] {
		return &api.Error{Kind: api.ErrInvalid, Message: "logs are available for pods, Deployments, StatefulSets, DaemonSets, ReplicaSets, and Jobs, not " + ref.GVR.String()}
	}
	raw, err := cl.readObject(ctx, ref)
	if err != nil {
		return classify(err)
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     json.RawMessage   `json:"spec"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	sel := workloadSelector(ref.GVR, obj.Spec)
	if sel == "" {
		return &api.Error{Kind: api.ErrInvalid, Message: ref.GVR.Resource + " " + ref.Name + " has no pod selector"}
	}
	w.namespace, w.name, w.selector = ref.Namespace, ref.Name, sel
	switch ref.GVR.Resource {
	case "statefulsets", "daemonsets", "replicasets":
		w.ownerUID = string(obj.Metadata.UID)
	}
	return nil
}

func (l *logStream) runWorkload() {
	w := l.workload
	if err := l.c.resolveWorkload(l.ctx, l.ref, w); err != nil {
		l.fail(err)
		return
	}
	l.checkDisk()
	pods, rv, err := l.listPods()
	if err != nil {
		l.fail(err)
		return
	}
	follow := l.opts.Follow && !l.opts.Previous
	l.mu.Lock()
	l.syncPodsLocked(pods)
	var srcs []*logSource
	for _, p := range w.rankedLocked(func(p *logPod) bool { return !p.gone }) {
		srcs = append(srcs, l.followPodLocked(p, false)...)
	}
	if t0, err := time.Parse(time.RFC3339Nano, l.t0); err == nil && follow {
		// The followed streams carry the lines from the open on; the history
		// below carries the older ones. sinceTime has second precision, so a
		// few lines can arrive from both; loadHistory drops them from the history.
		since := t0.Truncate(time.Second).Format(time.RFC3339)
		for _, s := range srcs {
			s.sinceTime = since
		}
	}
	// Pods that appear from now on stream at once, and LoadFullLog may run.
	l.ready = true
	l.dirty = true
	ctx, cancel := context.WithCancel(withOp(l.ctx, "log history"))
	done := make(chan struct{})
	l.histCancel, l.histDone = cancel, done
	l.hist = &api.LogHistory{Total: len(srcs), TailLines: historyTail(len(srcs), l.opts.TailLines)}
	l.mu.Unlock()
	// The pod list goes out before any line can arrive.
	l.emit()
	if follow {
		for _, s := range srcs {
			go l.runSource(s, l.resumeQuery(s), false)
		}
	}
	go l.loadHistory(ctx, srcs, done)
	if follow {
		l.watchPods(rv)
	}
}

// historyBudget is the number of recent lines a workload log loads in total
// at open, divided among its containers; see historyTail.
const historyBudget = 5000

// historyConcurrency is how many history requests a workload log runs at once.
const historyConcurrency = 16

// historyBatchWait is how long the history load collects finished requests
// before it merges them, so that a large workload merges in a few batches
// rather than one per container.
const historyBatchWait = 500 * time.Millisecond

// historyTail returns the number of recent lines to request per container
// when a workload log has n containers: an even share of historyBudget, at
// least 20 lines, and at most limit, the log's TailLines.
func historyTail(n, limit int) int {
	if n <= 0 {
		return limit
	}
	return min(limit, max(20, historyBudget/n))
}

// listPods lists the pods matching the workload's selector.
func (l *logStream) listPods() ([]corev1.Pod, string, error) {
	w := l.workload
	q := url.Values{"labelSelector": {w.selector}, "limit": {strconv.Itoa(l.c.opts.PageSize)}}
	var out []corev1.Pod
	for {
		meta, err := l.listPodsPage(q, func(p *corev1.Pod) { out = append(out, *p) })
		if err != nil {
			return nil, "", classify(err)
		}
		if meta.Continue == "" {
			return out, meta.ResourceVersion, nil
		}
		q.Set("continue", meta.Continue)
	}
}

// listPodsPage lists one page of pods, in protobuf unless disabled.
func (l *logStream) listPodsPage(q url.Values, pod func(*corev1.Pod)) (metav1.ListMeta, error) {
	resp, err := l.cl.do(withOp(l.ctx, "log pods"), http.MethodGet, resourcePath(gvrPods, l.workload.namespace), q, l.podsAccept(), nil)
	if err != nil {
		return metav1.ListMeta{}, err
	}
	defer resp.Body.Close()
	if isProtobuf(resp.Header.Get("Content-Type")) {
		return decodePBList(resp.Body, func(raw []byte) error {
			var p corev1.Pod
			if err := p.Unmarshal(raw); err != nil {
				return err
			}
			pod(&p)
			return nil
		})
	}
	return decodeJSONList(resp.Body, nil, func(raw []byte) error {
		var p corev1.Pod
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		pod(&p)
		return nil
	})
}

func (l *logStream) podsAccept() string {
	if l.c.opts.DisableProtobuf {
		return "application/json"
	}
	return pbAccept
}

// watchPods follows the workload's pods until the stream closes. A watch
// that ends resumes from the last resource version; 410 Gone relists.
func (l *logStream) watchPods(rv string) {
	attempt := 0
	for l.ctx.Err() == nil {
		if rv == "" {
			pods, v, err := l.listPods()
			if err != nil {
				l.setStreamErr(err)
				if !sleepCtx(l.ctx, l.cl.backoff(attempt)) {
					return
				}
				attempt++
				continue
			}
			l.mu.Lock()
			l.syncPodsLocked(pods)
			l.err = nil
			l.dirty = true
			l.mu.Unlock()
			rv = v
		}
		connected, err := l.watchPodsOnce(&rv)
		if l.ctx.Err() != nil {
			return
		}
		if connected {
			attempt = 0
		}
		switch {
		case errors.Is(err, errGone):
			rv = ""
		case err != nil:
			l.setStreamErr(err)
			if !sleepCtx(l.ctx, l.cl.backoff(attempt)) {
				return
			}
			attempt++
		}
	}
}

func (l *logStream) setStreamErr(err error) {
	l.mu.Lock()
	l.err = classify(err)
	l.dirty = true
	l.mu.Unlock()
}

func (l *logStream) watchPodsOnce(rv *string) (bool, error) {
	w := l.workload
	q := url.Values{
		"watch":               {"1"},
		"resourceVersion":     {*rv},
		"allowWatchBookmarks": {"true"},
		"labelSelector":       {w.selector},
		"timeoutSeconds":      {strconv.Itoa(300 + rand.IntN(300))},
	}
	resp, err := l.cl.do(withOp(l.ctx, "log pods"), http.MethodGet, resourcePath(gvrPods, w.namespace), q, l.podsAccept(), nil)
	if err != nil {
		if httpCode(err) == http.StatusGone {
			return false, errGone
		}
		return false, err
	}
	defer resp.Body.Close()
	l.mu.Lock()
	if l.err != nil {
		l.err = nil
		l.dirty = true
	}
	l.mu.Unlock()
	dec := newWatchDecoder(resp.Body, resp.Header.Get("Content-Type"))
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
		case "ADDED", "MODIFIED", "DELETED":
			var p corev1.Pod
			var err error
			if ev.PB {
				err = p.Unmarshal(ev.Object)
			} else {
				err = json.Unmarshal(ev.Object, &p)
			}
			if err != nil {
				continue
			}
			l.mu.Lock()
			l.podEventLocked(&p, ev.Type == "DELETED")
			l.mu.Unlock()
			if p.ResourceVersion != "" {
				*rv = p.ResourceVersion
			}
		}
	}
}

// syncPodsLocked applies a full pod list: pods missing from it are gone.
func (l *logStream) syncPodsLocked(pods []corev1.Pod) {
	seen := make(map[string]bool, len(pods))
	for i := range pods {
		seen[string(pods[i].UID)] = true
		l.podEventLocked(&pods[i], false)
	}
	for uid, p := range l.workload.pods {
		if !p.gone && !seen[uid] {
			l.podGoneLocked(p)
		}
	}
}

// podEventLocked applies one pod from a list or a watch event.
func (l *logStream) podEventLocked(pod *corev1.Pod, deleted bool) {
	w := l.workload
	uid := string(pod.UID)
	p := w.pods[uid]
	if deleted {
		if p != nil {
			l.podGoneLocked(p)
		}
		return
	}
	if w.ownerUID != "" && !controlledBy(pod, w.ownerUID) {
		return
	}
	if p == nil {
		p = &logPod{uid: uid, name: pod.Name, created: pod.CreationTimestamp.Time}
		p.short = w.shortName(pod)
		for _, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
			for _, ct := range list {
				p.containers = append(p.containers, ct.Name)
			}
		}
		w.pods[uid] = p
	}
	p.running = pod.Status.Phase == corev1.PodRunning
	p.deleting = pod.DeletionTimestamp != nil
	p.obj = trimPod(pod)
	l.dirty = true
	if !p.followed && l.followsNewPodsLocked() {
		l.followPodLocked(p, true)
	}
}

// followsNewPodsLocked reports whether a pod that appears now starts
// streaming at once. Before the initial lines are loaded, runWorkload follows
// the listed pods itself; a log that does not follow takes no new pods.
func (l *logStream) followsNewPodsLocked() bool {
	return l.ready && l.opts.Follow && !l.opts.Previous && l.ctx.Err() == nil
}

// trimPod keeps the fields of a pod that containerWait reads, so that a
// large workload does not hold every pod's full spec.
func trimPod(pod *corev1.Pod) *corev1.Pod {
	out := &corev1.Pod{}
	out.Name, out.Namespace, out.UID = pod.Name, pod.Namespace, pod.UID
	if n := pod.Annotations["kubectl.kubernetes.io/default-container"]; n != "" {
		out.Annotations = map[string]string{"kubectl.kubernetes.io/default-container": n}
	}
	out.Spec.NodeName, out.Spec.RestartPolicy = pod.Spec.NodeName, pod.Spec.RestartPolicy
	for _, c := range pod.Spec.InitContainers {
		out.Spec.InitContainers = append(out.Spec.InitContainers, corev1.Container{Name: c.Name, RestartPolicy: c.RestartPolicy})
	}
	for _, c := range pod.Spec.Containers {
		out.Spec.Containers = append(out.Spec.Containers, corev1.Container{Name: c.Name})
	}
	out.Status.Phase = pod.Status.Phase
	out.Status.Conditions = pod.Status.Conditions
	out.Status.InitContainerStatuses = pod.Status.InitContainerStatuses
	out.Status.ContainerStatuses = pod.Status.ContainerStatuses
	return out
}

// podGoneLocked marks a deleted pod. A followed pod keeps its lines and
// stays listed as gone; a pod that was never followed is forgotten.
func (l *logStream) podGoneLocked(p *logPod) {
	w := l.workload
	if p.gone {
		return
	}
	l.dirty = true
	if !p.followed {
		delete(w.pods, p.uid)
		if w.shorts[p.short] == p.name {
			delete(w.shorts, p.short)
		}
		return
	}
	p.gone, p.goneAt = true, time.Now()
	if p.cancel != nil {
		time.AfterFunc(goneGrace, p.cancel)
	}
}

func controlledBy(pod *corev1.Pod, uid string) bool {
	for _, o := range pod.OwnerReferences {
		if string(o.UID) == uid && o.Controller != nil && *o.Controller {
			return true
		}
	}
	return false
}

// shortName returns the short name of a pod: the part after its generateName,
// else the part after "<workload>-", as for StatefulSet pods, else the full
// name. A short name that another pod already has gives the full name.
func (w *workloadLog) shortName(pod *corev1.Pod) string {
	name := pod.Name
	s := name
	switch {
	case pod.GenerateName != "" && strings.HasPrefix(name, pod.GenerateName) && len(name) > len(pod.GenerateName):
		s = name[len(pod.GenerateName):]
	case strings.HasPrefix(name, w.name+"-") && len(name) > len(w.name)+1:
		s = name[len(w.name)+1:]
	}
	if other, ok := w.shorts[s]; ok && other != name {
		s = name
	}
	w.shorts[s] = name
	return s
}

// rankLess orders pods for selection: running pods first, then the newest, then by name.
func rankLess(a, b *logPod) bool {
	ar, br := a.running && !a.deleting, b.running && !b.deleting
	if ar != br {
		return ar
	}
	if !a.created.Equal(b.created) {
		return a.created.After(b.created)
	}
	return a.name < b.name
}

// rankedLocked returns the pods that keep accepts in selection order.
func (w *workloadLog) rankedLocked(keep func(*logPod) bool) []*logPod {
	var out []*logPod
	for _, p := range w.pods {
		if keep(p) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return rankLess(out[i], out[j]) })
	return out
}

// active reports whether a pod is followed, not gone, and a container of it
// may still produce output.
func (p *logPod) active() bool {
	if !p.followed || p.gone {
		return false
	}
	for _, s := range p.srcs {
		if !s.stopped {
			return true
		}
	}
	return false
}

// followPodLocked creates the sources of a pod, one per container, init
// containers first. With start set it also starts streaming them.
func (l *logStream) followPodLocked(p *logPod, start bool) []*logSource {
	w := l.workload
	p.followed = true
	var ctx context.Context
	ctx, p.cancel = context.WithCancel(withOp(l.ctx, "log follow"))
	path := objectPath(gvrPods, w.namespace, p.name) + "/log"
	late := ""
	if t0, err := time.Parse(time.RFC3339Nano, l.t0); start && err == nil && p.created.Before(t0.Truncate(time.Second)) {
		// The pod existed when the stream opened but was not listed then, as
		// after a relist; only its lines from now on are new.
		late = time.Now().UTC().Format(time.RFC3339)
	}
	for _, name := range p.containers {
		s := &logSource{container: name, path: path, ctx: ctx, pod: p, index: len(l.srcs), sinceTime: late}
		s.key = strconv.Itoa(s.index)
		s.prefix = []byte(s.key + " ")
		l.srcs = append(l.srcs, s)
		p.srcs = append(p.srcs, s)
		if start {
			go func() { l.runSource(s, l.resumeQuery(s), false) }()
		}
	}
	if late != "" {
		l.lateJoin = true
	}
	if late != "" && l.state == api.LogComplete && l.opts.SinceSeconds == 0 {
		// The older lines of this pod are not loaded.
		l.state = api.LogTail
		l.rotated = ""
	}
	return p.srcs
}

// podsLocked lists the pods for LogStatus.Pods.
func (w *workloadLog) podsLocked() []api.LogPod {
	followed := w.rankedLocked(func(p *logPod) bool { return p.followed && !p.gone })
	gone := w.rankedLocked(func(p *logPod) bool { return p.gone })
	sort.SliceStable(gone, func(i, j int) bool { return gone[i].goneAt.After(gone[j].goneAt) })
	out := make([]api.LogPod, 0, len(w.pods))
	for _, p := range followed {
		lp := api.LogPod{Name: p.name, Short: p.short, State: api.LogPodDone, Containers: p.containers, Error: p.err}
		if p.active() {
			lp.State = api.LogPodFollowing
		}
		for _, s := range p.srcs {
			if s.waiting != "" && !s.stopped {
				lp.Waiting = s.container + ": " + s.waiting
				break
			}
		}
		out = append(out, lp)
	}
	for _, p := range gone {
		out = append(out, api.LogPod{Name: p.name, Short: p.short, State: api.LogPodGone, Containers: p.containers, Error: p.err})
	}
	return out
}

// samePods reports whether two pod lists are equal, so that a status event
// can leave out an unchanged list.
func samePods(a, b []api.LogPod) bool {
	return slices.EqualFunc(a, b, func(x, y api.LogPod) bool {
		return x.Name == y.Name && x.Short == y.Short && x.State == y.State && x.Waiting == y.Waiting &&
			slices.Equal(x.Containers, y.Containers) && (x.Error == nil) == (y.Error == nil) &&
			(x.Error == nil || *x.Error == *y.Error)
	})
}

// splitLine returns the display text of a spill line and, in a workload log,
// the index of its source, else -1.
func (l *logStream) splitLine(raw []byte) (string, int) {
	if l.workload == nil {
		return l.displayLine(raw), -1
	}
	s := strings.TrimRight(string(raw), "\r\n")
	ts, rest, ok := strings.Cut(s, " ")
	if !ok {
		return s, -1
	}
	n, text, _ := strings.Cut(rest, " ")
	idx, err := strconv.Atoi(n)
	if err != nil || idx < 0 || idx >= len(l.srcs) {
		return l.displayLine(raw), -1
	}
	if l.opts.Timestamps {
		return ts + " " + text, idx
	}
	return text, idx
}

// keepSourceLocked reports whether the source filter keeps lines of a source.
func (l *logStream) keepSourceLocked(src int) bool {
	f := l.srcFilter
	if f == nil {
		return true
	}
	if src < 0 || src >= len(l.srcs) || l.srcs[src].pod == nil {
		return false
	}
	s := l.srcs[src]
	return (len(f.Pods) == 0 || slices.Contains(f.Pods, s.pod.name)) &&
		(len(f.Containers) == 0 || slices.Contains(f.Containers, s.container))
}

// pageSources builds the source table of a range of workload log lines. A
// nil pageSources, for a pod log, records nothing.
type pageSources struct {
	l     *logStream
	pos   map[int]int
	srcs  []api.LogSource
	index []int
}

func (l *logStream) newPageSources() *pageSources {
	if l.workload == nil {
		return nil
	}
	return &pageSources{l: l, pos: map[int]int{}}
}

func (p *pageSources) add(src int) {
	if p == nil {
		return
	}
	if src < 0 {
		p.index = append(p.index, -1)
		return
	}
	i, ok := p.pos[src]
	if !ok {
		s := p.l.srcs[src]
		i = len(p.srcs)
		p.pos[src] = i
		p.srcs = append(p.srcs, api.LogSource{Pod: s.pod.name, Short: s.pod.short, Container: s.container})
	}
	p.index = append(p.index, i)
}

func (p *pageSources) result() ([]api.LogSource, []int) {
	if p == nil {
		return nil, nil
	}
	return p.srcs, p.index
}

// downloadWorkload writes the merged full log of the workload's current
// pods, each line prefixed with "[<short>/<container>] ".
// Pods that are gone are not included, because the API no longer serves their logs.
func (c *Core) downloadWorkload(ctx context.Context, ref api.ObjectRef, opts api.LogOptions, path string) error {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return err
	}
	w := newWorkloadLog()
	if err := c.resolveWorkload(ctx, ref, w); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &logStream{c: c, ref: ref, opts: opts, cl: cl, ctx: ctx, merged: true, workload: w, srcFilter: normalizeSourceFilter(opts.Sources)}
	pods, _, err := l.listPods()
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.syncPodsLocked(pods)
	for _, p := range w.rankedLocked(func(p *logPod) bool { return !p.gone }) {
		l.followPodLocked(p, false)
	}
	srcs := l.srcs
	l.mu.Unlock()
	return l.downloadSources(srcs, path)
}

// histResult is the recent lines of one container, fetched by loadHistory.
type histResult struct {
	src   *logSource
	spill *logStream
	err   error
}

// loadHistory fetches the recent lines of the containers a workload log
// followed at open, historyConcurrency requests at a time, and merges each
// batch of finished requests into the spill file by timestamp. A batch is a
// prepend: the epoch increments and OldFirstLine maps the old first line, so
// a frontend keeps its lines in place. When every container's log is shorter
// than the tail requested, the log is Complete. LoadFullLog cancels the load
// through ctx, and done closes when it has returned.
func (l *logStream) loadHistory(ctx context.Context, srcs []*logSource, done chan struct{}) {
	defer close(done)
	complete := false
	defer func() {
		l.mu.Lock()
		l.hist = nil
		if complete && !l.lateJoin && l.state == api.LogTail {
			l.state = api.LogComplete
			l.rotated = rotatedNote
		}
		l.dirty = true
		l.mu.Unlock()
	}()
	if d := l.c.opts.LogHistoryDelay; d > 0 && !sleepCtx(ctx, d) {
		return
	}
	l.mu.Lock()
	tail := l.hist.TailLines
	queries := make([]url.Values, len(srcs))
	for i, s := range srcs {
		queries[i] = l.logQuery(s, true, false)
		if l.opts.SinceSeconds == 0 {
			queries[i].Set("tailLines", strconv.Itoa(tail))
		}
	}
	l.mu.Unlock()
	results := make(chan histResult, len(srcs))
	sem := make(chan struct{}, historyConcurrency)
	for i, s := range srcs {
		go func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results <- histResult{src: s, err: ctx.Err()}
				return
			}
			sp, err := l.fetchSpill(ctx, s.path, queries[i])
			<-sem
			results <- histResult{src: s, spill: sp, err: err}
		}()
	}
	complete = true
	var batch []histResult
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	pending := false
	for received := 0; received < len(srcs); {
		select {
		case <-ctx.Done():
			for _, r := range batch {
				closeSpills([]*logStream{r.spill})
			}
			for ; received < len(srcs); received++ {
				r := <-results
				closeSpills([]*logStream{r.spill})
			}
			complete = false
			return
		case r := <-results:
			received++
			batch = append(batch, r)
			if r.err != nil && waitingMessage(r.err) == "" && httpCode(r.err) != http.StatusBadRequest && httpCode(r.err) != http.StatusNotFound {
				// The container's older lines are missing; scrolling up loads them.
				complete = false
			}
			if received < len(srcs) {
				if !pending {
					pending = true
					timer.Reset(historyBatchWait)
				}
				continue
			}
		case <-timer.C:
		}
		pending = false
		timer.Stop()
		cut, err := l.mergeHistory(batch, tail)
		if cut {
			complete = false
		}
		if err != nil {
			l.mu.Lock()
			l.err = &api.Error{Kind: api.ErrInternal, Message: err.Error()}
			l.dirty = true
			l.mu.Unlock()
		}
		batch = nil
	}
}

// mergeHistory merges a batch of recent lines into the spill file by
// timestamp. A container's history ends before the first line its followed
// stream wrote, which carries the lines from there on; when the stream wrote
// nothing yet, it skips the lines the history holds instead. A batch that
// adds no line, because the followed streams hold all of it, leaves the file
// and the epoch as they are.
//
// cut reports whether the log of a container may hold lines older than any
// loaded: its history filled the tail, and its followed stream did not start
// before the history's first line, as it does for a container that started
// within the second before the log opened.
func (l *logStream) mergeHistory(batch []histResult, tail int) (cut bool, err error) {
	var spills []*logStream
	defer func() {
		for _, r := range batch {
			closeSpills([]*logStream{r.spill})
		}
	}()
	kf, err := l.c.newSpillFile()
	if err != nil {
		return false, err
	}
	defer kf.Close()
	nf, err := l.c.newSpillFile()
	if err != nil {
		return false, err
	}
	var writers []*logSource
	var until []string
	l.mu.Lock()
	if l.file == nil {
		l.mu.Unlock()
		nf.Close()
		return false, nil
	}
	follow := l.opts.Follow && !l.opts.Previous
	for _, r := range batch {
		s := r.src
		if !follow {
			s.stopped = true
		}
		if l.hist != nil {
			l.hist.Loaded++
		}
		if r.spill == nil || r.spill.lines == 0 {
			continue
		}
		if l.opts.SinceSeconds == 0 && r.spill.lines >= tail && (s.firstTS == "" || s.firstTS > r.spill.srcs[0].firstTS) {
			cut = true
		}
		if s.firstTS == "" {
			last := r.spill.srcs[0].lastTS
			s.skipThrough = max(s.skipThrough, last)
			if s.lastTS == "" {
				s.lastTS = last
			}
		}
		spills = append(spills, r.spill)
		writers = append(writers, &logSource{prefix: s.prefix})
		until = append(until, s.firstTS)
	}
	l.dirty = true
	if len(spills) == 0 {
		l.mu.Unlock()
		nf.Close()
		return cut, nil
	}
	// The current lines all stay; anchor is the first one, whose new place
	// the merge reports.
	kept := &logStream{c: l.c, file: kf}
	var anchor []byte
	err = l.scanLocked(0, func(i int, line []byte) bool {
		if i == 0 {
			anchor = slices.Clone(line)
		}
		kept.writeLinesLocked(nil, line)
		return true
	})
	mark := l.lines
	l.mu.Unlock()
	if err != nil {
		nf.Close()
		return cut, err
	}
	full := &logStream{c: l.c, file: nf}
	oldFirst, err := mergeSpills(full, append(spills, kept), append(writers, nil), anchor, append(until, ""))
	if err != nil || full.lines == kept.lines {
		nf.Close()
		return cut, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		nf.Close()
		return cut, nil
	}
	// Lines followed during the merge come after it.
	if err := l.scanLocked(mark, func(_ int, line []byte) bool {
		full.writeLinesLocked(nil, line)
		return true
	}); err != nil {
		nf.Close()
		return cut, err
	}
	l.file.Close()
	l.prepended = max(0, full.lines-l.lines)
	l.oldFirst = oldFirst
	l.file, l.size, l.index, l.lines = full.file, full.size, full.index, full.lines
	l.epoch++
	l.filters = nil
	l.dirty = true
	return cut, nil
}

// stopHistory cancels the background history load and waits for it to return.
func (l *logStream) stopHistory() {
	l.mu.Lock()
	cancel, done := l.histCancel, l.histDone
	l.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
