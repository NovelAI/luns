package core_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// A workload log of 30 pods with two containers each lists its pods before
// any line, follows every container at once, and loads each container's
// recent lines in the background: 83 lines each, the 5000-line budget over
// 60 containers, 16 requests at a time. The log proxy holds the history
// requests, so live lines arrive first; each released batch merges in by
// timestamp as a prepend whose OldFirstLine maps the old first line. A line
// that both the history and the followed stream returned appears once, and
// a container that wrote nothing before its history still streams after
// it. LoadFullLog then loads every line, and during a history load it
// replaces the load.
func TestWorkloadLogFollowsBeforeHistory(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "fastlog")
	ctx := context.Background()
	kube := env.Kube
	labels := map[string]string{"app": "big"}
	must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "big"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}}},
		},
	}, metav1.CreateOptions{}))
	proxy := env.NewLogProxy(t)
	const nPods, histLines, tail = 30, 200, 5000 / 60
	containers := []string{"main", "side"}
	var pods []string
	past := time.Now().Add(-10 * time.Minute)
	for range nPods {
		p := must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "big-5d8f7c-", Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}, {Name: "side", Image: "busybox"}}},
		}, metav1.CreateOptions{}))
		pods = append(pods, p.Name)
		for _, c := range containers {
			lines := make([]string, histLines)
			for i := range lines {
				lines[i] = fmt.Sprintf("hist %s %s %03d", p.Name, c, i+1)
			}
			proxy.Write(ns, p.Name, c, past, lines...)
		}
	}
	proxy.Hold()

	kc := env.NewKubeconfig().AdminVia("admin", proxy).Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	ref := api.ObjectRef{Context: "admin", GVR: gvrDeployments, Namespace: ns, Name: "big"}
	start := h.mark()
	id := must(h.c.OpenLog(ref, api.LogOptions{Follow: true, Timestamps: true}))
	isLog := func(ev api.Event) bool { return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id }
	first := h.waitFor(start, 30*time.Second, "the pod list", func(ev api.Event) bool { return isLog(ev) && len(ev.LogStatus.Pods) > 0 }).LogStatus
	if len(first.Pods) != nPods || first.Lines != 0 || first.History == nil || *first.History != (api.LogHistory{Total: 2 * nPods, TailLines: tail}) {
		t.Fatalf("first status with pods: %d pods, %d lines, history %+v", len(first.Pods), first.Lines, first.History)
	}

	// Live lines stream while every history request waits, 16 of them at once.
	quiet := pods[0] + "/side"
	live := map[string][]string{}
	for _, p := range pods {
		for _, c := range containers {
			if p+"/"+c == quiet {
				continue
			}
			text := fmt.Sprintf("live %s %s 1", p, c)
			live[p+"/"+c] = append(live[p+"/"+c], text)
			proxy.Write(ns, p, c, time.Now(), text)
		}
	}
	st := h.waitFor(start, 30*time.Second, "live lines", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.Lines == 2*nPods-1 }).LogStatus
	if st.Epoch != 0 || st.History == nil || st.History.Loaded != 0 || !st.Following {
		t.Fatalf("status with the live lines %+v", st)
	}
	eventually(t, 10*time.Second, "16 held history requests", func() bool { now, _ := proxy.Held(); return now == 16 })
	if _, most := proxy.Held(); most != 16 {
		t.Fatalf("%d history requests at once, want 16", most)
	}
	topOf := func() string { return must(h.c.LogLines(id, 0, 1)).Lines[0] }
	top := topOf()

	// The first 16 histories merge as one prepend; the old first line keeps its place.
	start = h.mark()
	proxy.Release(16)
	st = h.waitFor(start, 30*time.Second, "the first history batch", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.Epoch == 1 }).LogStatus
	if st.OldFirstLine == 0 || st.History == nil || st.History.Loaded != 16 || st.Prepended != st.Lines-(2*nPods-1) {
		t.Fatalf("status after the first batch %+v", st)
	}
	if got := must(h.c.LogLines(id, st.OldFirstLine, 1)).Lines[0]; got != top {
		t.Fatalf("old first line %q is at %d, which holds %q", top, st.OldFirstLine, got)
	}

	// The rest follow; the history load ends with the log still a tail.
	start = h.mark()
	proxy.Release(2*nPods - 16)
	st = h.waitFor(start, 30*time.Second, "the whole history", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.History == nil }).LogStatus
	if st.State != api.LogTail || st.Epoch < 2 {
		t.Fatalf("status after the history %+v", st)
	}
	if tails := proxy.Tails(); len(tails) != 2*nPods || slices.ContainsFunc(tails, func(n int) bool { return n != tail }) {
		t.Fatalf("history requests asked for tails %v, want %d of %d", tails, 2*nPods, tail)
	}
	// The quiet container streams lines written after its history.
	live[quiet] = []string{fmt.Sprintf("live %s side 1", pods[0])}
	proxy.Write(ns, pods[0], "side", time.Now(), live[quiet][0])
	h.waitFor(start, 30*time.Second, "the quiet container's line", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.Lines == st.Lines+1 })

	// read groups the log's lines by pod and container, checking that each
	// container's lines are in timestamp order. Followed lines of different
	// containers stay in the order they arrived.
	read := func() map[string][]string {
		t.Helper()
		out := map[string][]string{}
		prev := map[string]string{}
		for off := 0; ; off += 5000 {
			ll := must(h.c.LogLines(id, off, 5000))
			for i, s := range ll.Lines {
				ts, text, _ := strings.Cut(s, " ")
				src := ll.Sources[ll.SourceIndex[i]]
				key := src.Pod + "/" + src.Container
				if ts < prev[key] {
					t.Fatalf("line %d %q is older than the line of %s before it", off+i, s, key)
				}
				prev[key] = ts
				out[key] = append(out[key], text)
			}
			if off+5000 >= ll.Total {
				return out
			}
		}
	}
	// want lists a container's history lines from line from, then its live lines.
	want := func(key string, from int) []string {
		pod, c, _ := strings.Cut(key, "/")
		var out []string
		for i := from; i <= histLines; i++ {
			out = append(out, fmt.Sprintf("hist %s %s %03d", pod, c, i))
		}
		return append(out, live[key]...)
	}
	got := read()
	for _, p := range pods {
		for _, c := range containers {
			key := p + "/" + c
			// The tail of the other containers held their live line, which the stream wrote first.
			from := histLines - tail + 2
			if key == quiet {
				from = histLines - tail + 1
			}
			if !slices.Equal(got[key], want(key, from)) {
				t.Fatalf("%s holds %d lines %q..., want %d from history line %d", key, len(got[key]), got[key][:min(3, len(got[key]))], len(want(key, from)), from)
			}
		}
	}

	// The full log holds every line.
	start = h.mark()
	proxy.Release(1000)
	if err := h.c.LoadFullLog(id); err != nil {
		t.Fatal(err)
	}
	h.waitFor(start, 30*time.Second, "the full log", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.State == api.LogComplete })
	got = read()
	for key := range got {
		if !slices.Equal(got[key], want(key, 1)) {
			t.Fatalf("full log of %s holds %d lines, want %d", key, len(got[key]), len(want(key, 1)))
		}
	}
	h.c.CloseLog(id)

	// LoadFullLog during the history load replaces it.
	proxy.Hold()
	start = h.mark()
	id = must(h.c.OpenLog(ref, api.LogOptions{Follow: true, Timestamps: true}))
	h.waitFor(start, 30*time.Second, "the pods of the second log", func(ev api.Event) bool { return isLog(ev) && len(ev.LogStatus.Pods) == nPods })
	if err := h.c.LoadFullLog(id); err != nil {
		t.Fatal(err)
	}
	proxy.Release(1000)
	st = h.waitFor(start, 30*time.Second, "the full log during the history", func(ev api.Event) bool {
		return isLog(ev) && ev.LogStatus.State == api.LogComplete && ev.LogStatus.History == nil
	}).LogStatus
	got = read()
	for key := range got {
		if !slices.Equal(got[key], want(key, 1)) {
			t.Fatalf("full log during the history: %s holds %d lines, want %d", key, len(got[key]), len(want(key, 1)))
		}
	}
	if len(got) != 2*nPods {
		t.Fatalf("full log during the history has lines of %d containers", len(got))
	}
}

// Related pod lists never wait on usage, and the metrics poller lists only
// what the open Pods views show. With every metrics request delayed by two
// seconds, a related list of pods in one namespace, as a workload's overview
// opens it, is Synced at once with empty CPU and MEM cells, which fill in
// when the poll returns. It lists that namespace only, for its pods and for
// their metrics. A second namespace's list makes the poller list it at once,
// not after the 1-hour interval, and a Pods view across all namespaces
// makes it list cluster-wide.
func TestPodMetricsScope(t *testing.T) {
	mustT = t
	installFakeMetricsAPI(t)
	ctx := context.Background()
	nss := []string{env.Namespace(t, "scope-a"), env.Namespace(t, "scope-b")}
	for _, ns := range nss {
		must(env.Kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Labels: map[string]string{"app": "web"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
		}, metav1.CreateOptions{}))
		setUsage(t, ns, "web", [2]string{"250m", "64Mi"})
	}
	proxy := env.NewLogProxy(t)
	proxy.Slow("/apis/metrics.k8s.io/", 2*time.Second)
	kc := env.NewKubeconfig().AdminVia("admin", proxy).Write(t, t.TempDir())
	h := newHarness(t, kc, func(o *core.Options) { o.PodMetricsInterval = time.Hour })
	cpu := func(id api.ViewID) string {
		st := must(h.c.ViewStatus(id))
		rows := h.rows(id).Rows
		if ci := colIndex(st, "CPU"); ci >= 0 && len(rows) == 1 {
			return rows[0].Cells[ci].Text
		}
		return "?"
	}
	related := func(ns string) api.ViewSpec {
		return api.ViewSpec{Context: "admin", GVR: gvrPods, Namespaces: []string{ns}, LabelSelector: "app=web"}
	}
	metrics := func() []string { return proxy.Requests("/apis/metrics.k8s.io/v1beta1/") }

	start := h.mark()
	opened := time.Now()
	a := must(h.c.OpenView(related(nss[0])))
	h.waitView(start, a, api.ViewSynced, 30*time.Second)
	if took := time.Since(opened); took > 1500*time.Millisecond || cpu(a) != "" {
		t.Fatalf("related pods Synced after %s with CPU %q, want at once and empty", took, cpu(a))
	}
	eventually(t, 10*time.Second, "usage of the related pods", func() bool { return cpu(a) == "250m" })
	if got := metrics(); !slices.Equal(got, []string{"/apis/metrics.k8s.io/v1beta1/namespaces/" + nss[0] + "/pods"}) {
		t.Fatalf("metrics requests %v, want one for %s", got, nss[0])
	}
	if got := proxy.Requests("/api/v1/pods"); len(got) != 0 {
		t.Fatalf("related pods listed cluster-wide: %v", got)
	}

	b := must(h.c.OpenView(related(nss[1])))
	eventually(t, 10*time.Second, "usage of the second namespace's pods", func() bool { return cpu(b) == "250m" })
	if got := metrics()[1:]; len(got) != 2 || slices.Contains(got, "/apis/metrics.k8s.io/v1beta1/pods") {
		t.Fatalf("metrics requests after the second namespace %v, want one per namespace", got)
	}

	all := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrPods}))
	eventually(t, 10*time.Second, "a cluster-wide metrics poll", func() bool {
		return slices.Contains(metrics(), "/apis/metrics.k8s.io/v1beta1/pods")
	})
	if _, polls := core.PodMetricsPolls(h.c, "admin"); polls != 3 {
		t.Fatalf("%d polls, want 3", polls)
	}
	for _, id := range []api.ViewID{a, b, all} {
		h.c.CloseView(id)
	}
}
