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
	"k8s.io/apimachinery/pkg/api/resource"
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

func (r *ModelDeploymentReconciler) reconcileWeightCache(ctx context.Context, md *servingv1alpha1.ModelDeployment) error {
	log := logf.FromContext(ctx)
	size, class, mode := cacheSettings(md)

	pvc := &corev1.PersistentVolumeClaim{
		Name: weightCacheName(md.Name), Namespace: md.Namespace,
	}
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
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = size
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reconcile weight cache pvc %s/%s: %w", md.Namespace, pvc.Name, err)
	}
	if result != controllerutil.OperationResultNone {
		log.Info("Reconciled weight cache PVC", "pvc", pvc.Name, "operation", result,
			"size", size.String(), "accessMode", mode)
	}
	return nil
}
