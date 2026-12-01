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
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

// reconcileCanary runs the canary Deployment and Service while
// spec.rollout.canary is set and undecided, and removes them once the canary
// is gone from the spec, promoted or rolled back.
func (r *ModelDeploymentReconciler) reconcileCanary(ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed) error {
	if !canaryActive(md) {
		return r.removeCanary(ctx, md)
	}
	profile, err := hafenruntime.ForCanary(md)
	if err != nil {
		return fmt.Errorf("build canary runtime profile for %s/%s: %w", md.Namespace, md.Name, err)
	}
	replicas := canaryReplicas(obs.stable)
	dep, err := r.reconcileDeployment(ctx, md, md.Spec.Rollout.Canary.Model, versionCanary, profile,
		func(*appsv1.Deployment) int32 { return replicas })
	if err != nil {
		return err
	}
	obs.canary = dep
	return r.reconcileService(ctx, md, versionCanary)
}

// removeCanary deletes the canary Deployment and Service. It is a no-op when
// they are already gone, so it is safe to call on every reconcile.
func (r *ModelDeploymentReconciler) removeCanary(ctx context.Context, md *servingv1alpha1.ModelDeployment) error {
	key := types.NamespacedName{Name: versionName(md, versionCanary), Namespace: md.Namespace}

	dep := &appsv1.Deployment{}
	switch err := r.Get(ctx, key, dep); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("get canary deployment %s: %w", key, err)
	case dep.DeletionTimestamp.IsZero():
		// NotFound means a stale read: someone else already deleted it, so
		// there is nothing to report.
		err := r.Delete(ctx, dep, client.Preconditions{UID: &dep.UID})
		if apierrors.IsNotFound(err) {
			break
		}
		if err != nil {
			return fmt.Errorf("delete canary deployment %s: %w", key, err)
		}
		tpl := dep.Spec.Template.Annotations
		version := modelVersion(servingv1alpha1.ModelSource{
			Source: tpl[annotationModelSource], Revision: tpl[annotationModelRevision],
		})
		r.eventf(md, dep, corev1.EventTypeNormal, eventCanaryRemoved, actionDelete,
			"removed canary deployment %s for %s with %d/%d replicas ready",
			dep.Name, version, dep.Status.ReadyReplicas, deploymentReplicas(dep))
		logf.FromContext(ctx).Info("Removed canary Deployment", "deployment", dep.Name, "version", version)
	}

	svc := &corev1.Service{Name: key.Name, Namespace: key.Namespace}
	if err := r.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete canary service %s: %w", key, err)
	}
	return nil
}

// canaryReplicas is 1 while the stable version runs and 0 while it is scaled
// to zero, so an idle model does not keep a GPU busy for its canary. The
// router holds requests for both versions until the stable one wakes up.
// The canary is not autoscaled beyond that: one pod is enough to measure it
// against the stable version.
func canaryReplicas(stable *appsv1.Deployment) int32 {
	if stable != nil && stable.Spec.Replicas != nil && *stable.Spec.Replicas == 0 {
		return 0
	}
	return 1
}

func canaryEnabled(md *servingv1alpha1.ModelDeployment) bool {
	return md.Spec.Rollout != nil && md.Spec.Rollout.Canary != nil
}

// trafficSplit returns the traffic split the router applies. The canary gets
// its weight only once one of its pods is ready, so no request is sent to a
// version that cannot answer, and loses it at once when it is decided.
func trafficSplit(md *servingv1alpha1.ModelDeployment, canary *servingv1alpha1.VersionStatus) servingv1alpha1.TrafficStatus {
	if !canaryActive(md) || canary == nil || canary.ReadyReplicas < 1 {
		return servingv1alpha1.TrafficStatus{StableWeight: 100}
	}
	weight := md.Spec.Rollout.Canary.Weight
	return servingv1alpha1.TrafficStatus{StableWeight: 100 - weight, CanaryWeight: weight}
}
