package tui_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// The E2E tests need a cluster that runs pods. They read LUNS_E2E_KUBECONFIG
// and LUNS_E2E_CONTEXT, create a namespace, and delete it afterwards.
func newE2E(t *testing.T) (kubernetes.Interface, string, string, string) {
	t.Helper()
	if os.Getenv("LUNS_E2E") == "" {
		t.Skip("set LUNS_E2E=1, LUNS_E2E_KUBECONFIG, and LUNS_E2E_CONTEXT to run")
	}
	kc, ctxName := os.Getenv("LUNS_E2E_KUBECONFIG"), os.Getenv("LUNS_E2E_CONTEXT")
	if kc == "" || ctxName == "" {
		t.Fatal("LUNS_E2E_KUBECONFIG and LUNS_E2E_CONTEXT must be set")
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kc}, &clientcmd.ConfigOverrides{CurrentContext: ctxName}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	kube := kubernetes.NewForConfigOrDie(cfg)
	ns, err := kube.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "luns-tui-e2e-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kube.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{}) })
	return kube, kc, ctxName, ns.Name
}

func waitRunning(t *testing.T, kube kubernetes.Interface, ns, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		p, err := kube.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err == nil && p.Status.Phase == corev1.PodRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s not running: %v", name, err)
		}
		time.Sleep(time.Second)
	}
}

// Logs of a pod with three containers: the container prompt, the followed
// tail with SGR colours kept and other escape sequences removed, the full log
// loaded by scrolling to the top, the regex filter and its inverse over the
// whole log, timestamps, saving, $PAGER, the time ranges, head, and all
// containers merged with a prefix. Then the pod's container list starts a
// shell without a prompt, reports its exit code, and attaches to a
// container's main process. client-go logs no failed stdin copy when the
// sessions end.
func TestE2ELogsAndExec(t *testing.T) {
	klogOut := captureKlog(t)
	kube, kc, ctxName, ns := newE2E(t)
	ctx := context.Background()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "writer"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			Containers: []corev1.Container{
				{Name: "main", Image: "busybox:1.36", Command: []string{"sh", "-c",
					`seq 1 5000; printf '\033[31mred-text\033[0m \033]0;title\007tail\n'; echo done-writing; sleep 3600`}},
				{Name: "side", Image: "busybox:1.36", Command: []string{"sh", "-c", "echo side-says-hi; sleep 3600"}},
				{Name: "tty", Image: "busybox:1.36", Command: []string{"sh"}, Stdin: true, TTY: true},
			},
		},
	}
	if _, err := kube.CoreV1().Pods(ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitRunning(t, kube, ns, "writer")

	dir := t.TempDir()
	t.Chdir(dir)
	pager := filepath.Join(dir, "pager.sh")
	writeFile(t, pager, "#!/bin/sh\ncp \"$1\" '"+filepath.Join(dir, "paged.txt")+"'\n")
	opts := newOptions(dir, kc)
	opts.Context = ctxName
	opts.Env = append(opts.Env, "PAGER="+pager)
	tm := startTUI(t, opts)
	tm.send(":pods " + ns + keyEnter)
	tm.waitFor("writer", "Running", "1 rows")

	tm.send("l")
	tm.waitFor("Container of writer", "main", "side", "tty", "(all containers)")
	tm.send(keyEnter)
	tm.waitFor("Logs  "+ns+"/writer [main]", "1000 lines", "autoscroll", "red-text tail", "done-writing", "Scroll above the first line to load the full log.")
	if s := tm.screen(); strings.Contains(s, "title") || strings.Contains(s, "[31m") {
		t.Fatalf("escape sequences shown as text:\n%s", s)
	}
	tm.send("g")
	tm.waitFor("5002 lines", "paused")
	tm.waitMatch(`(Start of the available log|rotated)`)
	tm.send("g")
	tm.waitMatch(`\n1\n2\n3\n`)
	tm.send("/", `^42\d\d$`, keyEnter)
	tm.waitFor(`filter: /^42\d\d$ (100 matching)`)
	tm.send("g")
	tm.waitMatch(`\n4200\n4201\n`)
	tm.send("/", ctrlU, `!^\d+$`, keyEnter)
	tm.waitFor("(2 matching)", "red-text tail", "done-writing")
	tm.send(keyEsc)
	tm.waitGone("matching)")
	tm.send("t")
	tm.waitMatch(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d[.0-9]*Z \d+`)
	tm.send("t", ctrlS)
	m := tm.waitMatch(`saved log to (\S+)`)
	if b, err := os.ReadFile(m[1]); err != nil || !strings.HasSuffix(string(b), "done-writing\n") || !strings.HasPrefix(string(b), "1\n2\n") {
		t.Fatalf("saved log %s: %v", m[1], err)
	}
	tm.send("o")
	eventually(t, "pager run", func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "paged.txt"))
		return err == nil && strings.Contains(string(b), "\n4242\n")
	})
	tm.waitFor("Logs  " + ns + "/writer [main]")
	tm.send("5")
	tm.waitFor("range: 30m", "Lines from the last 30m.", "done-writing")
	tm.send("1")
	tm.waitFor("range: head", "paused")
	tm.waitMatch(`\n1\n2\n3\n`)
	tm.send("0")
	tm.waitFor("range: tail", "autoscroll", "1000 lines")
	tm.send("a")
	tm.waitFor("[all containers]", "[side] side-says-hi", "[main] done-writing")
	tm.send(keyEsc)
	tm.waitFor("1 rows", "writer")

	tm.send(keyEnter)
	tm.waitFor("Containers", "main", "side", "tty", "Running")
	tm.send("s")
	tm.waitFor("luns: shell in "+ns+"/writer [main]", "/ #")
	tm.send("stty size; echo luns-$((40+2))" + keyEnter)
	tm.waitFor(fmt.Sprintf("%d %d", termH, termW), "luns-42")
	tm.send("exit 3" + keyEnter)
	tm.waitFor("shell in "+ns+"/writer: exited with code 3", "Containers")
	tm.send("j", "j", "a")
	tm.waitFor("luns: attached to " + ns + "/writer [tty]")
	tm.send("echo att-$((40+2))" + keyEnter)
	tm.waitFor("att-42")
	tm.send("exit" + keyEnter)
	tm.waitMatch(`attach to ` + ns + `/writer( ended|: )`)
	time.Sleep(time.Second)
	if out := klogOut(); strings.Contains(out, "Copying stdin failed") || strings.Contains(out, "closed pipe") {
		t.Fatalf("client-go logged a failed stdin copy:\n%s", out)
	}
	tm.waitFor("Containers")
}

// A log opened while the init container runs shows the Waiting state with
// its reason, then the main container's output. The detail of a running
// metrics-server pod shows its current usage, and the Pods table shows CPU
// and MEM columns that sort numerically.
func TestE2EWaitingLogAndPodUsage(t *testing.T) {
	kube, kc, ctxName, ns := newE2E(t)
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "slow"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(1)),
			InitContainers:                []corev1.Container{{Name: "init", Image: "busybox:1.36", Command: []string{"sleep", "10"}}},
			Containers:                    []corev1.Container{{Name: "main", Image: "busybox:1.36", Command: []string{"sh", "-c", "echo started-main; sleep 3600"}}},
		},
	}
	if _, err := kube.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	opts := newOptions(dir, kc)
	opts.Context = ctxName
	tm := startTUI(t, opts)
	tm.send(":pods " + ns + keyEnter)
	tm.waitFor("slow", "1 rows")
	tm.send("l")
	tm.waitMatch(`Waiting for the container to start: \S+`)
	tm.waitFor("started-main", "autoscroll")
	tm.waitGone("Waiting for the container")
	tm.send(keyEsc)

	tm.send(":pods kube-system"+keyEnter, "/^metrics-server", keyEnter)
	tm.waitFor("ns: kube-system", "filter: /^metrics-server", "1 rows")
	tm.send("y")
	tm.waitFor("Resources", "CPU USED")
	tm.waitMatch(`metrics-server\s+\S+\s+\S+\s+\S+\s+\S+\s+\d+m\s+\d+(Mi|Ki)`)

	// The Pods table has CPU and MEM after RESTARTS, filled from metrics-server,
	// and the column cursor sorts by CPU in numeric order.
	tm.send(keyEsc, keyEsc)
	tm.waitGone("filter: /^metrics-server")
	tm.waitMatch(`RESTARTS\s+CPU\s+MEM`)
	tm.waitMatch(`metrics-server\S*\s.*\s\d+m\s+\d+(\.\d)?(Ki|Mi|Gi)\s`)
	tm.send(shiftRt, shiftRt, shiftRt, shiftRt, "O")
	tm.waitFor("CPU↑")
	tm.send("O")
	tm.waitFor("CPU↓")
	tm.waitUntil("rows in descending CPU order", cpuDescending)
}

// cpuDescending reports whether the table rows below the header with CPU↓
// show CPU values in descending numeric order, with at least two values. An
// empty cell, a pod without a sample, counts as below zero.
func cpuDescending(screen string) bool {
	lines := strings.Split(screen, "\n")
	for i, l := range lines {
		at := strings.Index(l, "CPU↓")
		end := strings.Index(l, "MEM")
		if at < 0 || end < at {
			continue
		}
		from, to := len([]rune(l[:at])), len([]rune(l[:end]))
		var cpus []float64
		for _, row := range lines[i+1:] {
			r := []rune(row)
			if strings.TrimSpace(row) == "" || len(r) < to {
				break
			}
			t := strings.TrimSpace(string(r[from:to]))
			v := -1.0
			if t != "" {
				n, err := strconv.ParseFloat(strings.TrimSuffix(t, "m"), 64)
				if err != nil {
					break
				}
				if v = n; !strings.HasSuffix(t, "m") {
					v *= 1000
				}
			}
			if len(cpus) > 0 && cpus[len(cpus)-1] < v {
				return false
			}
			cpus = append(cpus, v)
		}
		return len(cpus) >= 2 && cpus[1] > 0
	}
	return false
}

// A service port-forward prefilled from the service port serves traffic from
// the backing pod, shows in :pf, and stops with ctrl-d.
func TestE2EPortForward(t *testing.T) {
	kube, kc, ctxName, ns := newE2E(t)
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
	if _, err := kube.AppsV1().Deployments(ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "pf"},
		Spec:       corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}}},
	}
	if _, err := kube.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	opts := newOptions(dir, kc)
	opts.Context = ctxName
	tm := startTUI(t, opts)
	tm.send(":deploy " + ns + keyEnter)
	tm.waitFor("pf", "1/1")
	tm.send(":svc " + ns + keyEnter)
	tm.waitFor("pf", "80/TCP", "1 rows")
	tm.send("F")
	tm.waitFor("Port-forward service " + ns + "/pf, local:remote (local 0 picks a free port): 0:80")
	tm.send(keyEnter)
	m := tm.waitMatch(`forwarding 127\.0\.0\.1:(\d+) to (\S+):80`)
	port, _ := strconv.Atoi(m[1])
	podName := m[2]
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := strings.TrimSpace(string(body)); got != podName {
		t.Fatalf("served %q, want pod %q", got, podName)
	}
	tm.send(":pf" + keyEnter)
	tm.waitFor(fmt.Sprintf("127.0.0.1:%d", port), "Active", podName, "service/"+ns+"/pf")
	tm.send(ctrlD)
	tm.waitFor("stopped port-forward to "+ns+"/pf", "No port-forwards.")
	if _, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)); err == nil {
		t.Fatal("stopped forward still accepts connections")
	}
}

// The log of a Deployment merges the lines of its pods. Each line starts
// with the pod's short name and container in the pod's bright colour, in a
// column that lines the messages up. shift-p narrows the log to one pod,
// which also narrows the saved log. Scrolling to the top loads the full
// merged log. Scaling to three replicas adds the new pod to the pod line,
// and a deleted pod is marked gone while its lines stay searchable.
func TestE2EWorkloadLogs(t *testing.T) {
	kube, kc, ctxName, ns := newE2E(t)
	ctx := context.Background()
	labels := map[string]string{"app": "talk"}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "talk"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: ptr(int64(1)),
					Containers: []corev1.Container{{Name: "app", Image: "busybox:1.36", Command: []string{"sh", "-c",
						`i=0; while [ $i -lt 1500 ]; do i=$((i+1)); echo "boot-$HOSTNAME-$i"; done; sleep 2; ` +
							`i=0; while true; do i=$((i+1)); echo "msg-$HOSTNAME-$i"; sleep 0.5; done`}}},
				},
			},
		},
	}
	if _, err := kube.AppsV1().Deployments(ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// running waits until n pods run and have written a message line.
	running := func(n int) []corev1.Pod {
		t.Helper()
		var pods []corev1.Pod
		eventuallyLong(t, fmt.Sprintf("%d running pods with output", n), func() bool {
			list, err := kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=talk"})
			if err != nil {
				return false
			}
			pods = nil
			for _, p := range list.Items {
				if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
					continue
				}
				out, err := kube.CoreV1().Pods(ns).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr(int64(1))}).DoRaw(ctx)
				if err != nil || !strings.Contains(string(out), "msg-") {
					return false
				}
				pods = append(pods, p)
			}
			return len(pods) == n
		})
		return pods
	}
	short := func(p corev1.Pod) string { return strings.TrimPrefix(p.Name, p.GenerateName) }
	pods := running(2)

	dir := t.TempDir()
	t.Chdir(dir)
	opts := newOptions(dir, kc)
	opts.Context = ctxName
	tm := startTUI(t, opts)
	tm.send(":deploy " + ns + keyEnter)
	tm.waitFor("talk", "2/2")
	tm.send("l")
	tm.waitFor("Logs  deployment "+ns+"/talk", "2 pods", "autoscroll")
	for _, p := range pods {
		tm.waitMatch(`(?m)^` + short(p) + `/app\s+msg-` + p.Name + `-\d+`)
	}
	col := map[string]int{}
	s := tm.screen()
	for _, p := range pods {
		for _, line := range strings.Split(s, "\n") {
			if i := strings.Index(line, "msg-"+p.Name); i > 0 && strings.HasPrefix(line, short(p)+"/app") {
				col[p.Name] = i
			}
		}
	}
	if col[pods[0].Name] == 0 || col[pods[0].Name] != col[pods[1].Name] {
		t.Fatalf("messages start in columns %v; screen:\n%s", col, s)
	}
	c0, c1 := tm.fgOf("msg-"+pods[0].Name, short(pods[0])), tm.fgOf("msg-"+pods[1].Name, short(pods[1]))
	if !brightColor(c0) || !brightColor(c1) || c0 == c1 {
		t.Fatalf("prefix colours %v and %v, want two different bright colours", c0, c1)
	}

	// Show one pod only; the saved log then holds only its lines.
	tm.send("P")
	tm.waitFor("Pods and containers of talk", "[x] app")
	tm.send(space)
	hidden := tm.waitMatch(`\[ \] (\S+)\s+Following`)[1]
	shown := pods[0]
	if short(shown) == hidden {
		shown = pods[1]
	}
	tm.send(keyEnter)
	tm.waitFor("showing 1 of 2 pods")
	tm.waitUntil("only the lines of "+shown.Name, func(s string) bool {
		return strings.Contains(s, "msg-"+shown.Name) && !strings.Contains(s, "-"+hidden+"-")
	})
	tm.send(ctrlS)
	saved := tm.waitMatch(`saved log to (\S+)`)[1]
	b, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "["+short(shown)+"/app] boot-"+shown.Name+"-1\n") || strings.Contains(string(b), "-"+hidden+"-") {
		t.Fatalf("saved log %s holds other pods or misses %s:\n%.400s", saved, shown.Name, b)
	}
	tm.send("P", "a", keyEnter)
	tm.waitGone("showing")

	// The tail holds the last 1000 lines of each pod; the top loads the rest
	// and keeps the same first line on screen until the next scroll up.
	firstRow := regexp.MustCompile(`(?m)^pods:.*\n(.*)\n`)
	tm.send("g")
	s = tm.waitUntil("the top of the tail", func(s string) bool {
		return strings.Contains(s, "paused") && firstRow.MatchString(s)
	})
	tail := ""
	if strings.Contains(s, "Showing the most recent lines") || strings.Contains(s, "Loading the full log") {
		tail = strings.TrimSpace(firstRow.FindStringSubmatch(s)[1])
	}
	tm.waitMatch(`(Start of the available log|rotated)`)
	s = tm.screen()
	if regexp.MustCompile(`/app\s+boot-\S+-1\s*\n`).MatchString(s) {
		t.Fatalf("the full log moved the view to its first line:\n%s", s)
	}
	if top := strings.TrimSpace(firstRow.FindStringSubmatch(s)[1]); tail == "" {
		t.Logf("the full log loaded before the tail's top line was seen; top line now %q", top)
	} else if top != tail {
		t.Fatalf("the top line was %q before the full log loaded and %q after:\n%s", tail, top, s)
	}
	tm.send("g")
	tm.waitMatch(`/app\s+boot-\S+-1\s*\n.*/app\s+boot-\S+-2\s*\n`)
	tm.send("s")
	tm.waitFor("autoscroll")

	// A new pod joins the log, and a deleted pod is gone but keeps its lines.
	sc, err := kube.AppsV1().Deployments(ns).GetScale(ctx, "talk", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sc.Spec.Replicas = 3
	if _, err := kube.AppsV1().Deployments(ns).UpdateScale(ctx, "talk", sc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	var added corev1.Pod
	for _, p := range running(3) {
		if p.Name != pods[0].Name && p.Name != pods[1].Name {
			added = p
		}
	}
	tm.waitFor("3 pods", "pods:  ")
	tm.waitMatch(`(?m)^` + short(added) + `/app\s+msg-` + added.Name + `-\d+`)
	if err := kube.CoreV1().Pods(ns).Delete(ctx, pods[0].Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	tm.waitFor(short(pods[0])+" gone", "1 gone")
	tm.send("P")
	tm.waitMatch(`\[x\] ` + short(pods[0]) + `\s+Gone\s+` + pods[0].Name)
	tm.send(keyEsc)
	tm.send("/", "msg-"+pods[0].Name+"-", keyEnter)
	m := tm.waitMatch(`\((\d+) matching\)`)
	if n, _ := strconv.Atoi(m[1]); n == 0 {
		t.Fatalf("no lines of the gone pod %s remain", pods[0].Name)
	}
	tm.waitMatch(`(?m)^` + short(pods[0]) + `/app\s+msg-` + pods[0].Name + `-\d+`)
}

// eventuallyLong is eventually with the time a cluster needs to start pods.
func eventuallyLong(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(time.Second)
	}
}
