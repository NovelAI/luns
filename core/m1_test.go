package core_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/internal/testenv"
)

// A 5000-object list reports determinate progress, shows no rows before it is
// Synced, and then shows every object. A label-selected list reports progress
// without a total.
func TestListProgressAndSync(t *testing.T) {
	ns := env.Namespace(t, "progress")
	// The label value is the namespace, so repeated runs against the same API server stay separate.
	createConfigMaps(t, ns, 5000, map[string]string{"batch": ns})
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	// A local API server lists 5000 objects faster than the default 100ms coalesce interval.
	h := newHarness(t, kc, func(o *core.Options) { o.PageSize = 250; o.ViewCoalesce = time.Millisecond })

	start := h.mark()
	byName := api.SortSpec{Column: "Name"}
	id, err := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}, Sort: byName})
	if err != nil {
		t.Fatal(err)
	}
	h.waitView(start, id, api.ViewSynced, 60*time.Second)

	var loaded []int
	synced := false
	for _, ev := range h.events(start) {
		switch {
		case ev.Type == api.EvViewStatus && ev.ViewStatus.ID == id:
			st := ev.ViewStatus
			if st.State == api.ViewLoading && st.Progress.Loaded > 0 {
				if st.Progress.Total < 5000 {
					t.Fatalf("loading total %d, want >= 5000", st.Progress.Total)
				}
				loaded = append(loaded, st.Progress.Loaded)
			}
			if st.State == api.ViewSynced {
				synced = true
			}
		case ev.Type == api.EvViewChanged && ev.ViewChanged.ID == id && ev.ViewChanged.Total > 0 && !synced:
			t.Fatalf("rows published before Synced: %+v", ev.ViewChanged)
		}
	}
	if len(loaded) < 3 || !slices.IsSorted(loaded) {
		t.Fatalf("progress not increasing over pages: %v", loaded)
	}
	w := h.rows(id)
	if w.Total != 5000 || w.Rows[0].Ref.Name != "cm-00000" || w.Rows[4999].Ref.Name != "cm-04999" {
		t.Fatalf("got %d rows, first %q", w.Total, w.Rows[0].Ref.Name)
	}

	start = h.mark()
	sel, err := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, LabelSelector: "batch=" + ns})
	if err != nil {
		t.Fatal(err)
	}
	h.waitView(start, sel, api.ViewSynced, 60*time.Second)
	for _, ev := range h.events(start) {
		// While pages are still arriving the total is unknown. Once the list is complete the view can
		// report Loading at 5000/5000 for the moment it takes to build its rows.
		if ev.Type == api.EvViewStatus && ev.ViewStatus.ID == sel && ev.ViewStatus.State == api.ViewLoading &&
			ev.ViewStatus.Progress.Loaded < 5000 && ev.ViewStatus.Progress.Total != 0 {
			t.Fatalf("label-selected list reported a total while paging: %+v", ev.ViewStatus.Progress)
		}
	}
	if got := h.rows(sel).Total; got != 5000 {
		t.Fatalf("label-selected view has %d rows", got)
	}

	// Reopening a closed view, as a GUI tab switch does, reuses the source within its grace
	// period: the first status is Synced and arrives before the view's 1 s status tick.
	h.c.CloseView(id)
	start = h.mark()
	reopened, err := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}, Sort: byName})
	if err != nil {
		t.Fatal(err)
	}
	first := h.waitFor(start, 900*time.Millisecond, "first status of the reopened view", func(ev api.Event) bool {
		return ev.Type == api.EvViewStatus && ev.ViewStatus.ID == reopened
	})
	if first.ViewStatus.State != api.ViewSynced {
		t.Fatalf("reopened view started in %s, want Synced", first.ViewStatus.State)
	}
	// Seq follows the order statuses are computed: published statuses increase, and a status read
	// afterwards is newer than all of them.
	var last uint64
	for _, ev := range h.events(start) {
		if ev.Type == api.EvViewStatus && ev.ViewStatus.ID == reopened {
			if ev.ViewStatus.Seq <= last {
				t.Fatalf("status seq %d after %d", ev.ViewStatus.Seq, last)
			}
			last = ev.ViewStatus.Seq
		}
	}
	if st, err := h.c.ViewStatus(reopened); err != nil || st.Seq <= last {
		t.Fatalf("status read after events has seq %d, last event %d (%v)", st.Seq, last, err)
	}
	if got := h.rows(reopened).Total; got != 5000 {
		t.Fatalf("reopened view has %d rows", got)
	}
}

// Cutting the connection moves a synced view to Stale with a data age and the
// cluster to Degraded. Changes made during the outage appear after reconnect.
func TestStaleAndReconnect(t *testing.T) {
	ns := env.Namespace(t, "stale")
	createConfigMaps(t, ns, 3, nil)
	proxy := env.NewProxy(t)
	kc := env.NewKubeconfig().Admin("flaky", proxy.URL()).Write(t, t.TempDir())
	h := newHarness(t, kc, nil)

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{Context: "flaky", GVR: gvrConfigMaps, Namespaces: []string{ns}})
	h.waitView(start, id, api.ViewSynced, 30*time.Second)

	start = h.mark()
	proxy.SetDown(true)
	st := h.waitView(start, id, api.ViewStale, 30*time.Second)
	if st.StaleSince == nil || st.Error == nil || st.Error.Kind != api.ErrUnreachable {
		t.Fatalf("stale status missing age or error: %+v", st)
	}
	h.waitContext(start, "flaky", api.ClusterDegraded, 10*time.Second)
	if got := h.rows(id).Total; got != 3 {
		t.Fatalf("stale view lost rows: %d", got)
	}

	_, err := env.Kube.CoreV1().ConfigMaps(ns).Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "during-outage"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	start = h.mark()
	proxy.SetDown(false)
	h.waitView(start, id, api.ViewSynced, 30*time.Second)
	h.waitContext(start, "flaky", api.ClusterReady, 10*time.Second)
	eventually(t, 10*time.Second, "outage change visible", func() bool {
		return slices.Contains(names(h.rows(id)), "during-outage")
	})
}

// A revoked token moves the cluster to Failed(Auth) with a message, and the
// view to Failed instead of staying in Loading.
func TestAuthRevoked(t *testing.T) {
	ns := env.Namespace(t, "revoke")
	createConfigMaps(t, ns, 2, nil)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "viewer", testenv.ReaderRole))
	proxy := env.NewProxy(t)
	kc := env.NewKubeconfig().Exec("sa", proxy.URL(), env.Plugin(t), "token", tokenFile).Write(t, t.TempDir())
	h := newHarness(t, kc, nil)

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{Context: "sa", GVR: gvrConfigMaps, Namespaces: []string{ns}})
	h.waitView(start, id, api.ViewSynced, 30*time.Second)

	if err := env.Kube.CoreV1().ServiceAccounts(ns).Delete(context.Background(), "viewer", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// The API server caches token authentication for a few seconds.
	tokenCfg := rest.AnonymousClientConfig(env.Config)
	tokenCfg.BearerToken = strings.TrimSpace(readFile(t, tokenFile))
	tokenClient := kubernetes.NewForConfigOrDie(tokenCfg)
	eventually(t, 30*time.Second, "token rejected", func() bool {
		_, err := tokenClient.CoreV1().ConfigMaps(ns).List(context.Background(), metav1.ListOptions{})
		return apierrors.IsUnauthorized(err)
	})
	start = h.mark()
	proxy.Cut() // Existing watches stay authenticated; force a reconnect.
	info := h.waitContext(start, "sa", api.ClusterFailed, 30*time.Second)
	if info.Error == nil || info.Error.Kind != api.ErrAuth || !strings.Contains(info.Error.Message, "401") {
		t.Fatalf("want auth error, got %+v", info.Error)
	}
	st := h.waitView(start, id, api.ViewFailed, 10*time.Second)
	if st.Error.Kind != api.ErrAuth {
		t.Fatalf("view error %+v", st.Error)
	}
	if got := h.rows(id).Total; got != 2 {
		t.Fatalf("failed view should keep last rows, has %d", got)
	}
}

// A hanging browser-login plugin moves its cluster to AuthWaiting with a
// message, then to Failed(Auth) with the plugin's stderr. Another cluster in the
// same core stays Ready and serves views the whole time.
func TestHangingPluginIsolated(t *testing.T) {
	kc := env.NewKubeconfig().
		Admin("good", "").
		Exec("sso", "", env.Plugin(t), "oidc-login", "get-token", "hang").
		Write(t, t.TempDir())
	h := newHarness(t, kc, func(o *core.Options) {
		o.AuthWaitDelay = 200 * time.Millisecond
		o.InteractiveAuthTimeout = 3 * time.Second
		o.RetryBase = 10 * time.Second
	})
	start := h.mark()
	good, _ := h.c.OpenView(api.ViewSpec{Context: "good", GVR: api.GVR{Version: "v1", Resource: "namespaces"}})
	h.waitView(start, good, api.ViewSynced, 30*time.Second)

	start = h.mark()
	sso, _ := h.c.OpenView(api.ViewSpec{Context: "sso", GVR: gvrConfigMaps})
	waiting := h.waitContext(start, "sso", api.ClusterAuthWaiting, 10*time.Second)
	if !strings.Contains(waiting.AuthMessage, "Waiting for browser login") {
		t.Fatalf("auth message %q", waiting.AuthMessage)
	}
	h.waitView(start, sso, api.ViewAuthWaiting, 5*time.Second)
	failed := h.waitContext(start, "sso", api.ClusterFailed, 10*time.Second)
	if failed.Error == nil || failed.Error.Kind != api.ErrAuth || !strings.Contains(failed.Error.Message, "timed out") || !strings.Contains(failed.Error.Detail, "waiting forever") {
		t.Fatalf("want timeout with stderr, got %+v", failed.Error)
	}
	if failed.RetryAt == nil {
		t.Fatal("failed context has no retry time")
	}
	h.waitView(start, sso, api.ViewFailed, 5*time.Second)
	for _, ev := range h.events(start) {
		if ev.Type == api.EvContext && ev.Context.Name == "good" && ev.Context.State != api.ClusterReady {
			t.Fatalf("good cluster left Ready: %+v", ev.Context)
		}
	}
	if st, _ := h.c.ViewStatus(good); st.State != api.ViewSynced {
		t.Fatalf("good view %s", st.State)
	}
}

// Creating a CRD makes it appear in discovery; its view uses the CRD's printer columns.
func TestCRDDiscoveryAndColumns(t *testing.T) {
	// Delaying core's first CRD list puts the CRD's creation between the first discovery fetch and
	// that list, where it produces no watch event. Discovery must still pick it up.
	core.SetCRDListDelay(3 * time.Second)
	t.Cleanup(func() { core.SetCRDListDelay(0) })
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if _, err := h.c.Resources(context.Background(), "admin"); err != nil {
		t.Fatal(err)
	}
	ext := apiextclient.NewForConfigOrDie(env.Config)
	crd := &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.luns.test"},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "luns.test",
			Names: apiextv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList", ShortNames: []string{"wdg"}},
			Scope: apiextv1.NamespaceScoped,
			Versions: []apiextv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextv1.CustomResourceValidation{OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextv1.JSONSchemaProps{"spec": {Type: "object", Properties: map[string]apiextv1.JSONSchemaProps{
						"size":  {Type: "integer"},
						"color": {Type: "string"},
					}}},
				}},
				AdditionalPrinterColumns: []apiextv1.CustomResourceColumnDefinition{
					{Name: "Size", Type: "integer", JSONPath: ".spec.size"},
					{Name: "Color", Type: "string", JSONPath: ".spec.color"},
				},
			}},
		},
	}
	start := h.mark()
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(context.Background(), crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ext.ApiextensionsV1().CustomResourceDefinitions().Delete(context.Background(), crd.Name, metav1.DeleteOptions{})
	})
	h.waitFor(start, 30*time.Second, "widgets in discovery", func(e api.Event) bool {
		if e.Type != api.EvResources || e.Resources.Context != "admin" {
			return false
		}
		return slices.ContainsFunc(e.Resources.Resources, func(r api.ResourceKind) bool { return r.Kind == "Widget" })
	})

	ns := env.Namespace(t, "crd")
	dyn := dynamic.NewForConfigOrDie(env.Config)
	w := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "luns.test/v1", "kind": "Widget",
		"metadata": map[string]any{"name": "w1", "namespace": ns},
		"spec":     map[string]any{"size": int64(7), "color": "teal"},
	}}
	if _, err := dyn.Resource(schema.GroupVersionResource{Group: "luns.test", Version: "v1", Resource: "widgets"}).Namespace(ns).Create(context.Background(), w, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	start = h.mark()
	// Resolve by short name, as a user typing "wdg" would.
	id, _ := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: api.GVR{Resource: "wdg"}, Namespaces: []string{ns}})
	st := h.waitView(start, id, api.ViewSynced, 30*time.Second)
	si, ci, ai := colIndex(st, "Size"), colIndex(st, "Color"), colIndex(st, "Age")
	if si < 0 || ci < 0 || ai < 0 || colIndex(st, "Namespace") != 1 {
		t.Fatalf("columns %+v", st.Columns)
	}
	row := h.rows(id).Rows[0]
	if row.Cells[si].Number != 7 || row.Cells[ci].Text != "teal" || row.Cells[ai].Time == nil {
		t.Fatalf("cells %+v", row.Cells)
	}
}

// A user allowed to list configmaps in two namespaces sees Forbidden for the
// cluster-wide view, and merged rows once accessibleNamespaces is configured.
// A context whose kubeconfig sets a namespace lists that namespace without any
// config, and adds it to the configured ones.
func TestForbiddenAndAccessibleNamespaces(t *testing.T) {
	home := env.Namespace(t, "rbac-home")
	a, b, other := env.Namespace(t, "rbac-a"), env.Namespace(t, "rbac-b"), env.Namespace(t, "rbac-other")
	for _, ns := range []string{a, b, other} {
		createConfigMaps(t, ns, 2, nil)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, home, "limited", testenv.ReaderRole, a, b))
	kc := env.NewKubeconfig().
		Exec("limited", "", env.Plugin(t), "token", tokenFile).
		Exec("tenant", "", env.Plugin(t), "token", tokenFile).Namespace("tenant", a).
		Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	nsCount := func(id api.ViewID) map[string]int {
		w := h.rows(id)
		seen := map[string]int{"total": w.Total}
		for _, r := range w.Rows {
			seen[r.Ref.Namespace]++
		}
		return seen
	}

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{Context: "limited", GVR: gvrConfigMaps})
	tenant, _ := h.c.OpenView(api.ViewSpec{Context: "tenant", GVR: gvrConfigMaps})
	st := h.waitView(start, id, api.ViewFailed, 30*time.Second)
	if st.Error.Kind != api.ErrForbidden || !strings.Contains(st.Error.Message, "configmaps") {
		t.Fatalf("want forbidden, got %+v", st.Error)
	}
	h.waitView(start, tenant, api.ViewSynced, 30*time.Second)
	eventually(t, 10*time.Second, "rows from the context namespace", func() bool {
		seen := nsCount(tenant)
		return seen["total"] == 2 && seen[a] == 2
	})

	start = h.mark()
	if err := h.c.SetConfig(api.Config{AccessibleNamespaces: map[string][]string{"limited": {a, b}, "tenant": {b}}}); err != nil {
		t.Fatal(err)
	}
	h.waitView(start, id, api.ViewSynced, 30*time.Second)
	for _, v := range []api.ViewID{id, tenant} {
		eventually(t, 10*time.Second, "rows from both namespaces", func() bool {
			seen := nsCount(v)
			return seen["total"] == 4 && seen[a] == 2 && seen[b] == 2
		})
	}
}

// External edits to the config file apply live; an invalid file keeps the last
// valid rules and reports the error; writes through the API keep comments.
func TestConfigFileLifecycle(t *testing.T) {
	prod, dev := env.Namespace(t, "prod"), env.Namespace(t, "dev")
	createConfigMaps(t, prod, 1, nil)
	createConfigMaps(t, dev, 1, nil)
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	cfgPath := h.c.Config().Path

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{prod, dev}})
	h.waitView(start, id, api.ViewSynced, 30*time.Second)

	highlights := func() map[string]*api.Highlight {
		out := map[string]*api.Highlight{}
		for _, r := range h.rows(id).Rows {
			out[r.Ref.Namespace] = r.Highlight
		}
		return out
	}
	writeFile(t, cfgPath, "# team prod rules\nhighlight:\n  - context: \"*\"\n    namespaces: [\""+prod+"\"]\n    color: \"#ff3b30\"\n    protected: true\n")
	eventually(t, 10*time.Second, "highlight applied", func() bool {
		hl := highlights()
		return hl[prod] != nil && hl[prod].Color == "#ff3b30" && hl[prod].Protected && hl[dev] == nil
	})

	start = h.mark()
	writeFile(t, cfgPath, "highlight: [unclosed\n")
	ev := h.waitFor(start, 10*time.Second, "config error event", func(e api.Event) bool {
		return e.Type == api.EvConfig && e.Config.Error != nil
	})
	if ev.Config.Error.Kind != api.ErrInvalid || len(ev.Config.Config.Highlight) != 1 {
		t.Fatalf("invalid config should keep last rules: %+v", ev.Config)
	}
	if hl := highlights(); hl[prod] == nil {
		t.Fatal("highlight lost after invalid edit")
	}

	writeFile(t, cfgPath, "# team prod rules\nhighlight:\n  - context: \"*\"\n    namespaces: [\""+prod+"\"]\n    color: \"#ff3b30\"\n")
	eventually(t, 10*time.Second, "valid config reloaded", func() bool { return h.c.Config().Error == nil })
	cfg := h.c.Config().Config
	cfg.Highlight[0].Color = "#00ff00"
	if err := h.c.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), "# team prod rules") || !strings.Contains(string(raw), "#00ff00") {
		t.Fatalf("config write lost comment or value:\n%s", raw)
	}
	eventually(t, 10*time.Second, "new colour applied", func() bool {
		hl := highlights()
		return hl[prod] != nil && hl[prod].Color == "#00ff00"
	})
}

// Pod views use curated columns, without CPU and MEM on a cluster without the
// metrics API; sort, namespace filter, and regex search produce the expected
// window; a change to a matching pod emits ViewChanged.
func TestPodViewSortFilterSearch(t *testing.T) {
	ns, other := env.Namespace(t, "pods"), env.Namespace(t, "pods-other")
	mk := func(ns, name string) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PodSpec{NodeName: map[bool]string{true: "node-a"}[ns == other], Containers: []corev1.Container{
				{Name: "app", Image: "busybox"}, {Name: "sidecar", Image: "busybox"},
			}},
		}
		if _, err := env.Kube.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"web-2", "web-10", "db-1", "web-1"} {
		mk(ns, n)
	}
	mk(other, "web-99")
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)

	start := h.mark()
	id, _ := h.c.OpenView(api.ViewSpec{
		Context: "admin", GVR: api.GVR{Resource: "pods"}, Namespaces: []string{ns},
		Sort: api.SortSpec{Column: "Name", Desc: true}, Search: api.SearchSpec{Query: `^web-\d$`, Regex: true},
	})
	st := h.waitView(start, id, api.ViewSynced, 30*time.Second)
	if got := names(h.rows(id)); !slices.Equal(got, []string{"web-2", "web-1"}) {
		t.Fatalf("regex search + desc sort: %v", got)
	}
	ci, si := colIndex(st, "Containers"), colIndex(st, "Status")
	// envtest serves no metrics.k8s.io, so there are no usage columns and no poller.
	if running, polls := core.PodMetricsPolls(h.c, "admin"); colIndex(st, "CPU") >= 0 || colIndex(st, "MEM") >= 0 || running || polls != 0 {
		t.Fatalf("usage columns or poller without the metrics API: %+v %v %d", st.Columns, running, polls)
	}
	row := h.rows(id).Rows[0]
	if cs := row.Cells[ci].Containers; len(cs) != 2 || cs[0].Class != api.StatusPending {
		t.Fatalf("containers cell %+v", row.Cells[ci])
	}
	if row.Cells[si].Text != "Pending" || row.Cells[si].Class != api.StatusPending {
		t.Fatalf("status cell %+v", row.Cells[si])
	}

	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{ns, other}, Search: api.SearchSpec{Query: "WEB"}, Sort: api.SortSpec{Column: "Name"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "natural sort over two namespaces", func() bool {
		return slices.Equal(names(h.rows(id)), []string{"web-1", "web-2", "web-10", "web-99"})
	})

	start = h.mark()
	before := h.rows(id).Version
	pod, _ := env.Kube.CoreV1().Pods(ns).Get(context.Background(), "web-1", metav1.GetOptions{})
	pod.Labels = map[string]string{"touched": "yes"}
	if _, err := env.Kube.CoreV1().Pods(ns).Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.waitFor(start, 10*time.Second, "view changed after update", func(e api.Event) bool {
		return e.Type == api.EvViewChanged && e.ViewChanged.ID == id && e.ViewChanged.Version > before
	})
	if err := h.c.UpdateView(id, api.ViewSpec{Search: api.SearchSpec{Query: "(", Regex: true}}); err == nil {
		t.Fatal("invalid regex accepted")
	}

	// Inverse keeps the rows that do not match. Faults keeps rows with a warn
	// or error cell: none while all pods are pending, then the failed one.
	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{ns}, Search: api.SearchSpec{Query: "^web", Regex: true, Inverse: true}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "inverse search", func() bool { return slices.Equal(names(h.rows(id)), []string{"db-1"}) })
	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{ns}, Faults: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "no faults", func() bool { return h.rows(id).Total == 0 })
	failed, _ := env.Kube.CoreV1().Pods(ns).Get(context.Background(), "web-10", metav1.GetOptions{})
	failed.Status.Phase = corev1.PodFailed
	if _, err := env.Kube.CoreV1().Pods(ns).UpdateStatus(context.Background(), failed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the failed pod as a fault", func() bool { return slices.Equal(names(h.rows(id)), []string{"web-10"}) })

	// A field selector filters on the server, as the TUI's node drill-down does.
	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{ns, other}, FieldSelector: "spec.nodeName=node-a"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "field-selected pods", func() bool { return slices.Equal(names(h.rows(id)), []string{"web-99"}) })

	// A pod bound to a node waits for its kubelet on a normal delete, which
	// envtest lacks; DeleteNow uses grace period 0 and removes it at once.
	ctx := context.Background()
	ref := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: other, Name: "web-99"}
	if err := h.c.Delete(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	if p, err := env.Kube.CoreV1().Pods(other).Get(ctx, "web-99", metav1.GetOptions{}); err != nil || p.DeletionTimestamp == nil {
		t.Fatalf("graceful delete of a bound pod: %v %v", p, err)
	}
	if err := h.c.DeleteNow(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "pod removed by DeleteNow", func() bool { return h.rows(id).Total == 0 })
}

// A view reports Synced only once its rows are built: a long coalesce interval delays the rebuild
// after the source syncs, and the status published meanwhile must not be Synced with no rows.
func TestSyncedOnlyWithRows(t *testing.T) {
	ns := env.Namespace(t, "rowsready")
	createConfigMaps(t, ns, 20, nil)
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, func(o *core.Options) { o.ViewCoalesce = 3 * time.Second })
	start := h.mark()
	id, err := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}})
	if err != nil {
		t.Fatal(err)
	}
	h.waitView(start, id, api.ViewSynced, 30*time.Second)
	if w := h.rows(id); w.Total != 20 {
		t.Fatalf("view reported Synced with %d rows", w.Total)
	}
}

// Close waits for a discovery refresh in progress, and nothing writes to the cache directory after
// it returns. Test cleanup removes that directory, so a late write failed tests in CI.
func TestCloseWaitsForDiscovery(t *testing.T) {
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if _, err := h.c.Resources(context.Background(), "admin"); err != nil {
		t.Fatal(err)
	}
	core.SetDiscoveryWriteDelay(2 * time.Second)
	t.Cleanup(func() { core.SetDiscoveryWriteDelay(0) })
	core.RefreshDiscovery(h.c, "admin")
	time.Sleep(500 * time.Millisecond)
	h.c.Close()
	closed := time.Now()
	time.Sleep(2500 * time.Millisecond)
	// Other refreshes may have written the cache before Close; only writes after it are wrong.
	_ = filepath.Walk(filepath.Join(h.dir, "cache"), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.ModTime().After(closed) {
			t.Errorf("%s was written %v after Close returned", p, info.ModTime().Sub(closed))
		}
		return nil
	})
}
