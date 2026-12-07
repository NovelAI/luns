package tui_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const ctrlU = "\x15"

// order waits until the screen shows the strings in this order.
func (tm *term) order(want ...string) {
	tm.t.Helper()
	tm.waitUntil(strings.Join(want, " before "), func(s string) bool {
		last := -1
		for _, w := range want {
			i := strings.Index(s, w)
			if i <= last {
				return false
			}
			last = i
		}
		return true
	})
}

func owner(apiVersion, kind, name string, uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: name, UID: uid, Controller: ptr(true)}}
}

// The table keys follow k9s: a config alias names the tab; the filter is a
// regex with ! for the inverse and -l for a label selector; ctrl-z keeps
// faults; shift-n, shift-a, and shift-o with the column cursor sort; w hides
// and shows the wide columns; the digits switch to favourite namespaces;
// marks select rows for a bulk delete that asks for their count and then
// once for the protected namespace; delete takes a propagation policy; and
// the command line keeps its history.
func TestK9sTableKeys(t *testing.T) {
	ns := env.Namespace(t, "k9s")
	other := env.Namespace(t, "k9s-other")
	ctx := context.Background()
	pod(t, ns, "web-1", "", map[string]string{"app": "web"})
	pod(t, ns, "web-2", "", map[string]string{"app": "web"})
	pod(t, ns, "db-1", "", map[string]string{"app": "db"})
	pod(t, other, "elsewhere", "", nil)
	db, _ := env.Kube.CoreV1().Pods(ns).Get(ctx, "db-1", metav1.GetOptions{})
	db.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Image: "busybox", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	if _, err := env.Kube.CoreV1().Pods(ns).UpdateStatus(ctx, db, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployment(t, ns, "api", 1)
	dir := t.TempDir()
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	writeFile(t, opts.Core.ConfigPath, "aliases:\n  admin: prod1\n")
	tm := startTUI(t, opts)
	tm.waitFor("1 prod1:Pods")
	tm.send(":pods " + ns + keyEnter)
	tm.waitFor("3 rows", "0:all 1:"+ns)

	tm.send("/^web-[12]$")
	tm.waitFor("filter: /^web-[12]$", "2 rows", "web-1", "web-2")
	tm.waitGone("db-1")
	tm.send(keyEnter, "/", ctrlU, "!web")
	tm.waitFor("filter: /!web", "1 rows", "db-1")
	tm.send(keyEnter, "/", ctrlU, "-l app=web", keyEnter)
	tm.waitFor("labels: app=web", "2 rows")
	tm.waitGone("filter: /")
	tm.send(keyEsc)
	tm.waitFor("3 rows")
	tm.waitGone("labels:")

	tm.send(ctrlZ)
	tm.waitFor("faults", "1 rows", "db-1", "CrashLoopBackOff")
	tm.send(ctrlZ)
	tm.waitFor("3 rows")

	tm.send("N")
	tm.waitFor("NAME↑")
	tm.order("db-1", "web-1", "web-2")
	tm.send("N")
	tm.waitFor("NAME↓")
	tm.order("web-2", "web-1", "db-1")
	tm.send(shiftRt, shiftRt, "O")
	tm.waitFor("CONTAINERS↑")
	tm.waitMatch(`STATUS\s+IP\s+AGE`)
	tm.send("w")
	tm.waitMatch(`STATUS\s+AGE`)
	tm.send("w")
	tm.waitMatch(`STATUS\s+IP\s+AGE`)

	tm.send(":ns " + other + keyEnter)
	tm.waitFor("ns: "+other, "0:all 1:"+other+" 2:"+ns, "elsewhere")
	tm.send("2")
	tm.waitFor("ns: "+ns, "3 rows")
	tm.send("0")
	tm.waitFor("ns: all")
	tm.send("2")
	tm.waitFor("ns: "+ns, "3 rows")

	writeFile(t, opts.Core.ConfigPath, "aliases:\n  admin: prod1\nhighlight:\n  - context: admin\n    namespaces: ["+ns+"]\n    color: \"#00ff00\"\n    protected: true\n")
	tm.waitFor("config reloaded from")
	tm.send("N")
	tm.waitFor("NAME↑")
	tm.send("g", space, "G", ctrlSpc)
	tm.waitFor("3 marked")
	tm.send(ctrlBsl)
	tm.waitGone("3 marked")
	tm.send("g", "j", space, space)
	tm.waitFor("2 marked")
	tm.send(ctrlD)
	tm.waitFor("Delete 2 pods in admin?", ns+"/web-1, "+ns+"/web-2", "Type 2 to confirm")
	tm.send("2" + keyEnter)
	tm.confirm(ns)
	tm.waitFor("deleted 2 pods", "1 rows", "db-1")
	tm.waitGone("marked")

	tm.send(":deploy" + keyEnter)
	tm.waitFor("Deployments", "api", "1 rows")
	tm.send(ctrlD)
	tm.waitFor("Delete deployment "+ns+"/api in admin?", `Type "api" to confirm`, "Background", "Orphan")
	tm.send(shiftTab, shiftTab, "l", "l", keyTab, keyTab, "api", keyEnter)
	tm.confirm(ns)
	tm.waitFor("deleted " + ns + "/api")
	// envtest runs no garbage collector, so the orphan finalizer stays.
	eventually(t, "orphan finalizer", func() bool {
		d, err := env.Kube.AppsV1().Deployments(ns).Get(ctx, "api", metav1.GetOptions{})
		return err == nil && d.DeletionTimestamp != nil && strings.Contains(strings.Join(d.Finalizers, ","), "orphan")
	})

	tm.send(":", keyUp)
	tm.waitFor(":deploy")
	tm.send(keyUp)
	tm.waitFor(":ns " + other)
	tm.send(keyEsc)
}

// The detail page of a pod shows its resources with usage unavailable on
// envtest, its environment with the Secret value masked until x reveals it,
// its owner chain, its events, and the YAML, which ctrl-s saves. Enter on
// the Deployment opens its detail with the ReplicaSets newest first, and
// ctrl-l rolls back to an older one. shift-j opens the owner, Enter on a pod
// lists its containers, x decodes a Secret whose page lists the pod that
// uses it, c copies a value and x on the Data title reveals all, and a
// CronJob triggers, suspends, and resumes from its table row, its detail
// keys, and its action lines, and lists its Jobs, whose detail lists their pods.
func TestDetailPages(t *testing.T) {
	ns := env.Namespace(t, "detail")
	ctx := context.Background()
	kube := env.Kube
	mustDo := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mustDo(kube.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Data: map[string][]byte{"password": []byte("hunter2"), "config": []byte("a=1\nb=2")}}, metav1.CreateOptions{}))
	mustDo(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "settings"}, Data: map[string]string{"mode": "fast"}}, metav1.CreateOptions{}))
	labels := map[string]string{"app": "web"}
	tmpl := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}}}
	}
	dep, err := kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl("busybox:new")},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var rsNew *appsv1.ReplicaSet
	for _, rs := range []struct{ name, rev, image string }{{"web-old", "1", "busybox:old"}, {"web-new", "2", "busybox:new"}} {
		r, err := kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: rs.name, OwnerReferences: owner("apps/v1", "Deployment", "web", dep.UID), Annotations: map[string]string{"deployment.kubernetes.io/revision": rs.rev}},
			Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl(rs.image)},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		rsNew = r
	}
	p, err := kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-new-x", Labels: labels, OwnerReferences: owner("apps/v1", "ReplicaSet", "web-new", rsNew.UID)},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr(int64(0)),
			InitContainers:                []corev1.Container{{Name: "setup", Image: "busybox"}},
			Containers: []corev1.Container{{
				Name: "app", Image: "busybox",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
				Env: []corev1.EnvVar{
					{Name: "LITERAL", Value: "plain"},
					{Name: "MODE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}, Key: "mode"}}},
					{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}, Key: "password"}}},
				},
			}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Now())
	mustDo(kube.CoreV1().Events(ns).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "web-new-x.backoff"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: p.Name, UID: p.UID, APIVersion: "v1"},
		Reason:         "BackOff", Message: "Back-off restarting failed container", Type: "Warning", Count: 3,
		FirstTimestamp: now, LastTimestamp: now,
	}, metav1.CreateOptions{}))
	jobTmpl := batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "job", Image: "busybox"}}}}}}
	cj, err := kube.BatchV1().CronJobs(ns).Create(ctx, &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "nightly"}, Spec: batchv1.CronJobSpec{Schedule: "0 3 * * *", JobTemplate: jobTmpl}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job, err := kube.BatchV1().Jobs(ns).Create(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "nightly-1", OwnerReferences: owner("batch/v1", "CronJob", "nightly", cj.UID)}, Spec: jobTmpl.Spec}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mustDo(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly-1-abc", OwnerReferences: owner("batch/v1", "Job", "nightly-1", job.UID)},
		Spec:       corev1.PodSpec{TerminationGracePeriodSeconds: ptr(int64(0)), Containers: []corev1.Container{{Name: "job", Image: "busybox"}}},
	}, metav1.CreateOptions{}))

	dir := t.TempDir()
	t.Chdir(dir)
	opts := newOptions(dir, env.NewKubeconfig().Admin("admin", "").Write(t, dir))
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.send(":pods "+ns+keyEnter, "/web-new-x", keyEnter)
	tm.waitFor("1 rows", "web-new-x")
	tm.send("y")
	tm.waitFor("Detail", "pods "+ns+"/web-new-x (admin)", "Resources", "CPU REQ", "100m", "64Mi", "128Mi", "Usage unavailable",
		"container setup", "container app", "MODE", "fast", "PASSWORD", "••••••••", "secretKeyRef db/password", "LITERAL", "plain",
		"Owners", "ReplicaSet "+ns+"/web-new", "Deployment "+ns+"/web", "Events", "BackOff", "Back-off restarting", "YAML")
	tm.send("/PASSWORD", keyEnter, "x")
	tm.waitFor("hunter2")
	tm.send(ctrlS)
	m := tm.waitMatch(`saved YAML to (\S+)`)
	if b, err := os.ReadFile(m[1]); err != nil || !strings.Contains(string(b), "name: web-new-x") {
		t.Fatalf("saved YAML %s: %v", m[1], err)
	}

	tm.send("/", ctrlU, "Deployment "+ns, keyEnter, keyEnter)
	tm.waitFor("deployments "+ns+"/web (admin)", "Replicas", "Replica sets", "REVISION")
	tm.waitMatch(`Desired\s+1`)
	tm.order("web-new", "web-old")
	tm.send("/", ctrlU, "web-old", keyEnter, ctrlL)
	tm.waitFor("Roll back the deployment of replicaset " + ns + "/web-old to its template (revision 1)? [y/N]")
	tm.send("y")
	tm.waitFor("rolled back deployment web to web-old")
	eventually(t, "rolled back template", func() bool {
		d, err := kube.AppsV1().Deployments(ns).Get(ctx, "web", metav1.GetOptions{})
		return err == nil && d.Spec.Template.Spec.Containers[0].Image == "busybox:old"
	})

	tm.send(keyEsc, keyEsc)
	tm.waitFor("1 rows", "web-new-x")
	tm.send("J")
	tm.waitFor("replicasets "+ns+"/web-new (admin)", "Owners", "Deployment "+ns+"/web")
	tm.send(keyEsc, keyEnter)
	tm.waitFor("Containers", "pods "+ns+"/web-new-x (admin)", "setup", "init", "app", "main", "busybox")
	tm.send("j", "y")
	tm.waitFor("Detail", "Resources")
	tm.send(keyEsc, keyEsc)

	tm.send(":secrets"+keyEnter, "/^db$", keyEnter)
	tm.waitFor("Secrets  ns:", "filter: /^db$", "1 rows")
	tm.send("x")
	tm.waitFor("secrets "+ns+"/db (admin)", "Data (Opaque)", "password", "hunter2", "a=1  (+1 lines)",
		"Used by", "web-new-x", "env PASSWORD key password in app", "ReplicaSet web-new")
	tm.send(keyEsc, "y")
	tm.waitFor("Data (Opaque)", "••••••••")
	tm.waitGone("hunter2")
	tm.send("/password", keyEnter, "x")
	tm.waitFor("hunter2")
	tm.waitGone("a=1")
	tm.send("c")
	tm.waitFor("copied password to the clipboard")
	// x on the section title reveals every value, and again hides them.
	tm.send("/", ctrlU, "Data (Opaque)", keyEnter, "x")
	tm.waitFor("hunter2", "a=1  (+1 lines)")
	tm.send("x")
	tm.waitGone("hunter2")
	tm.send(keyEsc)

	tm.send(":cronjobs" + keyEnter)
	tm.waitFor("Cron Jobs", "nightly", "1 rows")
	tm.send("s")
	tm.waitFor("suspended " + ns + "/nightly")
	tm.send("t")
	m = tm.waitMatch(`created job ` + ns + `/(nightly-manual-\w+)`)
	tm.send("y")
	tm.waitFor("cronjobs "+ns+"/nightly (admin)", "Cron job", "Schedule", "Actions", "Resume", "Jobs", "nightly-1", m[1])
	tm.waitMatch(`State\s+Suspended`)
	tm.send("s")
	tm.waitFor("resumed "+ns+"/nightly", "Suspend")
	tm.waitMatch(`State\s+Active`)
	tm.send("/", ctrlU, "Trigger now", keyEnter)
	tm.waitFor("enter runs Trigger now")
	tm.send(keyEnter)
	tm.waitMatch(`created job ` + ns + `/nightly-manual-\w+`)
	tm.send("/", ctrlU, "nightly-1", keyEnter, keyEnter)
	tm.waitFor("jobs "+ns+"/nightly-1 (admin)", "Succeeded", "Pods", "nightly-1-abc", "Owners", "CronJob "+ns+"/nightly")
	tm.waitMatch(`Succeeded\s+0/1`)
	tm.send("/", ctrlU, "nightly-1-abc", keyEnter, keyEnter)
	tm.waitFor("pods " + ns + "/nightly-1-abc (admin)")
}
