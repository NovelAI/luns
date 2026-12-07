package core_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"

	"github.com/NovelAI/luns/core/api"
)

// outline lists a detail's sections as "Title/kind", in order.
func outline(d *api.Detail) []string {
	out := make([]string, len(d.Overview))
	for i, s := range d.Overview {
		out[i] = s.Title + "/" + string(s.Kind)
	}
	return out
}

func section(t *testing.T, d *api.Detail, title string) api.OverviewSection {
	t.Helper()
	for _, s := range d.Overview {
		if s.Title == title {
			return s
		}
	}
	t.Fatalf("%s %s has no section %q: %v", d.Kind, d.Ref.Name, title, outline(d))
	return api.OverviewSection{}
}

func fieldOf(t *testing.T, s api.OverviewSection, label string) api.OverviewField {
	t.Helper()
	for _, f := range s.Fields {
		if f.Label == label {
			return f
		}
	}
	t.Fatalf("section %q has no field %q: %+v", s.Title, label, s.Fields)
	return api.OverviewField{}
}

// wantField checks a field's value and class.
func wantField(t *testing.T, s api.OverviewSection, label, value string, class api.StatusClass) api.OverviewField {
	t.Helper()
	f := fieldOf(t, s, label)
	if f.Value != value || f.Class != class {
		t.Fatalf("%s/%s: got %q class %q, want %q class %q", s.Title, label, f.Value, f.Class, value, class)
	}
	return f
}

// wantLink checks that a link is set and points at the given object.
func wantLink(t *testing.T, what string, l *api.ObjectRef, gvr api.GVR, ns, name string) {
	t.Helper()
	if l == nil || l.Context != "admin" || l.GVR != gvr || l.Namespace != ns || l.Name != name {
		t.Fatalf("%s link %+v, want %s %s/%s", what, l, gvr, ns, name)
	}
}

// texts returns the text of each cell of a table row.
func texts(row []api.OverviewCell) []string {
	out := make([]string, len(row))
	for i, c := range row {
		out[i] = c.Text
	}
	return out
}

func wantRow(t *testing.T, s api.OverviewSection, i int, want ...string) []api.OverviewCell {
	t.Helper()
	if s.Table == nil || i >= len(s.Table.Rows) {
		t.Fatalf("section %q has no row %d: %+v", s.Title, i, s.Table)
	}
	row := s.Table.Rows[i]
	if len(row) != len(s.Table.Columns) || !slices.Equal(texts(row), want) {
		t.Fatalf("%s row %d: got %q (columns %q), want %q", s.Title, i, texts(row), s.Table.Columns, want)
	}
	return row
}

func wantRelated(t *testing.T, s api.OverviewSection, want api.ViewSpec) {
	t.Helper()
	if s.Kind != api.SectionRelated || s.Related == nil || len(s.Related.Columns) == 0 {
		t.Fatalf("related section %q: %+v", s.Title, s)
	}
	got := s.Related.Spec
	want.Context = "admin"
	if got.Context != want.Context || got.GVR != want.GVR || !slices.Equal(got.Namespaces, want.Namespaces) ||
		got.LabelSelector != want.LabelSelector || got.FieldSelector != want.FieldSelector || got.OwnerUID != want.OwnerUID {
		t.Fatalf("related %q spec %+v, want %+v", s.Title, got, want)
	}
}

var (
	gvrServices      = api.GVR{Version: "v1", Resource: "services"}
	gvrNamespaces    = api.GVR{Version: "v1", Resource: "namespaces"}
	gvrSecrets       = api.GVR{Version: "v1", Resource: "secrets"}
	gvrNodes         = api.GVR{Version: "v1", Resource: "nodes"}
	gvrPVCs          = api.GVR{Version: "v1", Resource: "persistentvolumeclaims"}
	gvrPVs           = api.GVR{Version: "v1", Resource: "persistentvolumes"}
	gvrSAs           = api.GVR{Version: "v1", Resource: "serviceaccounts"}
	gvrStorageClass  = api.GVR{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}
	gvrEndpointSlice = api.GVR{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
	gvrRoles         = api.GVR{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	gvrClusterRoles  = api.GVR{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
)

// Every built-in kind of the M8 table gets its sections, built from the object
// with links resolved through discovery. envtest runs no controllers, so the
// test writes the status fields that sections read. Pods, Deployments,
// Secrets, CronJobs, and Jobs get the sections that replaced their hand-built
// views in M11, owners included; a custom resource gets the generic sections.
func TestOverviewSections(t *testing.T) {
	mustT = t
	ctx := context.Background()
	kube := env.Kube
	ns := env.Namespace(t, "overview")
	// Cluster-scoped objects carry the namespace name so parallel runs and reruns do not collide.
	sfx := func(name string) string { return name + "-" + ns }
	cleanup := func(f func() error) { t.Cleanup(func() { _ = f() }) }
	del := metav1.DeleteOptions{}

	// The CRD comes first so that discovery serves it by the time core connects.
	ext := apiextclient.NewForConfigOrDie(env.Config)
	crd := must(ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets.luns.test"},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "luns.test",
			Names: apiextv1.CustomResourceDefinitionNames{Plural: "gadgets", Singular: "gadget", Kind: "Gadget", ListKind: "GadgetList"},
			Scope: apiextv1.NamespaceScoped,
			Versions: []apiextv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextv1.CustomResourceValidation{OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr(true),
				}},
			}},
		},
	}, metav1.CreateOptions{}))
	cleanup(func() error {
		return ext.ApiextensionsV1().CustomResourceDefinitions().Delete(context.Background(), crd.Name, del)
	})

	labels := map[string]string{"app": "web"}
	podSpec := corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "busybox"}}}
	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: podSpec}
	nodeName := sfx("node")
	pvName := sfx("pv")
	scName := sfx("fast")
	now := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))

	must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Labels: map[string]string{"team": "core"}, Annotations: map[string]string{"note": "hello"}, Finalizers: []string{"luns.test/keep"}},
		Data:       map[string]string{"b.conf": "x=1\ny=2\n", "a": "1"},
		BinaryData: map[string][]byte{"blob": {1, 2, 3}},
	}, metav1.CreateOptions{}))
	cleanup(func() error {
		cm, err := kube.CoreV1().ConfigMaps(ns).Get(context.Background(), "app", metav1.GetOptions{})
		if err != nil {
			return err
		}
		cm.Finalizers = nil
		_, err = kube.CoreV1().ConfigMaps(ns).Update(context.Background(), cm, metav1.UpdateOptions{})
		return err
	})
	must(kube.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls"}, Data: map[string][]byte{"k": []byte("v")}}, metav1.CreateOptions{}))
	must(kube.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: corev1.ServiceSpec{Selector: labels, SessionAffinity: corev1.ServiceAffinityClientIP,
			Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP}}},
	}, metav1.CreateOptions{}))
	podRef := &corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: "web-1"}
	//nolint:staticcheck // Endpoints is deprecated but still served and still has an overview.
	must(kube.CoreV1().Endpoints(ns).Create(ctx, &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Subsets: []corev1.EndpointSubset{{
			Addresses:         []corev1.EndpointAddress{{IP: "10.0.0.1", NodeName: &nodeName, TargetRef: podRef}},
			NotReadyAddresses: []corev1.EndpointAddress{{IP: "10.0.0.2"}},
			Ports:             []corev1.EndpointPort{{Name: "http", Port: 8080, Protocol: corev1.ProtocolTCP}},
		}},
	}, metav1.CreateOptions{}))
	must(kube.DiscoveryV1().EndpointSlices(ns).Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "web-abc", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}, TargetRef: podRef, NodeName: &nodeName, Zone: ptr("z1")},
			{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(false), Serving: ptr(true), Terminating: ptr(true)}},
		},
		Ports: []discoveryv1.EndpointPort{{Name: ptr("http"), Port: ptr(int32(8080)), Protocol: ptr(corev1.ProtocolTCP)}},
	}, metav1.CreateOptions{}))
	must(kube.NetworkingV1().Ingresses(ns).Create(ctx, &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr("nginx"),
			Rules: []networkingv1.IngressRule{{Host: "a.example.com", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path: "/", PathType: ptr(networkingv1.PathTypePrefix),
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 80}}},
			}}}}}},
			TLS: []networkingv1.IngressTLS{{Hosts: []string{"a.example.com"}, SecretName: "tls"}},
		},
	}, metav1.CreateOptions{}))
	tcp := corev1.ProtocolTCP
	port80 := intstr.FromInt32(80)
	must(kube.NetworkingV1().NetworkPolicies(ns).Create(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: labels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{
					{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "fe"}}},
					{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.0/8", Except: []string{"10.1.0.0/16"}}},
				},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port80}},
			}},
		},
	}, metav1.CreateOptions{}))
	must(kube.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: scName, Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}},
		Provisioner: "ebs.csi.aws.com", ReclaimPolicy: ptr(corev1.PersistentVolumeReclaimRetain),
		VolumeBindingMode: ptr(storagev1.VolumeBindingWaitForFirstConsumer), AllowVolumeExpansion: ptr(true),
		Parameters: map[string]string{"type": "gp3"},
	}, metav1.CreateOptions{}))
	cleanup(func() error { return kube.StorageV1().StorageClasses().Delete(context.Background(), scName, del) })
	gi := resource.MustParse("1Gi")
	pvc := must(kube.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: &scName, VolumeName: pvName,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: gi}},
		},
	}, metav1.CreateOptions{}))
	pvc.Status = corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, AccessModes: pvc.Spec.AccessModes, Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}}
	must(kube.CoreV1().PersistentVolumeClaims(ns).UpdateStatus(ctx, pvc, metav1.UpdateOptions{}))
	pv := must(kube.CoreV1().PersistentVolumes().Create(ctx, &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvName},
		Spec: corev1.PersistentVolumeSpec{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: gi}, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain, StorageClassName: scName,
			ClaimRef: &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: ns, Name: "data"},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: "ebs.csi.aws.com", VolumeHandle: "vol-1", VolumeAttributes: map[string]string{"fs": "ext4"},
			}},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"z1", "z2"}}},
			}}}},
		},
	}, metav1.CreateOptions{}))
	cleanup(func() error { return kube.CoreV1().PersistentVolumes().Delete(context.Background(), pvName, del) })
	pv.Status = corev1.PersistentVolumeStatus{Phase: corev1.VolumeReleased}
	must(kube.CoreV1().PersistentVolumes().UpdateStatus(ctx, pv, metav1.UpdateOptions{}))
	node := must(kube.CoreV1().Nodes().Create(ctx, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"node-role.kubernetes.io/worker": ""}},
		Spec:       corev1.NodeSpec{Unschedulable: true, Taints: []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}},
	}, metav1.CreateOptions{}))
	cleanup(func() error { return kube.CoreV1().Nodes().Delete(context.Background(), nodeName, del) })
	node.Status = corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse, Reason: "KubeletHasSufficientMemory", LastTransitionTime: now},
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", LastTransitionTime: now},
		},
		Addresses:   []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
		Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")},
		Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3800m"), corev1.ResourceMemory: resource.MustParse("7Gi")},
		NodeInfo:    corev1.NodeSystemInfo{KubeletVersion: "v1.35.0", OSImage: "Debian", ContainerRuntimeVersion: "containerd://2.1"},
	}
	must(kube.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{}))
	sts := must(kube.AppsV1().StatefulSets(ns).Create(ctx, &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db"},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr(int32(3)), ServiceName: "web", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			Template:       corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}}, Spec: podSpec},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr(int32(1))}}},
	}, metav1.CreateOptions{}))
	sts.Status = appsv1.StatefulSetStatus{Replicas: 3, ReadyReplicas: 2, CurrentReplicas: 3, UpdatedReplicas: 1, AvailableReplicas: 2}
	must(kube.AppsV1().StatefulSets(ns).UpdateStatus(ctx, sts, metav1.UpdateOptions{}))
	ds := must(kube.AppsV1().DaemonSets(ns).Create(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "agent"},
		Spec: appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "agent"}}, Spec: corev1.PodSpec{NodeSelector: map[string]string{"disk": "ssd"}, Containers: podSpec.Containers}}},
	}, metav1.CreateOptions{}))
	ds.Status = appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, CurrentNumberScheduled: 2, NumberReady: 2, UpdatedNumberScheduled: 2, NumberAvailable: 2, NumberMisscheduled: 1}
	must(kube.AppsV1().DaemonSets(ns).UpdateStatus(ctx, ds, metav1.UpdateOptions{}))
	rs := must(kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "web-7d9", Annotations: map[string]string{"deployment.kubernetes.io/revision": "3"}},
		Spec:       appsv1.ReplicaSetSpec{Replicas: ptr(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl},
	}, metav1.CreateOptions{}))
	dep := must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Labels: labels},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl},
	}, metav1.CreateOptions{}))
	dep.Status = appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", LastTransitionTime: now}}}
	must(kube.AppsV1().Deployments(ns).UpdateStatus(ctx, dep, metav1.UpdateOptions{}))
	must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Labels: labels}, Spec: podSpec}, metav1.CreateOptions{}))
	// The kinds that had hand-built views before M11: a pod owned through a
	// ReplicaSet by the Deployment, with init container, resources, and env, a
	// CronJob, and its finished Job.
	depRS := must(kube.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "web-5c4", OwnerReferences: controller("apps/v1", "Deployment", "web", string(dep.UID))},
		Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl},
	}, metav1.CreateOptions{}))
	cmKey := func(name, key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}}
	}
	api1 := must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-1", OwnerReferences: controller("apps/v1", "ReplicaSet", depRS.Name, string(depRS.UID))},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "setup", Image: "busybox:init"}},
			Containers: []corev1.Container{{
				Name: "api", Image: "busybox:api",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
				EnvFrom: []corev1.EnvFromSource{{Prefix: "CM_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}}}},
				Env: []corev1.EnvVar{
					{Name: "MODE", Value: "fast"},
					{Name: "A", ValueFrom: cmKey("app", "a")},
					{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "tls"}, Key: "k"}}},
					{Name: "POD", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
					{Name: "MODE", Value: "slow"},
				},
			}},
		},
	}, metav1.CreateOptions{}))
	api1.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "api", Image: "busybox:api", Ready: true, RestartCount: 2, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}}}
	api1.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "setup", Image: "busybox:init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}}}}
	must(kube.CoreV1().Pods(ns).UpdateStatus(ctx, api1, metav1.UpdateOptions{}))
	jobSpec := batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "job", Image: "busybox"}}}}}
	cron := must(kube.BatchV1().CronJobs(ns).Create(ctx, &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly"},
		Spec:       batchv1.CronJobSpec{Schedule: "0 3 * * *", Suspend: ptr(true), JobTemplate: batchv1.JobTemplateSpec{Spec: jobSpec}},
	}, metav1.CreateOptions{}))
	job := must(kube.BatchV1().Jobs(ns).Create(ctx, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly-1", OwnerReferences: controller("batch/v1", "CronJob", "nightly", string(cron.UID))},
		Spec:       jobSpec,
	}, metav1.CreateOptions{}))
	jobStart, jobEnd := metav1.NewTime(now.Add(-42*time.Second)), now
	job.Status = batchv1.JobStatus{Succeeded: 1, StartTime: &jobStart, CompletionTime: &jobEnd, Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}}
	must(kube.BatchV1().Jobs(ns).UpdateStatus(ctx, job, metav1.UpdateOptions{}))
	hpa := must(kube.AutoscalingV2().HorizontalPodAutoscalers(ns).Create(ctx, &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
			MinReplicas:    ptr(int32(2)), MaxReplicas: 5,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr(int32(80))},
			}}},
		},
	}, metav1.CreateOptions{}))
	hpa.Status = autoscalingv2.HorizontalPodAutoscalerStatus{
		CurrentReplicas: 5, DesiredReplicas: 5, LastScaleTime: &now,
		CurrentMetrics: []autoscalingv2.MetricStatus{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
			Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: ptr(int32(95))},
		}}},
		Conditions: []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.AbleToScale, Status: corev1.ConditionTrue, Reason: "ReadyForNewScale", LastTransitionTime: now}},
	}
	must(kube.AutoscalingV2().HorizontalPodAutoscalers(ns).UpdateStatus(ctx, hpa, metav1.UpdateOptions{}))
	pdb := must(kube.PolicyV1().PodDisruptionBudgets(ns).Create(ctx, &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec:       policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr(intstr.FromInt32(2)), Selector: &metav1.LabelSelector{MatchLabels: labels}},
	}, metav1.CreateOptions{}))
	pdb.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: pdb.Generation, CurrentHealthy: 1, DesiredHealthy: 2, DisruptionsAllowed: 0, ExpectedPods: 3}
	must(kube.PolicyV1().PodDisruptionBudgets(ns).UpdateStatus(ctx, pdb, metav1.UpdateOptions{}))
	hard := corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10"), corev1.ResourceRequestsCPU: resource.MustParse("4")}
	rq := must(kube.CoreV1().ResourceQuotas(ns).Create(ctx, &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "quota"}, Spec: corev1.ResourceQuotaSpec{Hard: hard}}, metav1.CreateOptions{}))
	rq.Status = corev1.ResourceQuotaStatus{Hard: hard, Used: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("9"), corev1.ResourceRequestsCPU: resource.MustParse("1")}}
	must(kube.CoreV1().ResourceQuotas(ns).UpdateStatus(ctx, rq, metav1.UpdateOptions{}))
	must(kube.CoreV1().LimitRanges(ns).Create(ctx, &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, Max: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			Default: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}, DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		}}},
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "builder"}, AutomountServiceAccountToken: ptr(false),
		Secrets: []corev1.ObjectReference{{Name: "tok"}}, ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
	}, metav1.CreateOptions{}))
	must(kube.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "reader"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods", "pods/log"}, Verbs: []string{"get", "list"}}},
	}, metav1.CreateOptions{}))
	crName := sfx("agg")
	must(kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta:      metav1.ObjectMeta{Name: crName},
		AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"luns.test/aggregate": "true"}}}},
		Rules:           []rbacv1.PolicyRule{{NonResourceURLs: []string{"/healthz"}, Verbs: []string{"get"}}},
	}, metav1.CreateOptions{}))
	cleanup(func() error { return kube.RbacV1().ClusterRoles().Delete(context.Background(), crName, del) })
	must(kube.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "read"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "builder", Namespace: ns}, {Kind: "User", APIGroup: rbacv1.GroupName, Name: "alice"}},
	}, metav1.CreateOptions{}))
	crbName := sfx("crb")
	must(kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: crbName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: crName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "builder", Namespace: ns}},
	}, metav1.CreateOptions{}))
	cleanup(func() error { return kube.RbacV1().ClusterRoleBindings().Delete(context.Background(), crbName, del) })
	must(kube.CoreV1().Events(ns).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "web-1.abc"},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: ns, Name: "web-1"},
		Type:           corev1.EventTypeWarning, Reason: "BackOff", Message: "Back-off restarting failed container", Count: 5,
		FirstTimestamp: now, LastTimestamp: now, Source: corev1.EventSource{Component: "kubelet", Host: nodeName},
	}, metav1.CreateOptions{}))
	gadgets := schema.GroupVersionResource{Group: "luns.test", Version: "v1", Resource: "gadgets"}
	eventually(t, 30*time.Second, "gadget created", func() bool {
		_, err := dynamic.NewForConfigOrDie(env.Config).Resource(gadgets).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "luns.test/v1", "kind": "Gadget",
			"metadata": map[string]any{"name": "g1", "namespace": ns, "labels": map[string]any{"tier": "gold"}},
			"spec":     map[string]any{"size": int64(3)},
			"status": map[string]any{"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "Waiting", "message": "not yet", "lastTransitionTime": now.UTC().Format(time.RFC3339)},
			}},
		}}, metav1.CreateOptions{})
		return err == nil
	})

	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	ref := func(gvr api.GVR, namespace, name string) api.ObjectRef {
		return api.ObjectRef{Context: "admin", GVR: gvr, Namespace: namespace, Name: name}
	}
	g := func(group, resource string) api.GVR { return api.GVR{Group: group, Version: "v1", Resource: resource} }
	podsOf := func(selector, owner string) api.ViewSpec {
		return api.ViewSpec{GVR: gvrPods, Namespaces: []string{ns}, LabelSelector: selector, OwnerUID: owner}
	}

	cases := []struct {
		ref   api.ObjectRef
		want  []string
		check func(t *testing.T, d *api.Detail)
	}{
		{ref(gvrConfigMaps, ns, "app"), []string{"Data/text", "Used by/usedBy", "Labels/labels", "Annotations/labels", "Finalizers/labels"}, func(t *testing.T, d *api.Detail) {
			b := section(t, d, "Data").Texts
			want := []api.TextBlock{{Name: "a", Text: "1", Size: 1}, {Name: "b.conf", Text: "x=1\ny=2\n", Size: 8}, {Name: "blob", Binary: true, Size: 3}}
			if !slices.Equal(b, want) {
				t.Fatalf("data blocks %+v", b)
			}
			wantLink(t, "used by", section(t, d, "Used by").UsedBy, gvrConfigMaps, ns, "app")
			if s := section(t, d, "Annotations"); !s.Collapsed || !slices.Equal(s.Labels, []api.KeyValue{{Key: "note", Value: "hello"}}) {
				t.Fatalf("annotations %+v", s)
			}
			if s := section(t, d, "Labels"); s.Collapsed || !slices.Equal(s.Labels, []api.KeyValue{{Key: "team", Value: "core"}}) {
				t.Fatalf("labels %+v", s)
			}
			if s := section(t, d, "Finalizers"); !slices.Equal(s.Labels, []api.KeyValue{{Key: "luns.test/keep"}}) {
				t.Fatalf("finalizers %+v", s)
			}
		}},
		{ref(gvrServices, ns, "web"), []string{"Service/fields", "Ports/table", "Selector/labels", "Endpoint slices/related", "Pods/related"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Service")
			wantField(t, s, "Type", "ClusterIP", "")
			wantField(t, s, "Session affinity", "ClientIP", "")
			if f := fieldOf(t, s, "Cluster IPs"); f.Value == "" {
				t.Fatal("no cluster IP")
			}
			wantRow(t, section(t, d, "Ports"), 0, "http", "80", "8080", "", "TCP")
			wantRelated(t, section(t, d, "Endpoint slices"), api.ViewSpec{GVR: gvrEndpointSlice, Namespaces: []string{ns}, LabelSelector: "kubernetes.io/service-name=web"})
			wantRelated(t, section(t, d, "Pods"), podsOf("app=web", ""))
		}},
		{ref(api.GVR{Version: "v1", Resource: "endpoints"}, ns, "web"), []string{"Addresses/table", "Ports/table"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Addresses")
			row := wantRow(t, s, 0, "10.0.0.1", "Yes", "", "Pod/web-1", nodeName)
			wantLink(t, "endpoint pod", row[3].Link, gvrPods, ns, "web-1")
			wantLink(t, "endpoint node", row[4].Link, gvrNodes, "", nodeName)
			if row[1].Class != api.StatusOK {
				t.Fatalf("ready class %q", row[1].Class)
			}
			if row := wantRow(t, s, 1, "10.0.0.2", "No", "", "", ""); row[1].Class != api.StatusError || row[3].Link != nil {
				t.Fatalf("not-ready row %+v", row)
			}
			wantRow(t, section(t, d, "Ports"), 0, "http", "8080", "TCP")
		}},
		{ref(gvrEndpointSlice, ns, "web-abc"), []string{"Endpoint slice/fields", "Endpoints/table", "Ports/table", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Endpoint slice")
			wantLink(t, "slice service", wantField(t, s, "Service", "web", "").Link, gvrServices, ns, "web")
			wantField(t, s, "Address type", "IPv4", "")
			e := section(t, d, "Endpoints")
			row := wantRow(t, e, 0, "10.0.0.1", "Yes", "Yes", "No", "Pod/web-1", nodeName, "z1")
			wantLink(t, "slice pod", row[4].Link, gvrPods, ns, "web-1")
			if row := wantRow(t, e, 1, "10.0.0.2", "No", "Yes", "Yes", "", "", ""); row[1].Class != api.StatusError || row[3].Class != api.StatusWarn {
				t.Fatalf("terminating endpoint classes %+v", row)
			}
			wantRow(t, section(t, d, "Ports"), 0, "http", "8080", "TCP", "")
		}},
		{ref(g("networking.k8s.io", "ingresses"), ns, "web"), []string{"Ingress/fields", "Rules/table", "TLS/table"}, func(t *testing.T, d *api.Detail) {
			wantLink(t, "ingress class", wantField(t, section(t, d, "Ingress"), "Class", "nginx", "").Link, g("networking.k8s.io", "ingressclasses"), "", "nginx")
			row := wantRow(t, section(t, d, "Rules"), 0, "a.example.com", "/", "Prefix", "web:80")
			wantLink(t, "backend", row[3].Link, gvrServices, ns, "web")
			row = wantRow(t, section(t, d, "TLS"), 0, "a.example.com", "tls")
			wantLink(t, "tls secret", row[1].Link, gvrSecrets, ns, "tls")
		}},
		{ref(g("networking.k8s.io", "networkpolicies"), ns, "web"), []string{"Network policy/fields", "Pod selector/labels", "Ingress rules/table", "Selected pods/related"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Network policy")
			wantField(t, s, "Policy types", "Ingress, Egress", "")
			wantField(t, s, "Egress", "all traffic denied", api.StatusWarn)
			r := section(t, d, "Ingress rules")
			wantRow(t, r, 0, "1", "namespaces: team=a; pods: role=fe", "TCP/80")
			wantRow(t, r, 1, "1", "ipBlock: 10.0.0.0/8 except 10.1.0.0/16", "TCP/80")
			if l := section(t, d, "Pod selector").Labels; !slices.Equal(l, []api.KeyValue{{Key: "app", Value: "web"}}) {
				t.Fatalf("pod selector %+v", l)
			}
			wantRelated(t, section(t, d, "Selected pods"), podsOf("app=web", ""))
		}},
		{ref(gvrPVCs, ns, "data"), []string{"Claim/fields", "Used by/usedBy", "Finalizers/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Claim")
			wantField(t, s, "Phase", "Bound", api.StatusOK)
			wantField(t, s, "Requested", "1Gi", "")
			wantField(t, s, "Capacity", "2Gi", "")
			wantField(t, s, "Access modes", "ReadWriteOnce", "")
			wantField(t, s, "Volume mode", "Filesystem", "")
			wantLink(t, "storage class", wantField(t, s, "Storage class", scName, "").Link, gvrStorageClass, "", scName)
			wantLink(t, "volume", wantField(t, s, "Volume", pvName, "").Link, gvrPVs, "", pvName)
		}},
		{ref(gvrPVs, "", pvName), []string{"Volume/fields", "Volume source/fields", "Volume attributes/labels", "Node affinity/fields", "Finalizers/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Volume")
			wantField(t, s, "Phase", "Released", api.StatusWarn)
			wantField(t, s, "Reclaim policy", "Retain", "")
			wantLink(t, "claim", wantField(t, s, "Claim", ns+"/data", "").Link, gvrPVCs, ns, "data")
			wantLink(t, "pv storage class", fieldOf(t, s, "Storage class").Link, gvrStorageClass, "", scName)
			src := section(t, d, "Volume source")
			wantField(t, src, "Type", "csi", "")
			wantField(t, src, "driver", "ebs.csi.aws.com", "")
			wantField(t, src, "volumeHandle", "vol-1", "")
			wantField(t, section(t, d, "Node affinity"), "Term 1", "topology.kubernetes.io/zone in (z1,z2)", "")
		}},
		{ref(gvrStorageClass, "", scName), []string{"Storage class/fields", "Parameters/labels", "Annotations/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Storage class")
			wantField(t, s, "Provisioner", "ebs.csi.aws.com", "")
			wantField(t, s, "Binding mode", "WaitForFirstConsumer", "")
			wantField(t, s, "Volume expansion", "Yes", "")
			wantField(t, s, "Default", "Yes", "")
			if l := section(t, d, "Parameters").Labels; !slices.Equal(l, []api.KeyValue{{Key: "type", Value: "gp3"}}) {
				t.Fatalf("parameters %+v", l)
			}
		}},
		{ref(gvrNamespaces, "", ns), []string{"Namespace/fields", "Resource quotas/related", "Limit ranges/related", "Pods/related", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			wantField(t, section(t, d, "Namespace"), "Phase", "Active", api.StatusOK)
			wantRelated(t, section(t, d, "Resource quotas"), api.ViewSpec{GVR: api.GVR{Version: "v1", Resource: "resourcequotas"}, Namespaces: []string{ns}})
			wantRelated(t, section(t, d, "Pods"), podsOf("", ""))
		}},
		{ref(gvrNodes, "", nodeName), []string{"Node/fields", "Addresses/fields", "System info/fields", "Capacity/table", "Taints/table", "Pods/related", "Conditions/table", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Node")
			wantField(t, s, "Roles", "worker", "")
			wantField(t, s, "Schedulable", "No (cordoned)", api.StatusWarn)
			wantField(t, section(t, d, "Addresses"), "InternalIP", "10.0.0.10", "")
			wantField(t, section(t, d, "System info"), "Kubelet", "v1.35.0", "")
			wantRow(t, section(t, d, "Capacity"), 0, "cpu", "4", "3800m")
			wantRow(t, section(t, d, "Taints"), 0, "dedicated", "gpu", "NoSchedule")
			c := section(t, d, "Conditions")
			if row := wantRow(t, c, 0, "MemoryPressure", "False", "KubeletHasSufficientMemory", "", now.UTC().Format(time.RFC3339)); row[1].Class != api.StatusOK || row[4].Time == nil {
				t.Fatalf("memory pressure row %+v", row)
			}
			if row := wantRow(t, c, 1, "Ready", "True", "KubeletReady", "", now.UTC().Format(time.RFC3339)); row[1].Class != api.StatusOK {
				t.Fatalf("ready row %+v", row)
			}
			wantRelated(t, section(t, d, "Pods"), api.ViewSpec{GVR: gvrPods, FieldSelector: "spec.nodeName=" + nodeName})
		}},
		{ref(g("apps", "statefulsets"), ns, "db"), []string{"Stateful set/fields", "Pods/related"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Stateful set")
			wantField(t, s, "Ready", "2/3", api.StatusWarn)
			wantField(t, s, "Update strategy", "RollingUpdate, partition 1, max unavailable 1", "")
			wantLink(t, "governing service", wantField(t, s, "Service", "web", "").Link, gvrServices, ns, "web")
			wantRelated(t, section(t, d, "Pods"), podsOf("app=db", string(sts.UID)))
		}},
		{ref(g("apps", "daemonsets"), ns, "agent"), []string{"Daemon set/fields", "Node selector/labels", "Pods/related", "Annotations/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Daemon set")
			wantField(t, s, "Ready", "2/2", api.StatusOK)
			wantField(t, s, "Misscheduled", "1", api.StatusWarn)
			wantField(t, s, "Update strategy", "RollingUpdate, max unavailable 1", "")
			if l := section(t, d, "Node selector").Labels; !slices.Equal(l, []api.KeyValue{{Key: "disk", Value: "ssd"}}) {
				t.Fatalf("node selector %+v", l)
			}
			wantRelated(t, section(t, d, "Pods"), api.ViewSpec{GVR: gvrPods, Namespaces: []string{ns}, LabelSelector: "app=agent", OwnerUID: string(ds.UID)})
		}},
		{ref(gvrReplicaSets, ns, "web-7d9"), []string{"Replica set/fields", "Pods/related", "Annotations/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Replica set")
			wantField(t, s, "Ready", "0/2", api.StatusError)
			wantField(t, s, "Revision", "3", "")
			wantRelated(t, section(t, d, "Pods"), podsOf("app=web", string(rs.UID)))
		}},
		// No version: discovery serves the preferred version, autoscaling/v2.
		{ref(api.GVR{Group: "autoscaling", Resource: "horizontalpodautoscalers"}, ns, "web"), []string{"Autoscaler/fields", "Metrics/table", "Conditions/table"}, func(t *testing.T, d *api.Detail) {
			if d.Ref.GVR.Version != "v2" {
				t.Fatalf("hpa resolved to %s", d.Ref.GVR)
			}
			s := section(t, d, "Autoscaler")
			wantLink(t, "scale target", wantField(t, s, "Target", "Deployment/web", "").Link, gvrDeployments, ns, "web")
			wantField(t, s, "Min replicas", "2", "")
			wantField(t, s, "Desired replicas", "5", api.StatusWarn)
			if f := fieldOf(t, s, "Last scale"); f.Time == nil || !f.Time.Equal(now.Time) {
				t.Fatalf("last scale %+v", f)
			}
			wantRow(t, section(t, d, "Metrics"), 0, "resource cpu", "95%", "80% (utilization)")
			wantRow(t, section(t, d, "Conditions"), 0, "AbleToScale", "True", "ReadyForNewScale", "", now.UTC().Format(time.RFC3339))
		}},
		{ref(g("policy", "poddisruptionbudgets"), ns, "web"), []string{"Disruption budget/fields", "Selector/labels", "Pods/related"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Disruption budget")
			wantField(t, s, "Min available", "2", "")
			wantField(t, s, "Current healthy", "1", api.StatusWarn)
			wantField(t, s, "Disruptions allowed", "0", api.StatusWarn)
			wantField(t, s, "Expected pods", "3", "")
			wantRelated(t, section(t, d, "Pods"), podsOf("app=web", ""))
		}},
		{ref(api.GVR{Version: "v1", Resource: "resourcequotas"}, ns, "quota"), []string{"Usage/table"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Usage")
			if row := wantRow(t, s, 0, "pods", "9", "10"); row[1].Class != api.StatusWarn {
				t.Fatalf("pods usage class %q", row[1].Class)
			}
			if row := wantRow(t, s, 1, "requests.cpu", "1", "4"); row[1].Class != api.StatusOK {
				t.Fatalf("cpu usage class %q", row[1].Class)
			}
		}},
		{ref(api.GVR{Version: "v1", Resource: "limitranges"}, ns, "limits"), []string{"Limits/table"}, func(t *testing.T, d *api.Detail) {
			wantRow(t, section(t, d, "Limits"), 0, "Container", "cpu", "", "2", "100m", "500m", "")
		}},
		{ref(gvrSAs, ns, "builder"), []string{"Service account/fields", "Secrets/table", "Used by/usedBy"}, func(t *testing.T, d *api.Detail) {
			wantField(t, section(t, d, "Service account"), "Automount token", "No", "")
			s := section(t, d, "Secrets")
			wantLink(t, "token secret", wantRow(t, s, 0, "Secret", "tok")[1].Link, gvrSecrets, ns, "tok")
			wantLink(t, "pull secret", wantRow(t, s, 1, "Image pull secret", "regcred")[1].Link, gvrSecrets, ns, "regcred")
		}},
		{ref(gvrRoles, ns, "reader"), []string{"Rules/table"}, func(t *testing.T, d *api.Detail) {
			wantRow(t, section(t, d, "Rules"), 0, `""`, "pods, pods/log", "", "get, list")
		}},
		{ref(gvrClusterRoles, "", crName), []string{"Rules/table", "Aggregation rule/table"}, func(t *testing.T, d *api.Detail) {
			wantRow(t, section(t, d, "Rules"), 0, "", "", "", "/healthz", "get")
			wantRow(t, section(t, d, "Aggregation rule"), 0, "luns.test/aggregate=true")
		}},
		{ref(g("rbac.authorization.k8s.io", "rolebindings"), ns, "read"), []string{"Binding/fields", "Subjects/table"}, func(t *testing.T, d *api.Detail) {
			wantLink(t, "role", wantField(t, section(t, d, "Binding"), "Role", "Role/reader", "").Link, gvrRoles, ns, "reader")
			s := section(t, d, "Subjects")
			wantLink(t, "subject", wantRow(t, s, 0, "ServiceAccount", "builder", ns)[1].Link, gvrSAs, ns, "builder")
			if row := wantRow(t, s, 1, "User", "alice", ""); row[1].Link != nil {
				t.Fatalf("user subject has a link %+v", row[1].Link)
			}
		}},
		{ref(g("rbac.authorization.k8s.io", "clusterrolebindings"), "", crbName), []string{"Binding/fields", "Subjects/table"}, func(t *testing.T, d *api.Detail) {
			wantLink(t, "cluster role", fieldOf(t, section(t, d, "Binding"), "Role").Link, gvrClusterRoles, "", crName)
		}},
		{ref(gvrEvents, ns, "web-1.abc"), []string{"Event/fields"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Event")
			wantLink(t, "involved object", wantField(t, s, "Object", "Pod/web-1", "").Link, gvrPods, ns, "web-1")
			wantField(t, s, "Type", "Warning", api.StatusWarn)
			wantField(t, s, "Reason", "BackOff", "")
			wantField(t, s, "Count", "5", "")
			wantField(t, s, "Source", "kubelet/"+nodeName, "")
			if f := fieldOf(t, s, "Last seen"); f.Time == nil || !f.Time.Equal(now.Time) {
				t.Fatalf("last seen %+v", f)
			}
		}},
		// The kinds whose views the frontends built before M11.
		{ref(gvrDeployments, ns, "web"), []string{"Replicas/fields", "Replica sets/related", "Conditions/table", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Replicas")
			wantField(t, s, "Desired", "1", "")
			wantField(t, s, "Ready", "0", api.StatusWarn)
			wantField(t, s, "Strategy", "RollingUpdate, max surge 25%, max unavailable 25%", "")
			wantRelated(t, section(t, d, "Replica sets"), api.ViewSpec{GVR: gvrReplicaSets, Namespaces: []string{ns}, OwnerUID: string(dep.UID)})
			if sort := section(t, d, "Replica sets").Related.Spec.Sort; sort.Column != "Revision" || !sort.Desc {
				t.Fatalf("replica sets sort %+v", sort)
			}
			if row := wantRow(t, section(t, d, "Conditions"), 0, "Available", "False", "MinimumReplicasUnavailable", "", now.UTC().Format(time.RFC3339)); row[1].Class != api.StatusError {
				t.Fatalf("available condition class %q", row[1].Class)
			}
		}},
		{ref(gvrPods, ns, "web-1"), []string{"Containers/table", "Resources/usage", "Environment/env", "Events/related", "Labels/labels"}, nil},
		{ref(gvrPods, ns, "api-1"), []string{"Owners/owners", "Containers/table", "Resources/usage", "Environment/env", "Events/related"}, func(t *testing.T, d *api.Detail) {
			own := section(t, d, "Owners").Owners
			if own.Ref.Name != "api-1" || len(own.Owners) != 1 || own.Owners[0].Kind != "ReplicaSet" || own.Owners[0].Ref.Name != "web-5c4" || !own.Owners[0].Resolved {
				t.Fatalf("owners %+v", own)
			}
			c := section(t, d, "Containers")
			if row := wantRow(t, c, 0, "setup", "init", "terminated: Completed", "No", "0", "busybox:init"); row[2].Class != api.StatusDone {
				t.Fatalf("init state class %q", row[2].Class)
			}
			if row := wantRow(t, c, 1, "api", "", "running", "Yes", "2", "busybox:api"); row[2].Class != api.StatusOK {
				t.Fatalf("state class %q", row[2].Class)
			}
			u := section(t, d, "Resources").Usage
			if u.Ref.Name != "api-1" || len(u.Containers) != 2 || !u.Containers[0].Init || u.Containers[1].Requests["cpu"] != "100m" ||
				u.Containers[1].CPURequestMilli != 100 || u.Containers[1].MemoryLimitBytes != 128<<20 || u.Containers[1].CPULimitMilli != 0 {
				t.Fatalf("usage %+v", u)
			}
			e := section(t, d, "Environment").Env
			if e.Ref.Name != "api-1" || len(e.Containers) != 2 || e.Containers[0].Container != "setup" || !e.Containers[0].Init || len(e.Containers[0].Vars) != 0 {
				t.Fatalf("env containers %+v", e.Containers)
			}
			ce := e.Containers[1]
			if ce.Resolved || len(ce.EnvFrom) != 1 || ce.EnvFrom[0].Prefix != "CM_" || ce.EnvFrom[0].Keys != 0 {
				t.Fatalf("api env from %+v", ce)
			}
			wantLink(t, "envFrom", ce.EnvFrom[0].Link, gvrConfigMaps, ns, "app")
			var got []string
			for _, v := range ce.Vars {
				got = append(got, fmt.Sprintf("%s=%s %s %v", v.Name, v.Value, v.Source, v.Overridden))
			}
			want := []string{"MODE=fast Value true", "A= ConfigMap false", "TOKEN= Secret false", "POD=api-1 Field false", "MODE=slow Value false"}
			if !slices.Equal(got, want) {
				t.Fatalf("api env %q", got)
			}
			wantLink(t, "configmap key", ce.Vars[1].Link, gvrConfigMaps, ns, "app")
			wantLink(t, "secret key", ce.Vars[2].Link, gvrSecrets, ns, "tls")
			wantRelated(t, section(t, d, "Events"), api.ViewSpec{GVR: gvrEvents, Namespaces: []string{ns}, FieldSelector: "involvedObject.uid=" + string(api1.UID)})
		}},
		{ref(gvrSecrets, ns, "tls"), []string{"Data/secret", "Used by/usedBy"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Data").Secret
			if s.Ref.Name != "tls" || s.Type != "Opaque" || !slices.Equal(s.Keys, []api.SecretKey{{Key: "k", Size: 1}}) {
				t.Fatalf("secret section %+v", s)
			}
		}},
		{ref(gvrCronJobs, ns, "nightly"), []string{"Cron job/fields", "Actions/actions", "Jobs/related"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Cron job")
			wantField(t, s, "Schedule", "0 3 * * *", "")
			wantField(t, s, "State", "Suspended", api.StatusWarn)
			wantField(t, s, "Last schedule", "never", "")
			wantField(t, s, "Running jobs", "0", "")
			a := section(t, d, "Actions").Actions
			if len(a) != 2 || a[0].ID != "trigger" || a[0].Label != "Trigger now" || a[1].ID != "resume" || a[1].Label != "Resume" || a[1].State != "Suspended" {
				t.Fatalf("actions %+v", a)
			}
			wantRelated(t, section(t, d, "Jobs"), api.ViewSpec{GVR: gvrJobs, Namespaces: []string{ns}, OwnerUID: string(cron.UID)})
		}},
		{ref(gvrJobs, ns, "nightly-1"), []string{"Owners/owners", "Job/fields", "Pods/related", "Conditions/table", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			s := section(t, d, "Job")
			wantField(t, s, "Succeeded", "1/1", api.StatusOK)
			wantField(t, s, "Parallelism", "1", "")
			wantField(t, s, "Failed", "0", "")
			wantField(t, s, "Duration", "42s", "")
			if f := fieldOf(t, s, "Started"); f.Time == nil || !f.Time.Equal(jobStart.Time) {
				t.Fatalf("started %+v", f)
			}
			wantRelated(t, section(t, d, "Pods"), api.ViewSpec{GVR: gvrPods, Namespaces: []string{ns}, OwnerUID: string(job.UID)})
		}},
		{ref(api.GVR{Group: "luns.test", Version: "v1", Resource: "gadgets"}, ns, "g1"), []string{"Conditions/table", "Labels/labels"}, func(t *testing.T, d *api.Detail) {
			if row := wantRow(t, section(t, d, "Conditions"), 0, "Ready", "False", "Waiting", "not yet", now.UTC().Format(time.RFC3339)); row[1].Class != api.StatusError {
				t.Fatalf("custom resource condition class %q", row[1].Class)
			}
		}},
	}
	for _, tc := range cases {
		name := tc.ref.GVR.Resource + "/" + tc.ref.Name
		t.Run(name, func(t *testing.T) {
			mustT = t
			var d *api.Detail
			// Discovery may not list the CRD until the CRD watch revalidates it.
			eventually(t, 30*time.Second, "detail of "+name, func() bool {
				var err error
				d, err = h.c.Get(ctx, tc.ref)
				return err == nil
			})
			if got := outline(d); !slices.Equal(got, tc.want) {
				t.Fatalf("sections %q, want %q", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, d)
			}
		})
	}
	mustT = t

	// The owner chain of the pod follows controllers to the Deployment.
	var chain []string
	for _, o := range must(h.c.OwnerChain(ctx, ref(gvrPods, ns, "api-1"))) {
		chain = append(chain, o.Kind+"/"+o.Ref.Name)
	}
	if !slices.Equal(chain, []string{"ReplicaSet/web-5c4", "Deployment/web"}) {
		t.Fatalf("owner chain %v", chain)
	}

	// A detail subscription carries the overview on every update.
	start := h.mark()
	id := must(h.c.OpenDetail(ref(gvrConfigMaps, ns, "app")))
	defer h.c.CloseDetail(id)
	h.waitFor(start, 10*time.Second, "configmap detail", func(e api.Event) bool {
		return e.Type == api.EvDetail && e.Detail.ID == id && e.Detail.Detail != nil && len(e.Detail.Detail.Overview) > 0
	})
	start = h.mark()
	cm := must(kube.CoreV1().ConfigMaps(ns).Get(ctx, "app", metav1.GetOptions{}))
	cm.Data["c"] = "new"
	must(kube.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{}))
	h.waitFor(start, 10*time.Second, "updated configmap overview", func(e api.Event) bool {
		if e.Type != api.EvDetail || e.Detail.ID != id || e.Detail.Detail == nil {
			return false
		}
		for _, s := range e.Detail.Detail.Overview {
			if s.Title == "Data" {
				return slices.ContainsFunc(s.Texts, func(b api.TextBlock) bool { return b.Name == "c" && b.Text == "new" })
			}
		}
		return false
	})
}

// usage formats a usage for comparison.
func usage(u api.Usage) string {
	return strings.TrimRight(fmt.Sprintf("%s %s %s %s", u.Kind, u.Container, u.Name, u.Key), " ")
}

// usedBy maps "Kind/name" to the formatted usages of each entry.
func usedBy(r api.UsedByResult) map[string][]string {
	out := map[string][]string{}
	for _, e := range r.Entries {
		var us []string
		for _, u := range e.Usages {
			us = append(us, usage(u))
		}
		out[e.Kind+"/"+e.Ref.Name] = us
	}
	return out
}

// UsedBy finds env, envFrom, volume, projected volume, image pull secret,
// service account, and claim references across pods and workload templates.
// A user who may not list Jobs and CronJobs gets the other kinds plus a
// Forbidden error for each of those two.
func TestUsedBy(t *testing.T) {
	mustT = t
	ctx := context.Background()
	kube := env.Kube
	ns := env.Namespace(t, "usedby")
	for _, name := range []string{"cfg", "other"} {
		must(kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"key": "v"}}, metav1.CreateOptions{}))
	}
	for _, name := range []string{"sec", "pull"} {
		must(kube.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}))
	}
	must(kube.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runner"}}, metav1.CreateOptions{}))
	must(kube.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim"},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
	}, metav1.CreateOptions{}))
	lor := func(n string) corev1.LocalObjectReference { return corev1.LocalObjectReference{Name: n} }

	dep := must(kube.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api"},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
			Spec: corev1.PodSpec{
				ImagePullSecrets: []corev1.LocalObjectReference{lor("pull")},
				Containers: []corev1.Container{{
					Name: "api", Image: "busybox",
					EnvFrom:      []corev1.EnvFromSource{{Prefix: "CFG_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: lor("cfg")}}},
					Env:          []corev1.EnvVar{{Name: "PW", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: lor("sec"), Key: "pw"}}}},
					VolumeMounts: []corev1.VolumeMount{{Name: "creds", MountPath: "/creds"}},
				}},
				Volumes: []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "sec", Items: []corev1.KeyToPath{{Key: "pw", Path: "pw"}}}}}},
			},
		}},
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", OwnerReferences: controller("apps/v1", "Deployment", "api", string(dep.UID))},
		Spec: corev1.PodSpec{
			ServiceAccountName: "runner",
			ImagePullSecrets:   []corev1.LocalObjectReference{lor("pull")},
			InitContainers: []corev1.Container{{
				Name: "init", Image: "busybox",
				Env: []corev1.EnvVar{{Name: "K", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: lor("cfg"), Key: "key"}}}},
			}},
			Containers: []corev1.Container{{
				Name: "main", Image: "busybox",
				EnvFrom:      []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: lor("sec")}}},
				VolumeMounts: []corev1.VolumeMount{{Name: "conf", MountPath: "/conf"}, {Name: "data", MountPath: "/data"}},
			}},
			Volumes: []corev1.Volume{
				{Name: "conf", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: lor("cfg")}}},
				{Name: "bundle", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{Secret: &corev1.SecretProjection{LocalObjectReference: lor("sec")}},
					{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: lor("other")}},
				}}}},
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "claim"}}},
			},
		},
	}, metav1.CreateOptions{}))
	must(kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "idle"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
	}, metav1.CreateOptions{}))
	must(kube.BatchV1().CronJobs(ns).Create(ctx, &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly"},
		Spec: batchv1.CronJobSpec{Schedule: "0 3 * * *", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, ServiceAccountName: "runner",
			Containers: []corev1.Container{{Name: "job", Image: "busybox", EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: lor("other")}}}}},
		}}}}},
	}, metav1.CreateOptions{}))

	// A user who may read core and apps objects but nothing in batch.
	role := must(kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "luns-no-batch-"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{"apps"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}},
		},
	}, metav1.CreateOptions{}))
	t.Cleanup(func() {
		_ = kube.RbacV1().ClusterRoles().Delete(context.Background(), role.Name, metav1.DeleteOptions{})
	})
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, env.ServiceAccountToken(t, ns, "nobatch", role.Name, ns))
	kc := env.NewKubeconfig().Admin("admin", "").Exec("limited", "", env.Plugin(t), "token", tokenFile).Write(t, t.TempDir())
	h := newHarness(t, kc, nil)
	ref := func(gvr api.GVR, name string) api.ObjectRef {
		return api.ObjectRef{Context: "admin", GVR: gvr, Namespace: ns, Name: name}
	}

	for _, tc := range []struct {
		ref  api.ObjectRef
		want map[string][]string
	}{
		{ref(gvrConfigMaps, "cfg"), map[string][]string{
			"Pod/worker":     {"env init K key", "volume main conf"},
			"Deployment/api": {"envFrom api CFG_"},
		}},
		{ref(gvrConfigMaps, "other"), map[string][]string{
			"Pod/worker":      {"projectedVolume  bundle"},
			"CronJob/nightly": {"envFrom job"},
		}},
		{ref(gvrSecrets, "sec"), map[string][]string{
			"Pod/worker":     {"envFrom main", "projectedVolume  bundle"},
			"Deployment/api": {"env api PW pw", "volume api creds pw"},
		}},
		{ref(gvrSecrets, "pull"), map[string][]string{
			"Pod/worker":     {"imagePullSecret"},
			"Deployment/api": {"imagePullSecret"},
		}},
		{ref(gvrPVCs, "claim"), map[string][]string{"Pod/worker": {"volume main data"}}},
		{ref(gvrSAs, "runner"), map[string][]string{"Pod/worker": {"serviceAccountName"}, "CronJob/nightly": {"serviceAccountName"}}},
		// A template without serviceAccountName runs as default.
		{ref(gvrSAs, "default"), map[string][]string{"Pod/idle": {"serviceAccountName"}, "Deployment/api": {"serviceAccountName"}}},
	} {
		r := must(h.c.UsedBy(ctx, tc.ref))
		if got := usedBy(r); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Fatalf("used by %s: got %v, want %v", tc.ref.Name, got, tc.want)
		}
		if len(r.Errors) != 0 || r.Ref.GVR.Version != "v1" {
			t.Fatalf("used by %s: errors %+v ref %+v", tc.ref.Name, r.Errors, r.Ref)
		}
	}
	// Entries come in kind order, pods first, and carry their controller.
	r := must(h.c.UsedBy(ctx, ref(gvrConfigMaps, "cfg")))
	if len(r.Entries) != 2 || r.Entries[0].Kind != "Pod" || r.Entries[1].Kind != "Deployment" {
		t.Fatalf("entry order %+v", r.Entries)
	}
	if o := r.Entries[0].Owner; o == nil || !o.Resolved || o.Ref.GVR != gvrDeployments || o.Ref.Name != "api" || r.Entries[1].Owner != nil {
		t.Fatalf("owners %+v %+v", r.Entries[0].Owner, r.Entries[1].Owner)
	}
	wantLink(t, "used by entry", &r.Entries[1].Ref, gvrDeployments, ns, "api")

	if _, err := h.c.UsedBy(ctx, ref(gvrServices, "web")); err == nil || err.(*api.Error).Kind != api.ErrInvalid {
		t.Fatalf("used by of a service: %v", err)
	}

	limited := ref(gvrConfigMaps, "other")
	limited.Context = "limited"
	lr := must(h.c.UsedBy(ctx, limited))
	if got := usedBy(lr); fmt.Sprint(got) != fmt.Sprint(map[string][]string{"Pod/worker": {"projectedVolume  bundle"}}) {
		t.Fatalf("limited used by %v", got)
	}
	var kinds []string
	for _, e := range lr.Errors {
		if e.Error.Kind != api.ErrForbidden {
			t.Fatalf("limited error %+v", e)
		}
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []string{"Job", "CronJob"}) {
		t.Fatalf("forbidden kinds %v", kinds)
	}
}
