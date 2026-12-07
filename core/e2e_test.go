package core_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// The E2E tests need a cluster that runs pods. They read LUNS_E2E_KUBECONFIG
// and LUNS_E2E_CONTEXT, create a namespace, and delete it afterwards.
type e2e struct {
	h    *harness
	kube kubernetes.Interface
	ctx  string
	ns   string
}

func newE2E(t *testing.T, mods ...func(*core.Options)) *e2e {
	t.Helper()
	if os.Getenv("LUNS_E2E") == "" {
		t.Skip("set LUNS_E2E=1, LUNS_E2E_KUBECONFIG, and LUNS_E2E_CONTEXT to run")
	}
	kc, ctxName := os.Getenv("LUNS_E2E_KUBECONFIG"), os.Getenv("LUNS_E2E_CONTEXT")
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kc}, &clientcmd.ConfigOverrides{CurrentContext: ctxName}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	kube := kubernetes.NewForConfigOrDie(cfg)
	ns, err := kube.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "luns-e2e-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kube.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{}) })
	mod := func(o *core.Options) {
		for _, m := range mods {
			m(o)
		}
	}
	return &e2e{h: newHarness(t, kc, mod), kube: kube, ctx: ctxName, ns: ns.Name}
}

func (e *e2e) runPod(t *testing.T, name string, labels map[string]string, script string) {
	t.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			Containers:                    []corev1.Container{{Name: "main", Image: "busybox:1.36", Command: []string{"sh", "-c", script}}},
		},
	}
	if _, err := e.kube.CoreV1().Pods(e.ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Minute, "pod "+name+" running", func() bool {
		p, err := e.kube.CoreV1().Pods(e.ns).Get(context.Background(), name, metav1.GetOptions{})
		return err == nil && p.Status.Phase == corev1.PodRunning
	})
}

func (e *e2e) podRef(name string) api.ObjectRef {
	return api.ObjectRef{Context: e.ctx, GVR: gvrPods, Namespace: e.ns, Name: name}
}

// A 200000-line log shows its tail first, then the full log after LoadFullLog,
// with line 0 readable and the heap staying small because lines live on disk.
func TestE2ELogs(t *testing.T) {
	e := newE2E(t)
	const n = 200000
	e.runPod(t, "writer", nil, fmt.Sprintf("seq 1 %d; echo done-writing; sleep 3600", n))
	eventually(t, time.Minute, "log written", func() bool {
		b, err := e.kube.CoreV1().Pods(e.ns).GetLogs("writer", &corev1.PodLogOptions{TailLines: ptr(int64(1))}).DoRaw(context.Background())
		return err == nil && strings.Contains(string(b), "done-writing")
	})

	start := e.h.mark()
	id, err := e.h.c.OpenLog(e.podRef("writer"), api.LogOptions{Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	e.h.waitFor(start, 30*time.Second, "tail loaded", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id && ev.LogStatus.Lines == 1000 && ev.LogStatus.Following
	})
	tail, _ := e.h.c.LogLines(id, 999, 1)
	if len(tail.Lines) != 1 || tail.Lines[0] != "done-writing" {
		t.Fatalf("last tail line %q", tail.Lines)
	}
	if st, _ := e.h.c.LogStatus(id); st.State != api.LogTail {
		t.Fatalf("state %s, want Tail", st.State)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := e.h.c.LoadFullLog(id); err != nil {
		t.Fatal(err)
	}
	ev := e.h.waitFor(start, 2*time.Minute, "full log loaded", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id && ev.LogStatus.State == api.LogComplete
	})
	st := ev.LogStatus
	if st.Lines != n+1 || st.Epoch != 1 || st.Prepended != n+1-1000 || st.OldFirstLine != st.Prepended || st.RotatedNote == "" {
		t.Fatalf("full status %+v", st)
	}
	first, _ := e.h.c.LogLines(id, 0, 3)
	if strings.Join(first.Lines, ",") != "1,2,3" {
		t.Fatalf("first lines %q", first.Lines)
	}
	mid, _ := e.h.c.LogLines(id, 123455, 1)
	if mid.Lines[0] != "123456" {
		t.Fatalf("line 123455 = %q", mid.Lines[0])
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if growth := int64(after.HeapInuse) - int64(before.HeapInuse); growth > 32<<20 {
		t.Fatalf("heap grew by %d MiB while loading the log", growth>>20)
	}
	res, err := e.h.c.SearchLog(id, api.SearchSpec{Query: `^19999\d$`, Regex: true})
	if err != nil || len(res.Matches) != 10 || res.Matches[0] != 199989 {
		t.Fatalf("search %+v %v", res, err)
	}
	path := t.TempDir() + "/writer.log"
	if err := e.h.c.DownloadLog(context.Background(), e.podRef("writer"), api.LogOptions{}, path); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() < n*6 {
		t.Fatalf("download %v %v", fi, err)
	}
}

// captureKlog sends client-go's klog output to a buffer until the test ends.
func captureKlog(t *testing.T) func() string {
	var mu sync.Mutex
	var buf strings.Builder
	klog.LogToStderr(false)
	klog.SetOutput(writerFunc(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		os.Stderr.Write(b)
		return buf.Write(b)
	}))
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
	return func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// Exec runs a command, runs an interactive shell with resize, and reports
// exit codes. Neither session end makes client-go log a failed stdin copy.
func TestE2EExec(t *testing.T) {
	klogOut := captureKlog(t)
	e := newE2E(t)
	e.runPod(t, "shell", nil, "sleep 3600")
	var mu sync.Mutex
	var out strings.Builder
	collect := func(b []byte) { mu.Lock(); out.Write(b); mu.Unlock() }
	output := func() string { mu.Lock(); defer mu.Unlock(); return out.String() }

	start := e.h.mark()
	id, err := e.h.c.StartExec(e.podRef("shell"), "", []string{"sh", "-c", "echo hello-$((1+2)); exit 7"}, 80, 24, collect)
	if err != nil {
		t.Fatal(err)
	}
	ev := e.h.waitFor(start, 30*time.Second, "exec exit", func(ev api.Event) bool {
		return ev.Type == api.EvExecStatus && ev.ExecStatus.ID == id && !ev.ExecStatus.Running
	})
	if ev.ExecStatus.ExitCode == nil || *ev.ExecStatus.ExitCode != 7 || !strings.Contains(output(), "hello-3") {
		t.Fatalf("exec status %+v output %q", ev.ExecStatus, output())
	}

	out.Reset()
	start = e.h.mark()
	sh, err := e.h.c.StartExec(e.podRef("shell"), "main", nil, 80, 24, collect)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	e.h.c.ExecResize(sh, 100, 40)
	time.Sleep(200 * time.Millisecond)
	_ = e.h.c.ExecInput(sh, []byte("stty size; echo luns-$((40+2))\n"))
	eventually(t, 10*time.Second, "shell output", func() bool {
		o := output()
		return strings.Contains(o, "40 100") && strings.Contains(o, "luns-42")
	})
	_ = e.h.c.ExecInput(sh, []byte("exit 0\n"))
	ev = e.h.waitFor(start, 10*time.Second, "shell exit", func(ev api.Event) bool {
		return ev.Type == api.EvExecStatus && ev.ExecStatus.ID == sh && !ev.ExecStatus.Running
	})
	if ev.ExecStatus.ExitCode == nil || *ev.ExecStatus.ExitCode != 0 {
		t.Fatalf("shell exit %+v", ev.ExecStatus)
	}
	// A session closed from luns' side ends its stdin copy the same way.
	start = e.h.mark()
	sh, err = e.h.c.StartExec(e.podRef("shell"), "main", nil, 80, 24, collect)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	e.h.c.CloseExec(sh)
	e.h.waitFor(start, 10*time.Second, "closed shell", func(ev api.Event) bool {
		return ev.Type == api.EvExecStatus && ev.ExecStatus.ID == sh && !ev.ExecStatus.Running
	})
	time.Sleep(time.Second)
	if out := klogOut(); strings.Contains(out, "Copying stdin failed") || strings.Contains(out, "closed pipe") {
		t.Fatalf("client-go logged a failed stdin copy:\n%s", out)
	}
}

// A service port-forward survives deletion of its backing pod: it reconnects
// to the replacement pod on the same local port.
func TestE2EPortForwardService(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	labels := map[string]string{"app": "pf"}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "pf"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: ptr(int64(1)),
					Containers: []corev1.Container{{
						Name: "web", Image: "busybox:1.36",
						Command:        []string{"sh", "-c", "mkdir -p /www && hostname > /www/index.html && httpd -f -p 8080 -h /www"},
						Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}, PeriodSeconds: 1},
					}},
				},
			},
		},
	}
	if _, err := e.kube.AppsV1().Deployments(e.ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "pf"},
		Spec:       corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}}},
	}
	if _, err := e.kube.CoreV1().Services(e.ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	start := e.h.mark()
	id, err := e.h.c.StartPortForward(api.PortForwardSpec{Target: api.ObjectRef{Context: e.ctx, GVR: api.GVR{Resource: "services"}, Namespace: e.ns, Name: "pf"}, RemotePort: 80})
	if err != nil {
		t.Fatal(err)
	}
	active := e.h.waitFor(start, 3*time.Minute, "forward active", func(ev api.Event) bool {
		return ev.Type == api.EvPortForward && ev.PortForward.ID == id && ev.PortForward.State == api.PFActive
	}).PortForward
	get := func() string {
		c := http.Client{Timeout: 3 * time.Second}
		resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", active.LocalPort))
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return strings.TrimSpace(string(b))
	}
	if got := get(); got != active.Pod {
		t.Fatalf("served %q, want pod %q", got, active.Pod)
	}

	start = e.h.mark()
	if err := e.kube.CoreV1().Pods(e.ns).Delete(ctx, active.Pod, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	e.h.waitFor(start, time.Minute, "forward reconnecting", func(ev api.Event) bool {
		return ev.Type == api.EvPortForward && ev.PortForward.ID == id && ev.PortForward.State == api.PFReconnecting
	})
	again := e.h.waitFor(start, 3*time.Minute, "forward active on new pod", func(ev api.Event) bool {
		return ev.Type == api.EvPortForward && ev.PortForward.ID == id && ev.PortForward.State == api.PFActive && ev.PortForward.Pod != active.Pod
	}).PortForward
	if again.LocalPort != active.LocalPort {
		t.Fatalf("local port changed from %d to %d", active.LocalPort, again.LocalPort)
	}
	eventually(t, 10*time.Second, "traffic to the new pod", func() bool { return get() == again.Pod })
	e.h.c.StopPortForward(id)
	if len(e.h.c.PortForwards()) != 0 {
		t.Fatal("stopped forward still listed")
	}
}

// A log opened during ContainerCreating, here held by a missing ConfigMap
// volume, or while the init container runs, reports Waiting with the
// kubelet's reason, then streams the main container once it starts. Search
// matches words split by colour escape sequences, which LogLines keeps. When
// the container exits and restarts, the followed log reports Waiting again
// and then shows the new run's output.
func TestE2ELogWaitingAnsiAndRestart(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	mount := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mount"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			Volumes:                       []corev1.Volume{{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "late"}}}}},
			Containers: []corev1.Container{{Name: "main", Image: "busybox:1.36", Command: []string{"sh", "-c", "echo \"$(cat /cfg/greeting)\"; sleep 3600"},
				VolumeMounts: []corev1.VolumeMount{{Name: "cfg", MountPath: "/cfg"}}}},
		},
	}
	if _, err := e.kube.CoreV1().Pods(e.ns).Create(ctx, mount, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	start := e.h.mark()
	mid, err := e.h.c.OpenLog(e.podRef("mount"), api.LogOptions{Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	e.h.waitFor(start, time.Minute, "log waiting in ContainerCreating", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == mid && ev.LogStatus.State == api.LogWaiting && ev.LogStatus.WaitingReason == "ContainerCreating"
	})
	if _, err := e.kube.CoreV1().ConfigMaps(e.ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "late"}, Data: map[string]string{"greeting": "hello from the volume"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.h.waitFor(start, 2*time.Minute, "log streaming after the mount", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == mid && ev.LogStatus.Lines == 1 && ev.LogStatus.Following && ev.LogStatus.State != api.LogWaiting
	})
	if l, _ := e.h.c.LogLines(mid, 0, 1); len(l.Lines) != 1 || l.Lines[0] != "hello from the volume" {
		t.Fatalf("mount log %q", l.Lines)
	}

	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "slow"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			InitContainers:                []corev1.Container{{Name: "init", Image: "busybox:1.36", Command: []string{"sleep", "8"}}},
			Containers: []corev1.Container{{Name: "main", Image: "busybox:1.36", Command: []string{"sh", "-c",
				`echo "run at $(cat /proc/uptime)"; printf 'level \033[31mcol\033[1moured-wo\033[0mrd end\n'; sleep 2; exit 1`}}},
		},
	}
	if _, err := e.kube.CoreV1().Pods(e.ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	start = e.h.mark()
	id, err := e.h.c.OpenLog(e.podRef("slow"), api.LogOptions{Container: "main", Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	isLog := func(ev api.Event) bool { return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id }
	waiting := e.h.waitFor(start, time.Minute, "log waiting during init", func(ev api.Event) bool {
		return isLog(ev) && ev.LogStatus.State == api.LogWaiting && ev.LogStatus.WaitingReason == "PodInitializing"
	}).LogStatus
	if waiting.Lines != 0 || waiting.Error != nil {
		t.Fatalf("waiting status %+v", waiting)
	}
	e.h.waitFor(start, 2*time.Minute, "first run's lines", func(ev api.Event) bool {
		return isLog(ev) && ev.LogStatus.Lines >= 2 && ev.LogStatus.State != api.LogWaiting
	})
	lines, _ := e.h.c.LogLines(id, 0, 10)
	if len(lines.Lines) < 2 || !strings.Contains(lines.Lines[1], "\x1b[31m") {
		t.Fatalf("lines %q", lines.Lines)
	}
	// The container restarts after 2 s, so on a slow runner the second run's coloured line may
	// already be in the log; every match must be a coloured line, and the first must be line 1.
	res, err := e.h.c.SearchLog(id, api.SearchSpec{Query: "coloured-word"})
	if err != nil || len(res.Matches) == 0 || res.Matches[0] != 1 {
		t.Fatalf("search across escape sequences: %+v %v", res, err)
	}
	for _, m := range res.Matches {
		if l, _ := e.h.c.LogLines(id, m, 1); len(l.Lines) != 1 || !strings.Contains(l.Lines[0], "\x1b[31mcol") {
			t.Fatalf("match %d is not a coloured line: %q", m, l.Lines)
		}
	}

	mark := e.h.mark()
	restart := e.h.waitFor(mark, 2*time.Minute, "waiting for the restart", func(ev api.Event) bool {
		return isLog(ev) && ev.LogStatus.State == api.LogWaiting
	}).LogStatus
	t.Logf("waiting reason between runs: %q", restart.WaitingReason)
	e.h.waitFor(mark, 3*time.Minute, "second run's lines", func(ev api.Event) bool {
		return isLog(ev) && ev.LogStatus.Lines >= 4
	})
	lines, _ = e.h.c.LogLines(id, 0, 10)
	runs := 0
	for _, l := range lines.Lines {
		if strings.HasPrefix(l, "run at ") {
			runs++
		}
	}
	if runs != 2 || len(lines.Lines) != 4 {
		t.Fatalf("after restart, want two runs without duplicates: %q", lines.Lines)
	}
}

// PodMetrics reports per-container usage from metrics-server. A kube-system
// pod is used because a new pod gets its first sample only after about a minute.
func TestE2EPodMetrics(t *testing.T) {
	e := newE2E(t)
	pods, err := e.kube.CoreV1().Pods("kube-system").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var target *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodRunning && strings.HasPrefix(p.Name, "metrics-server") {
			target = p
		}
	}
	if target == nil {
		t.Fatal("no running metrics-server pod in kube-system")
	}
	ref := api.ObjectRef{Context: e.ctx, GVR: gvrPods, Namespace: "kube-system", Name: target.Name}
	var m api.PodMetrics
	eventually(t, 90*time.Second, "metrics available", func() bool {
		m, err = e.h.c.PodMetrics(context.Background(), ref)
		return err == nil && m.Available
	})
	if len(m.Containers) == 0 || m.Containers[0].MemoryBytes <= 0 || m.Timestamp == nil {
		t.Fatalf("metrics %+v", m)
	}
	t.Logf("metrics for %s: %+v", target.Name, m)
}

// A Pods view of kube-system gains CPU and MEM columns with values from
// metrics-server within a minute. Sorting by CPU orders by the numeric value
// in both directions, and the poller stops when the last Pods view closes.
func TestE2EPodUsageColumns(t *testing.T) {
	e := newE2E(t, func(o *core.Options) { o.PodMetricsInterval = 2 * time.Second })
	h := e.h
	start := h.mark()
	id, err := h.c.OpenView(api.ViewSpec{Context: e.ctx, GVR: gvrPods, Namespaces: []string{"kube-system"}, Sort: api.SortSpec{Column: "CPU", Desc: true}})
	if err != nil {
		t.Fatal(err)
	}
	st := h.waitView(start, id, api.ViewSynced, time.Minute)
	ci, mi := colIndex(st, "CPU"), colIndex(st, "MEM")
	if ci < 0 || mi != ci+1 || st.Columns[ci].Wide {
		t.Fatalf("columns %+v", st.Columns)
	}
	cpuRe, memRe := regexp.MustCompile(`^(\d+m|\d+(\.\d)?)$`), regexp.MustCompile(`^\d+(\.\d)?(Ki|Mi|Gi)$`)
	eventually(t, time.Minute, "usage of the metrics-server pod", func() bool {
		for _, r := range h.rows(id).Rows {
			if strings.HasPrefix(r.Ref.Name, "metrics-server") && r.Cells[ci].Text != "" {
				return true
			}
		}
		return false
	})
	ordered := func(desc bool) {
		t.Helper()
		w := h.rows(id)
		withValues := 0
		for i, r := range w.Rows {
			cpu, mem := r.Cells[ci], r.Cells[mi]
			if cpu.Text != "" {
				withValues++
				if !cpuRe.MatchString(cpu.Text) || !memRe.MatchString(mem.Text) || mem.Number <= 0 {
					t.Fatalf("%s: cells %+v %+v", r.Ref.Name, cpu, mem)
				}
			}
			if i > 0 {
				prev := w.Rows[i-1].Cells[ci].Number
				if (desc && prev < cpu.Number) || (!desc && prev > cpu.Number) {
					t.Fatalf("rows not in numeric CPU order (desc %v) at %s: %d then %d", desc, r.Ref.Name, prev, cpu.Number)
				}
			}
		}
		if withValues < 2 {
			t.Fatalf("only %d of %d pods have usage", withValues, w.Total)
		}
	}
	ordered(true)
	if err := h.c.UpdateView(id, api.ViewSpec{Namespaces: []string{"kube-system"}, Sort: api.SortSpec{Column: "CPU"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "ascending sort applied", func() bool {
		st, err := h.c.ViewStatus(id)
		return err == nil && st.Sort.Column == "CPU" && !st.Sort.Desc
	})
	time.Sleep(200 * time.Millisecond)
	ordered(false)

	eventually(t, 10*time.Second, "a second poll", func() bool {
		running, polls := core.PodMetricsPolls(h.c, e.ctx)
		return running && polls >= 2
	})
	h.c.CloseView(id)
	running, polls := core.PodMetricsPolls(h.c, e.ctx)
	time.Sleep(5 * time.Second)
	if _, later := core.PodMetricsPolls(h.c, e.ctx); running || later != polls {
		t.Fatalf("polling continued after the last Pods view closed: %v, %d then %d polls", running, polls, later)
	}
}

// A merged log of every container, the init container included, starts with
// the tails ordered by timestamp, loads the full log of every container, and
// keeps following. FilterLog pages over the matching lines of the whole log,
// with inverse, and its total grows while lines arrive. SinceSeconds limits a
// log to a time window. Attach reaches the main process of a TTY container.
func TestE2EMergedLogFilterAndAttach(t *testing.T) {
	mustT = t
	e := newE2E(t)
	ctx := context.Background()
	sh := func(name, script string) corev1.Container {
		return corev1.Container{Name: name, Image: "busybox:1.36", Command: []string{"sh", "-c", script}}
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			InitContainers:                []corev1.Container{sh("setup", "echo setup-1; echo setup-2")},
			Containers: []corev1.Container{
				sh("a", "sleep 1; seq 1 3000 | sed 's/^/a-/'; n=0; while true; do n=$((n+1)); echo tick-$n; sleep 1; done"),
				sh("b", "sleep 1; echo b-1; sleep 1; echo b-2; sleep 3600"),
				{Name: "tty", Image: "busybox:1.36", Command: []string{"sh"}, Stdin: true, TTY: true},
			},
		},
	}
	if _, err := e.kube.CoreV1().Pods(e.ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Minute, "pod running with its lines written", func() bool {
		a, err := e.kube.CoreV1().Pods(e.ns).GetLogs("multi", &corev1.PodLogOptions{Container: "a", TailLines: ptr(int64(1))}).DoRaw(ctx)
		b, err2 := e.kube.CoreV1().Pods(e.ns).GetLogs("multi", &corev1.PodLogOptions{Container: "b"}).DoRaw(ctx)
		return err == nil && err2 == nil && strings.Contains(string(a), "tick-") && strings.Contains(string(b), "b-2")
	})
	all := func(id api.LogID) []string {
		var out []string
		for off := 0; ; off += 5000 {
			l, err := e.h.c.LogLines(id, off, 5000)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, l.Lines...)
			if off+5000 >= l.Total {
				return out
			}
		}
	}
	index := func(lines []string, want string) int {
		for i, l := range lines {
			if l == want {
				return i
			}
		}
		return -1
	}

	start := e.h.mark()
	id, err := e.h.c.OpenLog(e.podRef("multi"), api.LogOptions{AllContainers: true, Follow: true, TailLines: 100})
	if err != nil {
		t.Fatal(err)
	}
	isLog := func(ev api.Event) bool { return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id }
	e.h.waitFor(start, 30*time.Second, "merged tail", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.Lines >= 104 && ev.LogStatus.Following })
	lines := all(id)
	if st, _ := e.h.c.LogStatus(id); st.State != api.LogTail {
		t.Fatalf("merged tail state %+v", st)
	}
	if s1, b2 := index(lines, "[setup] setup-1"), index(lines, "[b] b-2"); s1 != 0 || b2 < 0 || index(lines, "[a] a-1") >= 0 {
		t.Fatalf("merged tail order: setup-1 at %d, b-2 at %d: %q", s1, b2, lines[:min(len(lines), 8)])
	}
	oldFirst := lines[0]
	if err := e.h.c.LoadFullLog(id); err != nil {
		t.Fatal(err)
	}
	full := e.h.waitFor(start, time.Minute, "merged full log", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.State == api.LogComplete }).LogStatus
	lines = all(id)
	// setup-1 was the first line and stays the first; the old first line keeps its exact place.
	if full.OldFirstLine >= len(lines) || lines[full.OldFirstLine] != oldFirst {
		t.Fatalf("old first line %q now at %d, which holds %q", oldFirst, full.OldFirstLine, lines[min(full.OldFirstLine, len(lines)-1)])
	}
	a1, a3000, b1 := index(lines, "[a] a-1"), index(lines, "[a] a-3000"), index(lines, "[b] b-1")
	if full.Epoch != 1 || full.Prepended < 2900 || index(lines, "[setup] setup-2") != 1 || a1 < 2 || a3000 < a1 || b1 < 0 {
		t.Fatalf("merged full log %+v: a-1 at %d, a-3000 at %d, b-1 at %d", full, a1, a3000, b1)
	}
	seen := map[string]int{}
	for _, l := range lines {
		seen[l]++
	}
	for l, n := range seen {
		if n > 1 && strings.HasPrefix(l, "[a]") {
			t.Fatalf("line %q appears %d times", l, n)
		}
	}

	f := must(e.h.c.FilterLog(id, api.SearchSpec{Query: `^\[a\] a-\d+$`, Regex: true}, 2048, 3))
	if f.Total != 3000 || strings.Join(f.Lines, ",") != "[a] a-2049,[a] a-2050,[a] a-2051" || f.Numbers[0] < a1+2048 || f.Numbers[2] <= f.Numbers[1] {
		t.Fatalf("filter page %+v", f)
	}
	if l := must(e.h.c.LogLines(id, f.Numbers[1], 1)); l.Lines[0] != "[a] a-2050" {
		t.Fatalf("line number of a filtered line: %q", l.Lines)
	}
	inv := must(e.h.c.FilterLog(id, api.SearchSpec{Query: "A-", Inverse: true}, 0, 5000))
	if inv.Lines[0] != "[setup] setup-1" || slices.ContainsFunc(inv.Lines, func(l string) bool { return strings.Contains(l, "a-") }) {
		t.Fatalf("inverse filter %q", inv.Lines[:min(len(inv.Lines), 5)])
	}
	eventually(t, 30*time.Second, "inverse filter total grows while following", func() bool {
		return must(e.h.c.FilterLog(id, api.SearchSpec{Query: "A-", Inverse: true}, 0, 1)).Total > inv.Total
	})
	if _, err := e.h.c.FilterLog(id, api.SearchSpec{Query: "(", Regex: true}, 0, 1); err == nil {
		t.Fatal("invalid regex accepted")
	}
	path := t.TempDir() + "/multi.log"
	if err := e.h.c.DownloadLog(ctx, e.podRef("multi"), api.LogOptions{AllContainers: true}, path); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(b), "[setup] setup-1\n[setup] setup-2\n") || !strings.Contains(string(b), "\n[a] a-3000\n") {
		t.Fatalf("merged download: %v", err)
	}
	e.h.c.CloseLog(id)

	// The window must start after the seq output, so wait until the pod is older than it.
	eventually(t, 30*time.Second, "a few ticks", func() bool {
		b, err := e.kube.CoreV1().Pods(e.ns).GetLogs("multi", &corev1.PodLogOptions{Container: "a", TailLines: ptr(int64(1))}).DoRaw(ctx)
		return err == nil && strings.Contains(string(b), "tick-9")
	})
	start = e.h.mark()
	since, err := e.h.c.OpenLog(e.podRef("multi"), api.LogOptions{Container: "a", SinceSeconds: 4})
	if err != nil {
		t.Fatal(err)
	}
	e.h.waitFor(start, 30*time.Second, "since window loaded", func(ev api.Event) bool {
		return ev.Type == api.EvLogStatus && ev.LogStatus.ID == since && ev.LogStatus.Lines > 0
	})
	_ = e.h.c.LoadFullLog(since)
	time.Sleep(time.Second)
	st, _ := e.h.c.LogStatus(since)
	wl := all(since)
	if st.State != api.LogComplete || st.Epoch != 0 || len(wl) > 6 || !strings.HasPrefix(wl[0], "tick-") {
		t.Fatalf("since window %+v: %d lines from %q", st, len(wl), wl[0])
	}

	var mu sync.Mutex
	var out strings.Builder
	start = e.h.mark()
	xid, err := e.h.c.StartAttach(e.podRef("multi"), "tty", 80, 24, func(b []byte) {
		mu.Lock()
		out.Write(b)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	output := func() string { mu.Lock(); defer mu.Unlock(); return out.String() }
	eventually(t, 30*time.Second, "attached shell answers", func() bool {
		_ = e.h.c.ExecInput(xid, []byte("echo attached-$((6*7))\n"))
		time.Sleep(300 * time.Millisecond)
		return strings.Contains(output(), "attached-42")
	})
	e.h.c.CloseExec(xid)
	e.h.waitFor(start, 30*time.Second, "attach ended", func(ev api.Event) bool {
		return ev.Type == api.EvExecStatus && ev.ExecStatus.ID == xid && !ev.ExecStatus.Running
	})
	pod, err := e.kube.CoreV1().Pods(e.ns).Get(ctx, "multi", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "tty" && (cs.RestartCount != 0 || cs.State.Running == nil) {
			t.Fatalf("detaching stopped the tty container: %+v", cs)
		}
	}
}

// A Deployment's workload log merges the logs of both containers of each pod
// with the pod's short name and container on every line. A pod added by a
// scale-up joins the log, a deleted pod is marked gone and keeps its lines,
// and its replacement joins too. Search, the source filter, and the download
// work over the merged log, and LoadFullLog merges every pod's full log by
// timestamp.
func TestE2EWorkloadLog(t *testing.T) {
	mustT = t
	e := newE2E(t)
	ctx := context.Background()
	script := func(name string, delay string) []string {
		return []string{"sh", "-c", fmt.Sprintf(`sleep %s; i=1; while [ $i -le 20 ]; do printf '%s line %%02d\n' $i; i=$((i+1)); sleep 0.2; done; sleep 3600`, delay, name)}
	}
	labels := map[string]string{"app": "wl"}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "wl"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: ptr(int64(1)),
					Containers: []corev1.Container{
						{Name: "app", Image: "busybox:1.36", Command: script("app", "0")},
						{Name: "side", Image: "busybox:1.36", Command: script("side", "0.1")},
					},
				},
			},
		},
	}
	if _, err := e.kube.AppsV1().Deployments(e.ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// printed returns the pods whose containers have written all their lines.
	printed := func() []string {
		pods, err := e.kube.CoreV1().Pods(e.ns).List(ctx, metav1.ListOptions{LabelSelector: "app=wl"})
		if err != nil {
			return nil
		}
		var out []string
		for _, p := range pods.Items {
			done := p.DeletionTimestamp == nil
			for _, c := range []string{"app", "side"} {
				b, err := e.kube.CoreV1().Pods(e.ns).GetLogs(p.Name, &corev1.PodLogOptions{Container: c, TailLines: ptr(int64(1))}).DoRaw(ctx)
				done = done && err == nil && strings.Contains(string(b), "line 20")
			}
			if done {
				out = append(out, p.Name)
			}
		}
		return out
	}
	eventually(t, 3*time.Minute, "both pods printed their lines", func() bool { return len(printed()) == 2 })
	orig := printed()
	slices.Sort(orig)

	ref := api.ObjectRef{Context: e.ctx, GVR: gvrDeployments, Namespace: e.ns, Name: "wl"}
	start := e.h.mark()
	id := must(e.h.c.OpenLog(ref, api.LogOptions{Follow: true, Timestamps: true, TailLines: 5}))
	isLog := func(ev api.Event) bool { return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id }
	type line struct{ ts, pod, short, container, text string }
	// read returns every line of the log, or of the filtered log when filtered is set.
	read := func(filtered bool) []line {
		var out []line
		for off := 0; ; off += 5000 {
			var texts []string
			var srcs []api.LogSource
			var idx []int
			total := 0
			if filtered {
				f := must(e.h.c.FilterLog(id, api.SearchSpec{}, off, 5000))
				texts, srcs, idx, total = f.Lines, f.Sources, f.SourceIndex, f.Total
			} else {
				l := must(e.h.c.LogLines(id, off, 5000))
				texts, srcs, idx, total = l.Lines, l.Sources, l.SourceIndex, l.Total
			}
			if len(idx) != len(texts) {
				t.Fatalf("%d source indexes for %d lines", len(idx), len(texts))
			}
			for i, s := range texts {
				ts, text, _ := strings.Cut(s, " ")
				src := srcs[idx[i]]
				out = append(out, line{ts, src.Pod, src.Short, src.Container, text})
			}
			if off+5000 >= total {
				return out
			}
		}
	}
	// check verifies that each pod and container has the wanted lines in order.
	check := func(lines []line, want map[string][2]int) {
		t.Helper()
		got := map[string][]string{}
		for _, l := range lines {
			if l.short != l.pod[strings.LastIndexByte(l.pod, '-')+1:] || !strings.HasPrefix(l.text, l.container+" line ") {
				t.Fatalf("line %+v", l)
			}
			got[l.pod+"/"+l.container] = append(got[l.pod+"/"+l.container], strings.TrimPrefix(l.text, l.container+" line "))
		}
		for pod, r := range want {
			for _, c := range []string{"app", "side"} {
				var exp []string
				for i := r[0]; i <= r[1]; i++ {
					exp = append(exp, fmt.Sprintf("%02d", i))
				}
				if !slices.Equal(got[pod+"/"+c], exp) {
					t.Fatalf("%s/%s lines %v, want %v", pod, c, got[pod+"/"+c], exp)
				}
			}
		}
		if len(got) != 2*len(want) {
			t.Fatalf("lines from %d sources, want %d", len(got), 2*len(want))
		}
	}
	podState := func(st *api.LogStatus, name string) api.LogPod {
		for _, p := range st.Pods {
			if p.Name == name {
				return p
			}
		}
		return api.LogPod{}
	}
	// waitLog waits for a status of the log that satisfies pred. Events leave
	// out the pods while they do not change; it fills them in from the last
	// event that carried them, starting from the current status.
	waitLog := func(from int, timeout time.Duration, desc string, pred func(*api.LogStatus) bool) *api.LogStatus {
		t.Helper()
		pods := must(e.h.c.LogStatus(id)).Pods
		var got api.LogStatus
		e.h.waitFor(from, timeout, desc, func(ev api.Event) bool {
			if !isLog(ev) {
				return false
			}
			got = *ev.LogStatus
			if got.Pods == nil {
				got.Pods = pods
			}
			pods = got.Pods
			return pred(&got)
		})
		return &got
	}
	waitLog(start, 30*time.Second, "tails of both pods", func(st *api.LogStatus) bool {
		return st.Lines == 20 && len(st.Pods) == 2 && st.Following && st.History == nil
	})
	check(read(false), map[string][2]int{orig[0]: {16, 20}, orig[1]: {16, 20}})
	if st := must(e.h.c.LogStatus(id)); st.State != api.LogTail || podState(&st, orig[0]).State != api.LogPodFollowing {
		t.Fatalf("status after the tails %+v", st)
	}

	// A scale-up adds a pod, which joins with its whole log.
	start = e.h.mark()
	if err := e.h.c.Scale(ctx, ref, 3, ""); err != nil {
		t.Fatal(err)
	}
	st := waitLog(start, 3*time.Minute, "the new pod's lines", func(st *api.LogStatus) bool {
		return len(st.Pods) == 3 && st.Lines == 60
	})
	var added string
	for _, p := range st.Pods {
		if !slices.Contains(orig, p.Name) {
			added = p.Name
		}
	}
	waited := waitLog(start, time.Second, "a waiting note for the new pod", func(st *api.LogStatus) bool {
		return podState(st, added).Waiting != ""
	})
	t.Logf("waiting note of the new pod: %q", podState(waited, added).Waiting)
	check(read(false), map[string][2]int{orig[0]: {16, 20}, orig[1]: {16, 20}, added: {1, 20}})
	if err := e.h.c.SetLogSources(id, api.LogSourceFilter{Pods: []string{added}}); err != nil {
		t.Fatal(err)
	}
	check(read(true), map[string][2]int{added: {1, 20}})

	// A deleted pod is gone and keeps its lines; its replacement joins.
	start = e.h.mark()
	if err := e.kube.CoreV1().Pods(e.ns).Delete(ctx, orig[0], metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	st = waitLog(start, 3*time.Minute, "gone pod and the replacement's lines", func(st *api.LogStatus) bool {
		return len(st.Pods) == 4 && podState(st, orig[0]).State == api.LogPodGone && st.Lines == 100
	})
	var repl string
	for _, p := range st.Pods {
		if p.Name != added && !slices.Contains(orig, p.Name) {
			repl = p.Name
		}
	}
	if st.Pods[3].Name != orig[0] || st.Pods[3].Error != nil {
		t.Fatalf("pods after the deletion %+v", st.Pods)
	}
	if err := e.h.c.SetLogSources(id, api.LogSourceFilter{Pods: []string{orig[0]}}); err != nil {
		t.Fatal(err)
	}
	check(read(true), map[string][2]int{orig[0]: {16, 20}})
	if res := must(e.h.c.SearchLog(id, api.SearchSpec{Query: "SIDE LINE 2"})); len(res.Matches) != 1 {
		t.Fatalf("search within the gone pod %+v", res)
	}
	if err := e.h.c.SetLogSources(id, api.LogSourceFilter{}); err != nil {
		t.Fatal(err)
	}
	if res := must(e.h.c.SearchLog(id, api.SearchSpec{Query: "side line 20"})); len(res.Matches) != 4 {
		t.Fatalf("search across pods %+v", res)
	}

	// The full log merges the full logs of the live pods with the gone pod's lines by timestamp.
	// Lines of the full log land before and between the old lines; the old
	// first line, a line of the gone pod or another tail, keeps its exact place.
	oldFirst := read(false)[0]
	// The tails merged in as one history batch, which counted as an epoch.
	epoch := must(e.h.c.LogStatus(id)).Epoch
	start = e.h.mark()
	if err := e.h.c.LoadFullLog(id); err != nil {
		t.Fatal(err)
	}
	full := e.h.waitFor(start, time.Minute, "full log", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.State == api.LogComplete }).LogStatus
	if full.Lines != 130 || full.Epoch != epoch+1 || full.Prepended != 30 {
		t.Fatalf("full log status %+v", full)
	}
	lines := read(false)
	if lines[full.OldFirstLine] != oldFirst {
		t.Fatalf("old first line %+v now at %d, which holds %+v", oldFirst, full.OldFirstLine, lines[full.OldFirstLine])
	}
	t.Logf("the old first line moved to %d; %d lines were added", full.OldFirstLine, full.Prepended)
	check(lines, map[string][2]int{orig[0]: {16, 20}, orig[1]: {1, 20}, added: {1, 20}, repl: {1, 20}})
	for i := 1; i < len(lines); i++ {
		if lines[i].ts < lines[i-1].ts {
			t.Fatalf("line %d %+v is older than line %d %+v", i, lines[i], i-1, lines[i-1])
		}
	}
	e.h.c.CloseLog(id)

	path := t.TempDir() + "/wl.log"
	if err := e.h.c.DownloadLog(ctx, ref, api.LogOptions{Sources: &api.LogSourceFilter{Pods: []string{orig[1]}, Containers: []string{"app"}}}, path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	short := orig[1][strings.LastIndexByte(orig[1], '-')+1:]
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); err != nil || len(got) != 20 || got[0] != "["+short+"/app] app line 01" || got[19] != "["+short+"/app] app line 20" {
		t.Fatalf("download: %v %q", err, got)
	}
}

// A workload log on a real cluster streams new lines before the history of
// its pods arrives, here held back by three seconds: the pods first, then
// live ticks while History reports nothing loaded, then the history as one
// prepend that keeps the old first line at OldFirstLine. Each container's
// lines then run in order with no tick twice.
func TestE2EWorkloadLogFollowsBeforeHistory(t *testing.T) {
	mustT = t
	e := newE2E(t, func(o *core.Options) { o.LogHistoryDelay = 3 * time.Second })
	ctx := context.Background()
	labels := map[string]string{"app": "fast"}
	script := []string{"sh", "-c", `i=1; while [ $i -le 300 ]; do echo burst-$i; i=$((i+1)); done; i=1; while true; do echo tick-$i; i=$((i+1)); sleep 0.3; done`}
	if _, err := e.kube.AppsV1().Deployments(e.ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "fast"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: ptr(int64(1)),
					Containers:                    []corev1.Container{{Name: "app", Image: "busybox:1.36", Command: script}},
				},
			},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Minute, "both pods running", func() bool {
		pods, err := e.kube.CoreV1().Pods(e.ns).List(ctx, metav1.ListOptions{LabelSelector: "app=fast", FieldSelector: "status.phase=Running"})
		return err == nil && len(pods.Items) == 2
	})
	time.Sleep(2 * time.Second)

	ref := api.ObjectRef{Context: e.ctx, GVR: gvrDeployments, Namespace: e.ns, Name: "fast"}
	start := e.h.mark()
	id := must(e.h.c.OpenLog(ref, api.LogOptions{Follow: true}))
	defer e.h.c.CloseLog(id)
	isLog := func(ev api.Event) bool { return ev.Type == api.EvLogStatus && ev.LogStatus.ID == id }
	first := e.h.waitFor(start, 30*time.Second, "the pod list", func(ev api.Event) bool { return isLog(ev) && len(ev.LogStatus.Pods) > 0 }).LogStatus
	if len(first.Pods) != 2 || first.Lines != 0 || first.History == nil || first.History.Total != 2 {
		t.Fatalf("first status %+v", first)
	}
	live := e.h.waitFor(start, 10*time.Second, "live lines", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.Lines >= 4 }).LogStatus
	if live.History == nil || live.History.Loaded != 0 || live.Epoch != 0 {
		t.Fatalf("live lines arrived with %+v", live)
	}
	top := must(e.h.c.LogLines(id, 0, 1)).Lines[0]
	if !strings.HasPrefix(top, "tick-") {
		t.Fatalf("first live line %q", top)
	}
	st := e.h.waitFor(start, 30*time.Second, "the history", func(ev api.Event) bool { return isLog(ev) && ev.LogStatus.History == nil }).LogStatus
	if st.Epoch != 1 || st.OldFirstLine < 600 {
		t.Fatalf("status after the history %+v", st)
	}
	if got := must(e.h.c.LogLines(id, st.OldFirstLine, 1)).Lines[0]; got != top {
		t.Fatalf("old first line %q is at %d, which holds %q", top, st.OldFirstLine, got)
	}
	ll := must(e.h.c.LogLines(id, 0, 5000))
	last := map[string]int{}
	for i, s := range ll.Lines {
		src := ll.Sources[ll.SourceIndex[i]].Pod
		kind, n, _ := strings.Cut(s, "-")
		v, _ := strconv.Atoi(n)
		if kind == "tick" {
			v += 1000
		}
		if v <= last[src] {
			t.Fatalf("line %d %q of %s follows line %d", i, s, src, last[src])
		}
		last[src] = v
	}
}
