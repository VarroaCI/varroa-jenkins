package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// podReplacedEventType is the activity type of an operator pod delete that
// is not a cell readiness roll: a restart, or the replace of a boot-failed
// pod. The record store reads it as the cause of an interrupted run.
const podReplacedEventType = "pod.replaced"

// podRestartClient is the client surface of a restart pod delete. Both
// ResourceClient and CommandCRUDClient hold it.
type podRestartClient interface {
	GetControllerPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	DeleteControllerPod(ctx context.Context, namespace, name string) error
	DeleteControllerPodUID(ctx context.Context, namespace, podName string, uid types.UID, graceSeconds int64) (bool, error)
}

// restartControllerPod deletes the Jenkins pod of the controller
// namespace/name for a restart. It answers the pod.replaced event of the
// delete, with cause as its reason and the UID of the deleted pod as its
// instance. It answers nil and no error when it deleted no pod.
//
// The delete carries the UID that the pod read found as its precondition, so
// the event never names a pod that the delete did not remove. The pod keeps
// its own termination grace. A missing pod, a terminating pod, and a new pod
// that takes the name before the delete answer nil: the pod goes or went
// with no delete of this call.
//
// A failed pod read deletes by name with no precondition, so a restart still
// happens. Its event then names no instance, and the record store gives its
// cause to no run.
func restartControllerPod(ctx context.Context, c podRestartClient, namespace, name, cause, message string) (*activity.Event, error) {
	pod, readErr := c.GetControllerPod(ctx, namespace, name)
	if readErr != nil {
		return restartControllerPodByName(ctx, c, namespace, name, cause, message)
	}
	if pod == nil || pod.DeletionTimestamp != nil {
		return nil, nil
	}
	deleted, err := c.DeleteControllerPodUID(ctx, namespace, pod.Name, pod.UID, 0)
	if err != nil || !deleted {
		return nil, err
	}
	e := podDeletedEvent(podReplacedEventType, namespace, name, message, cause, string(pod.UID))
	return &e, nil
}

// restartControllerPodByName is the restart of a pod that no read names. It
// deletes by name with no precondition and answers an event with no
// instance.
func restartControllerPodByName(ctx context.Context, c podRestartClient, namespace, name, cause, message string) (*activity.Event, error) {
	if err := c.DeleteControllerPod(ctx, namespace, name); err != nil {
		return nil, err
	}
	e := podDeletedEvent(podReplacedEventType, namespace, name, message, cause, "")
	return &e, nil
}

// restartPod deletes the Jenkins pod of cr for a restart and publishes the
// pod.replaced event of the delete. See restartControllerPod.
func (r *Reconciler) restartPod(ctx context.Context, cr *v1alpha1.Controller, cause, message string) error {
	e, err := restartControllerPod(ctx, r.client, cr.Namespace, cr.Name, cause, message)
	if err != nil {
		return err
	}
	if e != nil && r.activityPublisher != nil {
		r.activityPublisher.Publish(*e)
	}
	return nil
}
