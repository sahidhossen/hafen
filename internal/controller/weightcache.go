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
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const (
	labelName            = "app.kubernetes.io/name"
	labelManagedBy       = "app.kubernetes.io/managed-by"
	labelModelDeployment = "hafen.dev/model-deployment"

	appName = "hafen"

	weightCacheSuffix = "-weights"
)

var defaultCacheSize = resource.MustParse("20Gi")

// ManagedPodSelector selects the pods Hafen creates. The manager's pod cache
// is limited to it, so every pod the reconciler lists must carry these labels.
func ManagedPodSelector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{labelManagedBy: appName})
}

func weightCacheName(mdName string) string {
	return mdName + weightCacheSuffix
}

func ownedLabels(md *servingv1alpha1.ModelDeployment) map[string]string {
	return map[string]string{
		labelName:            appName,
		labelManagedBy:       appName,
		labelModelDeployment: md.Name,
	}
}

// cacheSettings returns the cache spec with API defaults filled in, so the
// reconciler behaves the same for objects created before the defaults existed.
func cacheSettings(md *servingv1alpha1.ModelDeployment) (resource.Quantity, *string, corev1.PersistentVolumeAccessMode) {
	size := defaultCacheSize
	mode := corev1.ReadWriteOnce
	var class *string
	if c := md.Spec.Cache; c != nil {
		if c.Size != nil {
			size = *c.Size
		}
		if c.AccessMode != "" {
			mode = corev1.PersistentVolumeAccessMode(c.AccessMode)
		}
		class = c.StorageClassName
	}
	return size, class, mode
}

func (r *ModelDeploymentReconciler) reconcileWeightCache(ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed) error {
	log := logf.FromContext(ctx)
	size, class, mode := cacheSettings(md)

	pvc := &corev1.PersistentVolumeClaim{
		Name: weightCacheName(md.Name), Namespace: md.Namespace,
	}
	var growFrom resource.Quantity
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, pvc, func() error {
		if pvc.Labels == nil {
			pvc.Labels = map[string]string{}
		}
		maps.Copy(pvc.Labels, ownedLabels(md))
		if err := controllerutil.SetControllerReference(md, pvc, r.Scheme); err != nil {
			return err
		}

		if pvc.CreationTimestamp.IsZero() {
			pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{mode}
			pvc.Spec.StorageClassName = class
			pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: size}
			return nil
		}

		// Storage class and access modes are immutable on a claim, so only
		// the size is reconciled. The API server rejects a resize until the
		// claim is bound; the Owns watch brings us back once it binds.
		current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if size.Cmp(current) > 0 {
			if pvc.Status.Phase != corev1.ClaimBound {
				log.Info("Weight cache resize waits for the claim to bind",
					"pvc", pvc.Name, "phase", pvc.Status.Phase, "current", current.String(), "wanted", size.String())
				return nil
			}
			growFrom = current
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = size
		}
		return nil
	})
	if err != nil {
		// RBAC allows PVC updates, so a forbidden resize comes from the
		// admission check that the storage class allows expansion. Retrying
		// cannot fix it, and the rest of the workload can still be served.
		if !growFrom.IsZero() && apierrors.IsForbidden(err) {
			obs.cacheResizeFailure = fmt.Sprintf("resize pvc %s from %s to %s rejected: %v",
				pvc.Name, growFrom.String(), size.String(), err)
			log.Info("Weight cache resize rejected", "pvc", pvc.Name,
				"current", growFrom.String(), "wanted", size.String(), "error", err.Error())
			return nil
		}
		return fmt.Errorf("reconcile weight cache pvc %s/%s: %w", md.Namespace, pvc.Name, err)
	}
	obs.cacheResizeFailure = resizeFailure(pvc)
	switch {
	case result == controllerutil.OperationResultCreated:
		r.eventf(md, pvc, corev1.EventTypeNormal, eventCacheCreated, actionCreate,
			"created pvc %s (%s)", pvc.Name, size.String())
	case result == controllerutil.OperationResultUpdated && !growFrom.IsZero():
		r.eventf(md, pvc, corev1.EventTypeNormal, eventCacheResized, actionResize,
			"resized pvc %s from %s to %s", pvc.Name, growFrom.String(), size.String())
	}
	if result != controllerutil.OperationResultNone {
		log.Info("Reconciled weight cache PVC", "pvc", pvc.Name, "operation", result,
			"size", size.String(), "accessMode", mode)
	}
	return nil
}

// resizeFailure explains why a claim's resize is stuck, or returns "" when it
// is not.
func resizeFailure(pvc *corev1.PersistentVolumeClaim) string {
	for _, c := range pvc.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == corev1.PersistentVolumeClaimControllerResizeError || c.Type == corev1.PersistentVolumeClaimNodeResizeError {
			return fmt.Sprintf("resize pvc %s failed: %s: %s", pvc.Name, c.Type, c.Message)
		}
	}
	switch s := pvc.Status.AllocatedResourceStatuses[corev1.ResourceStorage]; s {
	case corev1.PersistentVolumeClaimControllerResizeInfeasible, corev1.PersistentVolumeClaimNodeResizeInfeasible:
		return fmt.Sprintf("resize pvc %s failed: %s", pvc.Name, s)
	}
	return ""
}
