package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/internal/testenv"
)

var env *testenv.Env

func TestMain(m *testing.M) {
	var err error
	env, err = testenv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		os.Exit(1)
	}
	code := m.Run()
	env.Stop()
	os.Exit(code)
}

// harness is a Core under test plus a log of every event it published.
type harness struct {
	t   *testing.T
	c   *core.Core
	dir string

	mu   sync.Mutex
	log  []api.Event
	wake chan struct{}
}

func newHarness(t *testing.T, kubeconfig string, mod func(*core.Options)) *harness {
	t.Helper()
	dir := t.TempDir()
	opts := core.Options{
		ConfigPath:  filepath.Join(dir, "config", "config.yaml"),
		CacheDir:    filepath.Join(dir, "cache"),
		Kubeconfigs: []string{kubeconfig},
		RetryBase:   100 * time.Millisecond,
		RetryMax:    time.Second,
		GracePeriod: time.Second,
	}
	if os.Getenv("LUNS_TEST_LOG") != "" {
		opts.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	if mod != nil {
		mod(&opts)
	}
	c, err := core.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, c: c, dir: dir, wake: make(chan struct{})}
	ch, cancel := c.Subscribe()
	go func() {
		for ev := range ch {
			h.mu.Lock()
			h.log = append(h.log, ev)
			close(h.wake)
			h.wake = make(chan struct{})
			h.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		cancel()
		c.Close()
		if t.Failed() && os.Getenv("LUNS_TEST_DUMP") != "" {
			for _, ev := range h.events(0) {
				b, _ := json.Marshal(ev)
				t.Log(string(b))
			}
		}
	})
	return h
}

// mark returns the current event log position.
func (h *harness) mark() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.log)
}

// events returns a copy of the log from position from.
func (h *harness) events(from int) []api.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]api.Event(nil), h.log[from:]...)
}

// waitFor waits for an event at or after from that satisfies pred.
func (h *harness) waitFor(from int, timeout time.Duration, desc string, pred func(api.Event) bool) api.Event {
	h.t.Helper()
	deadline := time.After(timeout)
	for i := from; ; {
		h.mu.Lock()
		for ; i < len(h.log); i++ {
			if pred(h.log[i]) {
				ev := h.log[i]
				h.mu.Unlock()
				return ev
			}
		}
		wake := h.wake
		h.mu.Unlock()
		select {
		case <-wake:
		case <-deadline:
			h.t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

func (h *harness) waitView(from int, id api.ViewID, state api.ViewState, timeout time.Duration) api.ViewStatus {
	h.t.Helper()
	ev := h.waitFor(from, timeout, fmt.Sprintf("view %s %s", id, state), func(e api.Event) bool {
		return e.Type == api.EvViewStatus && e.ViewStatus.ID == id && e.ViewStatus.State == state
	})
	return *ev.ViewStatus
}

func (h *harness) waitContext(from int, name string, state api.ClusterState, timeout time.Duration) api.ContextInfo {
	h.t.Helper()
	ev := h.waitFor(from, timeout, fmt.Sprintf("context %s %s", name, state), func(e api.Event) bool {
		return e.Type == api.EvContext && e.Context.Name == name && e.Context.State == state
	})
	return *ev.Context
}

// rows reads the whole view.
func (h *harness) rows(id api.ViewID) api.Window {
	h.t.Helper()
	w, err := h.c.Window(id, 0, 1<<30)
	if err != nil {
		h.t.Fatal(err)
	}
	return w
}

// eventually polls cond until it returns true.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func names(w api.Window) []string {
	out := make([]string, len(w.Rows))
	for i, r := range w.Rows {
		out[i] = r.Ref.Name
	}
	return out
}

func colIndex(st api.ViewStatus, name string) int {
	for i, c := range st.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

var (
	gvrConfigMaps  = api.GVR{Version: "v1", Resource: "configmaps"}
	gvrPods        = api.GVR{Version: "v1", Resource: "pods"}
	gvrDeployments = api.GVR{Group: "apps", Version: "v1", Resource: "deployments"}
)

func createConfigMaps(t *testing.T, ns string, n int, labels map[string]string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	sem := make(chan struct{}, 32)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cm-%05d", i), Labels: labels}, Data: map[string]string{"k": "v"}}
			if _, err := env.Kube.CoreV1().ConfigMaps(ns).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
