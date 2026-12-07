package tui_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/internal/testenv"
	"github.com/NovelAI/luns/tui"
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

const (
	keyEnter = "\r"
	keyEsc   = "\x1b"
	keyTab   = "\t"
	keyDown  = "\x1b[B"
	keyUp    = "\x1b[A"
	ctrlD    = "\x04"
	ctrlK    = "\x0b"
	ctrlR    = "\x12"
	ctrlS    = "\x13"
	ctrlT    = "\x14"
	ctrlW    = "\x17"
	ctrlL    = "\x0c"
	ctrlZ    = "\x1a"
	ctrlBsl  = "\x1c"
	ctrlSpc  = "\x00"
	space    = " "
	shiftRt  = "\x1b[1;2C"
	shiftTab = "\x1b[Z"
)

// alt returns an alt-modified key as a terminal sends it: ESC, then the key.
func alt(k string) string { return "\x1b" + k }

// term runs the real TUI program against a virtual terminal emulator at a
// fixed size. Tests type into its input and read the rendered screen.
type term struct {
	t      *testing.T
	dir    string
	opts   tui.Options
	mu     sync.Mutex
	emu    *vt.Emulator
	in     *os.File
	cancel context.CancelFunc
	done   chan error
}

const termW, termH = 150, 36

// newOptions returns TUI options for a test: files under dir, fast retries,
// and the given kubeconfig only.
func newOptions(dir, kubeconfig string) tui.Options {
	return tui.Options{
		Core:     tuiCore(dir, kubeconfig),
		StateDir: filepath.Join(dir, "state"),
		Env:      []string{"TERM=xterm-256color", "HOME=" + dir, "PATH=" + os.Getenv("PATH"), "EDITOR=false"},
	}
}

func tuiCore(dir, kubeconfig string) core.Options {
	return core.Options{
		ConfigPath:  filepath.Join(dir, "config", "config.yaml"),
		CacheDir:    filepath.Join(dir, "cache"),
		Kubeconfigs: []string{kubeconfig},
		RetryBase:   100 * time.Millisecond,
		RetryMax:    time.Second,
		GracePeriod: time.Second,
	}
}

// startTUI runs the TUI on a pseudo-terminal until the test ends. The
// terminal side goes through a virtual terminal emulator.
func startTUI(t *testing.T, opts tui.Options) *term {
	t.Helper()
	emu := vt.NewEmulator(termW, termH)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: termH, Cols: termW}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tm := &term{t: t, opts: opts, emu: emu, in: ptmx, cancel: cancel, done: make(chan error, 1)}
	opts.Input, opts.Output = tty, tty
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				tm.mu.Lock()
				_, _ = emu.Write(buf[:n])
				tm.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	// The emulator answers terminal queries on its own input side; pass the answers on.
	go func() { _, _ = io.Copy(ptmx, emu) }()
	go func() { tm.done <- tui.Run(ctx, opts) }()
	defer tm.waitUntil("the first frame, drawn once the terminal is in raw mode", func(s string) bool { return strings.TrimSpace(s) != "" })
	t.Cleanup(func() {
		cancel()
		select {
		case <-tm.done:
		case <-time.After(10 * time.Second):
			t.Error("TUI did not stop")
		}
		tty.Close()
		ptmx.Close()
		if t.Failed() {
			if b, err := os.ReadFile(tui.LogPath(opts.StateDir)); err == nil {
				t.Logf("TUI log:\n%s", b)
			}
		}
	})
	return tm
}

// send writes keys to the program. A lone escape waits so the input parser
// does not read it as the start of a sequence.
func (tm *term) send(keys ...string) {
	tm.t.Helper()
	for _, k := range keys {
		if _, err := tm.in.WriteString(k); err != nil {
			tm.t.Fatal(err)
		}
		if k == keyEsc {
			time.Sleep(150 * time.Millisecond)
		}
	}
}

func (tm *term) screen() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.emu.String()
}

// waitFor waits until the screen shows every string.
func (tm *term) waitFor(want ...string) string {
	tm.t.Helper()
	return tm.waitUntil(strings.Join(want, ", "), func(s string) bool {
		for _, w := range want {
			if !strings.Contains(s, w) {
				return false
			}
		}
		return true
	})
}

// waitGone waits until the screen no longer shows s.
func (tm *term) waitGone(s string) {
	tm.t.Helper()
	tm.waitUntil("not "+s, func(scr string) bool { return !strings.Contains(scr, s) })
}

func (tm *term) waitMatch(re string) []string {
	tm.t.Helper()
	r := regexp.MustCompile(re)
	var m []string
	tm.waitUntil(re, func(s string) bool { m = r.FindStringSubmatch(s); return m != nil })
	return m
}

func (tm *term) waitUntil(desc string, ok func(string) bool) string {
	tm.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		s := tm.screen()
		if ok(s) {
			return s
		}
		select {
		case err := <-tm.done:
			tm.t.Fatalf("TUI exited (%v) while waiting for %s; screen:\n%s", err, desc, s)
		default:
		}
		if time.Now().After(deadline) {
			tm.t.Fatalf("timed out waiting for %s; screen:\n%s", desc, s)
		}
		time.Sleep(15 * time.Millisecond)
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

// confirm answers the protected-target prompt.
func (tm *term) confirm(text string) {
	tm.t.Helper()
	tm.waitFor("to confirm:")
	tm.send(text + keyEnter)
}

// quit types :q and waits for Run to return.
func (tm *term) quit() {
	tm.t.Helper()
	tm.send(":q" + keyEnter)
	select {
	case err := <-tm.done:
		if err != nil {
			tm.t.Fatalf("Run returned %v", err)
		}
		tm.done <- nil
	case <-time.After(10 * time.Second):
		tm.t.Fatalf("TUI did not quit; screen:\n%s", tm.screen())
	}
}

func eventually(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

func createConfigMaps(t *testing.T, ns string, n int) {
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
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cm-%05d", i)}, Data: map[string]string{"k": "v"}}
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

// pod creates a pod with grace period 0. A pod bound to a node with a
// longer grace period is not removed by a graceful delete on envtest, which
// has no kubelet.
func pod(t *testing.T, ns, name, node string, labels map[string]string) {
	t.Helper()
	podWithGrace(t, ns, name, node, labels, 0)
}

func podWithGrace(t *testing.T, ns, name, node string, labels map[string]string, grace int64) {
	t.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			NodeName: node, TerminationGracePeriodSeconds: ptr(grace),
			Containers: []corev1.Container{{Name: "app", Image: "busybox", Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}},
		},
	}
	if _, err := env.Kube.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func node(t *testing.T, prefix string) string {
	t.Helper()
	n, err := env.Kube.CoreV1().Nodes().Create(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix + "-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Kube.CoreV1().Nodes().Delete(context.Background(), n.Name, metav1.DeleteOptions{}) })
	return n.Name
}

func deployment(t *testing.T, ns, name string, replicas int32) {
	t.Helper()
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
			},
		},
	}
	if _, err := env.Kube.AppsV1().Deployments(ns).Create(context.Background(), d, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// fakeEditor is an $EDITOR script. Each run copies the file it was given to
// seen<n>.yaml and then runs step<n>.sh, if present, with the file as $1.
type fakeEditor struct {
	t   *testing.T
	dir string
}

func newFakeEditor(t *testing.T, dir string) *fakeEditor {
	e := &fakeEditor{t: t, dir: filepath.Join(dir, "editor")}
	script := `#!/bin/sh
d='` + e.dir + `'
n=$(( $(cat "$d/count" 2>/dev/null || echo 0) + 1 ))
echo $n > "$d/count"
cp "$1" "$d/seen$n.yaml"
if [ -f "$d/step$n.sh" ]; then . "$d/step$n.sh"; fi
`
	writeFile(t, filepath.Join(e.dir, "editor.sh"), script)
	return e
}

func (e *fakeEditor) path() string { return filepath.Join(e.dir, "editor.sh") }

// step sets the shell code for run n.
func (e *fakeEditor) step(n int, sh string) {
	writeFile(e.t, filepath.Join(e.dir, fmt.Sprintf("step%d.sh", n)), sh)
}

// replace is shell code that replaces text in the edited file.
func replace(from, to string) string {
	return fmt.Sprintf("sed 's|%s|%s|' \"$1\" > \"$1.new\" && mv \"$1.new\" \"$1\"\n", from, to)
}

func (e *fakeEditor) seen(n int) string {
	e.t.Helper()
	var b []byte
	eventually(e.t, fmt.Sprintf("editor run %d", n), func() bool {
		var err error
		b, err = os.ReadFile(filepath.Join(e.dir, fmt.Sprintf("seen%d.yaml", n)))
		return err == nil
	})
	return string(b)
}

func mustContain(t *testing.T, what, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("%s does not contain %q:\n%s", what, w, s)
		}
	}
}
