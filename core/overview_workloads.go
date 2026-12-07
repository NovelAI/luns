package core

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NovelAI/luns/core/api"
)

// The overviews of Pods, Deployments, Secrets, CronJobs, and Jobs. Until M11
// the frontends built these views themselves.

// owners adds the owner references of every object that has them. A
// frontend shows them at once and loads the chain to the top through OwnerChain.
func (o *overview) owners(meta *metav1.ObjectMeta) {
	if len(meta.OwnerReferences) == 0 {
		return
	}
	s := &api.OwnersSection{Ref: o.ref, Owners: []api.OwnerRef{}}
	for _, r := range meta.OwnerReferences {
		s.Owners = append(s.Owners, o.cl.ownerRef(meta.Namespace, r))
	}
	o.out = append(o.out, api.OverviewSection{Title: "Owners", Kind: api.SectionOwners, Owners: s})
}

// relatedEvents adds a live list of the events whose involved object has uid.
func (o *overview) relatedEvents(ns, uid string) {
	gvr, ok := o.served("", "events")
	if !ok || uid == "" {
		return
	}
	o.related("Events", api.ViewSpec{GVR: gvr, Namespaces: []string{ns}, FieldSelector: "involvedObject.uid=" + uid}, "Type", "Reason", "Message", "Count", "Last Seen")
}

func podOverview(o *overview, raw []byte) error {
	p, err := decode[corev1.Pod](raw)
	if err != nil {
		return err
	}
	var rows [][]api.OverviewCell
	add := func(c corev1.Container, init bool, statuses []corev1.ContainerStatus) {
		state, class := "waiting", api.StatusPending
		ready, restarts := "", ""
		for _, cs := range statuses {
			if cs.Name == c.Name {
				state, class = containerState(cs)
				ready, restarts = yesNo(cs.Ready), strconv.Itoa(int(cs.RestartCount))
			}
		}
		typ := ""
		if init {
			typ = "init"
		}
		rows = append(rows, []api.OverviewCell{ocell(c.Name), ocell(typ), classCell(state, class), ocell(ready), ocell(restarts), ocell(c.Image)})
	}
	for _, c := range p.Spec.InitContainers {
		add(c, true, p.Status.InitContainerStatuses)
	}
	for _, c := range p.Spec.Containers {
		add(c, false, p.Status.ContainerStatuses)
	}
	o.table("Containers", []string{"Name", "Type", "State", "Ready", "Restarts", "Image"}, rows)
	o.out = append(o.out,
		api.OverviewSection{Title: "Resources", Kind: api.SectionUsage, Usage: &api.UsageSection{Ref: o.ref, Containers: containerResources(&p.Spec)}},
		api.OverviewSection{Title: "Environment", Kind: api.SectionEnv, Env: &api.EnvSection{Ref: o.ref, Containers: podEnvs(o.cl, o.ref.Context, p)}},
	)
	o.relatedEvents(p.Namespace, string(p.UID))
	return nil
}

func deploymentOverview(o *overview, raw []byte) error {
	d, err := decode[appsv1.Deployment](raw)
	if err != nil {
		return err
	}
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	// below colours a count that has not reached the desired count yet.
	below := func(label string, n int32) api.OverviewField {
		f := intField(label, n)
		if n < desired {
			f.Class = api.StatusWarn
		}
		return f
	}
	st := d.Status
	unavailable := field("Unavailable", "")
	if st.UnavailableReplicas > 0 {
		unavailable = classField("Unavailable", strconv.Itoa(int(st.UnavailableReplicas)), api.StatusWarn)
	}
	strategy := string(d.Spec.Strategy.Type)
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil {
		if ru.MaxSurge != nil {
			strategy += ", max surge " + ru.MaxSurge.String()
		}
		if ru.MaxUnavailable != nil {
			strategy += ", max unavailable " + ru.MaxUnavailable.String()
		}
	}
	paused := field("Paused", "")
	if d.Spec.Paused {
		paused = classField("Paused", "Yes", api.StatusWarn)
	}
	o.fields("Replicas",
		intField("Desired", desired),
		intField("Current", st.Replicas),
		below("Updated", st.UpdatedReplicas),
		below("Ready", st.ReadyReplicas),
		below("Available", st.AvailableReplicas),
		unavailable,
		field("Strategy", strategy),
		paused,
	)
	if gvr, ok := o.served("apps", "replicasets"); ok {
		o.related("Replica sets", api.ViewSpec{GVR: gvr, Namespaces: []string{d.Namespace}, OwnerUID: string(d.UID), Sort: api.SortSpec{Column: "Revision", Desc: true}},
			"Revision", "Name", "Ready", "Age")
	}
	return nil
}

func secretOverview(o *overview, raw []byte) error {
	s, err := decode[corev1.Secret](raw)
	if err != nil {
		return err
	}
	sec := &api.SecretSection{Ref: o.ref, Type: string(s.Type), Keys: []api.SecretKey{}}
	if sec.Type == "" {
		sec.Type = string(corev1.SecretTypeOpaque)
	}
	for _, k := range slices.Sorted(maps.Keys(s.Data)) {
		sec.Keys = append(sec.Keys, api.SecretKey{Key: k, Size: len(s.Data[k]), Binary: !utf8.Valid(s.Data[k])})
	}
	o.out = append(o.out, api.OverviewSection{Title: "Data", Kind: api.SectionSecret, Secret: sec})
	o.usedBy()
	return nil
}

func cronJobOverview(o *overview, raw []byte) error {
	cj, err := decode[batchv1.CronJob](raw)
	if err != nil {
		return err
	}
	suspended := cj.Spec.Suspend != nil && *cj.Spec.Suspend
	state := classField("State", "Active", api.StatusOK)
	if suspended {
		state = classField("State", "Suspended", api.StatusWarn)
	}
	last := timeField("Last schedule", cj.Status.LastScheduleTime)
	if last.Value == "" {
		last.Value = "never"
	}
	o.fields("Cron job",
		field("Schedule", cj.Spec.Schedule),
		field("Time zone", deref(cj.Spec.TimeZone)),
		state,
		last,
		timeField("Last success", cj.Status.LastSuccessfulTime),
		intField("Running jobs", int32(len(cj.Status.Active))),
		field("Concurrency", string(cj.Spec.ConcurrencyPolicy)),
	)
	o.out = append(o.out, api.OverviewSection{Title: "Actions", Kind: api.SectionActions, Actions: cronJobActions(suspended)})
	if gvr, ok := o.served("batch", "jobs"); ok {
		o.related("Jobs", api.ViewSpec{GVR: gvr, Namespaces: []string{cj.Namespace}, OwnerUID: string(cj.UID)}, "Name", "Completions", "Status", "Age")
	}
	return nil
}

func jobOverview(o *overview, raw []byte) error {
	j, err := decode[batchv1.Job](raw)
	if err != nil {
		return err
	}
	completions := int32(1)
	if j.Spec.Completions != nil {
		completions = *j.Spec.Completions
	}
	parallelism := int32(1)
	if j.Spec.Parallelism != nil {
		parallelism = *j.Spec.Parallelism
	}
	succeeded := classField("Succeeded", fmt.Sprintf("%d/%d", j.Status.Succeeded, completions), api.StatusPending)
	if j.Status.Succeeded >= completions {
		succeeded.Class = api.StatusOK
	}
	failed := intField("Failed", j.Status.Failed)
	if j.Status.Failed > 0 {
		failed.Class = api.StatusError
	}
	duration := field("Duration", "")
	switch st := j.Status; {
	case st.StartTime != nil && st.CompletionTime != nil:
		duration.Value = FormatAge(st.StartTime.Time, st.CompletionTime.Time)
	case st.StartTime != nil:
		duration = classField("Duration", "running", api.StatusPending)
	}
	o.fields("Job",
		succeeded,
		intField("Parallelism", parallelism),
		intField("Active", j.Status.Active),
		failed,
		timeField("Started", j.Status.StartTime),
		timeField("Completed", j.Status.CompletionTime),
		duration,
	)
	o.related("Pods", api.ViewSpec{GVR: gvrPods, Namespaces: []string{j.Namespace}, OwnerUID: string(j.UID)}, "Name", "Status", "Restarts", "Age")
	return nil
}
