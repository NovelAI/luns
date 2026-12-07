package sidecar_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/internal/testenv"
	"github.com/NovelAI/luns/sidecar"
	"github.com/NovelAI/luns/sidecar/protocol"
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

func startServer(t *testing.T) (*core.Core, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, dir)
	c, err := core.New(core.Options{ConfigPath: filepath.Join(dir, "config.yaml"), CacheDir: filepath.Join(dir, "cache"), Kubeconfigs: []string{kc}, GracePeriod: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sidecar.New(c, sidecar.Options{Token: "secret", Origins: []string{"app://luns"}}).Handler())
	t.Cleanup(func() { srv.Close(); c.Close() })
	return c, srv
}

type client struct {
	t      *testing.T
	ws     *websocket.Conn
	nextID int64
	msgs   chan map[string]json.RawMessage
}

func dial(t *testing.T, srv *httptest.Server, header http.Header) (*client, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, resp, err
	}
	cl := &client{t: t, ws: ws, msgs: make(chan map[string]json.RawMessage, 1024)}
	go func() {
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				close(cl.msgs)
				return
			}
			var m map[string]json.RawMessage
			_ = json.Unmarshal(data, &m)
			cl.msgs <- m
		}
	}()
	t.Cleanup(func() { ws.Close(websocket.StatusNormalClosure, "") })
	return cl, resp, nil
}

// call sends a request and returns its result, collecting events seen meanwhile.
func (cl *client) call(method string, params any, out any) []api.Event {
	cl.t.Helper()
	cl.nextID++
	id := cl.nextID
	p, _ := json.Marshal(params)
	req, _ := json.Marshal(protocol.Request{ID: id, Method: method, Params: p})
	if err := cl.ws.Write(context.Background(), websocket.MessageText, req); err != nil {
		cl.t.Fatal(err)
	}
	var events []api.Event
	timeout := time.After(30 * time.Second)
	for {
		select {
		case m, ok := <-cl.msgs:
			if !ok {
				cl.t.Fatal("connection closed")
			}
			if raw, ok := m["event"]; ok {
				var ev api.Event
				_ = json.Unmarshal(raw, &ev)
				events = append(events, ev)
				continue
			}
			var rid int64
			_ = json.Unmarshal(m["id"], &rid)
			if rid != id {
				continue
			}
			if e, ok := m["error"]; ok {
				cl.t.Fatalf("%s failed: %s", method, e)
			}
			if out != nil {
				if err := json.Unmarshal(m["result"], out); err != nil {
					cl.t.Fatal(err)
				}
			}
			return events
		case <-timeout:
			cl.t.Fatalf("no response to %s", method)
		}
	}
}

// collect returns the events that arrive within d.
func (cl *client) collect(d time.Duration) []api.Event {
	var events []api.Event
	deadline := time.After(d)
	for {
		select {
		case m, ok := <-cl.msgs:
			if !ok {
				return events
			}
			if raw, ok := m["event"]; ok {
				var ev api.Event
				_ = json.Unmarshal(raw, &ev)
				events = append(events, ev)
			}
		case <-deadline:
			return events
		}
	}
}

func (cl *client) waitEvent(pred func(api.Event) bool) api.Event {
	cl.t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case m, ok := <-cl.msgs:
			if !ok {
				cl.t.Fatal("connection closed")
			}
			if raw, ok := m["event"]; ok {
				var ev api.Event
				_ = json.Unmarshal(raw, &ev)
				if pred(ev) {
					return ev
				}
			}
		case <-timeout:
			cl.t.Fatal("timed out waiting for event")
		}
	}
}

// Connections need the token, and browser connections need an allowed Origin.
func TestTokenAndOrigin(t *testing.T) {
	_, srv := startServer(t)
	if _, resp, err := dial(t, srv, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %v %v", err, resp)
	}
	if _, resp, err := dial(t, srv, http.Header{"X-Luns-Token": {"wrong"}}); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %v", err)
	}
	if _, resp, err := dial(t, srv, http.Header{"X-Luns-Token": {"secret"}, "Origin": {"https://evil.example"}}); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %v", err)
	}
	if _, _, err := dial(t, srv, http.Header{"X-Luns-Token": {"secret"}, "Origin": {"app://luns"}}); err != nil {
		t.Fatalf("allowed origin: %v", err)
	}
}

// A view opened over the socket reports progress and rows, and closes when the socket closes.
func TestViewOverWebSocket(t *testing.T) {
	c, srv := startServer(t)
	ns := env.Namespace(t, "ws")
	for i := range 3 {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cm-%d", i)}}
		if _, err := env.Kube.CoreV1().ConfigMaps(ns).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	cl, _, err := dial(t, srv, http.Header{"X-Luns-Token": {"secret"}})
	if err != nil {
		t.Fatal(err)
	}
	var hello protocol.HelloResult
	cl.call(protocol.MHello, nil, &hello)
	if len(hello.Contexts) != 1 || hello.Contexts[0].Name != "admin" {
		t.Fatalf("hello contexts %+v", hello.Contexts)
	}
	var id api.ViewID
	cl.call(protocol.MOpenView, protocol.OpenViewParams{Spec: api.ViewSpec{Context: "admin", GVR: api.GVR{Version: "v1", Resource: "configmaps"}, Namespaces: []string{ns}, Sort: api.SortSpec{Column: "Name"}}}, &id)
	cl.waitEvent(func(e api.Event) bool {
		return e.Type == api.EvViewChanged && e.ViewChanged.ID == id && e.ViewChanged.Total == 3
	})
	var w api.Window
	cl.call(protocol.MWindow, protocol.WindowParams{ID: id, Offset: 1, Limit: 10}, &w)
	if w.Total != 3 || len(w.Rows) != 2 || w.Rows[0].Ref.Name != "cm-1" {
		t.Fatalf("window %+v", w)
	}

	// Reopening the view, as a GUI tab switch does, reuses the synced source. The sidecar resends the
	// status outside the event stream, so it can arrive after a newer event; the status with the
	// highest seq must be Synced, which is the one a frontend keeps.
	var again api.ViewID
	evs := cl.call(protocol.MOpenView, protocol.OpenViewParams{Spec: api.ViewSpec{Context: "admin", GVR: api.GVR{Version: "v1", Resource: "configmaps"}, Namespaces: []string{ns}, Sort: api.SortSpec{Column: "Name"}}}, &again)
	evs = append(evs, cl.collect(1500*time.Millisecond)...)
	var newest *api.ViewStatus
	for _, e := range evs {
		if e.Type != api.EvViewStatus || e.ViewStatus.ID != again {
			continue
		}
		if e.ViewStatus.Seq == 0 {
			t.Fatalf("status without seq: %+v", e.ViewStatus)
		}
		if newest == nil || e.ViewStatus.Seq > newest.Seq {
			newest = e.ViewStatus
		}
	}
	if newest == nil || newest.State != api.ViewSynced {
		t.Fatalf("newest status of the reopened view: %+v", newest)
	}

	// Calls added in M7 dispatch through the socket.
	if _, err := env.Kube.CoreV1().Secrets(ns).Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Data: map[string][]byte{"k": []byte("v")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ref := api.ObjectRef{Context: "admin", Namespace: ns, Name: "s"}
	var sd api.SecretData
	cl.call(protocol.MSecretData, protocol.RefParams{Ref: ref}, &sd)
	var val string
	cl.call(protocol.MSecretValue, protocol.SecretValueParams{Ref: ref, Key: "k"}, &val)
	if len(sd.Entries) != 1 || sd.Entries[0].Value != "v" || val != "v" {
		t.Fatalf("secret data %+v value %q", sd, val)
	}
	// Used by, added in M8, dispatches through the socket.
	var ub api.UsedByResult
	cl.call(protocol.MUsedBy, protocol.RefParams{Ref: api.ObjectRef{Context: "admin", GVR: api.GVR{Version: "v1", Resource: "secrets"}, Namespace: ns, Name: "s"}}, &ub)
	if ub.Ref.Name != "s" || ub.Entries == nil || len(ub.Entries) != 0 || len(ub.Errors) != 0 {
		t.Fatalf("used by %+v", ub)
	}
	// Overview actions and the owner chain, added in M11, dispatch through the socket.
	if _, err := env.Kube.BatchV1().CronJobs(ns).Create(context.Background(), &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "nightly"}, Spec: batchv1.CronJobSpec{
		Schedule: "0 3 * * *", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "job", Image: "busybox"}},
		}}}},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var ar api.ActionResult
	cl.call(protocol.MRunOverviewAction, protocol.RunOverviewActionParams{Ref: api.ObjectRef{Context: "admin", GVR: api.GVR{Group: "batch", Version: "v1", Resource: "cronjobs"}, Namespace: ns, Name: "nightly"}, Action: "trigger"}, &ar)
	if ar.Created == nil || !strings.HasPrefix(ar.Created.Name, "nightly-manual-") {
		t.Fatalf("trigger result %+v", ar)
	}
	var chain []api.OwnerRef
	cl.call(protocol.MOwnerChain, protocol.RefParams{Ref: *ar.Created}, &chain)
	if len(chain) != 1 || chain[0].Kind != "CronJob" || chain[0].Ref.Name != "nightly" {
		t.Fatalf("owner chain %+v", chain)
	}
	secret := api.ObjectRef{Context: "admin", GVR: api.GVR{Version: "v1", Resource: "secrets"}, Namespace: ns, Name: "s"}
	cl.call(protocol.MDeleteWithOptions, protocol.DeleteWithOptionsParams{Ref: secret, Options: api.DeleteOptions{Propagation: api.PropagationOrphan}}, nil)
	if s, err := env.Kube.CoreV1().Secrets(ns).Get(context.Background(), "s", metav1.GetOptions{}); err != nil || !slices.Contains(s.Finalizers, metav1.FinalizerOrphanDependents) {
		t.Fatalf("secret after an orphaning delete: %v %v", s, err)
	}
	var m api.PodMetrics
	cl.call(protocol.MPodMetrics, protocol.RefParams{Ref: api.ObjectRef{Context: "admin", Namespace: ns, Name: "any"}}, &m)
	if m.Available || m.Reason == "" {
		t.Fatalf("pod metrics on envtest %+v", m)
	}

	// A workload log, added in M9, opens through openLog, and its source filter dispatches through the socket.
	labels := map[string]string{"app": "web"}
	podSpec := corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}}
	if _, err := env.Kube.AppsV1().Deployments(ns).Create(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: podSpec},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Kube.CoreV1().Pods(ns).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-abcde", Labels: labels}, Spec: podSpec}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var lid api.LogID
	cl.call(protocol.MOpenLog, protocol.OpenLogParams{Ref: api.ObjectRef{Context: "admin", GVR: api.GVR{Group: "apps", Version: "v1", Resource: "deployments"}, Namespace: ns, Name: "web"}, Options: api.LogOptions{Follow: true}}, &lid)
	cl.waitEvent(func(e api.Event) bool {
		return e.Type == api.EvLogStatus && e.LogStatus.ID == lid && len(e.LogStatus.Pods) == 1 && e.LogStatus.Pods[0].Short == "abcde"
	})
	cl.call(protocol.MSetLogSources, protocol.SetLogSourcesParams{ID: lid, Sources: api.LogSourceFilter{Containers: []string{"main"}}}, nil)
	cl.waitEvent(func(e api.Event) bool {
		return e.Type == api.EvLogStatus && e.LogStatus.ID == lid && e.LogStatus.Sources != nil && slices.Equal(e.LogStatus.Sources.Containers, []string{"main"})
	})
	cl.call(protocol.MCloseLog, protocol.LogIDParams{ID: lid}, nil)

	cl.ws.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := c.ViewStatus(id); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("view still open after the socket closed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The sidecar binary prints its port, serves the token-protected health check,
// and exits when stdin closes.
func TestBinaryExitsOnStdinClose(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "luns-sidecar")
	build := exec.Command("go", "build", "-o", bin, "../cmd/luns-sidecar")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, dir)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "LUNS_TOKEN=secret", "LUNS_SKIP_SHELL_ENV=1", "KUBECONFIG="+kc,
		"LUNS_CONFIG="+filepath.Join(dir, "config.yaml"), "LUNS_LOG_FILE="+filepath.Join(dir, "sidecar.log"))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var port int
	if _, err := fmt.Sscanf(line, "LUNS_LISTENING %d", &port); err != nil {
		t.Fatalf("bad ready line %q", line)
	}
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	req.Header.Set("X-Luns-Token", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("healthz %q", body)
	}
	stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sidecar did not exit after stdin closed")
	}
}
