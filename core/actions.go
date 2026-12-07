package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/NovelAI/luns/core/api"
)

// parseManifest converts YAML or JSON into an object map.
func parseManifest(text string) (map[string]any, error) {
	js, err := yaml.YAMLToJSON([]byte(text))
	if err != nil {
		return nil, &api.Error{Kind: api.ErrInvalid, Message: "invalid YAML: " + err.Error()}
	}
	var obj map[string]any
	if err := json.Unmarshal(js, &obj); err != nil || obj == nil {
		return nil, &api.Error{Kind: api.ErrInvalid, Message: "manifest is not an object"}
	}
	return obj, nil
}

func metaOf(obj map[string]any) map[string]any {
	m, _ := obj["metadata"].(map[string]any)
	if m == nil {
		m = map[string]any{}
		obj["metadata"] = m
	}
	return m
}

func applyError(err error) api.ApplyResult {
	return api.ApplyResult{Error: classify(err)}
}

// Create creates an object from a manifest. A server-side dry run runs first;
// validation errors return without creating anything.
func (c *Core) Create(ctx context.Context, contextName, manifest string) api.ApplyResult {
	obj, err := parseManifest(manifest)
	if err != nil {
		return applyError(err)
	}
	cl, err := c.cluster(contextName)
	if err != nil {
		return applyError(err)
	}
	if _, err := cl.waitResources(ctx); err != nil {
		return applyError(err)
	}
	apiVersion, _ := obj["apiVersion"].(string)
	kindName, _ := obj["kind"].(string)
	gvr, ok := cl.kindToGVR(apiVersion, kindName)
	if !ok {
		return applyError(&api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("unknown kind %s %s", apiVersion, kindName)})
	}
	kind, _ := cl.resolve(gvr)
	meta := metaOf(obj)
	ns, _ := meta["namespace"].(string)
	if kind.Namespaced && ns == "" {
		cl.mu.Lock()
		ns = cl.defaultNS
		cl.mu.Unlock()
		meta["namespace"] = ns
	}
	if !kind.Namespaced {
		ns = ""
	}
	body, _ := json.Marshal(obj)
	path := resourcePath(gvr, ns)
	if _, err := cl.send(ctx, http.MethodPost, path, url.Values{"dryRun": {"All"}}, body); err != nil {
		return applyError(err)
	}
	raw, err := cl.send(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return applyError(err)
	}
	name, _ := metaOf(mustObj(raw))["name"].(string)
	det, _ := objectToDetail(cl, api.ObjectRef{Context: contextName, GVR: gvr, Namespace: ns, Name: name}, raw)
	return api.ApplyResult{OK: true, Result: det}
}

func mustObj(raw []byte) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// send performs a write request and returns the response body.
func (cl *cluster) send(ctx context.Context, method, path string, q url.Values, body []byte) ([]byte, error) {
	resp, err := cl.do(ctx, method, path, q, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, err = buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

// Edit replaces an object with an edited manifest. The manifest must carry the
// resourceVersion it was based on. A dry run runs first. When the object changed
// on the server since, the result carries the current object and a diff, and
// nothing is written.
func (c *Core) Edit(ctx context.Context, ref api.ObjectRef, manifest, confirm string) api.ApplyResult {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return applyError(err)
	}
	if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
		return applyError(err)
	}
	obj, err := parseManifest(manifest)
	if err != nil {
		return applyError(err)
	}
	meta := metaOf(obj)
	if name, _ := meta["name"].(string); name != ref.Name {
		return applyError(&api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("metadata.name changed from %q to %q; renaming is not possible", ref.Name, name)})
	}
	if ref.Namespace != "" {
		if ns, _ := meta["namespace"].(string); ns != "" && ns != ref.Namespace {
			return applyError(&api.Error{Kind: api.ErrInvalid, Message: "metadata.namespace cannot change"})
		}
		meta["namespace"] = ref.Namespace
	}
	if rv, _ := meta["resourceVersion"].(string); rv == "" {
		return applyError(&api.Error{Kind: api.ErrInvalid, Message: "metadata.resourceVersion is required so concurrent changes are detected"})
	}
	body, _ := json.Marshal(obj)
	path := objectPath(ref.GVR, ref.Namespace, ref.Name)
	if _, err := cl.send(ctx, http.MethodPut, path, url.Values{"dryRun": {"All"}}, body); err != nil {
		if httpCode(err) == http.StatusConflict {
			return c.conflictResult(ctx, cl, ref, manifest, err)
		}
		return applyError(err)
	}
	raw, err := cl.send(ctx, http.MethodPut, path, nil, body)
	if err != nil {
		if httpCode(err) == http.StatusConflict {
			return c.conflictResult(ctx, cl, ref, manifest, err)
		}
		return applyError(err)
	}
	det, _ := objectToDetail(cl, ref, raw)
	return api.ApplyResult{OK: true, Result: det}
}

func (c *Core) conflictResult(ctx context.Context, cl *cluster, ref api.ObjectRef, mine string, cause error) api.ApplyResult {
	res := api.ApplyResult{Error: classify(cause)}
	res.Error.Kind = api.ErrConflict
	raw, err := cl.getRaw(ctx, ref)
	if err != nil {
		return res
	}
	cur, err := objectToDetail(cl, ref, raw)
	if err != nil {
		return res
	}
	res.Current = cur.YAML
	res.Diff = unifiedDiff("server", "yours", cur.YAML, mine)
	return res
}

// Delete deletes an object with background propagation.
func (c *Core) Delete(ctx context.Context, ref api.ObjectRef, confirm string) error {
	return c.DeleteWithOptions(ctx, ref, api.DeleteOptions{}, confirm)
}

// DeleteNow deletes an object with grace period 0, so a pod is removed at once
// instead of waiting for its containers to stop.
func (c *Core) DeleteNow(ctx context.Context, ref api.ObjectRef, confirm string) error {
	return c.DeleteWithOptions(ctx, ref, api.DeleteOptions{Force: true}, confirm)
}

// DeleteWithOptions deletes an object with a propagation policy, Background
// when empty, and a grace period. Force sets the grace period to 0, as
// kubectl delete --force --grace-period=0 does.
func (c *Core) DeleteWithOptions(ctx context.Context, ref api.ObjectRef, opts api.DeleteOptions, confirm string) error {
	policy := metav1.DeletionPropagation(opts.Propagation)
	switch opts.Propagation {
	case "":
		policy = metav1.DeletePropagationBackground
	case api.PropagationBackground, api.PropagationForeground, api.PropagationOrphan:
	default:
		return &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("unknown propagation policy %q; use Background, Foreground, or Orphan", opts.Propagation)}
	}
	grace := opts.GracePeriodSeconds
	if opts.Force {
		grace = ptr(int64(0))
	}
	if grace != nil && *grace < 0 {
		return &api.Error{Kind: api.ErrInvalid, Message: "the grace period cannot be negative"}
	}
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
		return err
	}
	body, _ := json.Marshal(metav1.DeleteOptions{PropagationPolicy: &policy, GracePeriodSeconds: grace})
	_, err = cl.send(ctx, http.MethodDelete, objectPath(ref.GVR, ref.Namespace, ref.Name), nil, body)
	return classifyOrNil(err)
}

// RollbackReplicaSet sets the pod template of the Deployment that controls a
// ReplicaSet to the ReplicaSet's template, without its pod-template-hash
// label, as kubectl rollout undo --to-revision does. kubectl also copies the
// ReplicaSet's annotations other than the revision bookkeeping onto the
// Deployment; core does not, so rollout history notes such as change-cause
// stay as they are. It returns the Deployment. A rollback in a protected
// namespace needs the confirmation.
func (c *Core) RollbackReplicaSet(ctx context.Context, ref api.ObjectRef, confirm string) (api.ObjectRef, error) {
	ref.GVR = api.GVR{Group: "apps", Version: "v1", Resource: "replicasets"}
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return api.ObjectRef{}, err
	}
	_, kube, err := cl.clients()
	if err != nil {
		return api.ObjectRef{}, err
	}
	rs, err := kube.AppsV1().ReplicaSets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return api.ObjectRef{}, classify(err)
	}
	owner := metav1.GetControllerOf(rs)
	if owner == nil || owner.Kind != "Deployment" {
		return api.ObjectRef{}, &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("replica set %s is not controlled by a deployment", rs.Name)}
	}
	dep := api.ObjectRef{Context: ref.Context, GVR: api.GVR{Group: "apps", Version: "v1", Resource: "deployments"}, Namespace: ref.Namespace, Name: owner.Name}
	if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
		return dep, err
	}
	tmpl := rs.Spec.Template.DeepCopy()
	delete(tmpl.Labels, "pod-template-hash")
	patch, err := json.Marshal([]map[string]any{
		// The test guards against a Deployment that was replaced since the ReplicaSet was read.
		{"op": "test", "path": "/metadata/uid", "value": owner.UID},
		{"op": "replace", "path": "/spec/template", "value": tmpl},
	})
	if err != nil {
		return dep, err
	}
	return dep, classifyOrNil(cl.patch(ctx, dep, "", types.JSONPatchType, patch))
}

func classifyOrNil(err error) error {
	if err == nil {
		return nil
	}
	return classify(err)
}

func ptr[T any](v T) *T { return &v }

func (cl *cluster) patch(ctx context.Context, ref api.ObjectRef, subresource string, pt types.PatchType, body []byte) error {
	path := objectPath(ref.GVR, ref.Namespace, ref.Name)
	if subresource != "" {
		path += "/" + subresource
	}
	cl.mu.Lock()
	client, host := cl.httpClient, cl.host
	cl.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, host+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", string(pt))
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(resp)
	}
	return nil
}

// Scale sets the replica count through the scale subresource. Scaling to 0 counts as destructive.
func (c *Core) Scale(ctx context.Context, ref api.ObjectRef, replicas int, confirm string) error {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if replicas == 0 {
		if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
			return err
		}
	}
	body := fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas)
	return classifyOrNil(cl.patch(ctx, ref, "scale", types.MergePatchType, body))
}

// Restart triggers a rollout restart, as `kubectl rollout restart` does.
func (c *Core) Restart(ctx context.Context, ref api.ObjectRef) error {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	body := fmt.Appendf(nil, `{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`, time.Now().Format(time.RFC3339))
	return classifyOrNil(cl.patch(ctx, ref, "", types.MergePatchType, body))
}

// Evict evicts a pod through the eviction subresource, honouring PodDisruptionBudgets.
func (c *Core) Evict(ctx context.Context, ref api.ObjectRef, confirm string) error {
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if ref.GVR.Resource != "pods" {
		return &api.Error{Kind: api.ErrInvalid, Message: "only pods can be evicted"}
	}
	if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
		return err
	}
	return classifyOrNil(cl.evict(ctx, ref.Namespace, ref.Name))
}

func (cl *cluster) evict(ctx context.Context, ns, name string) error {
	return cl.evictWith(ctx, ns, name, nil)
}

// evictWith evicts a pod with an optional grace period.
func (cl *cluster) evictWith(ctx context.Context, ns, name string, grace *int64) error {
	_, kube, err := cl.clients()
	if err != nil {
		return err
	}
	ev := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	if grace != nil {
		ev.DeleteOptions = &metav1.DeleteOptions{GracePeriodSeconds: grace}
	}
	return kube.PolicyV1().Evictions(ns).Evict(ctx, ev)
}

// Cordon marks a node unschedulable, or schedulable again when cordon is false.
func (c *Core) Cordon(ctx context.Context, contextName, node string, cordon bool) error {
	cl, err := c.cluster(contextName)
	if err != nil {
		return err
	}
	if err := cl.waitReady(ctx); err != nil {
		return err
	}
	ref := api.ObjectRef{Context: contextName, GVR: api.GVR{Version: "v1", Resource: "nodes"}, Name: node}
	body := fmt.Appendf(nil, `{"spec":{"unschedulable":%t}}`, cordon)
	return classifyOrNil(cl.patch(ctx, ref, "", types.MergePatchType, body))
}

// ---- drain ----

type drain struct {
	c      *Core
	cl     *cluster
	ctx    context.Context
	cancel context.CancelFunc

	opts api.DrainOptions

	mu     sync.Mutex
	status api.DrainStatus
}

// DrainTimeout bounds how long a drain retries evictions blocked by PodDisruptionBudgets.
var DrainTimeout = 10 * time.Minute

// Drain cordons a node and evicts its pods, skipping DaemonSet and mirror pods.
// If any pod is in a protected namespace, or the context is protected, confirm
// must equal the node name. Progress arrives as drain events.
func (c *Core) Drain(ctx context.Context, contextName, node, confirm string) (api.DrainID, error) {
	return c.DrainWithOptions(ctx, contextName, node, DefaultDrainOptions(), confirm)
}

// DefaultDrainOptions returns the options of a drain without options: each
// pod's own grace period, the default timeout, and evicting pods with emptyDir
// data and pods without a controller.
func DefaultDrainOptions() api.DrainOptions {
	return api.DrainOptions{GracePeriodSeconds: -1, TimeoutSeconds: int(DrainTimeout / time.Second), DeleteEmptyDirData: true, Force: true}
}

// DrainWithOptions drains a node with the semantics of kubectl drain
// --ignore-daemonsets. Without Force, pods without a controller block the
// drain; without DeleteEmptyDirData, pods with emptyDir volumes block it.
// Blocking pods make the call fail before the node is cordoned. DisableEviction
// deletes pods instead of evicting them.
func (c *Core) DrainWithOptions(ctx context.Context, contextName, node string, opts api.DrainOptions, confirm string) (api.DrainID, error) {
	if opts.GracePeriodSeconds < -1 || opts.TimeoutSeconds < 0 {
		return "", &api.Error{Kind: api.ErrInvalid, Message: "the grace period must be -1 or more and the timeout 0 or more"}
	}
	cl, err := c.cluster(contextName)
	if err != nil {
		return "", err
	}
	if err := cl.waitReady(ctx); err != nil {
		return "", err
	}
	pods, err := cl.nodePods(ctx, node)
	if err != nil {
		return "", classify(err)
	}
	protected := c.protectedConfirmation(contextName, "") != ""
	for _, p := range pods {
		if c.protectedConfirmation(contextName, p.Namespace) != "" {
			protected = true
		}
	}
	if protected && confirm != node {
		return "", &api.Error{Kind: api.ErrProtected, Message: fmt.Sprintf("node %s runs pods in protected namespaces: type %q to confirm", node, node), Detail: node}
	}
	var unmanaged, emptyDir []string
	for i := range pods {
		p := &pods[i]
		if drainSkipReason(p) != "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if !opts.Force && metav1.GetControllerOf(p) == nil {
			unmanaged = append(unmanaged, p.Namespace+"/"+p.Name)
		}
		if !opts.DeleteEmptyDirData && slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.EmptyDir != nil }) {
			emptyDir = append(emptyDir, p.Namespace+"/"+p.Name)
		}
	}
	if len(unmanaged)+len(emptyDir) > 0 {
		var parts []string
		if len(unmanaged) > 0 {
			parts = append(parts, "pods without a controller (force allows them): "+strings.Join(unmanaged, ", "))
		}
		if len(emptyDir) > 0 {
			parts = append(parts, "pods with emptyDir data (delete emptyDir data allows them): "+strings.Join(emptyDir, ", "))
		}
		return "", &api.Error{Kind: api.ErrInvalid, Message: "cannot drain node " + node + ": " + strings.Join(parts, "; ")}
	}
	timeout := DrainTimeout
	if opts.TimeoutSeconds > 0 {
		timeout = time.Duration(opts.TimeoutSeconds) * time.Second
	}
	dctx, cancel := context.WithTimeout(cl.ctx, timeout)
	d := &drain{c: c, cl: cl, ctx: dctx, cancel: cancel, opts: opts}
	d.status = api.DrainStatus{ID: api.DrainID(c.newID("dr")), Node: node, Pods: []api.DrainProgress{}}
	for _, p := range pods {
		st := "Pending"
		msg := ""
		if skip := drainSkipReason(&p); skip != "" {
			st, msg = "Skipped", skip
		}
		d.status.Pods = append(d.status.Pods, api.DrainProgress{Node: node, Namespace: p.Namespace, Pod: p.Name, State: st, Message: msg})
	}
	c.mu.Lock()
	c.drains[d.status.ID] = d
	c.mu.Unlock()
	go d.run()
	return d.status.ID, nil
}

func (cl *cluster) nodePods(ctx context.Context, node string) ([]corev1.Pod, error) {
	_, kube, err := cl.clients()
	if err != nil {
		return nil, err
	}
	list, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func drainSkipReason(p *corev1.Pod) string {
	if _, ok := p.Annotations[corev1.MirrorPodAnnotationKey]; ok {
		return "mirror pod"
	}
	for _, o := range p.OwnerReferences {
		if o.Controller != nil && *o.Controller && o.Kind == "DaemonSet" {
			return "DaemonSet pod"
		}
	}
	return ""
}

func (d *drain) set(i int, state, msg string) {
	d.mu.Lock()
	d.status.Pods[i].State = state
	d.status.Pods[i].Message = msg
	d.mu.Unlock()
	d.emit()
}

func (d *drain) emit() {
	d.mu.Lock()
	st := d.status
	st.Pods = append([]api.DrainProgress(nil), d.status.Pods...)
	d.mu.Unlock()
	d.c.publish(api.Event{Type: api.EvDrain, Drain: &st})
}

// DrainStatus returns the current state of a drain.
func (c *Core) DrainStatus(id api.DrainID) (api.DrainStatus, bool) {
	c.mu.Lock()
	d := c.drains[id]
	c.mu.Unlock()
	if d == nil {
		return api.DrainStatus{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.status
	st.Pods = append([]api.DrainProgress(nil), d.status.Pods...)
	return st, true
}

// CancelDrain stops a running drain. The node stays cordoned.
func (c *Core) CancelDrain(id api.DrainID) {
	c.mu.Lock()
	d := c.drains[id]
	c.mu.Unlock()
	if d != nil {
		d.cancel()
	}
}

func (d *drain) run() {
	defer d.cancel()
	d.emit()
	ref := api.ObjectRef{Context: d.cl.name, GVR: api.GVR{Version: "v1", Resource: "nodes"}, Name: d.status.Node}
	if err := d.cl.patch(d.ctx, ref, "", types.MergePatchType, []byte(`{"spec":{"unschedulable":true}}`)); err != nil {
		d.finish(classify(err))
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, p := range d.status.Pods {
		if p.State == "Skipped" {
			continue
		}
		wg.Add(1)
		go func(i int, ns, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d.evictOne(i, ns, name)
		}(i, p.Namespace, p.Pod)
	}
	wg.Wait()
	var failed []string
	d.mu.Lock()
	for _, p := range d.status.Pods {
		if p.State == "Failed" || p.State == "Blocked" {
			failed = append(failed, p.Namespace+"/"+p.Pod)
		}
	}
	d.mu.Unlock()
	if len(failed) > 0 {
		d.finish(&api.Error{Kind: api.ErrServer, Message: "pods not evicted: " + strings.Join(failed, ", ")})
		return
	}
	d.finish(nil)
}

func (d *drain) finish(err *api.Error) {
	d.mu.Lock()
	d.status.Done = true
	d.status.Error = err
	d.mu.Unlock()
	d.emit()
}

func (d *drain) evictOne(i int, ns, name string) {
	for {
		var grace *int64
		if d.opts.GracePeriodSeconds >= 0 {
			grace = ptr(int64(d.opts.GracePeriodSeconds))
		}
		ectx, cancel := context.WithTimeout(d.ctx, 30*time.Second)
		var err error
		if d.opts.DisableEviction {
			d.set(i, "Deleting", "")
			_, kube, kerr := d.cl.clients()
			if err = kerr; err == nil {
				err = kube.CoreV1().Pods(ns).Delete(ectx, name, metav1.DeleteOptions{GracePeriodSeconds: grace})
			}
		} else {
			d.set(i, "Evicting", "")
			err = d.cl.evictWith(ectx, ns, name, grace)
		}
		cancel()
		code := httpCode(err)
		switch {
		case err == nil:
		case d.ctx.Err() == nil && ectx.Err() != nil:
			d.set(i, "Blocked", "eviction request timed out; retrying")
			continue
		case code == http.StatusNotFound:
			d.set(i, "Evicted", d.doneMessage())
			return
		case code == http.StatusTooManyRequests:
			d.set(i, "Blocked", classify(err).Message)
			if !sleepCtx(d.ctx, 5*time.Second) {
				d.set(i, "Blocked", "timed out: "+classify(err).Message)
				return
			}
			continue
		default:
			d.set(i, "Failed", classify(err).Message)
			return
		}
		break
	}
	// Wait for the pod to go away.
	_, kube, _ := d.cl.clients()
	for {
		_, err := kube.CoreV1().Pods(ns).Get(d.ctx, name, metav1.GetOptions{})
		if httpCode(err) == http.StatusNotFound {
			d.set(i, "Evicted", d.doneMessage())
			return
		}
		if !sleepCtx(d.ctx, 2*time.Second) {
			d.set(i, "Failed", "timed out waiting for pod deletion")
			return
		}
	}
}

// ---- diff ----

// unifiedDiff returns a line diff of a and b in unified format with 3 lines of context.
func unifiedDiff(nameA, nameB, a, b string) string {
	al := strings.SplitAfter(a, "\n")
	bl := strings.SplitAfter(b, "\n")
	if len(al) > 5000 || len(bl) > 5000 {
		return "objects too large to diff"
	}
	n, m := len(al), len(bl)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		kind byte
		text string
	}
	var ops []op
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && al[i] == bl[j]:
			ops = append(ops, op{' ', al[i]})
			i++
			j++
		case j < m && (i == n || lcs[i][j+1] >= lcs[i+1][j]):
			ops = append(ops, op{'+', bl[j]})
			j++
		default:
			ops = append(ops, op{'-', al[i]})
			i++
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", nameA, nameB)
	const ctx = 3
	for k := 0; k < len(ops); {
		if ops[k].kind == ' ' {
			k++
			continue
		}
		start := max(0, k-ctx)
		end := k
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run-end > 2*ctx || run == len(ops) {
				end = min(end+ctx, len(ops))
				break
			}
			end = run
		}
		out.WriteString("@@\n")
		for _, o := range ops[start:end] {
			out.WriteByte(o.kind)
			out.WriteString(strings.TrimSuffix(o.text, "\n"))
			out.WriteByte('\n')
		}
		k = end
	}
	return out.String()
}

// doneMessage notes on a removed pod that it was deleted rather than evicted.
func (d *drain) doneMessage() string {
	if d.opts.DisableEviction {
		return "deleted without eviction"
	}
	return ""
}
