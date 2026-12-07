package core

import (
	"context"
	"fmt"
	"math/rand/v2"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/NovelAI/luns/core/api"
)

var (
	gvrJobs     = api.GVR{Group: "batch", Version: "v1", Resource: "jobs"}
	gvrCronJobs = api.GVR{Group: "batch", Version: "v1", Resource: "cronjobs"}
)

// Overview action IDs.
const (
	actionTrigger = "trigger"
	actionSuspend = "suspend"
	actionResume  = "resume"
)

// cronJobActions returns the actions of a CronJob's overview: Trigger now, and
// Suspend or Resume, whichever applies to the current state.
func cronJobActions(suspended bool) []api.OverviewAction {
	toggle := api.OverviewAction{ID: actionSuspend, Label: "Suspend", Style: api.ActionNormal, State: "Active", Key: "s"}
	if suspended {
		toggle = api.OverviewAction{ID: actionResume, Label: "Resume", Style: api.ActionNormal, State: "Suspended", Key: "s"}
	}
	return []api.OverviewAction{{ID: actionTrigger, Label: "Trigger now", Style: api.ActionNormal, Key: "t"}, toggle}
}

// RunOverviewAction runs one action of an object's overview by its ID. CronJobs
// have trigger, suspend, and resume. Trigger and resume start work, so, like
// scale up and restart, they run without the protected-namespace
// confirmation. Suspend stops a CronJob's runs, as scaling to 0 stops a
// workload, so in a protected namespace it needs confirm. An ID that the
// object's kind does not have is refused with ErrInvalid.
func (c *Core) RunOverviewAction(ctx context.Context, ref api.ObjectRef, actionID, confirm string) (api.ActionResult, error) {
	_, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return api.ActionResult{}, err
	}
	if ref.GVR.Group == gvrCronJobs.Group && ref.GVR.Resource == gvrCronJobs.Resource {
		switch actionID {
		case actionTrigger:
			job, err := c.triggerCronJob(ctx, ref)
			if err != nil {
				return api.ActionResult{}, err
			}
			return api.ActionResult{Message: "created job " + job.Namespace + "/" + job.Name, Created: &job}, nil
		case actionSuspend, actionResume:
			suspend := actionID == actionSuspend
			if suspend {
				if err := c.checkProtected(ref.Context, ref.Namespace, confirm); err != nil {
					return api.ActionResult{}, err
				}
			}
			if err := c.suspendCronJob(ctx, ref, suspend); err != nil {
				return api.ActionResult{}, err
			}
			if suspend {
				return api.ActionResult{Message: "suspended " + ref.Namespace + "/" + ref.Name}, nil
			}
			return api.ActionResult{Message: "resumed " + ref.Namespace + "/" + ref.Name}, nil
		}
	}
	return api.ActionResult{}, &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("%s has no action %q", ref.GVR.Resource, actionID)}
}

// triggerCronJob creates a Job from a CronJob's job template, as
// `kubectl create job --from=cronjob/<name>` does: the Job is named
// <cronjob>-manual-<suffix>, carries the template's labels and annotations
// plus cronjob.kubernetes.io/instantiate=manual, and has a controller owner
// reference to the CronJob. It returns the new Job.
func (c *Core) triggerCronJob(ctx context.Context, ref api.ObjectRef) (api.ObjectRef, error) {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return api.ObjectRef{}, err
	}
	_, kube, err := cl.clients()
	if err != nil {
		return api.ObjectRef{}, err
	}
	cj, err := kube.BatchV1().CronJobs(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return api.ObjectRef{}, classify(err)
	}
	annotations := map[string]string{"cronjob.kubernetes.io/instantiate": "manual"}
	for k, v := range cj.Spec.JobTemplate.Annotations {
		annotations[k] = v
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        manualJobName(cj.Name),
			Namespace:   cj.Namespace,
			Labels:      cj.Spec.JobTemplate.Labels,
			Annotations: annotations,
			// As in kubectl, BlockOwnerDeletion stays unset: setting it needs
			// permission on cronjobs/finalizers.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "CronJob", Name: cj.Name, UID: cj.UID, Controller: ptr(true),
			}},
		},
		Spec: cj.Spec.JobTemplate.Spec,
	}
	created, err := kube.BatchV1().Jobs(cj.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return api.ObjectRef{}, classify(err)
	}
	return api.ObjectRef{Context: ref.Context, GVR: gvrJobs, Namespace: created.Namespace, Name: created.Name}, nil
}

// manualJobName returns <cronjob>-manual-<5 random characters>, shortening the
// CronJob name so the result fits the 63-character limit of the job-name label.
func manualJobName(cronJob string) string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	suffix := make([]byte, 5)
	for i := range suffix {
		suffix[i] = alphabet[rand.IntN(len(alphabet))]
	}
	base := cronJob
	if limit := 63 - len("-manual-") - len(suffix); len(base) > limit {
		base = base[:limit]
	}
	return fmt.Sprintf("%s-manual-%s", base, suffix)
}

// suspendCronJob sets spec.suspend of a CronJob whose ref is resolved; false resumes it.
func (c *Core) suspendCronJob(ctx context.Context, ref api.ObjectRef, suspend bool) error {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return err
	}
	body := fmt.Appendf(nil, `{"spec":{"suspend":%t}}`, suspend)
	return classifyOrNil(cl.patch(ctx, ref, "", types.MergePatchType, body))
}
