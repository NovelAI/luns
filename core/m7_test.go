package core_test

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

var (
	gvrReplicaSets = api.GVR{Group: "apps", Version: "v1", Resource: "replicasets"}
	gvrJobs        = api.GVR{Group: "batch", Version: "v1", Resource: "jobs"}
	gvrCronJobs    = api.GVR{Group: "batch", Version: "v1", Resource: "cronjobs"}
	gvrEvents      = api.GVR{Version: "v1", Resource: "events"}
)

func controller(apiVersion, kind, name string, uid string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: name, UID: types.UID(uid), Controller: ptr(true)}}
}

// mustT is the running test for must. The core tests do not run in parallel.
var mustT *testing.T

// must returns v, failing the test in mustT when err is set. It takes a
// call's two results directly, which a function with a *testing.T parameter cannot.
func must[T any](v T, err error) T {
	if err != nil {
		mustT.Helper()
		mustT.Fatal(err)
	}
	return v
}

// wantKind fails the test in mustT unless err is a core error of this kind.
func wantKind(err error, kind api.ErrorKind) {
	mustT.Helper()
	if ae, ok := err.(*api.Error); !ok || ae.Kind != kind {
		mustT.Fatalf("want %s, got %v", kind, err)
	}
}

// Detail resolves owner references and workload selectors, so a frontend can
// walk Pod to ReplicaSet to Deployment. Views filtered by owner UID list a
// Deployment's ReplicaSets with their revision, and owned objects of a
// Table-format kind. Triggering a CronJob creates a Job as kubectl does, which
// the CronJob's owner-filtered Jobs view shows; suspend and resume patch the
// CronJob. These run as overview actions, and only suspend needs the
// protected-namespace confirmation.
func TestOwnersSelectorsAndCronJobs(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "owners")
	ctx := context.Background()
	kube := env.Kube
	labels := map[string]string{"app": "web"}
	tmpl := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "busybox"}}},
	}
	dep := must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl},
	}, metav1.CreateOptions{}))
	mkRS := func(name string, owners []metav1.OwnerReference, revision string) *appsv1.ReplicaSet {
		return must(kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, OwnerReferences: owners, Annotations: map[string]string{"deployment.kubernetes.io/revision": revision}},
			Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl},
		}, metav1.CreateOptions{}))
	}
	rs := mkRS("web-7d9", controller("apps/v1", "Deployment", "web", string(dep.UID)), "3")
	mkRS("stray", nil, "1")
	must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-7d9-x", OwnerReferences: controller("apps/v1", "ReplicaSet", rs.Name, string(rs.UID))},
		Spec:       tmpl.Spec,
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "web", "tier": "front"}, Ports: []corev1.ServicePort{{Port: 80}}},
	}, metav1.CreateOptions{}))
	// ConfigMaps use Table-format sources; owner references come from the row metadata.
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owned", OwnerReferences: controller("apps/v1", "Deployment", "web", string(dep.UID))}}, metav1.CreateOptions{}))
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "unowned"}}, metav1.CreateOptions{}))

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if err := h.c.SetConfig(api.Config{Highlight: []api.HighlightRule{{Context: "*", Namespaces: []string{ns}, Protected: true}}}); err != nil {
		t.Fatal(err)
	}

	// Walk the owner chain from the pod to the Deployment.
	ref := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "web-7d9-x"}
	for _, want := range []struct{ kind, name string }{{"ReplicaSet", rs.Name}, {"Deployment", "web"}} {
		det := must(h.c.Get(ctx, ref))
		if len(det.Owners) != 1 {
			t.Fatalf("%s owners %+v", ref.Name, det.Owners)
		}
		o := det.Owners[0]
		if !o.Controller || !o.Resolved || o.Kind != want.kind || o.Ref.Name != want.name || o.Ref.Namespace != ns || o.Ref.GVR.Version != "v1" {
			t.Fatalf("owner of %s: %+v", ref.Name, o)
		}
		ref = o.Ref
	}
	det := must(h.c.Get(ctx, ref))
	if len(det.Owners) != 0 || det.Selector != "app=web" {
		t.Fatalf("deployment owners %+v selector %q", det.Owners, det.Selector)
	}
	if svc := must(h.c.Get(ctx, api.ObjectRef{Context: "admin", GVR: api.GVR{Resource: "services"}, Namespace: ns, Name: "web"})); svc.Selector != "app=web,tier=front" {
		t.Fatalf("service selector %q", svc.Selector)
	}
	if cm := must(h.c.Get(ctx, api.ObjectRef{Context: "admin", GVR: gvrConfigMaps, Namespace: ns, Name: "unowned"})); cm.Selector != "" || cm.Owners != nil {
		t.Fatalf("configmap selector %q owners %+v", cm.Selector, cm.Owners)
	}

	start := h.mark()
	rsView := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrReplicaSets, Namespaces: []string{ns}, OwnerUID: string(dep.UID)}))
	cmView := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}, OwnerUID: string(dep.UID)}))
	st := h.waitView(start, rsView, api.ViewSynced, 30*time.Second)
	h.waitView(start, cmView, api.ViewSynced, 30*time.Second)
	rows := h.rows(rsView).Rows
	if len(rows) != 1 || rows[0].Ref.Name != rs.Name || rows[0].Cells[colIndex(st, "Revision")].Number != 3 {
		t.Fatalf("deployment's replicasets: %+v", rows)
	}
	if got := names(h.rows(cmView)); !slices.Equal(got, []string{"owned"}) {
		t.Fatalf("owned configmaps %v", got)
	}
	// Clearing the owner filter shows every row again.
	if err := h.c.UpdateView(rsView, api.ViewSpec{Namespaces: []string{ns}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "unfiltered replicasets", func() bool { return h.rows(rsView).Total == 2 })

	cj := must(kube.BatchV1().CronJobs(ns).Create(ctx, &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly"},
		Spec: batchv1.CronJobSpec{Schedule: "0 3 * * *", JobTemplate: batchv1.JobTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"team": "data"}, Annotations: map[string]string{"note": "kept"}},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "job", Image: "busybox"}},
			}}},
		}},
	}, metav1.CreateOptions{}))
	start = h.mark()
	jobsView := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrJobs, Namespaces: []string{ns}, OwnerUID: string(cj.UID)}))
	h.waitView(start, jobsView, api.ViewSynced, 30*time.Second)
	cjRef := api.ObjectRef{Context: "admin", GVR: gvrCronJobs, Namespace: ns, Name: "nightly"}
	res, err := h.c.RunOverviewAction(ctx, cjRef, "trigger", "")
	if err != nil {
		t.Fatalf("trigger in a protected namespace: %v", err)
	}
	jobRef := res.Created
	if jobRef == nil || !strings.HasPrefix(jobRef.Name, "nightly-manual-") || jobRef.GVR != gvrJobs || jobRef.Namespace != ns || res.Message != "created job "+ns+"/"+jobRef.Name {
		t.Fatalf("trigger result %+v", res)
	}
	job := must(kube.BatchV1().Jobs(ns).Get(ctx, jobRef.Name, metav1.GetOptions{}))
	if job.Annotations["cronjob.kubernetes.io/instantiate"] != "manual" || job.Annotations["note"] != "kept" || job.Labels["team"] != "data" {
		t.Fatalf("job metadata %+v %+v", job.Labels, job.Annotations)
	}
	if o := job.OwnerReferences; len(o) != 1 || o[0].UID != cj.UID || o[0].Kind != "CronJob" || o[0].Controller == nil || !*o[0].Controller {
		t.Fatalf("job owner %+v", o)
	}
	eventually(t, 10*time.Second, "triggered job in the cronjob's jobs", func() bool {
		return slices.Equal(names(h.rows(jobsView)), []string{jobRef.Name})
	})
	// Suspend stops the CronJob's runs, so the protected namespace asks for
	// its confirmation; resume does not. The overview offers the action that
	// applies to the current state.
	_, err = h.c.RunOverviewAction(ctx, cjRef, "suspend", "")
	wantKind(err, api.ErrProtected)
	for _, step := range []struct {
		action, confirm string
		suspend         bool
		next            string
	}{{"suspend", ns, true, "resume"}, {"resume", "", false, "suspend"}} {
		res, err := h.c.RunOverviewAction(ctx, cjRef, step.action, step.confirm)
		if err != nil || res.Message != strings.TrimSuffix(step.action, "e")+"ed "+ns+"/nightly" {
			t.Fatalf("%s: %+v %v", step.action, res, err)
		}
		got := must(kube.BatchV1().CronJobs(ns).Get(ctx, "nightly", metav1.GetOptions{}))
		if got.Spec.Suspend == nil || *got.Spec.Suspend != step.suspend {
			t.Fatalf("%s: suspend %v", step.action, got.Spec.Suspend)
		}
		var actions []string
		for _, s := range must(h.c.Get(ctx, cjRef)).Overview {
			for _, a := range s.Actions {
				actions = append(actions, a.ID)
			}
		}
		if !slices.Equal(actions, []string{"trigger", step.next}) {
			t.Fatalf("actions after %s: %v", step.action, actions)
		}
	}
	// An action the kind does not have is refused, also for other kinds.
	_, err = h.c.RunOverviewAction(ctx, cjRef, "explode", ns)
	wantKind(err, api.ErrInvalid)
	_, err = h.c.RunOverviewAction(ctx, ref, "trigger", ns)
	wantKind(err, api.ErrInvalid)
}

// PodEnv resolves literal values, ConfigMap keys, envFrom sources with
// prefixes, and pod fields, and names Secret keys without their values.
// SecretValue and SecretData read Secrets with the user's credentials, so a
// user without access to Secrets gets Forbidden, also in envFrom expansion.
func TestPodEnvAndSecrets(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "env")
	ctx := context.Background()
	kube := env.Kube
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app"}, Data: map[string]string{"LOG_LEVEL": "debug", "MODE": "fast"}}, metav1.CreateOptions{}))
	must(kube.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Data: map[string][]byte{"password": []byte("hunter2"), "user": []byte("admin"), "blob": {0xff, 0x00}}}, metav1.CreateOptions{}))
	sel := func(name, key string) *corev1.SecretKeySelector {
		return &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Labels: map[string]string{"app": "api"}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "busybox", Env: []corev1.EnvVar{{Name: "STAGE", Value: "init"}}}},
			Containers: []corev1.Container{{
				Name: "api", Image: "busybox",
				EnvFrom: []corev1.EnvFromSource{
					{Prefix: "CM_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}}},
					{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}}},
				},
				Env: []corev1.EnvVar{
					{Name: "PLAIN", Value: "1"},
					{Name: "LEVEL", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}, Key: "LOG_LEVEL"}}},
					{Name: "MISSING", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}, Key: "NOPE"}}},
					{Name: "password", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: sel("db", "password")}},
					{Name: "POD", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
					{Name: "APP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['app']"}}},
					{Name: "MEM", ValueFrom: &corev1.EnvVarSource{ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: "limits.memory", Divisor: resource.MustParse("1Mi")}}},
				},
			}},
		},
	}
	must(kube.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}))

	// A user who may read pods and configmaps but not secrets.
	role := must(kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "luns-no-secrets-"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods", "configmaps"}, Verbs: []string{"get", "list", "watch"}}},
	}, metav1.CreateOptions{}))
	t.Cleanup(func() {
		_ = kube.RbacV1().ClusterRoles().Delete(context.Background(), role.Name, metav1.DeleteOptions{})
	})
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "nosecrets", role.Name, ns))
	kc := env.NewKubeconfig().Admin("admin", "").Exec("limited", "", env.Plugin(t), "token", tokenFile).Write(t, t.TempDir())
	h := newHarness(t, kc, nil)

	podRef := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "api"}
	ce := must(h.c.PodEnv(ctx, podRef, "api"))
	vars := map[string]api.EnvVar{}
	var order []string
	for _, v := range ce.Vars {
		vars[v.Name] = v
		order = append(order, v.Name)
	}
	wantOrder := []string{"CM_LOG_LEVEL", "CM_MODE", "blob", "password", "user", "PLAIN", "LEVEL", "MISSING", "password", "POD", "APP", "MEM"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("env order %v", order)
	}
	check := func(name string, ok bool) {
		t.Helper()
		if !ok {
			t.Fatalf("%s: %+v", name, vars[name])
		}
	}
	check("CM_MODE", vars["CM_MODE"].Value == "fast" && vars["CM_MODE"].EnvFrom && vars["CM_MODE"].Source == api.EnvConfigMap && vars["CM_MODE"].RefKey == "MODE")
	check("PLAIN", vars["PLAIN"].Value == "1" && vars["PLAIN"].Source == api.EnvValue)
	check("LEVEL", vars["LEVEL"].Value == "debug" && vars["LEVEL"].RefName == "app" && vars["LEVEL"].Link != nil && vars["LEVEL"].Link.GVR == gvrConfigMaps && vars["LEVEL"].Link.Name == "app")
	check("MISSING", vars["MISSING"].Error != nil && vars["MISSING"].Error.Kind == api.ErrNotFound)
	check("password", vars["password"].Value == "" && vars["password"].Source == api.EnvSecret && vars["password"].RefName == "db" && vars["password"].RefKey == "password" && !vars["password"].Overridden)
	check("POD", vars["POD"].Value == "api" && vars["POD"].Source == api.EnvField)
	check("APP", vars["APP"].Value == "api")
	check("MEM", vars["MEM"].Source == api.EnvResourceField && vars["MEM"].RefName == "api" && strings.Contains(vars["MEM"].Description, "1Mi"))
	if !ce.Vars[3].Overridden || ce.Vars[3].Value != "" {
		t.Fatalf("envFrom password should be overridden and carry no value: %+v", ce.Vars[3])
	}
	if len(ce.EnvFrom) != 2 || ce.EnvFrom[0].Prefix != "CM_" || ce.EnvFrom[0].Keys != 2 || ce.EnvFrom[1].Keys != 3 || ce.EnvFrom[1].Error != nil {
		t.Fatalf("envFrom %+v", ce.EnvFrom)
	}
	if !ce.Resolved || ce.Init || ce.EnvFrom[1].Link == nil || ce.EnvFrom[1].Link.GVR.Resource != "secrets" {
		t.Fatalf("resolved %v init %v envFrom link %+v", ce.Resolved, ce.Init, ce.EnvFrom[1].Link)
	}
	if init := must(h.c.PodEnv(ctx, podRef, "init")); len(init.Vars) != 1 || init.Vars[0].Value != "init" || !init.Init {
		t.Fatalf("init env %+v", init)
	}
	if _, err := h.c.PodEnv(ctx, podRef, "nope"); err == nil || err.(*api.Error).Kind != api.ErrNotFound {
		t.Fatalf("unknown container: %v", err)
	}

	secretRef := api.ObjectRef{Context: "admin", Namespace: ns, Name: "db"}
	if v := must(h.c.SecretValue(ctx, secretRef, "password")); v != "hunter2" {
		t.Fatalf("secret value %q", v)
	}
	if _, err := h.c.SecretValue(ctx, secretRef, "nope"); err == nil || err.(*api.Error).Kind != api.ErrNotFound {
		t.Fatalf("missing key: %v", err)
	}
	sd := must(h.c.SecretData(ctx, secretRef))
	if sd.Type != "Opaque" || len(sd.Entries) != 3 || sd.Entries[0].Key != "blob" || !sd.Entries[0].Binary || sd.Entries[0].Value != "/wA=" || sd.Entries[1].Value != "hunter2" || sd.Ref.GVR.Resource != "secrets" {
		t.Fatalf("secret data %+v", sd)
	}

	limited := podRef
	limited.Context = "limited"
	le := must(h.c.PodEnv(ctx, limited, "api"))
	if e := le.EnvFrom[1].Error; e == nil || e.Kind != api.ErrForbidden || le.EnvFrom[0].Error != nil {
		t.Fatalf("limited envFrom %+v", le.EnvFrom)
	}
	secretRef.Context = "limited"
	for _, err := range []error{
		func() error { _, err := h.c.SecretValue(ctx, secretRef, "password"); return err }(),
		func() error { _, err := h.c.SecretData(ctx, secretRef); return err }(),
	} {
		if ae, ok := err.(*api.Error); !ok || ae.Kind != api.ErrForbidden {
			t.Fatalf("limited secret read: %v", err)
		}
	}
}

// A pod's events view selects events by involved object UID and sorts them by
// last occurrence, newest first, as every view without an explicit sort does
// by creation time. Pod metrics report
// unavailable on a cluster without metrics-server. A followed log of a pod
// that has not started reports Waiting, and ends when the pod is deleted.
func TestPodEventsMetricsAndWaitingLog(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "podextras")
	ctx := context.Background()
	kube := env.Kube
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a-older"}}, metav1.CreateOptions{}))
	time.Sleep(1100 * time.Millisecond) // creation timestamps have second precision
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "z-newer"}}, metav1.CreateOptions{}))
	pod := must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: "busybox",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
			},
		}}},
	}, metav1.CreateOptions{}))
	now := time.Now()
	mkEvent := func(name string, obj corev1.ObjectReference, last time.Time) {
		must(kube.CoreV1().Events(ns).Create(ctx, &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: name}, InvolvedObject: obj, Reason: name, Message: name, Type: corev1.EventTypeNormal,
			LastTimestamp: metav1.NewTime(last), FirstTimestamp: metav1.NewTime(last), Count: 1,
		}, metav1.CreateOptions{}))
	}
	podObj := corev1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: ns, Name: "app", UID: pod.UID}
	mkEvent("pulled", podObj, now.Add(-time.Hour))
	mkEvent("started", podObj, now.Add(-time.Minute))
	mkEvent("scheduled", podObj, now.Add(-2*time.Hour))
	mkEvent("unrelated", corev1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: ns, Name: "other", UID: "other-uid"}, now)

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, func(o *core.Options) { o.RetryBase = 50 * time.Millisecond })
	start := h.mark()
	events := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrEvents, Namespaces: []string{ns}, FieldSelector: "involvedObject.uid=" + string(pod.UID)}))
	cms := must(h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}}))
	est := h.waitView(start, events, api.ViewSynced, 30*time.Second)
	cst := h.waitView(start, cms, api.ViewSynced, 30*time.Second)
	if got := names(h.rows(events)); !slices.Equal(got, []string{"started", "pulled", "scheduled"}) {
		t.Fatalf("pod events %v", got)
	}
	if est.Sort != (api.SortSpec{Column: "Last Seen", Default: true}) || cst.Sort != (api.SortSpec{Column: "Age", Default: true}) {
		t.Fatalf("effective sorts %+v %+v", est.Sort, cst.Sort)
	}
	if got := names(h.rows(cms)); !slices.Equal(got, []string{"z-newer", "a-older"}) {
		t.Fatalf("default configmap order %v", got)
	}
	// An explicit sort applies as before and is reported as such.
	if err := h.c.UpdateView(cms, api.ViewSpec{Namespaces: []string{ns}, Sort: api.SortSpec{Column: "Name"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "name order", func() bool { return slices.Equal(names(h.rows(cms)), []string{"a-older", "z-newer"}) })
	if st := must(h.c.ViewStatus(cms)); st.Sort != (api.SortSpec{Column: "Name"}) {
		t.Fatalf("explicit sort reported as %+v", st.Sort)
	}

	podRef := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "app"}
	m, err := h.c.PodMetrics(ctx, podRef)
	if err != nil || m.Available || !strings.Contains(m.Reason, "metrics.k8s.io") || m.Containers == nil {
		t.Fatalf("metrics on envtest: %+v %v", m, err)
	}

	// envtest has no scheduler, so the pod never starts.
	start = h.mark()
	logID := must(h.c.OpenLog(podRef, api.LogOptions{Follow: true}))
	ev := h.waitFor(start, 30*time.Second, "log waiting", func(e api.Event) bool {
		return e.Type == api.EvLogStatus && e.LogStatus.ID == logID && e.LogStatus.State == api.LogWaiting
	})
	if !strings.Contains(ev.LogStatus.WaitingReason, "Pending") || ev.LogStatus.Following {
		t.Fatalf("waiting status %+v", ev.LogStatus)
	}
	if err := kube.CoreV1().Pods(ns).Delete(ctx, "app", metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	ev = h.waitFor(start, 30*time.Second, "log ended", func(e api.Event) bool {
		return e.Type == api.EvLogStatus && e.LogStatus.ID == logID && e.LogStatus.State != api.LogWaiting && e.LogStatus.Error != nil
	})
	if ev.LogStatus.Error.Kind != api.ErrNotFound || ev.LogStatus.WaitingReason != "" {
		t.Fatalf("log after pod deletion %+v", ev.LogStatus)
	}
}

// Contexts get short names: first two letters and the last letter of a
// one-part name, the first letters of up to three parts otherwise, digits on
// collision, and aliases from the config first. fullContextNames shows the
// full names over aliases. Alias and full-name changes republish the context
// list; empty or duplicate aliases are rejected.
func TestContextShortNames(t *testing.T) {
	mustT = t
	kc := env.NewKubeconfig().
		Admin("staging", "").Admin("sandbox", "").Admin("us-east", "").Admin("org_proj_zone_c1", "").
		Admin("primary", "").Admin("proxy", "").Admin("kind", "").
		Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	shorts := func(infos []api.ContextInfo) map[string]string {
		out := map[string]string{}
		for _, c := range infos {
			out[c.Name] = c.Short
		}
		return out
	}
	want := map[string]string{
		"staging": "stg", "sandbox": "sax", "us-east": "ue", "org_proj_zone_c1": "opz",
		"primary": "pry1", "proxy": "pry2", "kind": "kid",
	}
	if got := shorts(h.c.Contexts()); !maps.Equal(got, want) {
		t.Fatalf("short names %v", got)
	}

	start := h.mark()
	if err := h.c.SetConfig(api.Config{Aliases: map[string]string{"proxy": "px", "kind": "pry"}}); err != nil {
		t.Fatal(err)
	}
	ev := h.waitFor(start, 10*time.Second, "contexts after alias change", func(e api.Event) bool { return e.Type == api.EvContexts })
	want["proxy"], want["kind"], want["primary"] = "px", "pry", "pry1"
	if got := shorts(ev.Contexts); !maps.Equal(got, want) {
		t.Fatalf("short names with aliases %v", got)
	}
	if err := h.c.Connect("kind"); err != nil {
		t.Fatal(err)
	}
	if info := h.waitContext(start, "kind", api.ClusterReady, 30*time.Second); info.Short != "pry" {
		t.Fatalf("context event short name %q", info.Short)
	}
	start = h.mark()
	if err := h.c.SetConfig(api.Config{Aliases: map[string]string{"proxy": "px"}, FullContextNames: true}); err != nil {
		t.Fatal(err)
	}
	ev = h.waitFor(start, 10*time.Second, "contexts with full names", func(e api.Event) bool { return e.Type == api.EvContexts })
	for _, c := range ev.Contexts {
		if c.Short != c.Name {
			t.Fatalf("full names %v", shorts(ev.Contexts))
		}
	}
	if info := h.c.Config().Config; !info.FullContextNames || info.Aliases["proxy"] != "px" {
		t.Fatalf("config after the full-name change %+v", info)
	}
	for _, bad := range []map[string]string{{"kind": ""}, {"kind": "k", "sandbox": "k"}} {
		if err := h.c.SetConfig(api.Config{Aliases: bad}); err == nil {
			t.Fatalf("aliases %v accepted", bad)
		}
		if _, err := core.ParseConfig([]byte("aliases:\n" + aliasYAML(bad))); err == nil {
			t.Fatalf("ParseConfig accepted aliases %v", bad)
		}
	}
}

func aliasYAML(m map[string]string) string {
	var b strings.Builder
	for k, v := range m {
		b.WriteString("  " + k + ": \"" + v + "\"\n")
	}
	return b.String()
}

// DeleteWithOptions passes the propagation policy and grace period to the API
// server and keeps the protected check. On envtest no garbage collector runs,
// so Foreground and Orphan show as the finalizers the API server adds.
// RollbackReplicaSet patches the owning Deployment's template, without the
// pod-template-hash label. DrainWithOptions refuses pods without a controller
// and pods with emptyDir data before cordoning, unless force and delete
// emptyDir data allow them, and with eviction disabled it deletes pods past
// a PodDisruptionBudget.
func TestDeleteRollbackAndDrainOptions(t *testing.T) {
	mustT = t
	ns := env.Namespace(t, "options")
	ctx := context.Background()
	kube := env.Kube
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	if err := h.c.SetConfig(api.Config{Highlight: []api.HighlightRule{{Context: "*", Namespaces: []string{ns}, Protected: true}}}); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": "web"}
	tmpl := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}}}}
	}
	for _, name := range []string{"fg", "orphan"} {
		must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl("web:2")},
		}, metav1.CreateOptions{}))
	}
	depRef := func(name string) api.ObjectRef {
		return api.ObjectRef{Context: "admin", GVR: gvrDeployments, Namespace: ns, Name: name}
	}
	wantKind(h.c.DeleteWithOptions(ctx, depRef("fg"), api.DeleteOptions{Propagation: "Sideways"}, ns), api.ErrInvalid)
	wantKind(h.c.DeleteWithOptions(ctx, depRef("fg"), api.DeleteOptions{Propagation: api.PropagationForeground}, ""), api.ErrProtected)
	for name, p := range map[string]api.DeletePropagation{"fg": api.PropagationForeground, "orphan": api.PropagationOrphan} {
		if err := h.c.DeleteWithOptions(ctx, depRef(name), api.DeleteOptions{Propagation: p}, ns); err != nil {
			t.Fatal(err)
		}
		d := must(kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{}))
		want := map[string]string{"fg": metav1.FinalizerDeleteDependents, "orphan": metav1.FinalizerOrphanDependents}[name]
		if d.DeletionTimestamp == nil || !slices.Contains(d.Finalizers, want) {
			t.Fatalf("%s delete: finalizers %v", p, d.Finalizers)
		}
	}

	// A pod bound to a node waits for its kubelet; a grace period override and Force apply.
	nodeName := must(kube.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{GenerateName: "opts-"}}, metav1.CreateOptions{})).Name
	t.Cleanup(func() { _ = kube.CoreV1().Nodes().Delete(context.Background(), nodeName, metav1.DeleteOptions{}) })
	mkPod := func(name string, grace int64, owners []metav1.OwnerReference, volumes []corev1.Volume) {
		p := must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pod": name}, OwnerReferences: owners},
			Spec: corev1.PodSpec{NodeName: nodeName, TerminationGracePeriodSeconds: ptr(grace), Volumes: volumes,
				Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		}, metav1.CreateOptions{}))
		// Pending pods bypass PDBs during eviction; envtest has no kubelet to run them.
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		must(kube.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{}))
	}
	mkPod("slow", 30, nil, nil)
	slow := api.ObjectRef{Context: "admin", GVR: gvrPods, Namespace: ns, Name: "slow"}
	if err := h.c.DeleteWithOptions(ctx, slow, api.DeleteOptions{GracePeriodSeconds: ptr(int64(7))}, ns); err != nil {
		t.Fatal(err)
	}
	if p := must(kube.CoreV1().Pods(ns).Get(ctx, "slow", metav1.GetOptions{})); p.DeletionGracePeriodSeconds == nil || *p.DeletionGracePeriodSeconds != 7 {
		t.Fatalf("deletion grace period %v", p.DeletionGracePeriodSeconds)
	}
	if err := h.c.DeleteWithOptions(ctx, slow, api.DeleteOptions{Force: true}, ns); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "forced delete", func() bool {
		_, err := kube.CoreV1().Pods(ns).Get(ctx, "slow", metav1.GetOptions{})
		return err != nil
	})

	// Rollback to an older ReplicaSet of a Deployment.
	dep := must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api"},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl("api:2")},
	}, metav1.CreateOptions{}))
	old := tmpl("api:1")
	old.Labels = map[string]string{"app": "web", "pod-template-hash": "abc12"}
	must(kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "api-abc12", OwnerReferences: controller("apps/v1", "Deployment", "api", string(dep.UID))},
		Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: old.Labels}, Template: old},
	}, metav1.CreateOptions{}))
	must(kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "loose"},
		Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl("x")},
	}, metav1.CreateOptions{}))
	rsRef := api.ObjectRef{Context: "admin", GVR: gvrReplicaSets, Namespace: ns, Name: "api-abc12"}
	_, err := h.c.RollbackReplicaSet(ctx, rsRef, "")
	wantKind(err, api.ErrProtected)
	_, err = h.c.RollbackReplicaSet(ctx, api.ObjectRef{Context: "admin", Namespace: ns, Name: "loose"}, ns)
	wantKind(err, api.ErrInvalid)
	if got := must(h.c.RollbackReplicaSet(ctx, rsRef, ns)); got.Name != "api" || got.GVR.Resource != "deployments" {
		t.Fatalf("rollback returned %+v", got)
	}
	d := must(kube.AppsV1().Deployments(ns).Get(ctx, "api", metav1.GetOptions{}))
	if img := d.Spec.Template.Spec.Containers[0].Image; img != "api:1" || d.Spec.Template.Labels["pod-template-hash"] != "" || d.Spec.Template.Labels["app"] != "web" {
		t.Fatalf("rolled back template %s %v", img, d.Spec.Template.Labels)
	}

	// Drain options.
	rsOwner := controller("apps/v1", "ReplicaSet", "api-abc12", "00000000-0000-0000-0000-0000000000aa")
	mkPod("unmanaged", 0, nil, nil)
	mkPod("scratch", 0, rsOwner, []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}})
	mkPod("guarded", 0, rsOwner, nil)
	pdb := must(kube.PolicyV1().PodDisruptionBudgets(ns).Create(ctx, &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "guard"},
		Spec:       policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr(intstr.FromInt32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"pod": "guarded"}}},
	}, metav1.CreateOptions{}))
	pdb.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: pdb.Generation, DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1}
	must(kube.PolicyV1().PodDisruptionBudgets(ns).UpdateStatus(ctx, pdb, metav1.UpdateOptions{}))

	strict := api.DrainOptions{GracePeriodSeconds: -1}
	_, err = h.c.DrainWithOptions(ctx, "admin", nodeName, strict, nodeName)
	wantKind(err, api.ErrInvalid)
	if msg := err.Error(); !strings.Contains(msg, ns+"/unmanaged") || !strings.Contains(msg, ns+"/scratch") || strings.Contains(msg, "guarded") {
		t.Fatalf("drain blockers: %v", err)
	}
	if n := must(kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})); n.Spec.Unschedulable {
		t.Fatal("refused drain cordoned the node")
	}
	_, err = h.c.DrainWithOptions(ctx, "admin", nodeName, api.DrainOptions{GracePeriodSeconds: -2}, nodeName)
	wantKind(err, api.ErrInvalid)
	opts := api.DrainOptions{GracePeriodSeconds: 0, TimeoutSeconds: 60, DeleteEmptyDirData: true, Force: true, DisableEviction: true}
	_, err = h.c.DrainWithOptions(ctx, "admin", nodeName, opts, "")
	wantKind(err, api.ErrProtected)
	start := h.mark()
	id := must(h.c.DrainWithOptions(ctx, "admin", nodeName, opts, nodeName))
	done := h.waitFor(start, 30*time.Second, "drain done", func(e api.Event) bool {
		return e.Type == api.EvDrain && e.Drain.ID == id && e.Drain.Done
	}).Drain
	if done.Error != nil || len(done.Pods) != 3 {
		t.Fatalf("drain %+v", done)
	}
	for _, p := range done.Pods {
		if p.State != "Evicted" {
			t.Fatalf("drain pod %+v", p)
		}
	}
	if pods := must(kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})); len(pods.Items) != 0 {
		t.Fatalf("pods left after drain: %d", len(pods.Items))
	}
	if n := must(kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})); !n.Spec.Unschedulable {
		t.Fatal("node not cordoned")
	}
}
