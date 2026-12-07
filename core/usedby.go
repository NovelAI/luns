package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/NovelAI/luns/core/api"
)

// podSpecHolder is one pod or workload with its pod spec.
type podSpecHolder struct {
	meta *metav1.ObjectMeta
	spec *corev1.PodSpec
	// claimTemplates holds a StatefulSet's volume claim template names.
	claimTemplates []string
}

// usedByKind lists one kind of pod-spec-bearing object a page at a time.
type usedByKind struct {
	kind string
	gvr  api.GVR
	list func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error)
}

// usedByKinds is the scan order, which is also the order of the result.
var usedByKinds = []usedByKind{
	{"Pod", gvrPods, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.CoreV1().Pods(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec}
		}
		return out, l.Continue, nil
	}},
	{"Deployment", api.GVR{Group: "apps", Version: "v1", Resource: "deployments"}, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.AppsV1().Deployments(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec.Template.Spec}
		}
		return out, l.Continue, nil
	}},
	{"StatefulSet", api.GVR{Group: "apps", Version: "v1", Resource: "statefulsets"}, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.AppsV1().StatefulSets(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			s := &l.Items[i]
			h := podSpecHolder{meta: &s.ObjectMeta, spec: &s.Spec.Template.Spec}
			for _, t := range s.Spec.VolumeClaimTemplates {
				h.claimTemplates = append(h.claimTemplates, t.Name)
			}
			out[i] = h
		}
		return out, l.Continue, nil
	}},
	{"DaemonSet", api.GVR{Group: "apps", Version: "v1", Resource: "daemonsets"}, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.AppsV1().DaemonSets(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec.Template.Spec}
		}
		return out, l.Continue, nil
	}},
	{"ReplicaSet", api.GVR{Group: "apps", Version: "v1", Resource: "replicasets"}, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.AppsV1().ReplicaSets(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec.Template.Spec}
		}
		return out, l.Continue, nil
	}},
	{"Job", gvrJobs, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.BatchV1().Jobs(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec.Template.Spec}
		}
		return out, l.Continue, nil
	}},
	{"CronJob", api.GVR{Group: "batch", Version: "v1", Resource: "cronjobs"}, func(ctx context.Context, k kubernetes.Interface, ns string, o metav1.ListOptions) ([]podSpecHolder, string, error) {
		l, err := k.BatchV1().CronJobs(ns).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		out := make([]podSpecHolder, len(l.Items))
		for i := range l.Items {
			out[i] = podSpecHolder{meta: &l.Items[i].ObjectMeta, spec: &l.Items[i].Spec.JobTemplate.Spec.Template.Spec}
		}
		return out, l.Continue, nil
	}},
}

// UsedBy lists the pods and pod-template-bearing workloads (Deployments,
// StatefulSets, DaemonSets, ReplicaSets, Jobs, CronJobs) in the namespace of
// a ConfigMap, Secret, PersistentVolumeClaim, or ServiceAccount that
// reference it, and how. It lists with the user's credentials; a kind the
// user may not list, or that fails to list, is reported in Errors while the
// other kinds are still scanned. It fails as a whole only when the ref is
// not one of those kinds, or when every kind fails and none for lack of permission.
func (c *Core) UsedBy(ctx context.Context, ref api.ObjectRef) (api.UsedByResult, error) {
	ctx = withOp(ctx, "used by")
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return api.UsedByResult{}, err
	}
	switch {
	case ref.GVR.Group != "":
	case ref.GVR.Resource == "configmaps", ref.GVR.Resource == "secrets", ref.GVR.Resource == "persistentvolumeclaims", ref.GVR.Resource == "serviceaccounts":
		return c.usedBy(ctx, cl, ref)
	}
	return api.UsedByResult{}, &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("used by is available for ConfigMaps, Secrets, PersistentVolumeClaims, and ServiceAccounts, not %s", ref.GVR)}
}

func (c *Core) usedBy(ctx context.Context, cl *cluster, ref api.ObjectRef) (api.UsedByResult, error) {
	_, kube, err := cl.clients()
	if err != nil {
		return api.UsedByResult{}, err
	}
	type result struct {
		entries []api.UsedByEntry
		err     error
	}
	results := make([]result, len(usedByKinds))
	var wg sync.WaitGroup
	for i, k := range usedByKinds {
		if _, ok := cl.resolve(k.gvr); !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := metav1.ListOptions{Limit: int64(c.opts.PageSize)}
			for {
				items, cont, err := k.list(ctx, kube, ref.Namespace, opts)
				if err != nil {
					results[i] = result{err: err}
					return
				}
				for _, h := range items {
					usages := podSpecUsages(ref.GVR.Resource, ref.Name, k.kind, h)
					if len(usages) == 0 {
						continue
					}
					e := api.UsedByEntry{Ref: api.ObjectRef{Context: ref.Context, GVR: k.gvr, Namespace: h.meta.Namespace, Name: h.meta.Name}, Kind: k.kind, Usages: usages}
					for _, o := range h.meta.OwnerReferences {
						if o.Controller != nil && *o.Controller {
							owner := cl.ownerRef(h.meta.Namespace, o)
							e.Owner = &owner
						}
					}
					results[i].entries = append(results[i].entries, e)
				}
				if cont == "" {
					return
				}
				opts.Continue = cont
			}
		}()
	}
	wg.Wait()
	out := api.UsedByResult{Ref: ref, Entries: []api.UsedByEntry{}}
	var firstErr error
	forbidden, failed, scanned := false, 0, 0
	for i, r := range results {
		if r.err == nil {
			sort.Slice(r.entries, func(a, b int) bool { return r.entries[a].Ref.Name < r.entries[b].Ref.Name })
			out.Entries = append(out.Entries, r.entries...)
			scanned++
			continue
		}
		ae := classify(r.err)
		forbidden = forbidden || ae.Kind == api.ErrForbidden
		failed++
		if firstErr == nil {
			firstErr = ae
		}
		out.Errors = append(out.Errors, api.UsedByError{Kind: usedByKinds[i].kind, GVR: usedByKinds[i].gvr, Error: *ae})
	}
	if failed > 0 && scanned == 0 && !forbidden {
		return api.UsedByResult{}, firstErr
	}
	return out, nil
}

// containerRefs is the part of a container that can reference an object.
type containerRefs struct {
	name    string
	env     []corev1.EnvVar
	envFrom []corev1.EnvFromSource
	mounts  []corev1.VolumeMount
}

func podContainers(spec *corev1.PodSpec) []containerRefs {
	var out []containerRefs
	for _, c := range spec.InitContainers {
		out = append(out, containerRefs{c.Name, c.Env, c.EnvFrom, c.VolumeMounts})
	}
	for _, c := range spec.Containers {
		out = append(out, containerRefs{c.Name, c.Env, c.EnvFrom, c.VolumeMounts})
	}
	for _, c := range spec.EphemeralContainers {
		out = append(out, containerRefs{c.Name, c.Env, c.EnvFrom, c.VolumeMounts})
	}
	return out
}

// podSpecUsages returns the references from one pod spec to the object of
// the given resource and name.
func podSpecUsages(resource, name, kind string, h podSpecHolder) []api.Usage {
	spec := h.spec
	containers := podContainers(spec)
	var out []api.Usage
	// volume adds a usage per container that mounts the volume, or one
	// without a container when none does.
	volume := func(k api.UsageKind, vol string, keys []string) {
		key := strings.Join(keys, ", ")
		n := len(out)
		for _, c := range containers {
			for _, m := range c.mounts {
				if m.Name == vol {
					out = append(out, api.Usage{Kind: k, Container: c.name, Name: vol, Key: key})
					break
				}
			}
		}
		if len(out) == n {
			out = append(out, api.Usage{Kind: k, Name: vol, Key: key})
		}
	}
	keysOf := func(items []corev1.KeyToPath) []string {
		var ks []string
		for _, it := range items {
			ks = append(ks, it.Key)
		}
		return ks
	}
	switch resource {
	case "configmaps", "secrets":
		secret := resource == "secrets"
		for _, c := range containers {
			for _, e := range c.env {
				if vf := e.ValueFrom; vf != nil {
					if !secret && vf.ConfigMapKeyRef != nil && vf.ConfigMapKeyRef.Name == name {
						out = append(out, api.Usage{Kind: api.UsageEnv, Container: c.name, Name: e.Name, Key: vf.ConfigMapKeyRef.Key})
					}
					if secret && vf.SecretKeyRef != nil && vf.SecretKeyRef.Name == name {
						out = append(out, api.Usage{Kind: api.UsageEnv, Container: c.name, Name: e.Name, Key: vf.SecretKeyRef.Key})
					}
				}
			}
			for _, ef := range c.envFrom {
				if (!secret && ef.ConfigMapRef != nil && ef.ConfigMapRef.Name == name) || (secret && ef.SecretRef != nil && ef.SecretRef.Name == name) {
					out = append(out, api.Usage{Kind: api.UsageEnvFrom, Container: c.name, Name: ef.Prefix})
				}
			}
		}
		for _, v := range spec.Volumes {
			switch {
			case !secret && v.ConfigMap != nil && v.ConfigMap.Name == name:
				volume(api.UsageVolume, v.Name, keysOf(v.ConfigMap.Items))
			case secret && v.Secret != nil && v.Secret.SecretName == name:
				volume(api.UsageVolume, v.Name, keysOf(v.Secret.Items))
			case v.Projected != nil:
				for _, s := range v.Projected.Sources {
					if !secret && s.ConfigMap != nil && s.ConfigMap.Name == name {
						volume(api.UsageProjectedVolume, v.Name, keysOf(s.ConfigMap.Items))
					}
					if secret && s.Secret != nil && s.Secret.Name == name {
						volume(api.UsageProjectedVolume, v.Name, keysOf(s.Secret.Items))
					}
				}
			}
		}
		if secret {
			for _, s := range spec.ImagePullSecrets {
				if s.Name == name {
					out = append(out, api.Usage{Kind: api.UsageImagePullSecret})
				}
			}
		}
	case "persistentvolumeclaims":
		for _, v := range spec.Volumes {
			switch {
			case v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == name:
				volume(api.UsageVolume, v.Name, nil)
			case v.Ephemeral != nil && kind == "Pod" && h.meta.Name+"-"+v.Name == name:
				// The ephemeral volume controller names the claim <pod>-<volume>.
				volume(api.UsageVolume, v.Name, nil)
			}
		}
		// The StatefulSet controller names claims <template>-<statefulset>-<ordinal>.
		for _, t := range h.claimTemplates {
			if rest, ok := strings.CutPrefix(name, t+"-"+h.meta.Name+"-"); ok && rest != "" && strings.Trim(rest, "0123456789") == "" {
				out = append(out, api.Usage{Kind: api.UsageVolumeClaimTemplate, Name: t})
			}
		}
	case "serviceaccounts":
		sa := spec.ServiceAccountName
		if sa == "" {
			sa = spec.DeprecatedServiceAccount //nolint:staticcheck // older objects may set only this field
		}
		if sa == "" {
			sa = "default"
		}
		if sa == name {
			out = append(out, api.Usage{Kind: api.UsageServiceAccountName})
		}
	}
	return out
}
