package tui_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/internal/testenv"
)

// The TUI starts on the context list. A context whose exec plugin fails shows
// the real error with the plugin's stderr and the next retry, and ctrl-r
// connects it once the credentials work. A browser-login plugin shows
// AuthWaiting until esc cancels it. Tabs on several contexts keep their own
// state, and the tab keys switch and close them.
func TestContextsClusterStatesAndTabs(t *testing.T) {
	ns := env.Namespace(t, "tabs")
	ctx := context.Background()
	if _, err := env.Kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	plugin := env.Plugin(t)
	kc := env.NewKubeconfig().
		Admin("admin", "").
		Exec("sso", "", plugin, "oidc-login", "get-token", "hang").
		Exec("tok", "", plugin, "token", tokenFile).
		Write(t, dir)
	opts := newOptions(dir, kc)
	opts.Core.AuthWaitDelay = 200 * time.Millisecond
	opts.Core.RetryBase, opts.Core.RetryMax = time.Hour, time.Hour
	tm := startTUI(t, opts)

	tm.waitFor("CONTEXT", "SHORT", "admin", "adn", "sso", "tok", "Idle")
	tm.send("G", keyEnter)
	tm.waitFor("1 tok:Pods", "Cannot connect to tok", "Auth", "Details (exec plugin output):", "no such file or directory", "Next automatic retry in", "ctrl-r retries now")

	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "viewer", testenv.ReaderRole))
	tm.send(ctrlR)
	tm.waitFor("web-1", "Synced")
	tm.send(":ns " + ns + keyEnter)
	tm.waitFor("ns: "+ns, "1 rows", "web-1", "Pending")

	tm.send(":ctx sso" + keyEnter)
	tm.waitFor("2 sso:Pods", "Authenticating to sso", "Waiting for browser login (fakeplugin)", "esc cancels the login")
	tm.send(keyEsc)
	tm.waitFor("Cannot connect to sso", "was cancelled", "fake plugin: waiting forever")

	tm.send(":ctx admin" + keyEnter)
	tm.waitFor("3 adn:Pods", "web-1")
	tm.send(alt("1"))
	tm.waitFor("ns: "+ns, "web-1")
	tm.send("]")
	tm.waitFor("Cannot connect to sso")
	tm.send(ctrlW)
	tm.waitGone("sso:Pods")
	tm.waitFor("1 tok:Pods", "2 adn:Pods", "web-1")
}

// A large list shows its progress, then its rows. Filtering, kind and
// namespace commands with completion, drill-down from a Deployment, a
// Service, and a Node, and the live YAML detail all work from the keyboard.
func TestTablesCommandsDrillDownAndYAML(t *testing.T) {
	ns := env.Namespace(t, "tables")
	ctx := context.Background()
	createConfigMaps(t, ns, 1500)
	nodeName := node(t, "worker")
	deployment(t, ns, "api", 1)
	pod(t, ns, "api-1", nodeName, map[string]string{"app": "api"})
	pod(t, ns, "api-2", "", map[string]string{"app": "api"})
	pod(t, ns, "other-1", "", nil)
	if _, err := env.Kube.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "api-svc"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "api"}, Ports: []corev1.ServicePort{{Port: 80}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	// Small pages make the 1500-object list slow enough to watch its progress.
	opts.Core.PageSize = 5
	tm := startTUI(t, opts)
	tm.waitFor("1 adn:Pods", "Synced")

	tm.send(":cm " + ns + keyEnter)
	tm.waitMatch(`Listing config maps: \d+ / ~\d+`)
	// The default sort is newest first, which depends on how many seconds the
	// creation took; shift-n sorts by name, so the order is fixed.
	tm.waitFor("Config Maps", "ns: "+ns, "1500 rows", "NAME", "NAMESPACE", "AGE↑")
	tm.send("N")
	tm.waitFor("NAME↑", "cm-00000", "cm-00031")
	tm.waitGone("AGE↑")
	tm.send("/cm-0149")
	tm.waitFor("filter: /cm-0149", "10 rows", "cm-01490", "cm-01499")
	tm.send(keyEnter, keyEsc)
	tm.waitFor("1500 rows")
	// The wheel moves the selection 3 rows per step; 12 steps scroll the
	// 32-row table to start at cm-00005. A click on the second row selects it.
	for range 12 {
		tm.send("\x1b[<65;20;10M")
	}
	tm.waitGone("cm-00004")
	tm.waitFor("cm-00005", "cm-00036")
	tm.send("\x1b[<0;20;5M", "\x1b[<0;20;5m", "y")
	tm.waitFor("Detail", "configmaps "+ns+"/cm-00006 (admin)", "name: cm-00006")
	tm.send(keyEsc)

	tm.send(":deplo")
	tm.waitFor("deploy deployment deployments deployments.apps")
	tm.send("yme", keyTab)
	tm.waitFor(":deployment ")
	tm.send(" " + ns + keyEnter)
	tm.waitFor("Deployments", "1 rows", "api", "0/1")
	tm.send(keyEnter)
	tm.waitFor("deployment/api › Pods", "labels: app=api", "2 rows", "api-1", "api-2")
	tm.waitGone("other-1")
	tm.send(keyEsc)
	tm.waitFor("Deployments", "1 rows")

	tm.send(":svc" + keyEnter)
	tm.waitFor("Services", "api-svc", "80/TCP")
	tm.send(keyEnter)
	tm.waitFor("service/api-svc › Pods", "labels: app=api", "2 rows", "api-1", "api-2")
	tm.send(":nodes"+keyEnter, "/"+nodeName, keyEnter)
	tm.waitFor("Nodes", "1 rows", nodeName)
	tm.send(keyEnter)
	tm.waitFor("node/"+nodeName+" › Pods", "fields: spec.nodeName="+nodeName, "1 rows", "api-1")

	tm.send(":pods "+ns+keyEnter, "/api-2", keyEnter)
	tm.waitFor("1 rows", "api-2")
	tm.send("?")
	tm.waitFor("Keys for pods", "kill (delete with grace period 0)", "port-forward")
	tm.send(keyEsc, "y")
	tm.waitFor("Detail", "pods "+ns+"/api-2 (admin)", "live", "Resources", "container app", "kind: Pod", "name: api-2")
	p, _ := env.Kube.CoreV1().Pods(ns).Get(ctx, "api-2", metav1.GetOptions{})
	p.Labels["touched"] = "yes"
	if _, err := env.Kube.CoreV1().Pods(ns).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	tm.waitFor("touched: \"yes\"")
	if err := env.Kube.CoreV1().Pods(ns).Delete(ctx, "api-2", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	tm.waitFor("[deleted]", "touched: \"yes\"")
	tm.send(keyEsc)
	tm.waitFor("No pods found matching the filters.")
}

// Editing goes through $EDITOR and reopens it, as kubectl edit does, with the
// validation error and then with the conflict diff. :config rejects an invalid
// config the same way and protects a namespace; then delete, scale, and an
// edit there ask for the namespace name, and a wrong answer changes nothing.
// :create makes an object from the template.
func TestEditConfigProtectedDeleteScale(t *testing.T) {
	ns := env.Namespace(t, "edit")
	ctx := context.Background()
	if _, err := env.Kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "settings"}, Data: map[string]string{"mode": "fast"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployment(t, ns, "web", 2)
	dir := t.TempDir()
	ed := newFakeEditor(t, dir)
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	opts.Env = append(opts.Env, "EDITOR="+ed.path())
	tm := startTUI(t, opts)
	tm.send(":cm " + ns + keyEnter)
	tm.waitFor("settings", "1 rows")

	ed.step(1, "touch \"$d/waiting\"; while [ ! -f \"$d/go\" ]; do sleep 0.05; done\n"+replace("mode: fast", "mode: [1]"))
	ed.step(2, replace("mode: \\[1\\]", "mode: mine"))
	tm.send("e")
	eventually(t, "editor started", func() bool { _, err := os.Stat(filepath.Join(ed.dir, "waiting")); return err == nil })
	cm, _ := env.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "settings", metav1.GetOptions{})
	cm.Data["mode"] = "theirs"
	if _, err := env.Kube.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ed.dir, "go"), "")
	tm.waitFor("saved settings")
	mustContain(t, "first editor file", ed.seen(1), "# luns: Edit and save to apply", "mode: fast")
	mustContain(t, "file reopened after the invalid edit", ed.seen(2), "# luns: error: Invalid", "mode: [1]")
	mustContain(t, "file reopened after the conflict", ed.seen(3), "# luns: Conflict", "# luns: -  mode: theirs", "# luns: +  mode: mine", "mode: mine")
	if cm, _ := env.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "settings", metav1.GetOptions{}); cm.Data["mode"] != "mine" {
		t.Fatalf("server has %v", cm.Data)
	}

	ed.step(4, replace("highlight: \\[\\]", "highlight: [{namespaces: ["+ns+"], color: \"#ff0000\", protected: true}]"))
	ed.step(5, replace("namespaces:", "context: \"*\", namespaces:"))
	tm.send(":config" + keyEnter)
	tm.waitFor("config reloaded from")
	mustContain(t, "config reopened after the invalid edit", ed.seen(5), "# luns: error: highlight[0]: context is required")

	// Deleting a kind other than Pod needs its name typed, then the
	// protected namespace's name.
	tm.send(ctrlD)
	tm.waitFor("Delete configmap "+ns+"/settings in admin?", `Type "settings" to confirm`)
	tm.send("wrong" + keyEnter)
	tm.waitFor(`confirmation "wrong" does not match "settings"; nothing was deleted`)
	tm.send(ctrlD)
	tm.waitFor(`Type "settings" to confirm`)
	tm.send("settings" + keyEnter)
	tm.waitFor("namespace " + ns + " is protected: type \"" + ns + "\" to confirm:")
	tm.send("nope" + keyEnter)
	tm.waitFor("nothing was changed")
	tm.send(ctrlD)
	tm.waitFor(`Type "settings" to confirm`)
	tm.send("settings" + keyEnter)
	tm.waitFor("is protected")
	tm.send(ns + keyEnter)
	tm.waitFor("deleted "+ns+"/settings", "No config maps found matching the filters.")

	ed.step(6, replace("name: example", "name: made-by-tui"))
	tm.send(":create" + keyEnter)
	tm.waitFor("created made-by-tui", "1 rows")
	ed.step(7, replace("key: value", "key: changed"))
	tm.send("e")
	tm.waitFor("is protected")
	tm.send(ns + keyEnter)
	tm.waitFor("saved made-by-tui")
	if cm, err := env.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "made-by-tui", metav1.GetOptions{}); err != nil || cm.Data["key"] != "changed" {
		t.Fatalf("created and edited configmap: %v %v", cm, err)
	}

	tm.send(":deploy" + keyEnter)
	tm.waitFor("Deployments", "web", "0/2")
	tm.send("s")
	tm.waitFor("Scale deployment " + ns + "/web to replicas:")
	tm.send("0" + keyEnter)
	tm.waitFor("is protected")
	tm.send(ns + keyEnter)
	tm.waitFor("scaled " + ns + "/web to 0")
	if d, _ := env.Kube.AppsV1().Deployments(ns).Get(ctx, "web", metav1.GetOptions{}); *d.Spec.Replicas != 0 {
		t.Fatalf("replicas %d", *d.Spec.Replicas)
	}
}

// Node and pod actions: cordon and uncordon, drain with per-pod progress and
// the node name as confirmation for protected pods, delete versus kill of a
// pod bound to a node, evict, and restart.
func TestNodeAndPodActions(t *testing.T) {
	ns := env.Namespace(t, "nodes")
	ctx := context.Background()
	nodeName := node(t, "gpu")
	pod(t, ns, "train-a", nodeName, nil)
	pod(t, ns, "train-b", nodeName, nil)
	podWithGrace(t, ns, "stuck", "elsewhere", nil, 30)
	pod(t, ns, "evictme", "", nil)
	deployment(t, ns, "web", 1)
	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.waitFor("1 adn:Pods")
	writeFile(t, opts.Core.ConfigPath, "highlight:\n  - context: admin\n    namespaces: ["+ns+"]\n    color: \"#00ff00\"\n    protected: true\n")
	tm.waitFor("config reloaded from")

	tm.send(":nodes"+keyEnter, "/"+nodeName, keyEnter)
	tm.waitFor("1 rows", nodeName, "Unknown")
	tm.send("c")
	tm.waitFor("cordoned "+nodeName, "Unknown,SchedulingDisabled")
	tm.send("u")
	tm.waitFor("uncordoned " + nodeName)
	tm.waitGone("SchedulingDisabled")
	// The drain options follow kubectl drain; without force, the pods
	// without a controller block the drain before the node is cordoned.
	tm.send("r")
	tm.waitFor("Drain node "+nodeName+" in admin?", "Grace period", "Timeout", "10m0s", "Force pods without a controller", "[x]")
	tm.send(keyDown, keyDown, keyDown, space, keyEnter)
	tm.waitFor("node " + nodeName + " runs pods in protected namespaces: type \"" + nodeName + "\" to confirm:")
	tm.send(nodeName + keyEnter)
	tm.waitFor("pods without a controller (force allows them): " + ns + "/train-")
	tm.send("r")
	tm.waitFor("Force pods without a controller")
	tm.send(keyEnter)
	tm.waitFor("node " + nodeName + " runs pods in protected namespaces: type \"" + nodeName + "\" to confirm:")
	tm.send(nodeName + keyEnter)
	tm.waitFor("Node "+nodeName+": done", ns+"/train-a", ns+"/train-b", "Evicted", "drained node "+nodeName)
	tm.send(keyEsc)
	tm.waitFor("Unknown,SchedulingDisabled")

	tm.send(":pods "+ns+keyEnter, "/stuck", keyEnter)
	tm.waitFor("1 rows", "stuck")
	tm.send(ctrlD)
	tm.waitFor("Delete pod "+ns+"/stuck in admin?", "Propagation", "y or enter confirms")
	tm.send("y")
	tm.confirm(ns)
	tm.waitFor("deleted "+ns+"/stuck", "Terminating")
	tm.send(ctrlK)
	tm.waitFor("Kill pod " + ns + "/stuck in admin with grace period 0? [y/N]")
	tm.send("y")
	tm.confirm(ns)
	tm.waitFor("killed "+ns+"/stuck", "No pods found matching the filters.")

	tm.send(keyEsc, "/evictme", keyEnter)
	tm.waitFor("1 rows", "evictme")
	tm.send("x")
	tm.waitFor("Evict pod " + ns + "/evictme in admin? [y/N]")
	tm.send("y")
	tm.confirm(ns)
	tm.waitFor("evicted "+ns+"/evictme", "No pods found matching the filters.")

	tm.send(":deploy" + keyEnter)
	tm.waitFor("Deployments", "web")
	tm.send("r")
	tm.waitFor("Restart deployment " + ns + "/web? [y/N]")
	tm.send("y")
	tm.waitFor("restarted " + ns + "/web")
	if d, _ := env.Kube.AppsV1().Deployments(ns).Get(ctx, "web", metav1.GetOptions{}); d.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] == "" {
		t.Fatal("restart annotation missing")
	}
}

// Open tabs and their view stacks survive a restart. A corrupt or
// unknown-version state file is discarded with a message, and --context
// focuses a tab on that context.
func TestSavedTabsRestore(t *testing.T) {
	ns := env.Namespace(t, "restore")
	deployment(t, ns, "api", 1)
	pod(t, ns, "api-1", "", map[string]string{"app": "api"})
	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Admin("second", "").Write(t, dir))
	statePath := filepath.Join(opts.StateDir, "tui-state.json")
	writeFile(t, statePath, "{not json")

	tm := startTUI(t, opts)
	tm.waitFor("saved tabs discarded", "CONTEXT", "admin", "second")
	tm.send(keyEnter)
	tm.waitFor("1 adn:Pods")
	tm.send(":deploy " + ns + keyEnter)
	tm.waitFor("api", "1 rows")
	tm.send(keyEnter)
	tm.waitFor("deployment/api › Pods", "api-1")
	tm.send(ctrlT, "G", keyEnter)
	tm.waitFor("1 adn:Deployments", "2 sed:Pods")
	tm.send(alt("1"))
	tm.waitFor("deployment/api › Pods")
	tm.quit()

	opts.Context = "second"
	tm = startTUI(t, opts)
	// Namespace favourites and the command history survive the restart too.
	tm.waitFor("1 adn:Deployments", "2 sed:Pods", "Pods  ns: all")
	tm.waitGone(" 3 sed:")
	tm.send(":", keyUp, keyUp)
	tm.waitFor(":deploy " + ns)
	tm.send(keyEsc, alt("1"))
	tm.waitFor("deployment/api › Pods", "labels: app=api", "api-1", "0:all 1:"+ns)
	tm.send(keyEsc)
	tm.waitFor("Deployments  ns: "+ns, "api")
	tm.quit()

	writeFile(t, statePath, `{"version": 99, "tabs": []}`)
	opts.Context = ""
	tm = startTUI(t, opts)
	tm.waitFor("saved tabs discarded", "unknown version 99", "CONTEXT")
}
