package core_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/internal/testenv"
)

var gvrFakePodMetrics = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}

// installFakeMetricsAPI serves pods.metrics.k8s.io from a CRD, because envtest
// runs no metrics-server. PodMetrics objects then are custom resources with
// the same top-level fields. The returned function removes the CRD and waits
// until discovery drops the group; the cleanup calls it too, so later tests
// see a cluster without the metrics API again.
func installFakeMetricsAPI(t *testing.T) (remove func()) {
	t.Helper()
	ctx := context.Background()
	ext := apiextclient.NewForConfigOrDie(env.Config)
	crd := &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "pods.metrics.k8s.io", Annotations: map[string]string{"api-approved.kubernetes.io": "unapproved, test only"}},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "metrics.k8s.io",
			Names: apiextv1.CustomResourceDefinitionNames{Plural: "pods", Singular: "podmetrics", Kind: "PodMetrics", ListKind: "PodMetricsList"},
			Scope: apiextv1.NamespaceScoped,
			Versions: []apiextv1.CustomResourceDefinitionVersion{{
				Name: "v1beta1", Served: true, Storage: true,
				Schema: &apiextv1.CustomResourceValidation{OpenAPIV3Schema: &apiextv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr(true)}},
			}},
		},
	}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	served := func() bool {
		l, err := env.Kube.Discovery().ServerResourcesForGroupVersion("metrics.k8s.io/v1beta1")
		return err == nil && slices.ContainsFunc(l.APIResources, func(r metav1.APIResource) bool { return r.Name == "pods" })
	}
	remove = func() {
		_ = ext.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, crd.Name, metav1.DeleteOptions{})
		eventually(t, time.Minute, "metrics API removed", func() bool { return !served() })
	}
	t.Cleanup(remove)
	eventually(t, 30*time.Second, "metrics API served", served)
	return remove
}

// setUsage writes a PodMetrics object with one container per usage pair.
func setUsage(t *testing.T, ns, pod string, usage ...[2]string) {
	t.Helper()
	var cts []any
	for i, u := range usage {
		cts = append(cts, map[string]any{"name": "c" + string(rune('0'+i)), "usage": map[string]any{"cpu": u[0], "memory": u[1]}})
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata":  map[string]any{"name": pod, "namespace": ns},
		"timestamp": time.Now().UTC().Format(time.RFC3339), "window": "15s",
		"containers": cts,
	}}
	res := dynamic.NewForConfigOrDie(env.Config).Resource(gvrFakePodMetrics).Namespace(ns)
	ctx := context.Background()
	var err error
	if cur, gerr := res.Get(ctx, pod, metav1.GetOptions{}); gerr == nil {
		obj.SetResourceVersion(cur.GetResourceVersion())
		_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
	} else {
		_, err = res.Create(ctx, obj, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// On a cluster that serves PodMetrics, Pods views get CPU and MEM columns
// after Restarts, summed over containers and formatted, with empty cells for
// pods without a sample. A Pods view opened before the cluster served the
// API gains the columns when discovery does, and loses them when the API
// goes, without reopening. Sorting is numeric, polls update the rows, a user
// who may not list cluster-wide gets values through per-namespace lists, and
// polling stops when the last Pods view of a context closes or the API goes.
func TestPodUsageColumns(t *testing.T) {
	ns := env.Namespace(t, "usage")
	for _, n := range []string{"small", "big", "none"} {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: n}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}}}
		if _, err := env.Kube.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "limited", testenv.ReaderRole, ns))
	kc := env.NewKubeconfig().Admin("admin", "").
		Exec("limited", "", env.Plugin(t), "token", tokenFile).Namespace("limited", ns).
		Write(t, t.TempDir())
	h := newHarness(t, kc, func(o *core.Options) { o.PodMetricsInterval = 200 * time.Millisecond })
	usage := func(id api.ViewID) [][3]string {
		st, err := h.c.ViewStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		ci, mi := colIndex(st, "CPU"), colIndex(st, "MEM")
		var out [][3]string
		for _, r := range h.rows(id).Rows {
			if ci < 0 || mi < 0 {
				return nil
			}
			out = append(out, [3]string{r.Ref.Name, r.Cells[ci].Text, r.Cells[mi].Text})
		}
		return out
	}
	waitUsage := func(id api.ViewID, desc string, want ...[3]string) {
		t.Helper()
		eventually(t, 10*time.Second, desc, func() bool { return slices.Equal(usage(id), want) })
	}

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrPods, Namespaces: []string{ns}, Sort: api.SortSpec{Column: "CPU", Desc: true}})
	st := h.waitView(start, id, api.ViewSynced, 30*time.Second)
	cells := len(h.rows(id).Rows[0].Cells)
	if colIndex(st, "CPU") >= 0 || colIndex(st, "MEM") >= 0 {
		t.Fatalf("columns without the metrics API %+v", st.Columns)
	}
	remove := installFakeMetricsAPI(t)
	setUsage(t, ns, "small", [2]string{"100m", "64Mi"}, [2]string{"150m", "448Mi"})
	setUsage(t, ns, "big", [2]string{"1500m", "1288490189"})
	eventually(t, 30*time.Second, "CPU and MEM columns after discovery gained the metrics API", func() bool {
		st = must(h.c.ViewStatus(id))
		return colIndex(st, "CPU") >= 0 && st.State == api.ViewSynced
	})
	ri, ci, mi := colIndex(st, "Restarts"), colIndex(st, "CPU"), colIndex(st, "MEM")
	if ci != ri+1 || mi != ri+2 || st.Columns[ci].Wide || st.Columns[mi].Wide || st.Columns[ci].Kind != api.CellQuantity {
		t.Fatalf("columns %+v", st.Columns)
	}
	waitUsage(id, "usage, highest CPU first",
		[3]string{"big", "1.5", "1.2Gi"}, [3]string{"small", "250m", "512Mi"}, [3]string{"none", "", ""})

	// A later poll changes the values and the order.
	setUsage(t, ns, "small", [2]string{"1", "64Mi"}, [2]string{"1000m", "448Mi"})
	waitUsage(id, "updated usage",
		[3]string{"small", "2", "512Mi"}, [3]string{"big", "1.5", "1.2Gi"}, [3]string{"none", "", ""})
	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{ns}, Sort: api.SortSpec{Column: "MEM"}}); err != nil {
		t.Fatal(err)
	}
	waitUsage(id, "ascending memory, no sample first",
		[3]string{"none", "", ""}, [3]string{"small", "2", "512Mi"}, [3]string{"big", "1.5", "1.2Gi"})

	// The limited user may not list pods or PodMetrics cluster-wide; the
	// view and the poller both fall back to the context namespace.
	start = h.mark()
	lim, _ := h.c.OpenView(api.ViewSpec{Context: "limited", GVR: gvrPods, Sort: api.SortSpec{Column: "Name"}})
	h.waitView(start, lim, api.ViewSynced, 30*time.Second)
	waitUsage(lim, "usage through per-namespace lists",
		[3]string{"big", "1.5", "1.2Gi"}, [3]string{"none", "", ""}, [3]string{"small", "2", "512Mi"})

	if running, _ := core.PodMetricsPolls(h.c, "limited"); !running {
		t.Fatal("limited: poller not running with a Pods view open")
	}
	h.c.CloseView(lim)
	running, polls := core.PodMetricsPolls(h.c, "limited")
	time.Sleep(time.Second)
	if _, later := core.PodMetricsPolls(h.c, "limited"); running || later != polls {
		t.Fatalf("limited: polling continued after the last Pods view closed: %v, %d then %d polls", running, polls, later)
	}

	// Removing the metrics API removes the columns from the open view and stops its poller.
	if running, _ := core.PodMetricsPolls(h.c, "admin"); !running {
		t.Fatal("admin: poller not running with a Pods view open")
	}
	remove()
	eventually(t, 30*time.Second, "the columns gone after discovery lost the metrics API", func() bool {
		st := must(h.c.ViewStatus(id))
		rows := h.rows(id).Rows
		return colIndex(st, "CPU") < 0 && colIndex(st, "MEM") < 0 && st.State == api.ViewSynced && len(rows) == 3 && len(rows[0].Cells) == cells
	})
	running, polls = core.PodMetricsPolls(h.c, "admin")
	time.Sleep(time.Second)
	if _, later := core.PodMetricsPolls(h.c, "admin"); running || later != polls {
		t.Fatalf("admin: polling continued after the metrics API went: %v, %d then %d polls", running, polls, later)
	}
	h.c.CloseView(id)
}
