package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

// rowCtx carries what row builders need besides the object.
type rowCtx struct {
	cl         *cluster
	context    string
	gvr        api.GVR
	namespaced bool
	// metrics adds the CPU and MEM cells to pod rows.
	metrics bool
}

func (rc *rowCtx) ref(ns, name string) api.ObjectRef {
	return api.ObjectRef{Context: rc.context, GVR: rc.gvr, Namespace: ns, Name: name}
}

func (rc *rowCtx) link(gvr api.GVR, ns, name, text string) api.Cell {
	return api.Cell{Kind: api.CellLink, Text: text, Link: &api.ObjectRef{Context: rc.context, GVR: gvr, Namespace: ns, Name: name}}
}

func textCell(s string) api.Cell { return api.Cell{Kind: api.CellText, Text: s} }

func numCell(n int64) api.Cell {
	return api.Cell{Kind: api.CellNumber, Number: n, Text: strconv.FormatInt(n, 10)}
}

func ageCell(t metav1.Time) api.Cell {
	if t.IsZero() {
		return api.Cell{Kind: api.CellAge}
	}
	tt := t.UTC()
	return api.Cell{Kind: api.CellAge, Time: &tt}
}

func statusCell(text string, class api.StatusClass) api.Cell {
	return api.Cell{Kind: api.CellStatus, Text: text, Class: class}
}

// curated is a hand-written column set for one resource kind.
type curated struct {
	// cols are the columns between Name/Namespace and Age.
	cols []api.Column
	kind curatedKind
}

// curatedKind decodes objects of one built-in kind, from JSON or protobuf,
// and builds the cells of a row from the typed object.
type curatedKind struct {
	decodeJSON func(raw []byte) (any, error)
	decodePB   func(raw []byte) (any, error)
	cells      func(rc *rowCtx, obj any) (meta *metav1.ObjectMeta, cells []api.Cell, err error)
}

// pbMessage is a type with generated protobuf decoding, as every built-in kind has.
type pbMessage interface{ Unmarshal(data []byte) error }

// typed wraps the cell builder of one kind with its decoders.
func typed[T any, PT interface {
	*T
	pbMessage
}](cells func(rc *rowCtx, obj *T) (*metav1.ObjectMeta, []api.Cell, error)) curatedKind {
	return curatedKind{
		decodeJSON: func(raw []byte) (any, error) {
			var v T
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			return &v, nil
		},
		decodePB: func(raw []byte) (any, error) {
			var v T
			if err := PT(&v).Unmarshal(raw); err != nil {
				return nil, err
			}
			return &v, nil
		},
		cells: func(rc *rowCtx, obj any) (*metav1.ObjectMeta, []api.Cell, error) { return cells(rc, obj.(*T)) },
	}
}

func (c *curated) columnsFor(namespaced bool) []api.Column {
	out := []api.Column{{Name: "Name", Kind: api.CellText, Width: 40}}
	if namespaced {
		out = append(out, api.Column{Name: "Namespace", Kind: api.CellLink, Width: 20})
	}
	out = append(out, c.cols...)
	return append(out, api.Column{Name: "Age", Kind: api.CellAge, Width: 8})
}

// build decodes one object, from protobuf when pb is set and from JSON
// otherwise, and returns its row and resourceVersion.
func (c *curated) build(rc *rowCtx, raw []byte, pb bool) (*api.Row, string, error) {
	dec := c.kind.decodeJSON
	if pb {
		dec = c.kind.decodePB
	}
	obj, err := dec(raw)
	if err != nil {
		return nil, "", err
	}
	meta, cells, err := c.kind.cells(rc, obj)
	if err != nil {
		return nil, "", err
	}
	return finishRow(rc, meta, cells), meta.ResourceVersion, nil
}

func finishRow(rc *rowCtx, meta *metav1.ObjectMeta, cells []api.Cell) *api.Row {
	out := make([]api.Cell, 0, len(cells)+3)
	out = append(out, textCell(meta.Name))
	if rc.namespaced {
		out = append(out, rc.link(api.GVR{Version: "v1", Resource: "namespaces"}, "", meta.Namespace, meta.Namespace))
	}
	out = append(out, cells...)
	out = append(out, ageCell(meta.CreationTimestamp))
	key := string(meta.UID)
	if key == "" {
		key = meta.Namespace + "/" + meta.Name
	}
	return &api.Row{Key: key, Ref: rc.ref(meta.Namespace, meta.Name), Cells: out, OwnerUIDs: ownerUIDs(meta)}
}

// ownerUIDs returns the UIDs of an object's owner references, or nil when it
// has none, so rows of unowned objects carry no extra allocation.
func ownerUIDs(meta *metav1.ObjectMeta) []string {
	if len(meta.OwnerReferences) == 0 {
		return nil
	}
	out := make([]string, len(meta.OwnerReferences))
	for i, o := range meta.OwnerReferences {
		out[i] = string(o.UID)
	}
	return out
}

var curatedKinds = map[api.GVR]*curated{
	{Version: "v1", Resource: "pods"}:                        podCurated,
	{Group: "apps", Version: "v1", Resource: "deployments"}:  deploymentCurated,
	{Group: "apps", Version: "v1", Resource: "statefulsets"}: statefulSetCurated,
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:   daemonSetCurated,
	{Group: "apps", Version: "v1", Resource: "replicasets"}:  replicaSetCurated,
	{Group: "batch", Version: "v1", Resource: "jobs"}:        jobCurated,
	{Group: "batch", Version: "v1", Resource: "cronjobs"}:    cronJobCurated,
	{Version: "v1", Resource: "nodes"}:                       nodeCurated,
	{Version: "v1", Resource: "services"}:                    serviceCurated,
	{Version: "v1", Resource: "namespaces"}:                  namespaceCurated,
	{Version: "v1", Resource: "events"}:                      eventCurated,
	{Version: "v1", Resource: "persistentvolumeclaims"}:      pvcCurated,
}

func curatedFor(gvr api.GVR) *curated { return curatedKinds[gvr] }

func decode[T any](raw []byte) (*T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// ownerCell renders the controller owner reference as a link.
func ownerCell(rc *rowCtx, meta *metav1.ObjectMeta) api.Cell {
	for _, o := range meta.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			gvr, ok := rc.cl.kindToGVR(o.APIVersion, o.Kind)
			if !ok {
				return textCell(o.Kind)
			}
			ns := meta.Namespace
			if gvr.Resource == "nodes" {
				ns = ""
			}
			return rc.link(gvr, ns, o.Name, o.Kind)
		}
	}
	return textCell("")
}

// ---- pods ----

var podCurated = &curated{
	cols: []api.Column{
		{Name: "Containers", Kind: api.CellContainers, Width: 10},
		{Name: "Restarts", Kind: api.CellNumber, Width: 8},
		{Name: "Controlled By", Kind: api.CellLink, Width: 14},
		{Name: "Node", Kind: api.CellLink, Width: 18},
		{Name: "QoS", Kind: api.CellText, Width: 10},
		{Name: "Status", Kind: api.CellStatus, Width: 16},
		{Name: "IP", Kind: api.CellText, Width: 15, Wide: true},
	},
	kind: typed(func(rc *rowCtx, p *corev1.Pod) (*metav1.ObjectMeta, []api.Cell, error) {
		var restarts int64
		states := make([]api.ContainerState, 0, len(p.Spec.Containers))
		for _, cs := range p.Status.InitContainerStatuses {
			restarts += int64(cs.RestartCount)
			if cs.State.Running != nil || cs.State.Waiting != nil || (cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0) {
				st, cl := containerState(cs)
				states = append(states, api.ContainerState{Name: cs.Name, State: st, Class: cl, Init: true})
			}
		}
		seen := map[string]bool{}
		for _, cs := range p.Status.ContainerStatuses {
			restarts += int64(cs.RestartCount)
			st, cl := containerState(cs)
			states = append(states, api.ContainerState{Name: cs.Name, State: st, Class: cl})
			seen[cs.Name] = true
		}
		for _, c := range p.Spec.Containers {
			if !seen[c.Name] {
				states = append(states, api.ContainerState{Name: c.Name, State: "waiting", Class: api.StatusPending})
			}
		}
		nodeCell := textCell("")
		if p.Spec.NodeName != "" {
			nodeCell = rc.link(api.GVR{Version: "v1", Resource: "nodes"}, "", p.Spec.NodeName, p.Spec.NodeName)
		}
		status, class := podStatus(p)
		cells := make([]api.Cell, 0, 9)
		cells = append(cells,
			api.Cell{Kind: api.CellContainers, Containers: states, Number: int64(len(states))},
			numCell(restarts),
		)
		if rc.metrics {
			cpu, mem := usageCells(rc.cl.podUsageFor(p.Namespace, p.Name))
			cells = append(cells, cpu, mem)
		}
		cells = append(cells,
			ownerCell(rc, &p.ObjectMeta),
			nodeCell,
			textCell(string(p.Status.QOSClass)),
			statusCell(status, class),
			textCell(p.Status.PodIP),
		)
		return &p.ObjectMeta, cells, nil
	}),
}

func containerState(cs corev1.ContainerStatus) (string, api.StatusClass) {
	switch {
	case cs.State.Running != nil:
		if cs.Ready {
			return "running", api.StatusOK
		}
		return "running, not ready", api.StatusWarn
	case cs.State.Waiting != nil:
		r := cs.State.Waiting.Reason
		switch r {
		case "CrashLoopBackOff", "ErrImagePull", "ImagePullBackOff", "CreateContainerConfigError", "InvalidImageName", "CreateContainerError", "RunContainerError":
			return "waiting: " + r, api.StatusError
		}
		return "waiting: " + r, api.StatusPending
	case cs.State.Terminated != nil:
		t := cs.State.Terminated
		if t.ExitCode == 0 {
			return "terminated: " + t.Reason, api.StatusDone
		}
		return fmt.Sprintf("terminated: %s (exit %d)", t.Reason, t.ExitCode), api.StatusError
	}
	return "unknown", api.StatusNeutral
}

// podStatus follows kubectl's STATUS column logic.
func podStatus(p *corev1.Pod) (string, api.StatusClass) {
	reason := string(p.Status.Phase)
	if p.Status.Reason != "" {
		reason = p.Status.Reason
	}
	initializing := false
	for i, cs := range p.Status.InitContainerStatuses {
		switch {
		case cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0:
			continue
		case cs.State.Terminated != nil:
			if cs.State.Terminated.Reason == "" {
				reason = fmt.Sprintf("Init:ExitCode:%d", cs.State.Terminated.ExitCode)
			} else {
				reason = "Init:" + cs.State.Terminated.Reason
			}
			initializing = true
		case cs.State.Waiting != nil && cs.State.Waiting.Reason != "" && cs.State.Waiting.Reason != "PodInitializing":
			reason = "Init:" + cs.State.Waiting.Reason
			initializing = true
		case cs.State.Running != nil && isSidecar(p, cs.Name):
			continue
		default:
			reason = fmt.Sprintf("Init:%d/%d", i, len(p.Spec.InitContainers))
			initializing = true
		}
		break
	}
	if !initializing {
		hasRunning := false
		for i := len(p.Status.ContainerStatuses) - 1; i >= 0; i-- {
			cs := p.Status.ContainerStatuses[i]
			switch {
			case cs.State.Waiting != nil && cs.State.Waiting.Reason != "":
				reason = cs.State.Waiting.Reason
			case cs.State.Terminated != nil && cs.State.Terminated.Reason != "":
				reason = cs.State.Terminated.Reason
			case cs.State.Terminated != nil:
				if cs.State.Terminated.Signal != 0 {
					reason = fmt.Sprintf("Signal:%d", cs.State.Terminated.Signal)
				} else {
					reason = fmt.Sprintf("ExitCode:%d", cs.State.Terminated.ExitCode)
				}
			case cs.Ready && cs.State.Running != nil:
				hasRunning = true
			}
		}
		if reason == "Completed" && hasRunning {
			reason = "Running"
		}
	}
	if p.DeletionTimestamp != nil {
		if p.Status.Reason == "NodeLost" {
			reason = "Unknown"
		} else {
			reason = "Terminating"
		}
	}
	return reason, podStatusClass(reason)
}

func isSidecar(p *corev1.Pod, name string) bool {
	for _, c := range p.Spec.InitContainers {
		if c.Name == name && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			return true
		}
	}
	return false
}

func podStatusClass(reason string) api.StatusClass {
	switch {
	case reason == "Running":
		return api.StatusOK
	case reason == "Succeeded" || reason == "Completed":
		return api.StatusDone
	case reason == "Pending" || reason == "ContainerCreating" || reason == "PodInitializing" || strings.HasPrefix(reason, "Init:") && !strings.Contains(reason, "Error") && !strings.Contains(reason, "BackOff") && !strings.Contains(reason, "ExitCode"):
		return api.StatusPending
	case reason == "Terminating":
		return api.StatusWarn
	default:
		return api.StatusError
	}
}

// ---- workloads ----

func replicasStatus(ready, desired int32) (string, api.StatusClass) {
	s := fmt.Sprintf("%d/%d", ready, desired)
	switch {
	case desired == 0:
		return s, api.StatusNeutral
	case ready >= desired:
		return s, api.StatusOK
	case ready == 0:
		return s, api.StatusError
	default:
		return s, api.StatusWarn
	}
}

var deploymentCurated = &curated{
	cols: []api.Column{
		{Name: "Ready", Kind: api.CellStatus, Width: 8},
		{Name: "Up-to-date", Kind: api.CellNumber, Width: 8},
		{Name: "Available", Kind: api.CellNumber, Width: 8},
		{Name: "Conditions", Kind: api.CellText, Width: 20},
	},
	kind: typed(func(rc *rowCtx, d *appsv1.Deployment) (*metav1.ObjectMeta, []api.Cell, error) {
		desired := int32(1)
		if d.Spec.Replicas != nil {
			desired = *d.Spec.Replicas
		}
		st, cl := replicasStatus(d.Status.ReadyReplicas, desired)
		var conds []string
		for _, c := range d.Status.Conditions {
			if c.Status == corev1.ConditionTrue {
				conds = append(conds, string(c.Type))
			}
		}
		return &d.ObjectMeta, []api.Cell{
			statusCell(st, cl),
			numCell(int64(d.Status.UpdatedReplicas)),
			numCell(int64(d.Status.AvailableReplicas)),
			textCell(strings.Join(conds, " ")),
		}, nil
	}),
}

var statefulSetCurated = &curated{
	cols: []api.Column{
		{Name: "Ready", Kind: api.CellStatus, Width: 8},
		{Name: "Service", Kind: api.CellText, Width: 16},
	},
	kind: typed(func(rc *rowCtx, s *appsv1.StatefulSet) (*metav1.ObjectMeta, []api.Cell, error) {
		desired := int32(1)
		if s.Spec.Replicas != nil {
			desired = *s.Spec.Replicas
		}
		st, cl := replicasStatus(s.Status.ReadyReplicas, desired)
		return &s.ObjectMeta, []api.Cell{statusCell(st, cl), textCell(s.Spec.ServiceName)}, nil
	}),
}

var daemonSetCurated = &curated{
	cols: []api.Column{
		{Name: "Desired", Kind: api.CellNumber, Width: 8},
		{Name: "Ready", Kind: api.CellStatus, Width: 8},
		{Name: "Up-to-date", Kind: api.CellNumber, Width: 8},
		{Name: "Node Selector", Kind: api.CellText, Width: 24},
	},
	kind: typed(func(rc *rowCtx, d *appsv1.DaemonSet) (*metav1.ObjectMeta, []api.Cell, error) {
		st, cl := replicasStatus(d.Status.NumberReady, d.Status.DesiredNumberScheduled)
		var sel []string
		for k, v := range d.Spec.Template.Spec.NodeSelector {
			sel = append(sel, k+"="+v)
		}
		return &d.ObjectMeta, []api.Cell{
			numCell(int64(d.Status.DesiredNumberScheduled)),
			statusCell(st, cl),
			numCell(int64(d.Status.UpdatedNumberScheduled)),
			textCell(strings.Join(sel, ",")),
		}, nil
	}),
}

var replicaSetCurated = &curated{
	cols: []api.Column{
		{Name: "Ready", Kind: api.CellStatus, Width: 8},
		{Name: "Revision", Kind: api.CellNumber, Width: 8},
		{Name: "Controlled By", Kind: api.CellLink, Width: 14},
	},
	kind: typed(func(rc *rowCtx, r *appsv1.ReplicaSet) (*metav1.ObjectMeta, []api.Cell, error) {
		desired := int32(1)
		if r.Spec.Replicas != nil {
			desired = *r.Spec.Replicas
		}
		st, cl := replicasStatus(r.Status.ReadyReplicas, desired)
		// The Deployment controller records the rollout revision in this annotation.
		revision := api.Cell{Kind: api.CellNumber}
		if v, err := strconv.ParseInt(r.Annotations["deployment.kubernetes.io/revision"], 10, 64); err == nil {
			revision = numCell(v)
		}
		return &r.ObjectMeta, []api.Cell{statusCell(st, cl), revision, ownerCell(rc, &r.ObjectMeta)}, nil
	}),
}

var jobCurated = &curated{
	cols: []api.Column{
		{Name: "Completions", Kind: api.CellText, Width: 10},
		{Name: "Controlled By", Kind: api.CellLink, Width: 14},
		{Name: "Status", Kind: api.CellStatus, Width: 12},
	},
	kind: typed(func(rc *rowCtx, j *batchv1.Job) (*metav1.ObjectMeta, []api.Cell, error) {
		completions := int32(1)
		if j.Spec.Completions != nil {
			completions = *j.Spec.Completions
		}
		status, class := "Running", api.StatusPending
		for _, c := range j.Status.Conditions {
			if c.Status != corev1.ConditionTrue {
				continue
			}
			switch c.Type {
			case batchv1.JobComplete:
				status, class = "Complete", api.StatusDone
			case batchv1.JobFailed:
				status, class = "Failed", api.StatusError
			case batchv1.JobSuspended:
				status, class = "Suspended", api.StatusNeutral
			}
		}
		return &j.ObjectMeta, []api.Cell{
			textCell(fmt.Sprintf("%d/%d", j.Status.Succeeded, completions)),
			ownerCell(rc, &j.ObjectMeta),
			statusCell(status, class),
		}, nil
	}),
}

var cronJobCurated = &curated{
	cols: []api.Column{
		{Name: "Schedule", Kind: api.CellText, Width: 14},
		{Name: "Suspend", Kind: api.CellText, Width: 7},
		{Name: "Active", Kind: api.CellNumber, Width: 6},
		{Name: "Last Schedule", Kind: api.CellAge, Width: 10},
	},
	kind: typed(func(rc *rowCtx, c *batchv1.CronJob) (*metav1.ObjectMeta, []api.Cell, error) {
		suspend := "False"
		if c.Spec.Suspend != nil && *c.Spec.Suspend {
			suspend = "True"
		}
		last := api.Cell{Kind: api.CellAge}
		if c.Status.LastScheduleTime != nil {
			last = ageCell(*c.Status.LastScheduleTime)
		}
		return &c.ObjectMeta, []api.Cell{textCell(c.Spec.Schedule), textCell(suspend), numCell(int64(len(c.Status.Active))), last}, nil
	}),
}

// ---- cluster objects ----

var nodeCurated = &curated{
	cols: []api.Column{
		{Name: "Status", Kind: api.CellStatus, Width: 20},
		{Name: "Roles", Kind: api.CellText, Width: 14},
		{Name: "Version", Kind: api.CellText, Width: 12},
		{Name: "CPU", Kind: api.CellText, Width: 6},
		{Name: "Memory", Kind: api.CellText, Width: 8},
		{Name: "GPU", Kind: api.CellText, Width: 4},
		{Name: "Taints", Kind: api.CellNumber, Width: 6},
		{Name: "Internal IP", Kind: api.CellText, Width: 15, Wide: true},
	},
	kind: typed(func(rc *rowCtx, n *corev1.Node) (*metav1.ObjectMeta, []api.Cell, error) {
		status, class := "Unknown", api.StatusError
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady {
				if c.Status == corev1.ConditionTrue {
					status, class = "Ready", api.StatusOK
				} else {
					status, class = "NotReady", api.StatusError
				}
			}
		}
		if n.Spec.Unschedulable {
			status += ",SchedulingDisabled"
			if class == api.StatusOK {
				class = api.StatusWarn
			}
		}
		var roles []string
		for k := range n.Labels {
			if r, ok := strings.CutPrefix(k, "node-role.kubernetes.io/"); ok && r != "" {
				roles = append(roles, r)
			}
		}
		ip := ""
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				ip = a.Address
			}
		}
		gpu := ""
		if q, ok := n.Status.Allocatable["nvidia.com/gpu"]; ok {
			gpu = q.String()
		}
		cpu := n.Status.Allocatable.Cpu().String()
		mem := n.Status.Allocatable.Memory()
		return &n.ObjectMeta, []api.Cell{
			statusCell(status, class),
			textCell(strings.Join(roles, ",")),
			textCell(n.Status.NodeInfo.KubeletVersion),
			textCell(cpu),
			textCell(fmt.Sprintf("%.1fGi", float64(mem.Value())/(1<<30))),
			textCell(gpu),
			numCell(int64(len(n.Spec.Taints))),
			textCell(ip),
		}, nil
	}),
}

var serviceCurated = &curated{
	cols: []api.Column{
		{Name: "Type", Kind: api.CellText, Width: 12},
		{Name: "Cluster IP", Kind: api.CellText, Width: 15},
		{Name: "Ports", Kind: api.CellText, Width: 20},
		{Name: "External IP", Kind: api.CellText, Width: 15},
		{Name: "Selector", Kind: api.CellText, Width: 24, Wide: true},
	},
	kind: typed(func(rc *rowCtx, s *corev1.Service) (*metav1.ObjectMeta, []api.Cell, error) {
		var ports []string
		for _, p := range s.Spec.Ports {
			ps := fmt.Sprintf("%d/%s", p.Port, p.Protocol)
			if p.NodePort != 0 {
				ps = fmt.Sprintf("%d:%d/%s", p.Port, p.NodePort, p.Protocol)
			}
			ports = append(ports, ps)
		}
		var ext []string
		for _, i := range s.Status.LoadBalancer.Ingress {
			if i.IP != "" {
				ext = append(ext, i.IP)
			} else if i.Hostname != "" {
				ext = append(ext, i.Hostname)
			}
		}
		ext = append(ext, s.Spec.ExternalIPs...)
		var sel []string
		for k, v := range s.Spec.Selector {
			sel = append(sel, k+"="+v)
		}
		return &s.ObjectMeta, []api.Cell{
			textCell(string(s.Spec.Type)), textCell(s.Spec.ClusterIP), textCell(strings.Join(ports, ",")),
			textCell(strings.Join(ext, ",")), textCell(strings.Join(sel, ",")),
		}, nil
	}),
}

var namespaceCurated = &curated{
	cols: []api.Column{{Name: "Status", Kind: api.CellStatus, Width: 12}},
	kind: typed(func(rc *rowCtx, n *corev1.Namespace) (*metav1.ObjectMeta, []api.Cell, error) {
		class := api.StatusOK
		if n.Status.Phase != corev1.NamespaceActive {
			class = api.StatusWarn
		}
		return &n.ObjectMeta, []api.Cell{statusCell(string(n.Status.Phase), class)}, nil
	}),
}

var eventCurated = &curated{
	cols: []api.Column{
		{Name: "Type", Kind: api.CellStatus, Width: 8},
		{Name: "Reason", Kind: api.CellText, Width: 16},
		{Name: "Object", Kind: api.CellLink, Width: 24},
		{Name: "Message", Kind: api.CellText, Width: 60},
		{Name: "Count", Kind: api.CellNumber, Width: 6},
		{Name: "Last Seen", Kind: api.CellAge, Width: 8},
	},
	kind: typed(func(rc *rowCtx, e *corev1.Event) (*metav1.ObjectMeta, []api.Cell, error) {
		class := api.StatusNeutral
		if e.Type == corev1.EventTypeWarning {
			class = api.StatusWarn
		}
		obj := textCell(e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name)
		if gvr, ok := rc.cl.kindToGVR(e.InvolvedObject.APIVersion, e.InvolvedObject.Kind); ok {
			obj = rc.link(gvr, e.InvolvedObject.Namespace, e.InvolvedObject.Name, e.InvolvedObject.Kind+"/"+e.InvolvedObject.Name)
		}
		last := e.LastTimestamp
		if last.IsZero() {
			last = metav1.Time{Time: e.EventTime.Time}
		}
		if last.IsZero() {
			last = e.CreationTimestamp
		}
		count := int64(e.Count)
		if e.Series != nil {
			count = int64(e.Series.Count)
		}
		return &e.ObjectMeta, []api.Cell{
			statusCell(e.Type, class), textCell(e.Reason), obj,
			textCell(strings.ReplaceAll(e.Message, "\n", " ")), numCell(count), ageCell(last),
		}, nil
	}),
}

var pvcCurated = &curated{
	cols: []api.Column{
		{Name: "Status", Kind: api.CellStatus, Width: 8},
		{Name: "Volume", Kind: api.CellText, Width: 24},
		{Name: "Capacity", Kind: api.CellText, Width: 8},
		{Name: "Storage Class", Kind: api.CellText, Width: 16},
	},
	kind: typed(func(rc *rowCtx, p *corev1.PersistentVolumeClaim) (*metav1.ObjectMeta, []api.Cell, error) {
		class := api.StatusOK
		if p.Status.Phase != corev1.ClaimBound {
			class = api.StatusPending
		}
		capacity := ""
		if q, ok := p.Status.Capacity[corev1.ResourceStorage]; ok {
			capacity = q.String()
		}
		sc := ""
		if p.Spec.StorageClassName != nil {
			sc = *p.Spec.StorageClassName
		}
		return &p.ObjectMeta, []api.Cell{statusCell(string(p.Status.Phase), class), textCell(p.Spec.VolumeName), textCell(capacity), textCell(sc)}, nil
	}),
}

// ---- server-side Table rows ----

// tableColumns converts Table column definitions. Name comes first, then
// Namespace for namespaced kinds, then the server's columns. Age uses the
// object's creation timestamp so it stays current.
func tableColumns(defs []metav1.TableColumnDefinition, namespaced bool) []api.Column {
	var out []api.Column
	for i, d := range defs {
		c := api.Column{Name: d.Name, Kind: api.CellText, Wide: d.Priority > 0}
		switch {
		case i == 0 && strings.EqualFold(d.Name, "Name"):
			c.Width = 40
			out = append(out, c)
			if namespaced {
				out = append(out, api.Column{Name: "Namespace", Kind: api.CellLink, Width: 20})
			}
			continue
		case d.Name == "Age":
			c.Kind = api.CellAge
		case d.Type == "integer" || d.Type == "number":
			c.Kind = api.CellNumber
		}
		out = append(out, c)
	}
	if len(out) == 0 || out[0].Name != "Name" {
		head := []api.Column{{Name: "Name", Kind: api.CellText, Width: 40}}
		if namespaced {
			head = append(head, api.Column{Name: "Namespace", Kind: api.CellLink, Width: 20})
		}
		out = append(head, out...)
	}
	// CRDs with printer columns get no default Age column; luns always shows one.
	if !hasAgeDef(defs) {
		out = append(out, api.Column{Name: "Age", Kind: api.CellAge, Width: 8})
	}
	return out
}

func hasAgeDef(defs []metav1.TableColumnDefinition) bool {
	for _, d := range defs {
		if d.Name == "Age" {
			return true
		}
	}
	return false
}

func tableRowToRow(rc *rowCtx, defs []metav1.TableColumnDefinition, tr tableRow) (*api.Row, string, error) {
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(tr.Object, &obj); err != nil {
		return nil, "", err
	}
	meta := &obj.Metadata
	cells := make([]api.Cell, 0, len(defs)+2)
	hasName := len(defs) > 0 && strings.EqualFold(defs[0].Name, "Name")
	if !hasName {
		cells = append(cells, textCell(meta.Name))
		if rc.namespaced {
			cells = append(cells, rc.link(api.GVR{Version: "v1", Resource: "namespaces"}, "", meta.Namespace, meta.Namespace))
		}
	}
	for i, d := range defs {
		var v any
		if i < len(tr.Cells) {
			v = tr.Cells[i]
		}
		switch {
		case i == 0 && hasName:
			cells = append(cells, textCell(meta.Name))
			if rc.namespaced {
				cells = append(cells, rc.link(api.GVR{Version: "v1", Resource: "namespaces"}, "", meta.Namespace, meta.Namespace))
			}
		case d.Name == "Age":
			cells = append(cells, ageCell(meta.CreationTimestamp))
		case d.Type == "integer" || d.Type == "number":
			switch n := v.(type) {
			case float64:
				cells = append(cells, api.Cell{Kind: api.CellNumber, Number: int64(n), Text: strconv.FormatFloat(n, 'f', -1, 64)})
			default:
				cells = append(cells, api.Cell{Kind: api.CellNumber, Text: cellText(v)})
			}
		default:
			cells = append(cells, textCell(cellText(v)))
		}
	}
	if !hasAgeDef(defs) {
		cells = append(cells, ageCell(meta.CreationTimestamp))
	}
	key := string(meta.UID)
	if key == "" {
		key = meta.Namespace + "/" + meta.Name
	}
	return &api.Row{Key: key, Ref: rc.ref(meta.Namespace, meta.Name), Cells: cells, OwnerUIDs: ownerUIDs(meta)}, meta.ResourceVersion, nil
}

func cellText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// FormatAge renders a duration the way kubectl does. Frontends usually render
// ages themselves; core uses this for search and the debug CLI.
func FormatAge(t time.Time, now time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < 10*time.Minute:
		s := int(d.Seconds()) % 60
		if s == 0 {
			return fmt.Sprintf("%dm", int(d.Minutes()))
		}
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), s)
	case d < 3*time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 8*time.Hour:
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", int(d.Hours()))
		}
		return fmt.Sprintf("%dh%dm", int(d.Hours()), m)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 8*24*time.Hour:
		h := int(d.Hours()) % 24
		if h == 0 {
			return fmt.Sprintf("%dd", int(d.Hours()/24))
		}
		return fmt.Sprintf("%dd%dh", int(d.Hours()/24), h)
	case d < 2*365*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dy", int(d.Hours()/24/365))
	}
}
