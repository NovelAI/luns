package core_test

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// requestsOf returns the recorded requests of op after seq, and fails the
// test if any of them failed.
func requestsOf(t *testing.T, c *core.Core, since uint64, op string) []core.RequestRecord {
	t.Helper()
	recs, _ := c.APIRequests(since)
	var out []core.RequestRecord
	for _, r := range recs {
		if r.Op != op {
			continue
		}
		if r.Err != "" || r.Status >= 400 {
			t.Fatalf("%s request failed: %+v", op, r)
		}
		out = append(out, r)
	}
	return out
}

func lastSeq(c *core.Core) uint64 {
	_, seq := c.APIRequests(^uint64(0))
	return seq
}

// The request accounting shows what each operation costs: a cached connect
// fetches discovery once, a Pods view lists one page per PageSize objects in
// protobuf and then watches, a detail is a single watch, and reads of the
// object an open detail shows make no request at all.
func TestRequestAccounting(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "requests")
	for i := range 5 {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("p%d", i), Namespace: ns, Labels: map[string]string{"app": "x"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "a", Image: "busybox", Env: []corev1.EnvVar{{Name: "X", Value: "1"}}},
				{Name: "b", Image: "busybox"},
			}},
		}
		must(env.Kube.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}))
	}
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	cache := filepath.Join(t.TempDir(), "cache")
	opts := func(o *core.Options) { o.CacheDir = cache; o.PageSize = 2 }

	// The first connect has no cached discovery, so it fetches discovery at
	// once and again after the CRD and APIService lists. Each fetch is two
	// requests, /api and /apis.
	first := newHarness(t, kc, opts)
	must(first.c.Resources(context.Background(), "admin"))
	eventually(t, 10*time.Second, "discovery fetched twice", func() bool {
		return len(requestsOf(t, first.c, 0, "discovery")) == 4
	})
	first.c.Close()

	h := newHarness(t, kc, opts)
	must(h.c.Resources(context.Background(), "admin"))
	eventually(t, 10*time.Second, "both discovery watches", func() bool {
		return len(requestsOf(t, h.c, 0, "discovery watch customresourcedefinitions")) == 2 &&
			len(requestsOf(t, h.c, 0, "discovery watch apiservices")) == 2 && len(requestsOf(t, h.c, 0, "rbac")) == 1
	})
	time.Sleep(1500 * time.Millisecond)
	if n := len(requestsOf(t, h.c, 0, "discovery")); n != 2 {
		t.Fatalf("a cached connect fetched discovery with %d requests, want 2", n)
	}

	// A Pods view of one namespace with a selector, as a related list is:
	// three pages of two, then one watch from the list's version.
	seq := lastSeq(h.c)
	start := h.mark()
	view := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrPods, Namespaces: []string{ns}, LabelSelector: "app=x"}))
	h.waitView(start, view, api.ViewSynced, 30*time.Second)
	if w := h.rows(view); w.Total != 5 {
		t.Fatalf("view has %d rows", w.Total)
	}
	op := "source pods ns=" + ns + " selected"
	var reqs []core.RequestRecord
	defer func() {
		if t.Failed() {
			all, _ := h.c.APIRequests(seq)
			for _, r := range all {
				t.Logf("%s %s %s?%s %d %s", r.Op, r.Method, r.Path, r.Query, r.Status, r.ContentType)
			}
		}
	}()
	eventually(t, 10*time.Second, "the watch", func() bool {
		reqs = requestsOf(t, h.c, seq, op)
		return len(reqs) == 4
	})
	for i, r := range reqs {
		q, _ := url.ParseQuery(r.Query)
		if !strings.HasPrefix(r.ContentType, "application/vnd.kubernetes.protobuf") {
			t.Fatalf("request %d is %s, want protobuf", i, r.ContentType)
		}
		if i < 3 && (q.Get("limit") != "2" || (i == 0) != (q.Get("continue") == "")) {
			t.Fatalf("list page %d query %s", i, r.Query)
		}
		if i == 3 && (q.Get("watch") != "1" || q.Get("resourceVersion") == "") {
			t.Fatalf("watch query %s", r.Query)
		}
	}

	// A detail is one watch, with no GET before it.
	ref := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "p0"}
	seq = lastSeq(h.c)
	start = h.mark()
	did := must(h.c.OpenDetail(ref))
	h.waitFor(start, 30*time.Second, "the detail", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == did && e.Detail.Detail != nil
	})
	reqs = requestsOf(t, h.c, seq, "detail pods")
	if len(reqs) != 1 || !reqs[0].Streaming() {
		t.Fatalf("detail requests: %+v", reqs)
	}

	// The owner chain, each container's environment, and Get of the shown
	// object read the detail's copy.
	seq = lastSeq(h.c)
	if chain := must(h.c.OwnerChain(context.Background(), ref)); len(chain) != 0 {
		t.Fatalf("chain %+v", chain)
	}
	for _, ct := range []string{"a", "b"} {
		env := must(h.c.PodEnv(context.Background(), ref, ct))
		if ct == "a" && (len(env.Vars) != 1 || env.Vars[0].Value != "1") {
			t.Fatalf("env of a: %+v", env)
		}
	}
	must(h.c.Get(context.Background(), ref))
	if recs, _ := h.c.APIRequests(seq); len(recs) != 0 {
		t.Fatalf("reads of the shown object made requests: %+v", recs)
	}

	// The detail follows changes on its one watch.
	start = h.mark()
	p := must(env.Kube.CoreV1().Pods(ns).Get(context.Background(), "p0", metav1.GetOptions{}))
	p.Labels = map[string]string{"changed": "yes"}
	must(env.Kube.CoreV1().Pods(ns).Update(context.Background(), p, metav1.UpdateOptions{}))
	h.waitFor(start, 30*time.Second, "the change", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == did && e.Detail.Detail != nil && strings.Contains(e.Detail.Detail.YAML, "changed: \"yes\"")
	})
	if reqs := requestsOf(t, h.c, 0, "detail pods"); len(reqs) != 1 {
		t.Fatalf("detail made %d requests", len(reqs))
	}

	// A detail of an object that does not exist reports it deleted.
	start = h.mark()
	missing := must(h.c.OpenDetail(api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "nope"}))
	h.waitFor(start, 30*time.Second, "the missing object", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == missing && e.Detail.Detail != nil && e.Detail.Detail.Deleted
	})

	// Every request so far used one connection.
	recs, _ := h.c.APIRequests(0)
	conns := map[string]bool{}
	for _, r := range recs {
		conns[r.Conn] = true
	}
	if len(conns) != 1 {
		t.Fatalf("requests used %d connections", len(conns))
	}
}
