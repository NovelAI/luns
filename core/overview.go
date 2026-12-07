package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/NovelAI/luns/core/api"
)

// overview builds the overview sections of one detail. It reads only the
// object and the cluster's discovery data, so building it makes no API calls.
type overview struct {
	cl  *cluster
	ref api.ObjectRef
	out []api.OverviewSection
}

// overviewKinds holds the per-kind section builders, keyed by group and resource.
var overviewKinds = map[string]func(o *overview, raw []byte) error{
	"/pods":                                         podOverview,
	"apps/deployments":                              deploymentOverview,
	"batch/cronjobs":                                cronJobOverview,
	"batch/jobs":                                    jobOverview,
	"/configmaps":                                   configMapOverview,
	"/secrets":                                      secretOverview,
	"/services":                                     serviceOverview,
	"/endpoints":                                    endpointsOverview,
	"discovery.k8s.io/endpointslices":               endpointSliceOverview,
	"networking.k8s.io/ingresses":                   ingressOverview,
	"networking.k8s.io/networkpolicies":             networkPolicyOverview,
	"/persistentvolumeclaims":                       pvcOverview,
	"/persistentvolumes":                            pvOverview,
	"storage.k8s.io/storageclasses":                 storageClassOverview,
	"/namespaces":                                   namespaceOverview,
	"/nodes":                                        nodeOverview,
	"apps/statefulsets":                             statefulSetOverview,
	"apps/daemonsets":                               daemonSetOverview,
	"apps/replicasets":                              replicaSetOverview,
	"autoscaling/horizontalpodautoscalers":          hpaOverview,
	"policy/poddisruptionbudgets":                   pdbOverview,
	"/resourcequotas":                               resourceQuotaOverview,
	"/limitranges":                                  limitRangeOverview,
	"/serviceaccounts":                              serviceAccountOverview,
	"rbac.authorization.k8s.io/roles":               roleOverview,
	"rbac.authorization.k8s.io/clusterroles":        roleOverview,
	"rbac.authorization.k8s.io/rolebindings":        roleBindingOverview,
	"rbac.authorization.k8s.io/clusterrolebindings": roleBindingOverview,
	"/events":                                       eventOverview,
	"events.k8s.io/events":                          eventsV1Overview,
}

// buildOverview returns the owners, the per-kind sections, then the generic
// sections every kind gets: conditions, labels, annotations (collapsed), and
// finalizers. A per-kind builder that fails to decode the object leaves out
// its sections only.
func buildOverview(cl *cluster, ref api.ObjectRef, raw []byte, meta *metav1.ObjectMeta, obj map[string]any) []api.OverviewSection {
	o := &overview{cl: cl, ref: ref}
	o.owners(meta)
	if fn := overviewKinds[ref.GVR.Group+"/"+ref.GVR.Resource]; fn != nil {
		n := len(o.out)
		if err := fn(o, raw); err != nil {
			o.out = o.out[:n]
		}
	}
	o.conditions(ref.GVR, obj)
	o.labels("Labels", mapChips(meta.Labels), false)
	o.labels("Annotations", mapChips(meta.Annotations), true)
	var fin []api.KeyValue
	for _, f := range meta.Finalizers {
		fin = append(fin, api.KeyValue{Key: f})
	}
	o.labels("Finalizers", fin, false)
	return o.out
}

// ---- section helpers ----

// lookupKind finds a served kind by API group and kind name in discovery data.
func (cl *cluster) lookupKind(group, kind string) (api.ResourceKind, bool) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	r, ok := cl.kindIndex[group+"/"+kind]
	return r, ok
}

// link points at an object of the given kind. apiVersion may be a bare group
// version or empty for the core group. It returns nil when name is empty or
// the cluster does not serve the kind.
func (o *overview) link(apiVersion, kind, ns, name string) *api.ObjectRef {
	if name == "" {
		return nil
	}
	gv, _ := parseGroupVersion(apiVersion)
	return o.linkGroup(gv[0], kind, ns, name)
}

func (o *overview) linkGroup(group, kind, ns, name string) *api.ObjectRef {
	if name == "" {
		return nil
	}
	k, ok := o.cl.lookupKind(group, kind)
	if !ok {
		return nil
	}
	if !k.Namespaced {
		ns = ""
	}
	return &api.ObjectRef{Context: o.ref.Context, GVR: k.GVR, Namespace: ns, Name: name}
}

// served returns the GVR of a served resource by group and resource name.
func (o *overview) served(group, resource string) (api.GVR, bool) {
	k, ok := o.cl.resolve(api.GVR{Group: group, Resource: resource})
	if !ok || k.GVR.Group != group {
		return api.GVR{}, false
	}
	return k.GVR, true
}

func field(label, value string) api.OverviewField {
	return api.OverviewField{Label: label, Value: value}
}

func classField(label, value string, class api.StatusClass) api.OverviewField {
	return api.OverviewField{Label: label, Value: value, Class: class}
}

func linkField(label, value string, link *api.ObjectRef) api.OverviewField {
	return api.OverviewField{Label: label, Value: value, Link: link}
}

func timeField(label string, t *metav1.Time) api.OverviewField {
	if t == nil || t.IsZero() {
		return api.OverviewField{Label: label}
	}
	tt := t.UTC()
	return api.OverviewField{Label: label, Value: tt.Format(time.RFC3339), Time: &tt}
}

func intField(label string, n int32) api.OverviewField {
	return field(label, strconv.Itoa(int(n)))
}

func ocell(text string) api.OverviewCell { return api.OverviewCell{Text: text} }

func classCell(text string, class api.StatusClass) api.OverviewCell {
	return api.OverviewCell{Text: text, Class: class}
}

func linkCell(text string, link *api.ObjectRef) api.OverviewCell {
	return api.OverviewCell{Text: text, Link: link}
}

// fields adds a fields section. Fields without a value or a link are left
// out, and a section left without fields is not added.
func (o *overview) fields(title string, fs ...api.OverviewField) {
	var keep []api.OverviewField
	for _, f := range fs {
		if f.Value != "" || f.Link != nil {
			keep = append(keep, f)
		}
	}
	if len(keep) == 0 {
		return
	}
	o.out = append(o.out, api.OverviewSection{Title: title, Kind: api.SectionFields, Fields: keep})
}

// table adds a table section unless it has no rows.
func (o *overview) table(title string, cols []string, rows [][]api.OverviewCell) {
	if len(rows) == 0 {
		return
	}
	o.out = append(o.out, api.OverviewSection{Title: title, Kind: api.SectionTable, Table: &api.OverviewTable{Columns: cols, Rows: rows}})
}

func (o *overview) labels(title string, kv []api.KeyValue, collapsed bool) {
	if len(kv) == 0 {
		return
	}
	o.out = append(o.out, api.OverviewSection{Title: title, Kind: api.SectionLabels, Labels: kv, Collapsed: collapsed})
}

func (o *overview) texts(title string, blocks []api.TextBlock) {
	if len(blocks) == 0 {
		return
	}
	o.out = append(o.out, api.OverviewSection{Title: title, Kind: api.SectionText, Texts: blocks})
}

func (o *overview) related(title string, spec api.ViewSpec, cols ...string) {
	spec.Context = o.ref.Context
	o.out = append(o.out, api.OverviewSection{Title: title, Kind: api.SectionRelated, Related: &api.RelatedView{Spec: spec, Columns: cols}})
}

func (o *overview) usedBy() {
	ref := o.ref
	o.out = append(o.out, api.OverviewSection{Title: "Used by", Kind: api.SectionUsedBy, UsedBy: &ref})
}

// The columns of related pod lists, from the curated pod columns.
var (
	podColumns      = []string{"Name", "Containers", "Restarts", "Node", "Status", "IP", "Age"}
	podColumnsAllNS = []string{"Name", "Namespace", "Containers", "Restarts", "Status", "IP", "Age"}
	gvrServices     = api.GVR{Version: "v1", Resource: "services"}
)

// relatedPods adds a related view of the pods in ns matched by selector,
// optionally only those owned by ownerUID.
func (o *overview) relatedPods(title, ns, selector, ownerUID string) {
	o.related(title, api.ViewSpec{GVR: gvrPods, Namespaces: []string{ns}, LabelSelector: selector, OwnerUID: ownerUID}, podColumns...)
}

func mapChips(m map[string]string) []api.KeyValue {
	if len(m) == 0 {
		return nil
	}
	out := make([]api.KeyValue, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, api.KeyValue{Key: k, Value: m[k]})
	}
	return out
}

// selectorChips renders a label selector: one chip per matchLabels entry,
// then one key-only chip per expression, such as "env in (a,b)".
func selectorChips(s *metav1.LabelSelector) []api.KeyValue {
	if s == nil {
		return nil
	}
	out := mapChips(s.MatchLabels)
	for _, e := range s.MatchExpressions {
		out = append(out, api.KeyValue{Key: requirementText(e.Key, string(e.Operator), e.Values)})
	}
	return out
}

func requirementText(key, op string, values []string) string {
	switch op {
	case "Exists":
		return key
	case "DoesNotExist":
		return "!" + key
	case "In", "NotIn":
		return fmt.Sprintf("%s %s (%s)", key, strings.ToLower(op), strings.Join(values, ","))
	}
	return fmt.Sprintf("%s %s %s", key, op, strings.Join(values, ","))
}

// selectorString returns a selector in the form ViewSpec.LabelSelector takes.
// ok is false for a nil or invalid selector, which selects nothing.
func selectorString(s *metav1.LabelSelector) (string, bool) {
	if s == nil {
		return "", false
	}
	sel, err := metav1.LabelSelectorAsSelector(s)
	if err != nil {
		return "", false
	}
	return sel.String(), true
}

func join[T ~string](xs []T, sep string) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = string(x)
	}
	return strings.Join(s, sep)
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

func boolClass(b bool) api.StatusClass {
	if b {
		return api.StatusOK
	}
	return api.StatusError
}

func quantity(l corev1.ResourceList, name corev1.ResourceName) string {
	if q, ok := l[name]; ok {
		return q.String()
	}
	return ""
}

func resourceNames(lists ...corev1.ResourceList) []corev1.ResourceName {
	seen := map[corev1.ResourceName]bool{}
	for _, l := range lists {
		for k := range l {
			seen[k] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// ---- generic sections ----

// negativeConditions are condition types whose True status means trouble.
var negativeConditions = map[string]bool{
	"MemoryPressure": true, "DiskPressure": true, "PIDPressure": true, "NetworkUnavailable": true,
	"ReplicaFailure": true, "Failed": true, "FailureTarget": true, "Degraded": true, "Stalled": true,
	"DisruptionTarget": true, "Terminating": true,
	"NamespaceDeletionDiscoveryFailure": true, "NamespaceDeletionContentFailure": true,
	"NamespaceDeletionGroupVersionParsingFailure": true, "NamespaceContentRemaining": true, "NamespaceFinalizersRemaining": true,
}

// conditionClass colours a condition status by the condition's polarity.
func conditionClass(typ, status string) api.StatusClass {
	switch status {
	case "True":
		if negativeConditions[typ] {
			return api.StatusError
		}
		return api.StatusOK
	case "False":
		if negativeConditions[typ] {
			return api.StatusOK
		}
		return api.StatusError
	}
	return api.StatusPending
}

// conditions adds a table from status.conditions when it is a list of
// objects with a type and a status, as it is for built-in kinds and most CRDs.
func (o *overview) conditions(gvr api.GVR, obj map[string]any) {
	status, _ := obj["status"].(map[string]any)
	list, _ := status["conditions"].([]any)
	var rows [][]api.OverviewCell
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := c["type"].(string)
		st, _ := c["status"].(string)
		if typ == "" || st == "" {
			continue
		}
		reason, _ := c["reason"].(string)
		msg, _ := c["message"].(string)
		var at api.OverviewCell
		for _, k := range []string{"lastTransitionTime", "lastUpdateTime", "lastHeartbeatTime", "lastProbeTime"} {
			if s, ok := c[k].(string); ok && s != "" {
				at = ocell(s)
				if t, err := time.Parse(time.RFC3339, s); err == nil {
					t = t.UTC()
					at.Time = &t
				}
				break
			}
		}
		rows = append(rows, []api.OverviewCell{ocell(typ), classCell(st, conditionClass(typ, st)), ocell(reason), ocell(msg), at})
	}
	o.table("Conditions", []string{"Type", "Status", "Reason", "Message", "Last Transition"}, rows)
}

// ---- config and storage ----

func configMapOverview(o *overview, raw []byte) error {
	cm, err := decode[corev1.ConfigMap](raw)
	if err != nil {
		return err
	}
	var blocks []api.TextBlock
	for _, k := range slices.Sorted(maps.Keys(cm.Data)) {
		blocks = append(blocks, api.TextBlock{Name: k, Text: cm.Data[k], Size: len(cm.Data[k])})
	}
	for _, k := range slices.Sorted(maps.Keys(cm.BinaryData)) {
		blocks = append(blocks, api.TextBlock{Name: k, Binary: true, Size: len(cm.BinaryData[k])})
	}
	o.texts("Data", blocks)
	o.usedBy()
	return nil
}

func pvcPhaseClass(p corev1.PersistentVolumeClaimPhase) api.StatusClass {
	switch p {
	case corev1.ClaimBound:
		return api.StatusOK
	case corev1.ClaimLost:
		return api.StatusError
	}
	return api.StatusPending
}

func pvcOverview(o *overview, raw []byte) error {
	p, err := decode[corev1.PersistentVolumeClaim](raw)
	if err != nil {
		return err
	}
	mode := string(deref(p.Spec.VolumeMode))
	if mode == "" {
		mode = string(corev1.PersistentVolumeFilesystem)
	}
	sc := deref(p.Spec.StorageClassName)
	o.fields("Claim",
		classField("Phase", string(p.Status.Phase), pvcPhaseClass(p.Status.Phase)),
		field("Requested", quantity(p.Spec.Resources.Requests, corev1.ResourceStorage)),
		field("Capacity", quantity(p.Status.Capacity, corev1.ResourceStorage)),
		field("Access modes", join(p.Spec.AccessModes, ", ")),
		field("Volume mode", mode),
		linkField("Storage class", sc, o.linkGroup("storage.k8s.io", "StorageClass", "", sc)),
		linkField("Volume", p.Spec.VolumeName, o.linkGroup("", "PersistentVolume", "", p.Spec.VolumeName)),
	)
	o.usedBy()
	return nil
}

func pvPhaseClass(p corev1.PersistentVolumePhase) api.StatusClass {
	switch p {
	case corev1.VolumeBound, corev1.VolumeAvailable:
		return api.StatusOK
	case corev1.VolumeReleased:
		return api.StatusWarn
	case corev1.VolumeFailed:
		return api.StatusError
	}
	return api.StatusPending
}

func pvOverview(o *overview, raw []byte) error {
	pv, err := decode[corev1.PersistentVolume](raw)
	if err != nil {
		return err
	}
	mode := string(deref(pv.Spec.VolumeMode))
	if mode == "" {
		mode = string(corev1.PersistentVolumeFilesystem)
	}
	claim, claimText := (*api.ObjectRef)(nil), ""
	if c := pv.Spec.ClaimRef; c != nil {
		claimText = c.Namespace + "/" + c.Name
		claim = o.linkGroup("", "PersistentVolumeClaim", c.Namespace, c.Name)
	}
	sc := pv.Spec.StorageClassName
	o.fields("Volume",
		classField("Phase", string(pv.Status.Phase), pvPhaseClass(pv.Status.Phase)),
		field("Reason", pv.Status.Reason),
		field("Message", pv.Status.Message),
		field("Capacity", quantity(pv.Spec.Capacity, corev1.ResourceStorage)),
		field("Access modes", join(pv.Spec.AccessModes, ", ")),
		field("Reclaim policy", string(pv.Spec.PersistentVolumeReclaimPolicy)),
		field("Volume mode", mode),
		linkField("Storage class", sc, o.linkGroup("storage.k8s.io", "StorageClass", "", sc)),
		linkField("Claim", claimText, claim),
		field("Mount options", strings.Join(pv.Spec.MountOptions, ", ")),
	)
	o.volumeSource(pv.Spec.PersistentVolumeSource)
	if na := pv.Spec.NodeAffinity; na != nil && na.Required != nil {
		var fs []api.OverviewField
		for i, term := range na.Required.NodeSelectorTerms {
			fs = append(fs, field(fmt.Sprintf("Term %d", i+1), nodeSelectorTermText(term)))
		}
		o.fields("Node affinity", fs...)
	}
	return nil
}

// volumeSource describes the one set field of a PersistentVolumeSource: its
// name as the type, then its scalar fields. A CSI volume's attributes become chips.
func (o *overview) volumeSource(src corev1.PersistentVolumeSource) {
	b, err := json.Marshal(src)
	if err != nil {
		return
	}
	var m map[string]map[string]any
	if json.Unmarshal(b, &m) != nil || len(m) != 1 {
		return
	}
	for typ, v := range m {
		fs := []api.OverviewField{field("Type", typ)}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			switch x := v[k].(type) {
			case string:
				fs = append(fs, field(k, x))
			case bool:
				fs = append(fs, field(k, strconv.FormatBool(x)))
			case float64:
				fs = append(fs, field(k, strconv.FormatFloat(x, 'f', -1, 64)))
			}
		}
		o.fields("Volume source", fs...)
		if src.CSI != nil {
			o.labels("Volume attributes", mapChips(src.CSI.VolumeAttributes), false)
		}
	}
}

func nodeSelectorTermText(t corev1.NodeSelectorTerm) string {
	var parts []string
	for _, e := range t.MatchExpressions {
		parts = append(parts, requirementText(e.Key, string(e.Operator), e.Values))
	}
	for _, e := range t.MatchFields {
		parts = append(parts, requirementText(e.Key, string(e.Operator), e.Values))
	}
	return strings.Join(parts, ", ")
}

func storageClassOverview(o *overview, raw []byte) error {
	sc, err := decode[storagev1.StorageClass](raw)
	if err != nil {
		return err
	}
	reclaim := string(deref(sc.ReclaimPolicy))
	if reclaim == "" {
		reclaim = string(corev1.PersistentVolumeReclaimDelete)
	}
	binding := string(deref(sc.VolumeBindingMode))
	if binding == "" {
		binding = string(storagev1.VolumeBindingImmediate)
	}
	isDefault := sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" || sc.Annotations["storageclass.beta.kubernetes.io/is-default-class"] == "true"
	o.fields("Storage class",
		field("Provisioner", sc.Provisioner),
		field("Reclaim policy", reclaim),
		field("Binding mode", binding),
		field("Volume expansion", yesNo(deref(sc.AllowVolumeExpansion))),
		field("Default", yesNo(isDefault)),
		field("Mount options", strings.Join(sc.MountOptions, ", ")),
	)
	o.labels("Parameters", mapChips(sc.Parameters), false)
	return nil
}

// ---- networking ----

func serviceOverview(o *overview, raw []byte) error {
	s, err := decode[corev1.Service](raw)
	if err != nil {
		return err
	}
	clusterIPs := strings.Join(s.Spec.ClusterIPs, ", ")
	if clusterIPs == "" {
		clusterIPs = s.Spec.ClusterIP
	}
	o.fields("Service",
		field("Type", string(s.Spec.Type)),
		field("Cluster IPs", clusterIPs),
		field("External IPs", strings.Join(s.Spec.ExternalIPs, ", ")),
		field("Load balancer", lbIngressText(s.Status.LoadBalancer.Ingress)),
		field("External name", s.Spec.ExternalName),
		field("Session affinity", string(s.Spec.SessionAffinity)),
		field("External traffic policy", string(s.Spec.ExternalTrafficPolicy)),
		field("Internal traffic policy", string(deref(s.Spec.InternalTrafficPolicy))),
	)
	var rows [][]api.OverviewCell
	for _, p := range s.Spec.Ports {
		node := ""
		if p.NodePort != 0 {
			node = strconv.Itoa(int(p.NodePort))
		}
		target := p.TargetPort.String()
		if p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal == 0 {
			target = strconv.Itoa(int(p.Port))
		}
		rows = append(rows, []api.OverviewCell{ocell(p.Name), ocell(strconv.Itoa(int(p.Port))), ocell(target), ocell(node), ocell(string(p.Protocol))})
	}
	o.table("Ports", []string{"Name", "Port", "Target Port", "Node Port", "Protocol"}, rows)
	o.labels("Selector", mapChips(s.Spec.Selector), false)
	if gvr, ok := o.served("discovery.k8s.io", "endpointslices"); ok {
		o.related("Endpoint slices", api.ViewSpec{GVR: gvr, Namespaces: []string{s.Namespace}, LabelSelector: discoveryv1.LabelServiceName + "=" + s.Name},
			"Name", "AddressType", "Ports", "Endpoints", "Age")
	}
	if sel := workloadSelector(gvrServices, mustJSON(s.Spec)); sel != "" {
		o.relatedPods("Pods", s.Namespace, sel, "")
	}
	return nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func lbIngressText(ing []corev1.LoadBalancerIngress) string {
	var out []string
	for _, i := range ing {
		if i.IP != "" {
			out = append(out, i.IP)
		}
		if i.Hostname != "" {
			out = append(out, i.Hostname)
		}
	}
	return strings.Join(out, ", ")
}

func (o *overview) targetLink(t *corev1.ObjectReference, ns string) api.OverviewCell {
	if t == nil {
		return ocell("")
	}
	if t.Namespace != "" {
		ns = t.Namespace
	}
	return linkCell(t.Kind+"/"+t.Name, o.link(t.APIVersion, t.Kind, ns, t.Name))
}

func (o *overview) nodeCell(name string) api.OverviewCell {
	return linkCell(name, o.linkGroup("", "Node", "", name))
}

func endpointsOverview(o *overview, raw []byte) error {
	//nolint:staticcheck // Endpoints is deprecated in favour of EndpointSlice but still served.
	ep, err := decode[corev1.Endpoints](raw)
	if err != nil {
		return err
	}
	var rows, ports [][]api.OverviewCell
	seen := map[string]bool{}
	for _, ss := range ep.Subsets {
		add := func(a corev1.EndpointAddress, ready bool) {
			rows = append(rows, []api.OverviewCell{
				ocell(a.IP), classCell(yesNo(ready), boolClass(ready)), ocell(a.Hostname),
				o.targetLink(a.TargetRef, ep.Namespace), o.nodeCell(deref(a.NodeName)),
			})
		}
		for _, a := range ss.Addresses {
			add(a, true)
		}
		for _, a := range ss.NotReadyAddresses {
			add(a, false)
		}
		for _, p := range ss.Ports {
			key := fmt.Sprintf("%s/%d/%s", p.Name, p.Port, p.Protocol)
			if !seen[key] {
				seen[key] = true
				ports = append(ports, []api.OverviewCell{ocell(p.Name), ocell(strconv.Itoa(int(p.Port))), ocell(string(p.Protocol))})
			}
		}
	}
	o.table("Addresses", []string{"Address", "Ready", "Hostname", "Target", "Node"}, rows)
	o.table("Ports", []string{"Name", "Port", "Protocol"}, ports)
	return nil
}

func endpointSliceOverview(o *overview, raw []byte) error {
	es, err := decode[discoveryv1.EndpointSlice](raw)
	if err != nil {
		return err
	}
	svc := es.Labels[discoveryv1.LabelServiceName]
	o.fields("Endpoint slice",
		linkField("Service", svc, o.linkGroup("", "Service", es.Namespace, svc)),
		field("Address type", string(es.AddressType)),
		field("Managed by", es.Labels[discoveryv1.LabelManagedBy]),
	)
	var rows [][]api.OverviewCell
	for _, e := range es.Endpoints {
		// The API defines a nil ready condition as ready, a nil serving
		// condition as equal to ready, and a nil terminating condition as false.
		ready := e.Conditions.Ready == nil || *e.Conditions.Ready
		serving := ready
		if e.Conditions.Serving != nil {
			serving = *e.Conditions.Serving
		}
		terminating := deref(e.Conditions.Terminating)
		termClass := api.StatusNeutral
		if terminating {
			termClass = api.StatusWarn
		}
		rows = append(rows, []api.OverviewCell{
			ocell(strings.Join(e.Addresses, ", ")),
			classCell(yesNo(ready), boolClass(ready)),
			classCell(yesNo(serving), boolClass(serving)),
			classCell(yesNo(terminating), termClass),
			o.targetLink(e.TargetRef, es.Namespace),
			o.nodeCell(deref(e.NodeName)),
			ocell(deref(e.Zone)),
		})
	}
	o.table("Endpoints", []string{"Addresses", "Ready", "Serving", "Terminating", "Target", "Node", "Zone"}, rows)
	var ports [][]api.OverviewCell
	for _, p := range es.Ports {
		port := ""
		if p.Port != nil {
			port = strconv.Itoa(int(*p.Port))
		}
		ports = append(ports, []api.OverviewCell{ocell(deref(p.Name)), ocell(port), ocell(string(deref(p.Protocol))), ocell(deref(p.AppProtocol))})
	}
	o.table("Ports", []string{"Name", "Port", "Protocol", "App Protocol"}, ports)
	return nil
}

// ingressBackend renders an Ingress backend as text and a link to its Service or resource.
func (o *overview) ingressBackend(ns string, b *networkingv1.IngressBackend) api.OverviewCell {
	switch {
	case b == nil:
		return ocell("")
	case b.Service != nil:
		port := b.Service.Port.Name
		if port == "" {
			port = strconv.Itoa(int(b.Service.Port.Number))
		}
		return linkCell(b.Service.Name+":"+port, o.linkGroup("", "Service", ns, b.Service.Name))
	case b.Resource != nil:
		return linkCell(b.Resource.Kind+"/"+b.Resource.Name, o.linkGroup(deref(b.Resource.APIGroup), b.Resource.Kind, ns, b.Resource.Name))
	}
	return ocell("")
}

func ingressOverview(o *overview, raw []byte) error {
	ing, err := decode[networkingv1.Ingress](raw)
	if err != nil {
		return err
	}
	class := deref(ing.Spec.IngressClassName)
	if class == "" {
		class = ing.Annotations["kubernetes.io/ingress.class"]
	}
	def := o.ingressBackend(ing.Namespace, ing.Spec.DefaultBackend)
	var lb []string
	for _, i := range ing.Status.LoadBalancer.Ingress {
		if i.IP != "" {
			lb = append(lb, i.IP)
		}
		if i.Hostname != "" {
			lb = append(lb, i.Hostname)
		}
	}
	o.fields("Ingress",
		linkField("Class", class, o.linkGroup("networking.k8s.io", "IngressClass", "", class)),
		linkField("Default backend", def.Text, def.Link),
		field("Load balancer", strings.Join(lb, ", ")),
	)
	var rows [][]api.OverviewCell
	for _, r := range ing.Spec.Rules {
		host := r.Host
		if host == "" {
			host = "*"
		}
		if r.HTTP == nil {
			rows = append(rows, []api.OverviewCell{ocell(host), ocell(""), ocell(""), ocell("")})
			continue
		}
		for _, p := range r.HTTP.Paths {
			rows = append(rows, []api.OverviewCell{ocell(host), ocell(p.Path), ocell(string(deref(p.PathType))), o.ingressBackend(ing.Namespace, &p.Backend)})
		}
	}
	o.table("Rules", []string{"Host", "Path", "Path Type", "Backend"}, rows)
	var tls [][]api.OverviewCell
	for _, t := range ing.Spec.TLS {
		tls = append(tls, []api.OverviewCell{ocell(strings.Join(t.Hosts, ", ")), linkCell(t.SecretName, o.linkGroup("", "Secret", ing.Namespace, t.SecretName))})
	}
	o.table("TLS", []string{"Hosts", "Secret"}, tls)
	return nil
}

func peerSelectorText(s *metav1.LabelSelector) string {
	sel, ok := selectorString(s)
	if !ok {
		return "invalid selector"
	}
	if sel == "" {
		return "all"
	}
	return sel
}

func peerText(p networkingv1.NetworkPolicyPeer) string {
	var parts []string
	if p.NamespaceSelector != nil {
		parts = append(parts, "namespaces: "+peerSelectorText(p.NamespaceSelector))
	}
	if p.PodSelector != nil {
		parts = append(parts, "pods: "+peerSelectorText(p.PodSelector))
	}
	if b := p.IPBlock; b != nil {
		s := "ipBlock: " + b.CIDR
		if len(b.Except) > 0 {
			s += " except " + strings.Join(b.Except, ", ")
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func policyPortsText(ports []networkingv1.NetworkPolicyPort) string {
	if len(ports) == 0 {
		return "all"
	}
	var out []string
	for _, p := range ports {
		proto := string(corev1.ProtocolTCP)
		if p.Protocol != nil {
			proto = string(*p.Protocol)
		}
		switch {
		case p.Port == nil:
			out = append(out, proto)
		case p.EndPort != nil:
			out = append(out, fmt.Sprintf("%s/%s-%d", proto, p.Port.String(), *p.EndPort))
		default:
			out = append(out, proto+"/"+p.Port.String())
		}
	}
	return strings.Join(out, ", ")
}

func policyRuleRows(peersOf func(i int) []networkingv1.NetworkPolicyPeer, portsOf func(i int) []networkingv1.NetworkPolicyPort, n int) [][]api.OverviewCell {
	var rows [][]api.OverviewCell
	for i := range n {
		ports := policyPortsText(portsOf(i))
		peers := peersOf(i)
		if len(peers) == 0 {
			rows = append(rows, []api.OverviewCell{ocell(strconv.Itoa(i + 1)), ocell("any"), ocell(ports)})
		}
		for _, p := range peers {
			rows = append(rows, []api.OverviewCell{ocell(strconv.Itoa(i + 1)), ocell(peerText(p)), ocell(ports)})
		}
	}
	return rows
}

func networkPolicyOverview(o *overview, raw []byte) error {
	np, err := decode[networkingv1.NetworkPolicy](raw)
	if err != nil {
		return err
	}
	sel, _ := selectorString(&np.Spec.PodSelector)
	types := np.Spec.PolicyTypes
	if len(types) == 0 {
		// The API server defaults policyTypes, but objects from older servers may lack it.
		types = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
		if len(np.Spec.Egress) > 0 {
			types = append(types, networkingv1.PolicyTypeEgress)
		}
	}
	podsText := ""
	if sel == "" {
		podsText = "all pods in the namespace"
	}
	fs := []api.OverviewField{field("Pod selector", podsText), field("Policy types", join(types, ", "))}
	if slices.Contains(types, networkingv1.PolicyTypeIngress) && len(np.Spec.Ingress) == 0 {
		fs = append(fs, classField("Ingress", "all traffic denied", api.StatusWarn))
	}
	if slices.Contains(types, networkingv1.PolicyTypeEgress) && len(np.Spec.Egress) == 0 {
		fs = append(fs, classField("Egress", "all traffic denied", api.StatusWarn))
	}
	o.fields("Network policy", fs...)
	o.labels("Pod selector", selectorChips(&np.Spec.PodSelector), false)
	o.table("Ingress rules", []string{"Rule", "From", "Ports"}, policyRuleRows(
		func(i int) []networkingv1.NetworkPolicyPeer { return np.Spec.Ingress[i].From },
		func(i int) []networkingv1.NetworkPolicyPort { return np.Spec.Ingress[i].Ports }, len(np.Spec.Ingress)))
	o.table("Egress rules", []string{"Rule", "To", "Ports"}, policyRuleRows(
		func(i int) []networkingv1.NetworkPolicyPeer { return np.Spec.Egress[i].To },
		func(i int) []networkingv1.NetworkPolicyPort { return np.Spec.Egress[i].Ports }, len(np.Spec.Egress)))
	o.relatedPods("Selected pods", np.Namespace, sel, "")
	return nil
}

// ---- cluster objects ----

func namespaceOverview(o *overview, raw []byte) error {
	ns, err := decode[corev1.Namespace](raw)
	if err != nil {
		return err
	}
	class := api.StatusOK
	if ns.Status.Phase != corev1.NamespaceActive {
		class = api.StatusWarn
	}
	o.fields("Namespace", classField("Phase", string(ns.Status.Phase), class))
	// Quota usage comes from a related view rather than from the quotas
	// themselves, so the detail makes no extra API calls. The server's Table
	// columns for ResourceQuotas show used against hard.
	if gvr, ok := o.served("", "resourcequotas"); ok {
		o.related("Resource quotas", api.ViewSpec{GVR: gvr, Namespaces: []string{ns.Name}}, "Name", "Request", "Limit", "Age")
	}
	if gvr, ok := o.served("", "limitranges"); ok {
		o.related("Limit ranges", api.ViewSpec{GVR: gvr, Namespaces: []string{ns.Name}}, "Name", "Age")
	}
	o.relatedPods("Pods", ns.Name, "", "")
	return nil
}

func nodeOverview(o *overview, raw []byte) error {
	n, err := decode[corev1.Node](raw)
	if err != nil {
		return err
	}
	var roles []string
	for _, k := range slices.Sorted(maps.Keys(n.Labels)) {
		if r, ok := strings.CutPrefix(k, "node-role.kubernetes.io/"); ok && r != "" {
			roles = append(roles, r)
		}
	}
	sched := classField("Schedulable", "Yes", api.StatusOK)
	if n.Spec.Unschedulable {
		sched = classField("Schedulable", "No (cordoned)", api.StatusWarn)
	}
	cidrs := strings.Join(n.Spec.PodCIDRs, ", ")
	if cidrs == "" {
		cidrs = n.Spec.PodCIDR
	}
	o.fields("Node", field("Roles", strings.Join(roles, ", ")), sched, field("Pod CIDRs", cidrs), field("Provider ID", n.Spec.ProviderID))
	var addrs []api.OverviewField
	for _, a := range n.Status.Addresses {
		addrs = append(addrs, field(string(a.Type), a.Address))
	}
	o.fields("Addresses", addrs...)
	info := n.Status.NodeInfo
	o.fields("System info",
		field("Kubelet", info.KubeletVersion),
		field("Kube-proxy", info.KubeProxyVersion), //nolint:staticcheck // still reported by many kubelets
		field("OS image", info.OSImage),
		field("Kernel", info.KernelVersion),
		field("Container runtime", info.ContainerRuntimeVersion),
		field("OS", info.OperatingSystem),
		field("Architecture", info.Architecture),
	)
	var res [][]api.OverviewCell
	for _, r := range resourceNames(n.Status.Capacity, n.Status.Allocatable) {
		res = append(res, []api.OverviewCell{ocell(string(r)), ocell(quantity(n.Status.Capacity, r)), ocell(quantity(n.Status.Allocatable, r))})
	}
	o.table("Capacity", []string{"Resource", "Capacity", "Allocatable"}, res)
	var taints [][]api.OverviewCell
	for _, t := range n.Spec.Taints {
		taints = append(taints, []api.OverviewCell{ocell(t.Key), ocell(t.Value), ocell(string(t.Effect))})
	}
	o.table("Taints", []string{"Key", "Value", "Effect"}, taints)
	o.related("Pods", api.ViewSpec{GVR: gvrPods, FieldSelector: "spec.nodeName=" + n.Name}, podColumnsAllNS...)
	return nil
}

// ---- workloads ----

func (o *overview) replicasField(label string, ready, desired int32) api.OverviewField {
	s, class := replicasStatus(ready, desired)
	return classField(label, s, class)
}

func statefulSetOverview(o *overview, raw []byte) error {
	s, err := decode[appsv1.StatefulSet](raw)
	if err != nil {
		return err
	}
	desired := int32(1)
	if s.Spec.Replicas != nil {
		desired = *s.Spec.Replicas
	}
	strategy := string(s.Spec.UpdateStrategy.Type)
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil {
		if ru.Partition != nil && *ru.Partition > 0 {
			strategy += fmt.Sprintf(", partition %d", *ru.Partition)
		}
		if ru.MaxUnavailable != nil {
			strategy += ", max unavailable " + ru.MaxUnavailable.String()
		}
	}
	o.fields("Stateful set",
		o.replicasField("Ready", s.Status.ReadyReplicas, desired),
		intField("Current", s.Status.CurrentReplicas),
		intField("Updated", s.Status.UpdatedReplicas),
		intField("Available", s.Status.AvailableReplicas),
		linkField("Service", s.Spec.ServiceName, o.linkGroup("", "Service", s.Namespace, s.Spec.ServiceName)),
		field("Update strategy", strategy),
		field("Pod management", string(s.Spec.PodManagementPolicy)),
	)
	sel, _ := selectorString(s.Spec.Selector)
	o.relatedPods("Pods", s.Namespace, sel, string(s.UID))
	return nil
}

func daemonSetOverview(o *overview, raw []byte) error {
	d, err := decode[appsv1.DaemonSet](raw)
	if err != nil {
		return err
	}
	strategy := string(d.Spec.UpdateStrategy.Type)
	if ru := d.Spec.UpdateStrategy.RollingUpdate; ru != nil {
		if ru.MaxUnavailable != nil {
			strategy += ", max unavailable " + ru.MaxUnavailable.String()
		}
		if ru.MaxSurge != nil && ru.MaxSurge.String() != "0" {
			strategy += ", max surge " + ru.MaxSurge.String()
		}
	}
	mis := classField("Misscheduled", strconv.Itoa(int(d.Status.NumberMisscheduled)), api.StatusOK)
	if d.Status.NumberMisscheduled > 0 {
		mis.Class = api.StatusWarn
	}
	o.fields("Daemon set",
		intField("Desired", d.Status.DesiredNumberScheduled),
		intField("Current", d.Status.CurrentNumberScheduled),
		o.replicasField("Ready", d.Status.NumberReady, d.Status.DesiredNumberScheduled),
		intField("Up-to-date", d.Status.UpdatedNumberScheduled),
		intField("Available", d.Status.NumberAvailable),
		mis,
		field("Update strategy", strategy),
	)
	o.labels("Node selector", mapChips(d.Spec.Template.Spec.NodeSelector), false)
	sel, _ := selectorString(d.Spec.Selector)
	o.relatedPods("Pods", d.Namespace, sel, string(d.UID))
	return nil
}

func replicaSetOverview(o *overview, raw []byte) error {
	r, err := decode[appsv1.ReplicaSet](raw)
	if err != nil {
		return err
	}
	desired := int32(1)
	if r.Spec.Replicas != nil {
		desired = *r.Spec.Replicas
	}
	o.fields("Replica set",
		o.replicasField("Ready", r.Status.ReadyReplicas, desired),
		intField("Current", r.Status.Replicas),
		intField("Available", r.Status.AvailableReplicas),
		field("Revision", r.Annotations["deployment.kubernetes.io/revision"]),
	)
	sel, _ := selectorString(r.Spec.Selector)
	o.relatedPods("Pods", r.Namespace, sel, string(r.UID))
	return nil
}

func hpaOverview(o *overview, raw []byte) error {
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return err
	}
	if head.APIVersion == "autoscaling/v1" {
		return hpaV1Overview(o, raw)
	}
	h, err := decode[autoscalingv2.HorizontalPodAutoscaler](raw)
	if err != nil {
		return err
	}
	t := h.Spec.ScaleTargetRef
	o.hpaFields(t.APIVersion, t.Kind, t.Name, h.Namespace, h.Spec.MinReplicas, h.Spec.MaxReplicas, h.Status.CurrentReplicas, h.Status.DesiredReplicas, h.Status.LastScaleTime)
	var rows [][]api.OverviewCell
	for i, m := range h.Spec.Metrics {
		var cur *autoscalingv2.MetricStatus
		for j := range h.Status.CurrentMetrics {
			if sameMetric(m, h.Status.CurrentMetrics[j]) {
				cur = &h.Status.CurrentMetrics[j]
				break
			}
		}
		if cur == nil && i < len(h.Status.CurrentMetrics) && h.Status.CurrentMetrics[i].Type == m.Type && m.Type != autoscalingv2.ResourceMetricSourceType {
			cur = &h.Status.CurrentMetrics[i]
		}
		name, target := metricSpecText(m)
		current := "unknown"
		if cur != nil {
			current = metricValueText(metricStatusValue(*cur))
		}
		rows = append(rows, []api.OverviewCell{ocell(name), ocell(current), ocell(target)})
	}
	o.table("Metrics", []string{"Metric", "Current", "Target"}, rows)
	return nil
}

func hpaV1Overview(o *overview, raw []byte) error {
	h, err := decode[autoscalingv1.HorizontalPodAutoscaler](raw)
	if err != nil {
		return err
	}
	t := h.Spec.ScaleTargetRef
	o.hpaFields(t.APIVersion, t.Kind, t.Name, h.Namespace, h.Spec.MinReplicas, h.Spec.MaxReplicas, h.Status.CurrentReplicas, h.Status.DesiredReplicas, h.Status.LastScaleTime)
	if h.Spec.TargetCPUUtilizationPercentage != nil {
		current := "unknown"
		if h.Status.CurrentCPUUtilizationPercentage != nil {
			current = fmt.Sprintf("%d%%", *h.Status.CurrentCPUUtilizationPercentage)
		}
		o.table("Metrics", []string{"Metric", "Current", "Target"}, [][]api.OverviewCell{{ocell("resource cpu"), ocell(current), ocell(fmt.Sprintf("%d%% (utilization)", *h.Spec.TargetCPUUtilizationPercentage))}})
	}
	return nil
}

func (o *overview) hpaFields(apiVersion, kind, name, ns string, minReplicas *int32, maxReplicas, current, desired int32, last *metav1.Time) {
	minR := int32(1)
	if minReplicas != nil {
		minR = *minReplicas
	}
	desiredField := intField("Desired replicas", desired)
	if desired >= maxReplicas && maxReplicas > 0 {
		desiredField.Class = api.StatusWarn
	}
	o.fields("Autoscaler",
		linkField("Target", kind+"/"+name, o.link(apiVersion, kind, ns, name)),
		intField("Min replicas", minR),
		intField("Max replicas", maxReplicas),
		intField("Current replicas", current),
		desiredField,
		timeField("Last scale", last),
	)
}

func sameMetric(s autoscalingv2.MetricSpec, st autoscalingv2.MetricStatus) bool {
	if s.Type != st.Type {
		return false
	}
	switch s.Type {
	case autoscalingv2.ResourceMetricSourceType:
		return s.Resource != nil && st.Resource != nil && s.Resource.Name == st.Resource.Name
	case autoscalingv2.ContainerResourceMetricSourceType:
		return s.ContainerResource != nil && st.ContainerResource != nil && s.ContainerResource.Name == st.ContainerResource.Name && s.ContainerResource.Container == st.ContainerResource.Container
	case autoscalingv2.PodsMetricSourceType:
		return s.Pods != nil && st.Pods != nil && s.Pods.Metric.Name == st.Pods.Metric.Name
	case autoscalingv2.ObjectMetricSourceType:
		return s.Object != nil && st.Object != nil && s.Object.Metric.Name == st.Object.Metric.Name && s.Object.DescribedObject.Name == st.Object.DescribedObject.Name
	case autoscalingv2.ExternalMetricSourceType:
		return s.External != nil && st.External != nil && s.External.Metric.Name == st.External.Metric.Name
	}
	return false
}

func metricSpecText(m autoscalingv2.MetricSpec) (name, target string) {
	var t autoscalingv2.MetricTarget
	switch {
	case m.Resource != nil:
		name, t = "resource "+string(m.Resource.Name), m.Resource.Target
	case m.ContainerResource != nil:
		name, t = fmt.Sprintf("resource %s of container %s", m.ContainerResource.Name, m.ContainerResource.Container), m.ContainerResource.Target
	case m.Pods != nil:
		name, t = "pods "+m.Pods.Metric.Name, m.Pods.Target
	case m.Object != nil:
		name, t = fmt.Sprintf("object %s on %s/%s", m.Object.Metric.Name, m.Object.DescribedObject.Kind, m.Object.DescribedObject.Name), m.Object.Target
	case m.External != nil:
		name, t = "external "+m.External.Metric.Name, m.External.Target
	default:
		return string(m.Type), ""
	}
	v := metricValueText(autoscalingv2.MetricValueStatus{Value: t.Value, AverageValue: t.AverageValue, AverageUtilization: t.AverageUtilization})
	switch t.Type {
	case autoscalingv2.UtilizationMetricType:
		v += " (utilization)"
	case autoscalingv2.AverageValueMetricType:
		v += " (average)"
	}
	return name, v
}

func metricStatusValue(s autoscalingv2.MetricStatus) autoscalingv2.MetricValueStatus {
	switch {
	case s.Resource != nil:
		return s.Resource.Current
	case s.ContainerResource != nil:
		return s.ContainerResource.Current
	case s.Pods != nil:
		return s.Pods.Current
	case s.Object != nil:
		return s.Object.Current
	case s.External != nil:
		return s.External.Current
	}
	return autoscalingv2.MetricValueStatus{}
}

func metricValueText(v autoscalingv2.MetricValueStatus) string {
	switch {
	case v.AverageUtilization != nil:
		return fmt.Sprintf("%d%%", *v.AverageUtilization)
	case v.AverageValue != nil:
		return v.AverageValue.String()
	case v.Value != nil:
		return v.Value.String()
	}
	return "unknown"
}

func pdbOverview(o *overview, raw []byte) error {
	p, err := decode[policyv1.PodDisruptionBudget](raw)
	if err != nil {
		return err
	}
	var fs []api.OverviewField
	if p.Spec.MinAvailable != nil {
		fs = append(fs, field("Min available", p.Spec.MinAvailable.String()))
	}
	if p.Spec.MaxUnavailable != nil {
		fs = append(fs, field("Max unavailable", p.Spec.MaxUnavailable.String()))
	}
	healthy := classField("Current healthy", strconv.Itoa(int(p.Status.CurrentHealthy)), api.StatusOK)
	if p.Status.CurrentHealthy < p.Status.DesiredHealthy {
		healthy.Class = api.StatusWarn
	}
	allowed := classField("Disruptions allowed", strconv.Itoa(int(p.Status.DisruptionsAllowed)), api.StatusOK)
	if p.Status.DisruptionsAllowed == 0 {
		allowed.Class = api.StatusWarn
	}
	fs = append(fs, healthy, intField("Desired healthy", p.Status.DesiredHealthy), allowed, intField("Expected pods", p.Status.ExpectedPods))
	if p.Spec.UnhealthyPodEvictionPolicy != nil {
		fs = append(fs, field("Unhealthy pod eviction", string(*p.Spec.UnhealthyPodEvictionPolicy)))
	}
	o.fields("Disruption budget", fs...)
	o.labels("Selector", selectorChips(p.Spec.Selector), false)
	if sel, ok := selectorString(p.Spec.Selector); ok {
		o.relatedPods("Pods", p.Namespace, sel, "")
	}
	return nil
}

// usageClass colours used against hard: error at or above the limit, warn from 80%.
func usageClass(used, hard resource.Quantity) api.StatusClass {
	h := hard.AsApproximateFloat64()
	u := used.AsApproximateFloat64()
	switch {
	case h == 0 && u == 0:
		return api.StatusNeutral
	case u >= h:
		return api.StatusError
	case u >= 0.8*h:
		return api.StatusWarn
	}
	return api.StatusOK
}

func resourceQuotaOverview(o *overview, raw []byte) error {
	q, err := decode[corev1.ResourceQuota](raw)
	if err != nil {
		return err
	}
	var rows [][]api.OverviewCell
	for _, r := range resourceNames(q.Spec.Hard, q.Status.Hard) {
		hard, ok := q.Status.Hard[r]
		if !ok {
			hard = q.Spec.Hard[r]
		}
		used, ok := q.Status.Used[r]
		usedCell := ocell("")
		if ok {
			usedCell = classCell(used.String(), usageClass(used, hard))
		}
		rows = append(rows, []api.OverviewCell{ocell(string(r)), usedCell, ocell(hard.String())})
	}
	o.table("Usage", []string{"Resource", "Used", "Hard"}, rows)
	o.fields("Quota", field("Scopes", join(q.Spec.Scopes, ", ")))
	return nil
}

func limitRangeOverview(o *overview, raw []byte) error {
	lr, err := decode[corev1.LimitRange](raw)
	if err != nil {
		return err
	}
	var rows [][]api.OverviewCell
	for _, l := range lr.Spec.Limits {
		for _, r := range resourceNames(l.Min, l.Max, l.Default, l.DefaultRequest, l.MaxLimitRequestRatio) {
			rows = append(rows, []api.OverviewCell{
				ocell(string(l.Type)), ocell(string(r)), ocell(quantity(l.Min, r)), ocell(quantity(l.Max, r)),
				ocell(quantity(l.DefaultRequest, r)), ocell(quantity(l.Default, r)), ocell(quantity(l.MaxLimitRequestRatio, r)),
			})
		}
	}
	o.table("Limits", []string{"Type", "Resource", "Min", "Max", "Default Request", "Default Limit", "Max Limit/Request Ratio"}, rows)
	return nil
}

// ---- access control ----

func serviceAccountOverview(o *overview, raw []byte) error {
	sa, err := decode[corev1.ServiceAccount](raw)
	if err != nil {
		return err
	}
	automount := "default (Yes)"
	if sa.AutomountServiceAccountToken != nil {
		automount = yesNo(*sa.AutomountServiceAccountToken)
	}
	o.fields("Service account", field("Automount token", automount))
	var rows [][]api.OverviewCell
	for _, s := range sa.Secrets {
		ns := s.Namespace
		if ns == "" {
			ns = sa.Namespace
		}
		rows = append(rows, []api.OverviewCell{ocell("Secret"), linkCell(s.Name, o.linkGroup("", "Secret", ns, s.Name))})
	}
	for _, s := range sa.ImagePullSecrets {
		rows = append(rows, []api.OverviewCell{ocell("Image pull secret"), linkCell(s.Name, o.linkGroup("", "Secret", sa.Namespace, s.Name))})
	}
	o.table("Secrets", []string{"Use", "Secret"}, rows)
	o.usedBy()
	return nil
}

func roleOverview(o *overview, raw []byte) error {
	r, err := decode[rbacv1.ClusterRole](raw)
	if err != nil {
		return err
	}
	cluster := o.ref.GVR.Resource == "clusterroles"
	groups := func(gs []string) string {
		out := make([]string, len(gs))
		for i, g := range gs {
			if g == "" {
				g = `""`
			}
			out[i] = g
		}
		return strings.Join(out, ", ")
	}
	var rows [][]api.OverviewCell
	for _, rule := range r.Rules {
		row := []api.OverviewCell{ocell(groups(rule.APIGroups)), ocell(strings.Join(rule.Resources, ", ")), ocell(strings.Join(rule.ResourceNames, ", "))}
		if cluster {
			row = append(row, ocell(strings.Join(rule.NonResourceURLs, ", ")))
		}
		rows = append(rows, append(row, ocell(strings.Join(rule.Verbs, ", "))))
	}
	cols := []string{"API Groups", "Resources", "Resource Names", "Verbs"}
	if cluster {
		cols = []string{"API Groups", "Resources", "Resource Names", "Non-resource URLs", "Verbs"}
	}
	o.table("Rules", cols, rows)
	if ar := r.AggregationRule; ar != nil {
		var sel [][]api.OverviewCell
		for _, s := range ar.ClusterRoleSelectors {
			text, _ := selectorString(&s)
			sel = append(sel, []api.OverviewCell{ocell(text)})
		}
		o.table("Aggregation rule", []string{"Cluster role selector"}, sel)
	}
	return nil
}

func roleBindingOverview(o *overview, raw []byte) error {
	b, err := decode[rbacv1.RoleBinding](raw)
	if err != nil {
		return err
	}
	ns := b.Namespace
	o.fields("Binding", linkField("Role", b.RoleRef.Kind+"/"+b.RoleRef.Name, o.linkGroup(b.RoleRef.APIGroup, b.RoleRef.Kind, ns, b.RoleRef.Name)))
	var rows [][]api.OverviewCell
	for _, s := range b.Subjects {
		name := ocell(s.Name)
		if s.Kind == rbacv1.ServiceAccountKind {
			sns := s.Namespace
			if sns == "" {
				sns = ns
			}
			name.Link = o.linkGroup("", "ServiceAccount", sns, s.Name)
		}
		rows = append(rows, []api.OverviewCell{ocell(s.Kind), name, ocell(s.Namespace)})
	}
	o.table("Subjects", []string{"Kind", "Name", "Namespace"}, rows)
	return nil
}

// ---- events ----

func eventTypeClass(t string) api.StatusClass {
	if t == corev1.EventTypeWarning {
		return api.StatusWarn
	}
	return api.StatusNeutral
}

func eventOverview(o *overview, raw []byte) error {
	e, err := decode[corev1.Event](raw)
	if err != nil {
		return err
	}
	io := e.InvolvedObject
	count := e.Count
	if e.Series != nil {
		count = e.Series.Count
	}
	first := e.FirstTimestamp
	if first.IsZero() {
		first = metav1.Time{Time: e.EventTime.Time}
	}
	last := e.LastTimestamp
	if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
		last = metav1.Time{Time: e.Series.LastObservedTime.Time}
	}
	if last.IsZero() {
		last = metav1.Time{Time: e.EventTime.Time}
	}
	source := strings.Trim(e.Source.Component+"/"+e.Source.Host, "/")
	if source == "" {
		source = strings.Trim(e.ReportingController+"/"+e.ReportingInstance, "/")
	}
	fs := []api.OverviewField{
		linkField("Object", io.Kind+"/"+io.Name, o.link(io.APIVersion, io.Kind, io.Namespace, io.Name)),
		classField("Type", e.Type, eventTypeClass(e.Type)),
		field("Reason", e.Reason),
		field("Message", e.Message),
		intField("Count", count),
		timeField("First seen", &first),
		timeField("Last seen", &last),
		field("Source", source),
		field("Action", e.Action),
	}
	if r := e.Related; r != nil {
		fs = append(fs, linkField("Related", r.Kind+"/"+r.Name, o.link(r.APIVersion, r.Kind, r.Namespace, r.Name)))
	}
	o.fields("Event", fs...)
	return nil
}

func eventsV1Overview(o *overview, raw []byte) error {
	e, err := decode[eventsv1.Event](raw)
	if err != nil {
		return err
	}
	r := e.Regarding
	count := e.DeprecatedCount
	last := e.DeprecatedLastTimestamp
	if e.Series != nil {
		count = e.Series.Count
		last = metav1.Time{Time: e.Series.LastObservedTime.Time}
	}
	if last.IsZero() {
		last = metav1.Time{Time: e.EventTime.Time}
	}
	first := e.DeprecatedFirstTimestamp
	if first.IsZero() {
		first = metav1.Time{Time: e.EventTime.Time}
	}
	fs := []api.OverviewField{
		linkField("Object", r.Kind+"/"+r.Name, o.link(r.APIVersion, r.Kind, r.Namespace, r.Name)),
		classField("Type", e.Type, eventTypeClass(e.Type)),
		field("Reason", e.Reason),
		field("Message", e.Note),
		intField("Count", count),
		timeField("First seen", &first),
		timeField("Last seen", &last),
		field("Source", strings.Trim(e.ReportingController+"/"+e.ReportingInstance, "/")),
		field("Action", e.Action),
	}
	if rel := e.Related; rel != nil {
		fs = append(fs, linkField("Related", rel.Kind+"/"+rel.Name, o.link(rel.APIVersion, rel.Kind, rel.Namespace, rel.Name)))
	}
	o.fields("Event", fs...)
	return nil
}
