package tui_test

import (
	"context"
	"fmt"
	"image/color"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
)

// fgOf returns the foreground colour of text in the first screen line that
// contains marker, or nil when no line shows both.
func (tm *term) fgOf(marker, text string) color.Color {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for y, line := range strings.Split(tm.emu.String(), "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		if i := strings.Index(line, text); i >= 0 {
			if c := tm.emu.CellAt(ansi.StringWidth(line[:i]), y); c != nil {
				return c.Style.Fg
			}
		}
	}
	return nil
}

// waitColor waits until text shows in the given colour on the line with marker.
func (tm *term) waitColor(marker, text string, want ansi.BasicColor) {
	tm.t.Helper()
	tm.waitUntil(fmt.Sprintf("%s in colour %d on the line with %s", text, want, marker), func(string) bool { return tm.fgOf(marker, text) == want })
}

// Every detail page renders the overview sections that core builds: a
// ConfigMap's values folded past five lines, its Used by with the pod's
// usages, and its annotations folded until Enter; a Service's ports,
// selector, and live pod list; an Ingress whose backend link opens the
// Service, with esc going back; a NetworkPolicy's rules and selected pods; a
// PVC's status and its user; a Node's conditions in their status colours;
// and a custom resource's generic sections. A user who may not list batch
// objects sees those kinds as forbidden in Used by.
func TestOverviewSections(t *testing.T) {
	ns := env.Namespace(t, "overview")
	ctx := context.Background()
	kube := env.Kube
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ext := apiextclient.NewForConfigOrDie(env.Config)
	must(ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.luns.test"},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "luns.test",
			Names: apiextv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Scope: apiextv1.NamespaceScoped,
			Versions: []apiextv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextv1.CustomResourceValidation{OpenAPIV3Schema: &apiextv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr(true)}}}},
		},
	}, metav1.CreateOptions{}))
	t.Cleanup(func() {
		_ = ext.ApiextensionsV1().CustomResourceDefinitions().Delete(context.Background(), "widgets.luns.test", metav1.DeleteOptions{})
	})
	widgets := schema.GroupVersionResource{Group: "luns.test", Version: "v1", Resource: "widgets"}
	eventually(t, "widget created", func() bool {
		_, err := dynamic.NewForConfigOrDie(env.Config).Resource(widgets).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "luns.test/v1", "kind": "Widget",
			"metadata": map[string]any{"name": "w1", "labels": map[string]any{"tier": "gold"}, "annotations": map[string]any{"owner": "team-a"}},
			"spec":     map[string]any{"size": int64(3)},
			"status": map[string]any{"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "Waiting", "message": "not yet"},
			}},
		}}, metav1.CreateOptions{})
		return err == nil
	})

	script := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "settings", Labels: map[string]string{"team": "core"}, Annotations: map[string]string{"note": "hello-annotation"}},
		Data:       map[string]string{"mode": "fast", "script.sh": script},
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
	}, metav1.CreateOptions{}))
	pvc, _ := kube.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "data", metav1.GetOptions{})
	pvc.Status = corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, AccessModes: pvc.Spec.AccessModes, Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}}
	must(kube.CoreV1().PersistentVolumeClaims(ns).UpdateStatus(ctx, pvc, metav1.UpdateOptions{}))

	nodeName := node(t, "m8")
	n, _ := kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	n.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", Message: "kubelet is posting ready status"},
		{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue, Reason: "KubeletHasInsufficientMemory"},
	}
	n.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("110")}
	n.Status.NodeInfo.KubeletVersion = "v1.35.0"
	must(kube.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{}))

	labels := map[string]string{"app": "web"}
	must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1", Labels: labels},
		Spec: corev1.PodSpec{
			NodeName: nodeName, TerminationGracePeriodSeconds: ptr(int64(0)),
			Containers: []corev1.Container{{
				Name: "app", Image: "busybox",
				Env:          []corev1.EnvVar{{Name: "MODE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}, Key: "mode"}}}},
				VolumeMounts: []corev1.VolumeMount{{Name: "cfg", MountPath: "/etc/cfg"}, {Name: "data", MountPath: "/data"}},
			}},
			Volumes: []corev1.Volume{
				{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}}},
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
			},
		},
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: corev1.ServiceSpec{Selector: labels, SessionAffinity: corev1.ServiceAffinityClientIP,
			Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP}}},
	}, metav1.CreateOptions{}))
	must(kube.NetworkingV1().Ingresses(ns).Create(ctx, &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "front"},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "example.test", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: "/api", PathType: ptr(networkingv1.PathTypePrefix),
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 80}}}}},
		}}}}},
	}, metav1.CreateOptions{}))
	must(kube.NetworkingV1().NetworkPolicies(ns).Create(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "web-ingress"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: labels},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "frontend"}}}},
				Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(8080))}},
			}},
		},
	}, metav1.CreateOptions{}))

	crowded := env.Namespace(t, "crowded")
	for i := range 105 {
		pod(t, crowded, fmt.Sprintf("pod-%03d", i), "", nil)
	}

	// A user who may read core objects but nothing in batch.
	role, err := kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "luns-no-batch-"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{"apps"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = kube.RbacV1().ClusterRoles().Delete(context.Background(), role.Name, metav1.DeleteOptions{})
	})
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "nobatch", role.Name, ns))
	kc := env.NewKubeconfig().Admin("admin", "").Exec("limited", "", env.Plugin(t), "token", tokenFile).Write(t, dir)
	opts := newOptions(dir, kc)
	opts.Context = "admin"
	tm := startTUI(t, opts)
	tm.waitFor("1 adn:Pods")
	// open shows the detail of one object from its table.
	open := func(kind, title, name string, nsArg string) {
		t.Helper()
		tm.send(":" + kind + nsArg + keyEnter)
		tm.waitFor(title, name)
		tm.send("/^"+name+"$", keyEnter)
		tm.waitFor("filter: /^"+name+"$", "1 rows")
		tm.send("y")
		tm.waitFor("Detail", "live")
	}

	open("cm", "Config Maps", "settings", " "+ns)
	tm.waitFor("configmaps "+ns+"/settings (admin)", "Data", "mode", "fast", "script.sh", "line1", "line5",
		"… 3 more lines, enter expands", "Used by", "KIND", "USAGES", "web-1", "env MODE key mode in app, volume cfg in app",
		"Labels", "team=core", "Annotations  (1, enter expands)", "YAML")
	tm.order("Data", "Used by", "Labels", "Annotations", "YAML")
	if s := tm.screen(); strings.Contains(s, "note=hello-annotation") {
		t.Fatalf("folded annotations show:\n%s", s)
	}
	tm.send("/more lines", keyEnter)
	tm.waitFor("c copies script.sh")
	tm.send(keyEnter)
	tm.waitFor("enter folds")
	tm.waitGone("more lines")
	tm.send("c")
	tm.waitFor("copied script.sh to the clipboard")
	tm.send("/", ctrlU, "Annotations", keyEnter, keyEnter)
	tm.waitFor("note=hello-annotation")
	tm.send("/", ctrlU, "web-1", keyEnter)
	tm.waitFor("enter opens pod " + ns + "/web-1")
	tm.send(keyEnter)
	tm.waitFor("pods "+ns+"/web-1 (admin)", "Resources", "container app", "Labels", "app=web")
	tm.send(keyEsc)
	// The page comes back with its folds as they were.
	tm.waitFor("configmaps "+ns+"/settings (admin)", "line8", "note=hello-annotation", "env MODE key mode in app")

	open("svc", "Services", "web", " "+ns)
	tm.waitFor("services "+ns+"/web (admin)", "Service", "Type", "ClusterIP", "Session affinity", "ClientIP",
		"Ports", "TARGET PORT", "http", "8080", "TCP", "Selector", "app=web", "Endpoint slices", "Pods", "NODE", nodeName, "web-1", "Pending")
	tm.order("Ports", "Selector", "Endpoint slices", "Pods", "web-1", "YAML")
	tm.send("/", ctrlU, "web-1", keyEnter)
	tm.waitFor("enter opens pod " + ns + "/web-1")

	open("ingress", "Ingresses", "front", " "+ns)
	tm.waitFor("ingresses "+ns+"/front (admin)", "Rules", "HOST", "PATH TYPE", "BACKEND", "example.test", "/api", "Prefix", "web:80")
	tm.send("/", ctrlU, "web:80", keyEnter)
	tm.waitFor("enter opens service " + ns + "/web")
	tm.send(keyEnter)
	tm.waitFor("services "+ns+"/web (admin)", "Ports", "app=web")
	tm.send(keyEsc)
	tm.waitFor("ingresses "+ns+"/front (admin)", "Rules", "web:80")

	open("netpol", "Network Policies", "web-ingress", " "+ns)
	tm.waitFor("networkpolicies "+ns+"/web-ingress (admin)", "Network policy", "Policy types", "Ingress", "Pod selector", "app=web",
		"Ingress rules", "FROM", "role=frontend", "8080", "Selected pods", "web-1")

	open("pvc", "Persistent Volume Claims", "data", " "+ns)
	tm.waitFor("persistentvolumeclaims "+ns+"/data (admin)", "Claim", "Phase", "Bound", "Requested", "1Gi", "Capacity", "2Gi",
		"Access modes", "ReadWriteOnce", "Volume mode", "Filesystem", "Used by", "web-1", "volume data in app")
	tm.waitColor("Phase", "Bound", ansi.Green)

	open("nodes", "Nodes", nodeName, "")
	tm.waitFor("nodes "+nodeName+" (admin)", "Schedulable", "System info", "v1.35.0", "Capacity", "ALLOCATABLE", "cpu",
		"Pods", "web-1", "Conditions", "Ready", "KubeletReady", "MemoryPressure", "KubeletHasInsufficientMemory")
	tm.waitColor("KubeletReady", "True", ansi.Green)
	tm.waitColor("KubeletHasInsufficientMemory", "True", ansi.Red)
	tm.order("Capacity", "Pods", "Conditions", "YAML")

	open("widgets", "Widgets", "w1", " "+ns)
	tm.waitFor("widgets "+ns+"/w1 (admin)", "Conditions", "TYPE", "STATUS", "REASON", "Ready", "False", "Waiting", "not yet",
		"Labels", "tier=gold", "Annotations  (1, enter expands)", "YAML", "size: 3")

	// A related list longer than the cap reads its rows as they come on
	// screen, and its last line opens the whole list as a table.
	open("namespaces", "Namespaces", crowded, "")
	tm.waitFor("namespaces "+crowded+" (admin)", "Phase", "Active", "Resource quotas", "Limit ranges", "Pods", "CONTAINERS", "pod-")
	tm.send("/", ctrlU, "more, enter opens", keyEnter)
	tm.waitMatch(`pod-\d{3}[^\n]*\n\s*… 5 more, enter opens the list`)
	tm.send(keyEnter)
	tm.waitFor("namespace/"+crowded+" › Pods", "ns: "+crowded, "105 rows")
	tm.send(keyEsc)
	tm.waitFor("namespaces "+crowded+" (admin)", "… 5 more")

	// A kind the user may not list shows as forbidden; the others still list.
	tm.send(":ctx limited" + keyEnter)
	tm.waitFor("2 lid:Pods")
	open("cm", "Config Maps", "settings", " "+ns)
	tm.waitFor("configmaps "+ns+"/settings (limited)", "Used by", "web-1", "Job: forbidden", "CronJob: forbidden")
}
