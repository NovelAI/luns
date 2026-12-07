package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/NovelAI/luns/core/api"
)

type detail struct {
	mu   sync.Mutex
	last *api.DetailEvent
	// cur is the object the detail shows, as JSON, with its resolved ref, or
	// nil while it shows none. Reads of the same object use it.
	cur    []byte
	curRef api.ObjectRef
	id     api.DetailID
	ref    api.ObjectRef
	cl     *cluster
	ctx    context.Context
	cancel context.CancelFunc
}

func objectPath(gvr api.GVR, ns, name string) string {
	return resourcePath(gvr, ns) + "/" + url.PathEscape(name)
}

// resolveRef fills in the GVR of a ref from discovery and drops the namespace for cluster-scoped kinds.
func (c *Core) resolveRef(ctx context.Context, ref api.ObjectRef) (*cluster, api.ObjectRef, api.ResourceKind, error) {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return nil, ref, api.ResourceKind{}, err
	}
	if _, err := cl.waitResources(ctx); err != nil {
		return nil, ref, api.ResourceKind{}, err
	}
	kind, ok := cl.resolve(ref.GVR)
	if !ok {
		return nil, ref, api.ResourceKind{}, &api.Error{Kind: api.ErrNotFound, Message: "unknown resource " + ref.GVR.String()}
	}
	ref.GVR = kind.GVR
	if !kind.Namespaced {
		ref.Namespace = ""
	}
	return cl, ref, kind, nil
}

// Get returns the full object behind a ref.
func (c *Core) Get(ctx context.Context, ref api.ObjectRef) (*api.Detail, error) {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if opFrom(ctx) == "" {
		ctx = withOp(ctx, "get")
	}
	raw, err := cl.readObject(ctx, ref)
	if err != nil {
		return nil, classify(err)
	}
	return objectToDetail(cl, ref, raw)
}

// readObject returns an object as JSON for a read that may share its result.
// An open detail of the same object answers from its copy, which its watch
// keeps current, and concurrent reads of one object make one request.
// Callers must not modify the returned bytes. Reads that must see the server's
// state at the time of the call, such as after a conflict, use getRaw.
func (cl *cluster) readObject(ctx context.Context, ref api.ObjectRef) (json.RawMessage, error) {
	if raw := cl.c.detailObject(ref); raw != nil {
		return raw, nil
	}
	key := objectPath(ref.GVR, ref.Namespace, ref.Name)
	for {
		cl.readsMu.Lock()
		if cl.reads == nil {
			cl.reads = map[string]*sharedRead{}
		}
		if r := cl.reads[key]; r != nil {
			cl.readsMu.Unlock()
			select {
			case <-r.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if r.err != nil && errors.Is(r.err, context.Canceled) && ctx.Err() == nil {
				// The read was cancelled by its caller, not by this one. Read again.
				continue
			}
			return r.raw, r.err
		}
		r := &sharedRead{done: make(chan struct{})}
		cl.reads[key] = r
		cl.readsMu.Unlock()
		r.raw, r.err = cl.getRaw(ctx, ref)
		cl.readsMu.Lock()
		delete(cl.reads, key)
		cl.readsMu.Unlock()
		close(r.done)
		return r.raw, r.err
	}
}

// sharedRead is a read in progress that concurrent reads of the same object wait for.
type sharedRead struct {
	done chan struct{}
	raw  json.RawMessage
	err  error
}

// detailObject returns the object an open detail shows for ref, or nil.
func (c *Core) detailObject(ref api.ObjectRef) []byte {
	c.mu.Lock()
	ds := make([]*detail, 0, len(c.details))
	for _, d := range c.details {
		ds = append(ds, d)
	}
	c.mu.Unlock()
	for _, d := range ds {
		d.mu.Lock()
		raw, r := d.cur, d.curRef
		d.mu.Unlock()
		if raw != nil && r.Context == ref.Context && r.GVR == ref.GVR && r.Namespace == ref.Namespace && r.Name == ref.Name {
			return raw
		}
	}
	return nil
}

func (cl *cluster) getRaw(ctx context.Context, ref api.ObjectRef) (json.RawMessage, error) {
	resp, err := cl.do(ctx, http.MethodGet, objectPath(ref.GVR, ref.Namespace, ref.Name), nil, "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// objectToDetail strips managedFields, renders YAML, and fills the structured
// fields: owners, the workload selector, and pod containers and resources.
func objectToDetail(cl *cluster, ref api.ObjectRef, raw []byte) (*api.Detail, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	d := &api.Detail{Ref: ref}
	d.Kind, _ = obj["kind"].(string)
	if meta, ok := obj["metadata"].(map[string]any); ok {
		delete(meta, "managedFields")
		d.ResourceVersion, _ = meta["resourceVersion"].(string)
		d.UID, _ = meta["uid"].(string)
	}
	var typed struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     json.RawMessage   `json:"spec"`
	}
	if err := json.Unmarshal(raw, &typed); err == nil {
		for _, o := range typed.Metadata.OwnerReferences {
			d.Owners = append(d.Owners, cl.ownerRef(typed.Metadata.Namespace, o))
		}
		d.Selector = workloadSelector(ref.GVR, typed.Spec)
		d.Overview = buildOverview(cl, ref, raw, &typed.Metadata, obj)
	}
	if d.Kind == "Pod" {
		if spec, ok := obj["spec"].(map[string]any); ok {
			d.Containers = containerNames(spec["containers"])
			d.InitContainers = containerNames(spec["initContainers"])
		}
	}
	js, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	y, err := yaml.JSONToYAML(js)
	if err != nil {
		return nil, err
	}
	d.YAML = string(y)
	return d, nil
}

// ownerRef resolves an owner reference of an object in namespace ns.
func (cl *cluster) ownerRef(ns string, o metav1.OwnerReference) api.OwnerRef {
	out := api.OwnerRef{
		APIVersion: o.APIVersion, Kind: o.Kind, UID: string(o.UID),
		Controller: o.Controller != nil && *o.Controller,
		Ref:        api.ObjectRef{Context: cl.name, Namespace: ns, Name: o.Name},
	}
	gvr, ok := cl.kindToGVR(o.APIVersion, o.Kind)
	if !ok {
		return out
	}
	out.Ref.GVR, out.Resolved = gvr, true
	if kind, ok := cl.resolve(gvr); (ok && !kind.Namespaced) || gvr.Resource == "nodes" {
		out.Ref.Namespace = ""
	}
	return out
}

// OwnerChain follows the controlling owners of an object up to the top, for
// example a pod's ReplicaSet and then its Deployment, reading each owner with
// the user's credentials. It stops at an owner whose kind the cluster does not
// serve, and after 8 levels. A failed read returns the chain so far with the error.
func (c *Core) OwnerChain(ctx context.Context, ref api.ObjectRef) ([]api.OwnerRef, error) {
	chain := []api.OwnerRef{}
	ctx = withOp(ctx, "owner chain")
	det, err := c.Get(ctx, ref)
	if err != nil {
		return chain, err
	}
	owners := det.Owners
	for range 8 {
		var o *api.OwnerRef
		for i := range owners {
			if owners[i].Controller {
				o = &owners[i]
				break
			}
		}
		if o == nil {
			return chain, nil
		}
		chain = append(chain, *o)
		if !o.Resolved {
			return chain, nil
		}
		det, err := c.Get(ctx, o.Ref)
		if err != nil {
			return chain, err
		}
		owners = det.Owners
	}
	return chain, nil
}

var selectorKinds = map[api.GVR]bool{
	{Group: "apps", Version: "v1", Resource: "deployments"}:  true,
	{Group: "apps", Version: "v1", Resource: "statefulsets"}: true,
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:   true,
	{Group: "apps", Version: "v1", Resource: "replicasets"}:  true,
	{Group: "batch", Version: "v1", Resource: "jobs"}:        true,
}

// workloadSelector returns the label selector of a workload or Service spec as a selector string.
func workloadSelector(gvr api.GVR, spec json.RawMessage) string {
	if len(spec) == 0 {
		return ""
	}
	if gvr == (api.GVR{Version: "v1", Resource: "services"}) {
		var s struct {
			Selector map[string]string `json:"selector"`
		}
		if json.Unmarshal(spec, &s) != nil || len(s.Selector) == 0 {
			return ""
		}
		return labels.SelectorFromSet(s.Selector).String()
	}
	if !selectorKinds[gvr] {
		return ""
	}
	var s struct {
		Selector *metav1.LabelSelector `json:"selector"`
	}
	if json.Unmarshal(spec, &s) != nil || s.Selector == nil {
		return ""
	}
	sel, err := metav1.LabelSelectorAsSelector(s.Selector)
	if err != nil {
		return ""
	}
	return sel.String()
}

// containerResources lists requests and limits per container, init containers first.
func containerResources(spec *corev1.PodSpec) []api.ContainerResources {
	var out []api.ContainerResources
	add := func(c corev1.Container, init bool) {
		r := api.ContainerResources{Name: c.Name, Init: init}
		if len(c.Resources.Requests) > 0 {
			r.Requests = map[string]string{}
			for k, q := range c.Resources.Requests {
				r.Requests[string(k)] = q.String()
			}
		}
		if len(c.Resources.Limits) > 0 {
			r.Limits = map[string]string{}
			for k, q := range c.Resources.Limits {
				r.Limits[string(k)] = q.String()
			}
		}
		if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
			r.CPURequestMilli = q.MilliValue()
		}
		if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			r.CPULimitMilli = q.MilliValue()
		}
		if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
			r.MemoryRequestBytes = q.Value()
		}
		if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			r.MemoryLimitBytes = q.Value()
		}
		out = append(out, r)
	}
	for _, c := range spec.InitContainers {
		add(c, true)
	}
	for _, c := range spec.Containers {
		add(c, false)
	}
	return out
}

func containerNames(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, c := range list {
		if m, ok := c.(map[string]any); ok {
			if n, ok := m["name"].(string); ok {
				out = append(out, n)
			}
		}
	}
	return out
}

// OpenDetail fetches an object and streams its updates as detail events.
func (c *Core) OpenDetail(ref api.ObjectRef) (api.DetailID, error) {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(withOp(cl.ctx, "detail "+ref.GVR.Resource))
	d := &detail{id: api.DetailID(c.newID("d")), ref: ref, cl: cl, ctx: ctx, cancel: cancel}
	c.mu.Lock()
	c.details[d.id] = d
	c.mu.Unlock()
	go d.run(c)
	return d.id, nil
}

// CloseDetail ends a detail subscription.
func (c *Core) CloseDetail(id api.DetailID) {
	c.mu.Lock()
	d := c.details[id]
	delete(c.details, id)
	c.mu.Unlock()
	if d != nil {
		d.cancel()
	}
}

func (d *detail) emit(c *Core, det *api.Detail, err error) {
	ev := &api.DetailEvent{ID: d.id, Detail: det}
	if err != nil {
		ev.Error = classify(err)
	}
	d.mu.Lock()
	ev.Seq = c.nextSeq()
	d.last = ev
	d.mu.Unlock()
	c.publish(api.Event{Type: api.EvDetail, Detail: ev})
}

// DetailSnapshot returns the last event of a detail subscription, if any.
func (c *Core) DetailSnapshot(id api.DetailID) *api.DetailEvent {
	c.mu.Lock()
	d := c.details[id]
	c.mu.Unlock()
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last
}

// detailMissingCheck is how long a detail watch that started without a
// resourceVersion waits for the object's ADDED event before it reads the
// object, to report one that does not exist.
const detailMissingCheck = 1500 * time.Millisecond

// run follows one object with a single watch on its name. A watch without a
// resourceVersion starts with an ADDED event for the current object, so no GET
// precedes it. Bookmarks keep the resume point recent, so a watch that ends
// resumes without resending the object; after 410 Gone it starts over. A
// watch the user may not make falls back to reading the object, with backoff.
func (d *detail) run(c *Core) {
	_, ref, _, err := c.resolveRef(d.ctx, d.ref)
	if err != nil {
		if d.ctx.Err() == nil {
			d.emit(c, nil, err)
		}
		return
	}
	w := &detailWatch{d: d, c: c, ref: ref}
	attempt := 0
	for d.ctx.Err() == nil {
		connected, err := w.watch()
		if d.ctx.Err() != nil {
			return
		}
		if connected {
			attempt = 0
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, errGone):
			w.rv = ""
			continue
		case httpCode(err) == http.StatusForbidden:
			// Without watch permission, read the object instead.
			w.get()
		default:
			d.emit(c, nil, err)
		}
		if !sleepCtx(d.ctx, d.cl.backoff(attempt)) {
			return
		}
		attempt++
	}
}

// detailWatch is the watch state of one detail.
type detailWatch struct {
	d   *detail
	c   *Core
	ref api.ObjectRef
	// rv is the resourceVersion to resume from, or empty to start over.
	rv string
	// mu orders emits between the watch and the missing-object check.
	mu sync.Mutex
	// lastRV is the resourceVersion of the object last emitted.
	lastRV  string
	emitted bool
	// got is set once the current watch delivered an object or a deletion.
	got bool
}

func (w *detailWatch) emitObject(raw []byte, rv string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = true
	if w.emitted && rv != "" && rv == w.lastRV {
		// A restarted watch resends the object it already showed.
		return
	}
	det, err := objectToDetail(w.d.cl, w.ref, raw)
	if err != nil {
		w.d.emit(w.c, nil, err)
		return
	}
	w.lastRV, w.emitted = det.ResourceVersion, true
	w.d.mu.Lock()
	w.d.cur, w.d.curRef = raw, w.ref
	w.d.mu.Unlock()
	w.d.emit(w.c, det, nil)
}

func (w *detailWatch) emitDeleted(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = true
	w.lastRV, w.emitted = "", true
	w.d.mu.Lock()
	w.d.cur = nil
	w.d.mu.Unlock()
	w.d.emit(w.c, &api.Detail{Ref: w.ref, Deleted: true}, err)
}

// get reads the object and emits it, or a deletion on 404, or the error.
func (w *detailWatch) get() {
	raw, err := w.d.cl.getRaw(w.d.ctx, w.ref)
	if w.d.ctx.Err() != nil {
		return
	}
	switch {
	case err == nil:
		w.emitObject(raw, extractRV(raw))
	case httpCode(err) == http.StatusNotFound:
		w.emitDeleted(err)
	default:
		w.d.emit(w.c, nil, err)
	}
}

// watch streams changes to the object until the watch ends. It returns
// errGone when the resume point expired.
func (w *detailWatch) watch() (connected bool, err error) {
	d, ref := w.d, w.ref
	q := url.Values{
		"watch":               {"1"},
		"resourceVersion":     {w.rv},
		"allowWatchBookmarks": {"true"},
		"fieldSelector":       {"metadata.name=" + ref.Name},
		"timeoutSeconds":      {strconv.Itoa(300 + rand.IntN(300))},
	}
	resp, err := d.cl.do(d.ctx, http.MethodGet, resourcePath(ref.GVR, ref.Namespace), q, "application/json", nil)
	if err != nil {
		if httpCode(err) == http.StatusGone {
			return false, errGone
		}
		return false, err
	}
	defer resp.Body.Close()
	if w.rv == "" {
		// The current object arrives first. If it does not, the object may not exist.
		w.mu.Lock()
		w.got = false
		w.mu.Unlock()
		t := time.AfterFunc(detailMissingCheck, func() {
			w.mu.Lock()
			got := w.got
			w.mu.Unlock()
			if !got {
				w.get()
			}
		})
		defer t.Stop()
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return true, err
		}
		v := extractRV(ev.Object)
		switch ev.Type {
		case "ADDED", "MODIFIED":
			w.emitObject(ev.Object, v)
		case "DELETED":
			w.emitDeleted(nil)
		case "BOOKMARK":
		case "ERROR":
			var st metav1.Status
			_ = json.Unmarshal(ev.Object, &st)
			if st.Code == http.StatusGone {
				return true, errGone
			}
			return true, &statusErr{code: int(st.Code), e: &api.Error{Kind: kindForCode(int(st.Code)), Message: st.Message}}
		}
		if v != "" {
			w.rv = v
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

var errNotPod = errors.New("not a pod")
