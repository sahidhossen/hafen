/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/phase"
)

const (
	conditionReady       = "Ready"
	conditionProgressing = "Progressing"
	conditionDegraded    = "Degraded"

	reasonReplicasReady      = "ReplicasReady"
	reasonReplicasNotReady   = "ReplicasNotReady"
	reasonScaledToZero       = "ScaledToZero"
	reasonRolloutInProgress  = "RolloutInProgress"
	reasonRolloutComplete    = "RolloutComplete"
	reasonReconcileSucceeded = "ReconcileSucceeded"
	reasonReconcileError     = "ReconcileError"
	reasonCacheResizeFailed  = "CacheResizeFailed"

	reasonColdStartTimeoutExceeded = "ColdStartTimeoutExceeded"
)

// observed collects what the reconcile steps saw, so the status can be
// built from it without reading the objects again.
type observed struct {
	// stable is the stable Deployment as last read or written, nil when the
	// reconcile failed before reaching it.
	stable *appsv1.Deployment
	// canary is the canary Deployment as last read or written, nil when
	// there is no canary or the reconcile failed before reaching it.
	canary *appsv1.Deployment
	// cacheResizeFailure explains why the weight cache cannot grow, empty
	// when it can.
	cacheResizeFailure string
	// scaling is the outcome of this reconcile's scaling tick, nil when no
	// tick ran.
	scaling *servingv1alpha1.ScalingStatus
}

// computeStatus returns the status md should have and, when the phase can
// still time out into Failed, how long until it does.
func (r *ModelDeploymentReconciler) computeStatus(
	md *servingv1alpha1.ModelDeployment, obs *observed, reconcileErr error, now time.Time,
) (servingv1alpha1.ModelDeploymentStatus, time.Duration) {
	st := *md.Status.DeepCopy()
	gen := md.Generation
	st.ObservedGeneration = gen
	st.Endpoint = r.RouterEndpoint

	degraded := metav1.Condition{
		Type: conditionDegraded, Status: metav1.ConditionFalse,
		Reason: reasonReconcileSucceeded, Message: "Reconcile succeeded",
	}
	switch {
	case reconcileErr != nil:
		degraded.Status, degraded.Reason, degraded.Message = metav1.ConditionTrue, reasonReconcileError, reconcileErr.Error()
	case obs.cacheResizeFailure != "":
		degraded.Status, degraded.Reason, degraded.Message = metav1.ConditionTrue, reasonCacheResizeFailed, obs.cacheResizeFailure
	}
	setCondition(&st.Conditions, degraded, gen, now)

	switch {
	case !scalingEnabled(md):
		st.Scaling = nil
	case obs.scaling != nil:
		st.Scaling = obs.scaling
	}

	// Without a fresh look at the Deployment the last known pod counts and
	// conditions stay as they were.
	desired := st.Stable.Replicas
	if dep := obs.stable; dep != nil {
		desired = deploymentReplicas(dep)
		st.Stable = versionStatus(dep)
		setCondition(&st.Conditions, readyCondition(dep), gen, now)

		// A spec change starts a new wait for ready pods, so a version that
		// timed out gets a full cold start window once it is fixed.
		progressing := progressingCondition(dep)
		if old := meta.FindStatusCondition(st.Conditions, conditionProgressing); old != nil &&
			old.ObservedGeneration != gen && progressing.Status == metav1.ConditionTrue {
			meta.RemoveStatusCondition(&st.Conditions, conditionProgressing)
		}
		setCondition(&st.Conditions, progressing, gen, now)
	}

	switch {
	case !canaryEnabled(md):
		st.Canary = nil
	case obs.canary != nil:
		st.Canary = new(versionStatus(obs.canary))
	case st.Canary != nil:
		// Without a fresh look at the canary its pods cannot be trusted to
		// serve, so it gets no traffic until the next successful read.
		st.Canary.ReadyReplicas = 0
	}
	st.Traffic = trafficSplit(md, st.Canary)

	// Progressing turns true whenever the Deployment changes and stays true
	// until every pod is ready, so its transition time is when the current
	// wait for ready pods began.
	var notReadySince time.Time
	if c := meta.FindStatusCondition(st.Conditions, conditionProgressing); c != nil && c.Status == metav1.ConditionTrue {
		notReadySince = c.LastTransitionTime.Time
	}
	timeout := coldStartTimeout(md)
	res := phase.Compute(phase.Input{
		Ready:            meta.IsStatusConditionTrue(st.Conditions, conditionReady),
		Canary:           st.Canary != nil,
		Failure:          obs.cacheResizeFailure != "" || (reconcileErr != nil && !isTransient(reconcileErr)),
		Pods:             st.Stable.Replicas,
		DesiredPods:      desired,
		NotReadySince:    notReadySince,
		ColdStartTimeout: timeout,
		Now:              now,
	})
	st.Phase = res.Phase
	if res.TimedOut {
		setCondition(&st.Conditions, metav1.Condition{
			Type:   conditionReady,
			Status: metav1.ConditionFalse,
			Reason: reasonColdStartTimeoutExceeded,
			Message: fmt.Sprintf("%d/%d stable replicas ready after the %s coldStartTimeout",
				st.Stable.ReadyReplicas, st.Stable.Replicas, timeout),
		}, gen, now)
	}
	return st, res.Requeue
}

// isTransient reports whether err is likely to clear on its own when the
// reconcile is retried.
func isTransient(err error) bool {
	return apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || apierrors.IsUnexpectedServerError(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// versionStatus reports the model a Deployment's live template serves, not
// what the spec asks for, so a pending template change does not show early.
func versionStatus(dep *appsv1.Deployment) servingv1alpha1.VersionStatus {
	tpl := dep.Spec.Template.Annotations
	return servingv1alpha1.VersionStatus{
		Source:        tpl[annotationModelSource],
		Revision:      tpl[annotationModelRevision],
		Replicas:      dep.Status.Replicas,
		ReadyReplicas: dep.Status.ReadyReplicas,
	}
}

func deploymentReplicas(dep *appsv1.Deployment) int32 {
	if dep.Spec.Replicas == nil {
		return 1
	}
	return *dep.Spec.Replicas
}

func readyCondition(dep *appsv1.Deployment) metav1.Condition {
	desired, ready := deploymentReplicas(dep), dep.Status.ReadyReplicas
	c := metav1.Condition{
		Type:    conditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  reasonReplicasNotReady,
		Message: fmt.Sprintf("%d/%d stable replicas ready", ready, desired),
	}
	switch {
	case desired == 0:
		c.Status, c.Reason, c.Message = metav1.ConditionTrue, reasonScaledToZero, "Stable version is scaled to zero"
	case ready >= 1:
		c.Status, c.Reason = metav1.ConditionTrue, reasonReplicasReady
	}
	return c
}

func progressingCondition(dep *appsv1.Deployment) metav1.Condition {
	desired, s := deploymentReplicas(dep), dep.Status
	c := metav1.Condition{
		Type:   conditionProgressing,
		Status: metav1.ConditionTrue,
		Reason: reasonRolloutInProgress,
		Message: fmt.Sprintf("%d/%d replicas updated, %d/%d available",
			s.UpdatedReplicas, desired, s.AvailableReplicas, desired),
	}
	if phase.RolloutComplete(dep.Generation, s.ObservedGeneration, desired, s.Replicas, s.UpdatedReplicas, s.AvailableReplicas) {
		c.Status, c.Reason = metav1.ConditionFalse, reasonRolloutComplete
	}
	return c
}

// setCondition keeps the transition time of a condition whose status did not
// change, so an unchanged condition never causes a status write.
func setCondition(conditions *[]metav1.Condition, c metav1.Condition, gen int64, now time.Time) {
	c.ObservedGeneration = gen
	c.LastTransitionTime = metav1.NewTime(now)
	meta.SetStatusCondition(conditions, c)
}

// updateStatus writes the status through the status subresource when it
// differs from the stored one. It returns how long until the status needs
// another look even if nothing else changes.
func (r *ModelDeploymentReconciler) updateStatus(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed, reconcileErr error,
) (time.Duration, error) {
	st, requeue := r.computeStatus(md, obs, reconcileErr, r.now())
	if equality.Semantic.DeepEqual(st, md.Status) {
		return requeue, nil
	}

	previous := md.Status
	md.Status = st
	if err := r.Status().Update(ctx, md); err != nil {
		return 0, fmt.Errorf("update status of modeldeployment %s/%s: %w", md.Namespace, md.Name, err)
	}
	r.recordStatusEvents(md, &previous, &st)
	if previous.Phase != st.Phase {
		logf.FromContext(ctx).Info("ModelDeployment phase changed", "from", previous.Phase, "to", st.Phase,
			"replicas", st.Stable.Replicas, "readyReplicas", st.Stable.ReadyReplicas)
	}
	return requeue, nil
}
