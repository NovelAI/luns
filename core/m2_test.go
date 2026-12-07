package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

func ptr[T any](v T) *T { return &v }

// Create and edit run a dry run first, so invalid manifests change nothing.
// An edit based on an old resourceVersion returns the server object and a diff.
// Detail subscriptions stream every change.
func TestDetailCreateEditConflict(t *testing.T) {
	ns := env.Namespace(t, "edit")
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	ctx := context.Background()

	bad := h.c.Create(ctx, "admin", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: "+ns+"\ndata:\n  mode: [1, 2]\n")
	if bad.OK || bad.Error == nil || bad.Error.Kind != api.ErrInvalid {
		t.Fatalf("invalid create: %+v", bad)
	}
	if _, err := env.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "settings", metav1.GetOptions{}); err == nil {
		t.Fatal("dry run failure still created the object")
	}
	created := h.c.Create(ctx, "admin", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: "+ns+"\ndata:\n  mode: fast\n")
	if !created.OK {
		t.Fatalf("create: %+v", created.Error)
	}

	ref := api.ObjectRef{Context: "admin", GVR: api.GVR{Resource: "configmap"}, Namespace: ns, Name: "settings"}
	start := h.mark()
	did, err := h.c.OpenDetail(ref)
	if err != nil {
		t.Fatal(err)
	}
	first := h.waitFor(start, 10*time.Second, "detail", func(e api.Event) bool { return e.Type == api.EvDetail && e.Detail.ID == did && e.Detail.Detail != nil })
	orig := first.Detail.Detail
	if !strings.Contains(orig.YAML, "mode: fast") || strings.Contains(orig.YAML, "managedFields") {
		t.Fatalf("detail yaml:\n%s", orig.YAML)
	}

	res := h.c.Edit(ctx, ref, strings.Replace(orig.YAML, "mode: fast", "mode: [1]", 1), "")
	if res.OK || res.Error.Kind != api.ErrInvalid {
		t.Fatalf("invalid edit: %+v", res)
	}
	start = h.mark()
	res = h.c.Edit(ctx, ref, strings.Replace(orig.YAML, "mode: fast", "mode: slow", 1), "")
	if !res.OK {
		t.Fatalf("edit: %+v", res.Error)
	}
	h.waitFor(start, 10*time.Second, "detail update", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == did && e.Detail.Detail != nil && strings.Contains(e.Detail.Detail.YAML, "mode: slow")
	})

	// orig.YAML still carries the old resourceVersion.
	conflict := h.c.Edit(ctx, ref, strings.Replace(orig.YAML, "mode: fast", "mode: other", 1), "")
	if conflict.OK || conflict.Error.Kind != api.ErrConflict {
		t.Fatalf("want conflict: %+v", conflict)
	}
	if !strings.Contains(conflict.Current, "mode: slow") || !strings.Contains(conflict.Diff, "-  mode: slow") || !strings.Contains(conflict.Diff, "+  mode: other") {
		t.Fatalf("conflict current/diff:\n%s\n%s", conflict.Current, conflict.Diff)
	}
	cm, _ := env.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "settings", metav1.GetOptions{})
	if cm.Data["mode"] != "slow" {
		t.Fatalf("conflicting edit overwrote: %v", cm.Data)
	}

	start = h.mark()
	if err := h.c.Delete(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	h.waitFor(start, 10*time.Second, "detail deleted", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == did && e.Detail.Detail != nil && e.Detail.Detail.Deleted
	})
}

// Destructive actions on a protected namespace require the namespace name as
// confirmation; non-destructive actions do not.
func TestProtectedActions(t *testing.T) {
	prod := env.Namespace(t, "prod")
	ctx := context.Background()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "busybox"}}},
			},
		},
	}
	if _, err := env.Kube.AppsV1().Deployments(prod).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "w", Image: "busybox"}}}}
	if _, err := env.Kube.CoreV1().Pods(prod).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	createConfigMaps(t, prod, 1, nil)

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if err := h.c.SetConfig(api.Config{Highlight: []api.HighlightRule{{Context: "*", Namespaces: []string{prod}, Color: "#f00", Protected: true}}}); err != nil {
		t.Fatal(err)
	}
	depRef := api.ObjectRef{Context: "admin", GVR: gvrDeployments, Namespace: prod, Name: "api"}
	wantProtected := func(err error) {
		t.Helper()
		ae, ok := err.(*api.Error)
		if !ok || ae.Kind != api.ErrProtected || ae.Detail != prod {
			t.Fatalf("want protected error naming %s, got %v", prod, err)
		}
	}

	if err := h.c.Scale(ctx, depRef, 3, ""); err != nil {
		t.Fatalf("scale up should not need confirmation: %v", err)
	}
	wantProtected(h.c.Scale(ctx, depRef, 0, ""))
	if err := h.c.Scale(ctx, depRef, 0, prod); err != nil {
		t.Fatal(err)
	}
	d, _ := env.Kube.AppsV1().Deployments(prod).Get(ctx, "api", metav1.GetOptions{})
	if *d.Spec.Replicas != 0 {
		t.Fatalf("replicas %d", *d.Spec.Replicas)
	}

	if err := h.c.Restart(ctx, depRef); err != nil {
		t.Fatal(err)
	}
	d, _ = env.Kube.AppsV1().Deployments(prod).Get(ctx, "api", metav1.GetOptions{})
	if d.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] == "" {
		t.Fatal("restart annotation missing")
	}

	cmRef := api.ObjectRef{Context: "admin", GVR: gvrConfigMaps, Namespace: prod, Name: "cm-00000"}
	wantProtected(h.c.Delete(ctx, cmRef, ""))
	det, err := h.c.Get(ctx, cmRef)
	if err != nil {
		t.Fatal(err)
	}
	if res := h.c.Edit(ctx, cmRef, det.YAML, ""); res.OK || res.Error.Kind != api.ErrProtected {
		t.Fatalf("protected edit without confirmation: %+v", res)
	}
	if res := h.c.Edit(ctx, cmRef, det.YAML, prod); !res.OK {
		t.Fatalf("confirmed edit: %+v", res.Error)
	}
	if err := h.c.Delete(ctx, cmRef, prod); err != nil {
		t.Fatal(err)
	}

	podRef := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: prod, Name: "worker"}
	wantProtected(h.c.Evict(ctx, podRef, ""))
	if err := h.c.Evict(ctx, podRef, prod); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "evicted pod gone", func() bool {
		_, err := env.Kube.CoreV1().Pods(prod).Get(ctx, "worker", metav1.GetOptions{})
		return err != nil
	})
}

// Drain cordons the node, evicts regular pods, skips DaemonSet pods, retries a
// PDB-blocked pod until the PDB allows it, and reports per-pod progress.
func TestDrain(t *testing.T) {
	ns := env.Namespace(t, "drain")
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{GenerateName: "gpu-node-"}}
	node, err := env.Kube.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Kube.CoreV1().Nodes().Delete(context.Background(), node.Name, metav1.DeleteOptions{}) })
	mkPod := func(name string, labels map[string]string, owners []metav1.OwnerReference) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, OwnerReferences: owners},
			Spec: corev1.PodSpec{
				NodeName: node.Name, TerminationGracePeriodSeconds: ptr(int64(0)),
				Containers: []corev1.Container{{Name: "c", Image: "busybox"}},
			},
		}
		p, err := env.Kube.CoreV1().Pods(ns).Create(ctx, p, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Pending pods bypass PDBs during eviction; envtest has no kubelet to run them.
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if _, err := env.Kube.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mkPod("plain", nil, nil)
	mkPod("guarded", map[string]string{"app": "guarded"}, nil)
	mkPod("agent", nil, []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "agent", UID: "00000000-0000-0000-0000-000000000001", Controller: ptr(true)}})
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "guard"},
		Spec:       policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr(intstr.FromInt32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "guarded"}}},
	}
	pdb, err = env.Kube.PolicyV1().PodDisruptionBudgets(ns).Create(ctx, pdb, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// envtest has no disruption controller; set the status it would compute.
	pdb.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: pdb.Generation, DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1}
	if _, err := env.Kube.PolicyV1().PodDisruptionBudgets(ns).UpdateStatus(ctx, pdb, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if err := h.c.SetConfig(api.Config{Highlight: []api.HighlightRule{{Context: "admin", Namespaces: []string{ns}, Protected: true}}}); err != nil {
		t.Fatal(err)
	}
	old := core.DrainTimeout
	core.DrainTimeout = time.Minute
	t.Cleanup(func() { core.DrainTimeout = old })

	if _, err := h.c.Drain(ctx, "admin", node.Name, ""); err == nil || err.(*api.Error).Kind != api.ErrProtected {
		t.Fatalf("drain over protected pods without confirmation: %v", err)
	}
	start := h.mark()
	id, err := h.c.Drain(ctx, "admin", node.Name, node.Name)
	if err != nil {
		t.Fatal(err)
	}
	podState := func(st *api.DrainStatus, pod string) string {
		for _, p := range st.Pods {
			if p.Pod == pod {
				return p.State
			}
		}
		return ""
	}
	h.waitFor(start, 30*time.Second, "plain evicted and guarded blocked", func(e api.Event) bool {
		return e.Type == api.EvDrain && e.Drain.ID == id && podState(e.Drain, "plain") == "Evicted" && podState(e.Drain, "guarded") == "Blocked"
	})
	n, _ := env.Kube.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if !n.Spec.Unschedulable {
		t.Fatal("node not cordoned")
	}
	if err := env.Kube.PolicyV1().PodDisruptionBudgets(ns).Delete(ctx, "guard", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	done := h.waitFor(start, 30*time.Second, "drain done", func(e api.Event) bool {
		return e.Type == api.EvDrain && e.Drain.ID == id && e.Drain.Done
	})
	if done.Drain.Error != nil || podState(done.Drain, "guarded") != "Evicted" || podState(done.Drain, "agent") != "Skipped" {
		t.Fatalf("drain result %+v", done.Drain)
	}
	if _, err := env.Kube.CoreV1().Pods(ns).Get(ctx, "agent", metav1.GetOptions{}); err != nil {
		t.Fatal("DaemonSet pod was removed")
	}
	if err := h.c.Cordon(ctx, "admin", node.Name, false); err != nil {
		t.Fatal(err)
	}
	n, _ = env.Kube.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if n.Spec.Unschedulable {
		t.Fatal("uncordon failed")
	}
}
