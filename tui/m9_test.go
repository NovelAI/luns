package tui_test

import (
	"context"
	"image/color"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// brightColor reports whether c is one of the bright ANSI colours that pod
// prefixes use, from bright red to bright cyan.
func brightColor(c color.Color) bool {
	b, ok := c.(ansi.BasicColor)
	return ok && b >= ansi.BrightRed && b <= ansi.BrightCyan
}

// l on a Deployment opens the merged log of its pods. envtest has no
// kubelet, so the pods never write lines; the test covers what the log
// status drives. The view line counts the pods, and the pod line shows each
// pod in its own bright colour with its waiting state. shift-p lists the
// pods with their state and waiting note and the containers; unchecking a
// pod and a container narrows the log and greys the pod, and a checks all
// again. A deleted pod is marked gone. l on the Deployment's detail page
// opens a new log of the remaining pods, and the help lists the keys.
func TestWorkloadLogPods(t *testing.T) {
	ns := env.Namespace(t, "wlog")
	ctx := context.Background()
	kube := env.Kube
	deployment(t, ns, "web", 3)
	mkPod := func(name string) *corev1.Pod {
		p, err := kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app": "web"}},
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr(int64(0)),
				InitContainers:                []corev1.Container{{Name: "init", Image: "busybox"}},
				Containers:                    []corev1.Container{{Name: "app", Image: "busybox"}},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Selection order: running first, then newest. Creation times have
	// second precision, so charlie is older than bravo.
	mkPod("web-charlie")
	time.Sleep(1100 * time.Millisecond)
	mkPod("web-bravo")
	alpha := mkPod("web-alpha")
	alpha.Status.Phase = corev1.PodRunning
	if _, err := kube.CoreV1().Pods(ns).UpdateStatus(ctx, alpha, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.send(":deploy "+ns+keyEnter, "?")
	tm.waitFor("Keys for deployments", "logs of all its pods, merged")
	tm.send(keyEsc)
	tm.waitFor("web", "1 rows")
	tm.send("l")
	tm.waitFor("Logs  deployment "+ns+"/web", "3 pods", "pods:  alpha waiting  bravo waiting  charlie waiting", "No log lines yet.")
	ca, cb := tm.fgOf("pods:", "alpha"), tm.fgOf("pods:", "bravo")
	if !brightColor(ca) || !brightColor(cb) || ca == cb {
		t.Fatalf("pod colours %v and %v, want two different bright colours", ca, cb)
	}

	tm.send("P")
	tm.waitMatch(`\[x\] alpha\s+Following\s+web-alpha\s+waiting: init: Pending`)
	tm.waitMatch(`\[x\] bravo\s+Following\s+web-bravo`)
	tm.waitMatch(`\[x\] charlie\s+Following\s+web-charlie\s+waiting: init: Pending`)
	tm.waitFor("Containers", "[x] init", "[x] app")
	tm.send(space, keyEnter)
	tm.waitFor("showing 2 of 3 pods", "No lines from the chosen pods and containers yet.")
	tm.waitColor("pods:", "alpha", ansi.BrightBlack)
	if c := tm.fgOf("pods:", "bravo"); c != cb {
		t.Fatalf("bravo changed colour from %v to %v", cb, c)
	}
	tm.send("P")
	tm.waitFor("[ ] alpha", "[x] bravo")
	tm.send("G", "k", space, keyEnter)
	tm.waitFor("showing 2 of 3 pods, containers app")
	tm.send("P", "a", keyEnter)
	tm.waitGone("showing")
	tm.waitColor("pods:", "alpha", ca.(ansi.BasicColor))
	tm.send("?")
	tm.waitFor("shift-p", "choose the pods and containers to show", "ctrl-s and o leave out deleted pods")
	tm.send(keyEsc)

	if err := kube.CoreV1().Pods(ns).Delete(ctx, "web-alpha", metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	tm.waitFor("2 pods, 1 gone", "alpha gone", "charlie waiting")

	tm.send(keyEsc)
	tm.waitFor("web", "1 rows")
	tm.send("y")
	tm.waitFor("Detail", "deployments "+ns+"/web (admin)")
	tm.send("l")
	tm.waitFor("Logs  deployment "+ns+"/web", "2 pods", "pods:  bravo waiting  charlie waiting")
}

// With 90 pods the pod line of a workload log counts the pods by state
// instead of listing them, and the pod picker lists every pod under a
// heading that stays in place while the list scrolls.
func TestWorkloadLogManyPods(t *testing.T) {
	ns := env.Namespace(t, "wlogmany")
	ctx := context.Background()
	kube := env.Kube
	deployment(t, ns, "web", 90)
	var names []string
	for range 90 {
		p, err := kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "web-5d8f7c9b4-", Labels: map[string]string{"app": "web"}},
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr(int64(0)),
				Containers:                    []corev1.Container{{Name: "app", Image: "busybox"}, {Name: "proxy", Image: "busybox"}},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, p.Name)
	}

	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.send(":deploy " + ns + keyEnter)
	tm.waitFor("web", "1 rows")
	tm.send("l")
	tm.waitFor("Logs  deployment "+ns+"/web", "90 pods", "pods: 90  90 following  90 waiting   shift-p lists them")
	if err := kube.CoreV1().Pods(ns).Delete(ctx, names[0], metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	tm.waitFor("89 pods, 1 gone", "pods: 90  89 following  89 waiting  1 gone")

	tm.send("P")
	tm.waitFor("Pods  90, 90 checked, at 1")
	tm.send("G")
	tm.waitFor("Pods  90, 90 checked", "Containers", "[x] app", "[x] proxy")
	tm.waitGone("at 1")
	// Two keys up from the last container is the last pod, the gone one.
	tm.send("k", "k")
	tm.waitMatch(`Pods  90, 90 checked, at 90\n(?:.*\n)*.*\[x\] \w+\s+Gone\s+web-5d8f7c9b4-`)
	tm.send(space, keyEnter)
	tm.waitFor("showing 89 of 90 pods", "pods: 90  89 following  89 waiting  1 gone  89 shown")
}
