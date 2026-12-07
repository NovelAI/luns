package core_test

import (
	"context"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

var gvrStatefulSets = api.GVR{Group: "apps", Version: "v1", Resource: "statefulsets"}

// A workload log follows every pod of a Deployment's selector, 47 here, in
// selection order: running pods first, then the newest. envtest has no
// kubelet, so every pod waits with a per-pod note while the stream itself
// stays healthy, and the waiting containers are checked against the pod
// watch's copies, so the goroutines stay a few per container. Status events
// leave out the pod list while it does not change. Deleting a pod marks it
// gone; a new pod is followed at once. Closing the log ends its goroutines.
// A StatefulSet's log keeps only the pods it controls and names them by ordinal.
func TestWorkloadLogMembership(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "wlog")
	ctx := context.Background()
	kube := env.Kube
	labels := map[string]string{"app": "web"}
	must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}}},
		},
	}, metav1.CreateOptions{}))
	var pods []*corev1.Pod
	mkPod := func(name string, lbl map[string]string, running bool) *corev1.Pod {
		meta := metav1.ObjectMeta{Name: name, Labels: lbl}
		if name == "" {
			meta.GenerateName = "web-7cb9dd566c-"
		}
		p := must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: meta, Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
			Containers:     []corev1.Container{{Name: "main", Image: "busybox"}},
		}}, metav1.CreateOptions{}))
		if running {
			p.Status.Phase = corev1.PodRunning
			p = must(kube.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{}))
		}
		if lbl["app"] == "web" {
			pods = append(pods, p)
		}
		return p
	}
	// Creation timestamps have second precision; the batches differ by more.
	for i := range 4 {
		mkPod("", labels, i < 2)
	}
	time.Sleep(1100 * time.Millisecond)
	for range 38 {
		mkPod("", labels, false)
	}
	time.Sleep(1100 * time.Millisecond)
	for range 3 {
		mkPod("", labels, false)
	}
	mkPod("web-2", labels, false)
	mkPod("standalone", labels, false)
	mkPod("unrelated", map[string]string{"app": "other"}, false)
	// The expected order: running first, then newest, then by name.
	sort.Slice(pods, func(i, j int) bool {
		a, b := pods[i], pods[j]
		if ar, br := a.Status.Phase == corev1.PodRunning, b.Status.Phase == corev1.PodRunning; ar != br {
			return ar
		}
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.After(b.CreationTimestamp.Time)
		}
		return a.Name < b.Name
	})
	podNames := func(ps []*corev1.Pod) []string {
		out := make([]string, len(ps))
		for i, p := range ps {
			out[i] = p.Name
		}
		return out
	}
	byState := func(st *api.LogStatus, state api.LogPodState) []string {
		var out []string
		for _, p := range st.Pods {
			if p.State == state {
				out = append(out, p.Name)
			}
		}
		return out
	}

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	ref := api.ObjectRef{Context: "admin", GVR: gvrDeployments, Namespace: ns, Name: "web"}
	goroutines := runtime.NumGoroutine()
	start := h.mark()
	id := must(h.c.OpenLog(ref, api.LogOptions{Follow: true}))
	// withPods fills in the pods that an event leaves out because they did not change.
	withPods := func(ev api.Event) *api.LogStatus {
		if ev.Type != api.EvLogStatus || ev.LogStatus.ID != id {
			return nil
		}
		st := *ev.LogStatus
		if st.Pods == nil {
			st.Pods = must(h.c.LogStatus(id)).Pods
		}
		return &st
	}
	// Each pod's containers are fetched in parallel, so the main container can report waiting before
	// the init container does. The note names the first waiting container in pod order once both
	// have answered; wait for that settled state.
	st := withPods(h.waitFor(start, 60*time.Second, "every pod waiting on its init container", func(ev api.Event) bool {
		st := withPods(ev)
		if st == nil || len(st.Pods) != len(pods) {
			return false
		}
		for _, p := range st.Pods {
			if !strings.HasPrefix(p.Waiting, "init: ") {
				return false
			}
		}
		return true
	}))
	if got, want := byState(st, api.LogPodFollowing), podNames(pods); !slices.Equal(got, want) {
		t.Fatalf("followed pods\n got %v\nwant %v", got, want)
	}
	if st.State == api.LogFailed || st.State == api.LogWaiting || st.Error != nil || st.Lines != 0 {
		t.Fatalf("stream status %+v", st)
	}
	for _, p := range st.Pods {
		want := strings.TrimPrefix(p.Name, "web-7cb9dd566c-")
		switch p.Name {
		case "web-2":
			want = "2"
		case "standalone":
			want = "standalone"
		}
		if p.Short != want || len(want) == 0 {
			t.Fatalf("short name of %s is %q, want %q", p.Name, p.Short, want)
		}
		if !slices.Equal(p.Containers, []string{"init", "main"}) || !strings.HasPrefix(p.Waiting, "init: Pending") || p.Error != nil {
			t.Fatalf("followed pod %+v", p)
		}
	}
	// Two sources per pod; waiting sources hold no request open.
	if n := runtime.NumGoroutine() - goroutines; n > 2*2*len(pods)+20 {
		t.Fatalf("%d goroutines for %d pods", n, len(pods))
	}
	// An event that changes only the source filter leaves out the unchanged pods.
	start = h.mark()
	if err := h.c.SetLogSources(id, api.LogSourceFilter{Containers: []string{"main"}}); err != nil {
		t.Fatal(err)
	}
	ev := h.waitFor(start, 10*time.Second, "status with the filter", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id && ev.LogStatus.Sources != nil
	})
	if ev.LogStatus.Pods != nil || len(must(h.c.LogStatus(id)).Pods) != len(pods) {
		t.Fatalf("status event after a filter change carried %d pods", len(ev.LogStatus.Pods))
	}
	if err := h.c.SetLogSources(id, api.LogSourceFilter{}); err != nil {
		t.Fatal(err)
	}

	// Deleting a pod marks it gone; the others keep following.
	gone1 := pods[10].Name
	start = h.mark()
	if err := kube.CoreV1().Pods(ns).Delete(ctx, gone1, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	st = withPods(h.waitFor(start, 30*time.Second, "deleted pod gone", func(ev api.Event) bool {
		st := withPods(ev)
		return st != nil && slices.Equal(byState(st, api.LogPodGone), []string{gone1})
	}))
	if got := byState(st, api.LogPodFollowing); len(got) != len(pods)-1 || slices.Contains(got, gone1) {
		t.Fatalf("after deletion, followed %v", got)
	}

	// A new pod is followed at once, ahead of the older pods that do not run.
	start = h.mark()
	time.Sleep(1100 * time.Millisecond)
	fresh := mkPod("", labels, false)
	st = withPods(h.waitFor(start, 30*time.Second, "new pod followed", func(ev api.Event) bool {
		st := withPods(ev)
		return st != nil && slices.Contains(byState(st, api.LogPodFollowing), fresh.Name)
	}))
	if got := byState(st, api.LogPodFollowing); len(got) != len(pods)-1 || got[2] != fresh.Name {
		t.Fatalf("followed after the new pod joined %v", got)
	}
	gone2 := pods[0].Name
	start = h.mark()
	if err := kube.CoreV1().Pods(ns).Delete(ctx, gone2, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	st = withPods(h.waitFor(start, 30*time.Second, "second pod gone", func(ev api.Event) bool {
		st := withPods(ev)
		return st != nil && len(byState(st, api.LogPodGone)) == 2
	}))
	if got := byState(st, api.LogPodGone); !slices.Equal(got, []string{gone2, gone1}) {
		t.Fatalf("gone pods %v, want the latest first", got)
	}
	if res := must(h.c.SearchLog(id, api.SearchSpec{})); len(res.Matches) != 0 {
		t.Fatalf("search in an empty workload log %+v", res)
	}
	if err := h.c.SetLogSources(id, api.LogSourceFilter{Pods: []string{fresh.Name}}); err != nil {
		t.Fatal(err)
	}
	if f := must(h.c.FilterLog(id, api.SearchSpec{}, 0, 10)); f.Total != 0 {
		t.Fatalf("filtered empty log %+v", f)
	}
	h.c.CloseLog(id)
	eventually(t, 30*time.Second, "the log's goroutines to end", func() bool { return runtime.NumGoroutine() <= goroutines+10 })

	// A StatefulSet's log keeps the pods it controls only, and without Follow
	// every pod is Done once its lines are loaded.
	sts := must(kube.AppsV1().StatefulSets(ns).Create(ctx, &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db"},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "db", Image: "busybox"}}}},
		},
	}, metav1.CreateOptions{}))
	for _, name := range []string{"db-0", "db-stray"} {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app": "db"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "db", Image: "busybox"}}}}
		if name == "db-0" {
			p.OwnerReferences = controller("apps/v1", "StatefulSet", "db", string(sts.UID))
		}
		must(kube.CoreV1().Pods(ns).Create(ctx, p, metav1.CreateOptions{}))
	}
	start = h.mark()
	sid := must(h.c.OpenLog(api.ObjectRef{Context: "admin", GVR: gvrStatefulSets, Namespace: ns, Name: "db"}, api.LogOptions{}))
	sst := h.waitFor(start, 30*time.Second, "statefulset log loaded", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == sid && len(ev.LogStatus.Pods) > 0 && ev.LogStatus.State == api.LogComplete
	}).LogStatus
	if len(sst.Pods) != 1 || sst.Pods[0].Name != "db-0" || sst.Pods[0].Short != "0" || sst.Pods[0].State != api.LogPodDone {
		t.Fatalf("statefulset pods %+v", sst.Pods)
	}
	if err := h.c.SetLogSources(must(h.c.OpenLog(api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "db-0"}, api.LogOptions{})), api.LogSourceFilter{Pods: []string{"db-0"}}); err == nil {
		t.Fatal("a pod log accepted a source filter")
	}
}
