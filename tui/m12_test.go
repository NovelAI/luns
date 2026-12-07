package tui_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A detail page opened from a table row shows the row's fields at once and
// the full object when it arrives, which a proxy delays by three seconds. A
// workload log follows its pods while their history loads; the history
// merges in as a prepend that keeps the view at the bottom while it follows,
// and keeps the visible lines in place after the user scrolled up.
func TestDetailPlaceholderAndLogPrepend(t *testing.T) {
	ns := env.Namespace(t, "fast")
	ctx := context.Background()
	kube := env.Kube
	labels := map[string]string{"app": "web"}
	if _, err := kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	proxy := env.NewLogProxy(t)
	past := time.Now().Add(-10 * time.Minute)
	pods := []string{"web-7d9c-aaaaa", "web-7d9c-bbbbb"}
	for _, name := range pods {
		if _, err := kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		lines := make([]string, 100)
		for i := range lines {
			lines[i] = fmt.Sprintf("hist %s %03d", name, i+1)
		}
		proxy.Write(ns, name, "main", past, lines...)
	}
	// The detail is a watch with a field selector; a read follows when it is slow.
	proxy.Slow("metadata.name=web", 3*time.Second)
	proxy.Slow("/deployments/web", 3*time.Second)

	dir := t.TempDir()
	kc := env.NewKubeconfig().AdminVia("admin", proxy).Write(t, dir)
	opts := newOptions(dir, kc)
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.send(":deploy " + ns + keyEnter)
	tm.waitFor("Deployments", "web", "1 rows", "0/2")
	opened := time.Now()
	tm.send("y")
	tm.waitFor("Deployment web", "Namespace", ns, "Ready", "0/2", "loading the full object…")
	if took := time.Since(opened); took > 2*time.Second {
		t.Fatalf("the row's fields showed after %s", took)
	}
	tm.waitFor("Replica sets", "kind: Deployment")
	tm.waitGone("loading the full object…")
	tm.send(keyEsc)
	tm.waitFor("1 rows")

	// The log follows both pods while the proxy holds their history.
	live := func(tag string, n int) {
		for _, name := range pods {
			lines := make([]string, n)
			for i := range lines {
				lines[i] = fmt.Sprintf("%s %s %02d", tag, name, i+1)
			}
			proxy.Write(ns, name, "main", time.Now(), lines...)
		}
	}
	proxy.Hold()
	tm.send("l")
	tm.waitFor("Loading the recent lines of each container: 0 of 2", "2 pods")
	// bottom is the last log line on screen, above the status bar.
	bottom := func(scr string) string {
		lines := strings.Split(strings.TrimRight(scr, "\n "), "\n")
		return strings.TrimSpace(lines[len(lines)-2])
	}
	live("live", 40)
	// The status can show the new count a frame before the lines it reads.
	lastLive := regexp.MustCompile(`live web-7d9c-\w+ 40$`)
	last := bottom(tm.waitUntil("the last live line at the bottom while following", func(s string) bool {
		return strings.Contains(s, "80 lines") && strings.Contains(s, "autoscroll") && lastLive.MatchString(bottom(s))
	}))
	proxy.Release(2)
	scr := tm.waitFor("current log file", "280 lines")
	if got := bottom(scr); got != last || !strings.Contains(scr, "autoscroll") {
		t.Fatalf("the view left the bottom when the history merged, %q became %q:\n%s", last, got, scr)
	}

	// After the user scrolls up, the history keeps the visible lines in place.
	// The reopened log follows from its open on, at second precision; let
	// the first live lines fall into an earlier second.
	time.Sleep(1100 * time.Millisecond)
	tm.send("t")
	tm.waitFor("timestamps", "Loading the recent lines of each container: 0 of 2")
	live("more", 40)
	tm.waitFor("80 lines", "more web-7d9c-")
	for range 10 {
		tm.send(keyUp)
	}
	tm.waitFor("paused")
	// The first visible line once every key is handled and the screen settled.
	first := regexp.MustCompile(`more web-7d9c-\w+ \d\d`)
	top := ""
	for settled := 0; settled < 3; {
		time.Sleep(150 * time.Millisecond)
		if cur := first.FindString(tm.screen()); cur != top {
			top, settled = cur, 0
		} else {
			settled++
		}
	}
	if top == "" {
		t.Fatalf("no line on screen:\n%s", tm.screen())
	}
	proxy.Release(2)
	scr = tm.waitFor("current log file", "360 lines")
	if got := first.FindString(scr); got != top {
		t.Fatalf("the first visible line was %q and is %q after the history merged:\n%s", top, got, scr)
	}
}
