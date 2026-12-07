package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

var (
	gvrPods        = api.GVR{Version: "v1", Resource: "pods"}
	gvrSecrets     = api.GVR{Version: "v1", Resource: "secrets"}
	gvrConfigMaps  = api.GVR{Version: "v1", Resource: "configmaps"}
	gvrPodMetrics  = api.GVR{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
	metricsMissing = "the cluster does not serve the metrics API (metrics.k8s.io); metrics-server is probably not installed"
)

// getPod reads a pod with the user's credentials.
func (c *Core) getPod(ctx context.Context, ref api.ObjectRef) (*cluster, api.ObjectRef, *corev1.Pod, error) {
	ref.GVR = gvrPods
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return nil, ref, nil, err
	}
	raw, err := cl.readObject(ctx, ref)
	if err != nil {
		return nil, ref, nil, classify(err)
	}
	var pod corev1.Pod
	if err := json.Unmarshal(raw, &pod); err != nil {
		return nil, ref, nil, err
	}
	return cl, ref, &pod, nil
}

// PodMetrics returns the current CPU and memory usage of each container of a
// pod from metrics.k8s.io. A cluster without the metrics API, or without a
// sample for the pod yet, gives Available=false with a reason rather than an
// error. Errors are kept for failures such as Forbidden.
func (c *Core) PodMetrics(ctx context.Context, ref api.ObjectRef) (api.PodMetrics, error) {
	ctx = withOp(ctx, "pod usage")
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return api.PodMetrics{}, err
	}
	if _, err := cl.waitResources(ctx); err != nil {
		return api.PodMetrics{}, err
	}
	none := api.PodMetrics{Containers: []api.ContainerUsage{}}
	if _, ok := cl.resolve(gvrPodMetrics); !ok {
		none.Reason = metricsMissing
		return none, nil
	}
	var m struct {
		Timestamp  metav1.Time     `json:"timestamp"`
		Window     metav1.Duration `json:"window"`
		Containers []struct {
			Name  string              `json:"name"`
			Usage corev1.ResourceList `json:"usage"`
		} `json:"containers"`
	}
	err = cl.getJSON(ctx, objectPath(gvrPodMetrics, ref.Namespace, ref.Name), nil, &m)
	switch code := httpCode(err); {
	case code == http.StatusNotFound:
		none.Reason = "metrics-server has no sample for this pod yet; new pods get one within about a minute"
		return none, nil
	case code == http.StatusServiceUnavailable:
		none.Reason = "the metrics API is unavailable: " + classify(err).Message
		return none, nil
	case err != nil:
		return api.PodMetrics{}, classify(err)
	}
	out := api.PodMetrics{Available: true, Window: m.Window.Duration.String(), Containers: []api.ContainerUsage{}}
	if !m.Timestamp.IsZero() {
		t := m.Timestamp.UTC()
		out.Timestamp = &t
	}
	for _, ct := range m.Containers {
		u := api.ContainerUsage{Name: ct.Name}
		if q, ok := ct.Usage[corev1.ResourceCPU]; ok {
			u.CPUMilli = q.MilliValue()
		}
		if q, ok := ct.Usage[corev1.ResourceMemory]; ok {
			u.MemoryBytes = q.Value()
		}
		out.Containers = append(out.Containers, u)
	}
	sort.Slice(out.Containers, func(i, j int) bool { return out.Containers[i].Name < out.Containers[j].Name })
	return out, nil
}

// PodEnv resolves the environment of one container of a pod, init containers
// included. ConfigMap references are resolved to their values. Secret
// references carry the Secret name and key only; SecretValue reads a value
// when the user reveals it. envFrom sources are expanded to their keys, which
// for a Secret means reading it with the user's credentials; the values are
// discarded. Field references to common pod fields are resolved from the pod.
func (c *Core) PodEnv(ctx context.Context, ref api.ObjectRef, container string) (api.ContainerEnv, error) {
	ctx = withOp(ctx, "pod env")
	cl, ref, pod, err := c.getPod(ctx, ref)
	if err != nil {
		return api.ContainerEnv{}, err
	}
	for i, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for j := range list {
			if list[j].Name == container {
				r := &envResolver{ctx: ctx, cl: cl, ns: ref.Namespace, configMaps: map[string]*corev1.ConfigMap{}, secretKeys: map[string][]string{}, errs: map[string]*api.Error{}}
				return containerEnv(cl, ref.Context, pod, &list[j], i == 0, r), nil
			}
		}
	}
	return api.ContainerEnv{}, &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("pod %s has no container %q", ref.Name, container)}
}

// podEnvs returns the environment of every container of a pod, init
// containers first, from the spec alone, for the overview.
func podEnvs(cl *cluster, context string, pod *corev1.Pod) []api.ContainerEnv {
	out := []api.ContainerEnv{}
	for i, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for j := range list {
			out = append(out, containerEnv(cl, context, pod, &list[j], i == 0, nil))
		}
	}
	return out
}

// containerEnv builds the environment of one container. With a resolver it
// reads ConfigMaps and expands envFrom sources; without one it uses the spec only.
func containerEnv(cl *cluster, context string, pod *corev1.Pod, ct *corev1.Container, init bool, r *envResolver) api.ContainerEnv {
	link := func(src api.EnvSource, name string) *api.ObjectRef {
		gvr := gvrConfigMaps
		if src == api.EnvSecret {
			gvr = gvrSecrets
		}
		if _, ok := cl.resolve(gvr); !ok || name == "" {
			return nil
		}
		return &api.ObjectRef{Context: context, GVR: gvr, Namespace: pod.Namespace, Name: name}
	}
	out := api.ContainerEnv{Container: ct.Name, Init: init, Resolved: r != nil, Vars: []api.EnvVar{}, EnvFrom: []api.EnvFromSource{}}
	for _, ef := range ct.EnvFrom {
		src := api.EnvFromSource{Prefix: ef.Prefix}
		switch {
		case ef.ConfigMapRef != nil:
			src.Source, src.Name, src.Optional = api.EnvConfigMap, ef.ConfigMapRef.Name, ptrTrue(ef.ConfigMapRef.Optional)
		case ef.SecretRef != nil:
			src.Source, src.Name, src.Optional = api.EnvSecret, ef.SecretRef.Name, ptrTrue(ef.SecretRef.Optional)
		default:
			continue
		}
		src.Link = link(src.Source, src.Name)
		var keys []string
		var values map[string]string
		switch {
		case r != nil && src.Source == api.EnvConfigMap:
			cm, err := r.configMap(src.Name)
			src.Error = err
			if cm != nil {
				values = cm.Data
				for k := range cm.Data {
					keys = append(keys, k)
				}
			}
		case r != nil:
			keys, src.Error = r.secretKeyList(src.Name)
		}
		sort.Strings(keys)
		src.Keys = len(keys)
		out.EnvFrom = append(out.EnvFrom, src)
		for _, k := range keys {
			v := api.EnvVar{Name: ef.Prefix + k, Source: src.Source, RefName: src.Name, RefKey: k, Optional: src.Optional, EnvFrom: true, Link: src.Link}
			if src.Source == api.EnvConfigMap {
				v.Value = values[k]
				v.Description = "envFrom configMap " + src.Name
			} else {
				v.Description = "envFrom secret " + src.Name
			}
			out.Vars = append(out.Vars, v)
		}
	}
	for _, e := range ct.Env {
		v := envVar(r, pod, ct, e)
		if v.Source == api.EnvConfigMap || v.Source == api.EnvSecret {
			v.Link = link(v.Source, v.RefName)
		}
		out.Vars = append(out.Vars, v)
	}
	// The kubelet applies entries in order, so a later entry with the same name wins.
	last := map[string]int{}
	for i, v := range out.Vars {
		last[v.Name] = i
	}
	for i := range out.Vars {
		out.Vars[i].Overridden = last[out.Vars[i].Name] != i
	}
	return out
}

func ptrTrue(b *bool) bool { return b != nil && *b }

// envResolver reads the ConfigMaps and Secrets a container references, each once.
type envResolver struct {
	ctx        context.Context
	cl         *cluster
	ns         string
	configMaps map[string]*corev1.ConfigMap
	secretKeys map[string][]string
	errs       map[string]*api.Error
}

func (r *envResolver) configMap(name string) (*corev1.ConfigMap, *api.Error) {
	key := "cm/" + name
	if e := r.errs[key]; e != nil {
		return nil, e
	}
	if cm := r.configMaps[name]; cm != nil {
		return cm, nil
	}
	raw, err := r.cl.readObject(r.ctx, api.ObjectRef{Context: r.cl.name, GVR: gvrConfigMaps, Namespace: r.ns, Name: name})
	if err != nil {
		r.errs[key] = classify(err)
		return nil, r.errs[key]
	}
	var cm corev1.ConfigMap
	if err := json.Unmarshal(raw, &cm); err != nil {
		r.errs[key] = classify(err)
		return nil, r.errs[key]
	}
	r.configMaps[name] = &cm
	return &cm, nil
}

// secretKeyList returns the keys of a Secret. The values are read and dropped.
func (r *envResolver) secretKeyList(name string) ([]string, *api.Error) {
	key := "secret/" + name
	if e := r.errs[key]; e != nil {
		return nil, e
	}
	if keys, ok := r.secretKeys[name]; ok {
		return keys, nil
	}
	raw, err := r.cl.readObject(r.ctx, api.ObjectRef{Context: r.cl.name, GVR: gvrSecrets, Namespace: r.ns, Name: name})
	if err != nil {
		r.errs[key] = classify(err)
		return nil, r.errs[key]
	}
	var s struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		r.errs[key] = classify(err)
		return nil, r.errs[key]
	}
	keys := make([]string, 0, len(s.Data))
	for k := range s.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	r.secretKeys[name] = keys
	return keys, nil
}

// envVar describes one env entry. A nil resolver leaves ConfigMap values unread.
func envVar(r *envResolver, pod *corev1.Pod, ct *corev1.Container, e corev1.EnvVar) api.EnvVar {
	v := api.EnvVar{Name: e.Name, Source: api.EnvValue, Value: e.Value}
	vf := e.ValueFrom
	switch {
	case vf == nil:
	case vf.ConfigMapKeyRef != nil:
		ref := vf.ConfigMapKeyRef
		v.Source, v.RefName, v.RefKey, v.Optional = api.EnvConfigMap, ref.Name, ref.Key, ptrTrue(ref.Optional)
		v.Description = "configMapKeyRef " + ref.Name + "/" + ref.Key
		if r == nil {
			break
		}
		cm, err := r.configMap(ref.Name)
		switch {
		case err != nil:
			v.Error = err
		case !hasKey(cm.Data, ref.Key):
			v.Error = &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("ConfigMap %s has no key %q", ref.Name, ref.Key)}
		default:
			v.Value = cm.Data[ref.Key]
		}
	case vf.SecretKeyRef != nil:
		ref := vf.SecretKeyRef
		v.Source, v.RefName, v.RefKey, v.Optional = api.EnvSecret, ref.Name, ref.Key, ptrTrue(ref.Optional)
		v.Description = "secretKeyRef " + ref.Name + "/" + ref.Key
	case vf.FieldRef != nil:
		v.Source, v.RefKey = api.EnvField, vf.FieldRef.FieldPath
		v.Description = "fieldRef " + vf.FieldRef.FieldPath
		v.Value = podField(pod, vf.FieldRef.FieldPath)
	case vf.ResourceFieldRef != nil:
		ref := vf.ResourceFieldRef
		name := ref.ContainerName
		if name == "" {
			name = ct.Name
		}
		v.Source, v.RefName, v.RefKey = api.EnvResourceField, name, ref.Resource
		v.Description = "resourceFieldRef " + ref.Resource + " of container " + name
		if !ref.Divisor.IsZero() {
			v.Description += " (divisor " + ref.Divisor.String() + ")"
		}
	}
	return v
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

// podField resolves the pod fields that fieldRef supports and the pod object
// already holds. It returns "" for fields known only to the kubelet.
func podField(p *corev1.Pod, path string) string {
	switch path {
	case "metadata.name":
		return p.Name
	case "metadata.namespace":
		return p.Namespace
	case "metadata.uid":
		return string(p.UID)
	case "spec.nodeName":
		return p.Spec.NodeName
	case "spec.serviceAccountName":
		return p.Spec.ServiceAccountName
	case "status.podIP":
		return p.Status.PodIP
	case "status.hostIP":
		return p.Status.HostIP
	}
	for prefix, m := range map[string]map[string]string{"metadata.labels": p.Labels, "metadata.annotations": p.Annotations} {
		if rest, ok := strings.CutPrefix(path, prefix+"['"); ok {
			return m[strings.TrimSuffix(rest, "']")]
		}
	}
	return ""
}

// readSecret reads a Secret with the user's credentials. A forbidden read
// returns a Forbidden error.
func (c *Core) readSecret(ctx context.Context, ref api.ObjectRef) (api.ObjectRef, *corev1.Secret, error) {
	ref.GVR = gvrSecrets
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return ref, nil, err
	}
	raw, err := cl.readObject(ctx, ref)
	if err != nil {
		return ref, nil, classify(err)
	}
	var s corev1.Secret
	if err := json.Unmarshal(raw, &s); err != nil {
		return ref, nil, err
	}
	return ref, &s, nil
}

// SecretValue returns one decoded value of a Secret, for revealing a Secret
// reference in a pod's environment. ref's GVR is ignored.
func (c *Core) SecretValue(ctx context.Context, ref api.ObjectRef, key string) (string, error) {
	ctx = withOp(ctx, "secret")
	_, s, err := c.readSecret(ctx, ref)
	if err != nil {
		return "", err
	}
	v, ok := s.Data[key]
	if !ok {
		return "", &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("Secret %s has no key %q", ref.Name, key)}
	}
	return string(v), nil
}

// SecretData returns the decoded keys and values of a Secret, sorted by key,
// for the Secret detail view. Frontends mask the values until revealed.
// ref's GVR is ignored.
func (c *Core) SecretData(ctx context.Context, ref api.ObjectRef) (api.SecretData, error) {
	ctx = withOp(ctx, "secret")
	ref, s, err := c.readSecret(ctx, ref)
	if err != nil {
		return api.SecretData{}, err
	}
	out := api.SecretData{Ref: ref, Type: string(s.Type), Entries: []api.SecretEntry{}}
	for k, v := range s.Data {
		e := api.SecretEntry{Key: k, Value: string(v)}
		if !utf8.Valid(v) {
			e.Value, e.Binary = base64.StdEncoding.EncodeToString(v), true
		}
		out.Entries = append(out.Entries, e)
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Key < out.Entries[j].Key })
	return out, nil
}
