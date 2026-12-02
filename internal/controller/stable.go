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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

func (r *ModelDeploymentReconciler) reconcileStable(ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed) error {
	model := stableModel(md)
	serving := md
	if model != md.Spec.Model {
		serving = md.DeepCopy()
		serving.Spec.Model = model
	}
	profile, err := hafenruntime.ForStable(serving)
	if err != nil {
		return fmt.Errorf("build stable runtime profile for %s/%s: %w", md.Namespace, md.Name, err)
	}
	dep, err := r.reconcileDeployment(ctx, md, model, versionStable, profile,
		func(dep *appsv1.Deployment) int32 { return desiredReplicas(md, dep) })
	if err != nil {
		return err
	}
	obs.stable = dep
	if err := r.reconcileService(ctx, md, versionStable); err != nil {
		return err
	}
	if !scalingEnabled(md) {
		// Cold starts are only timed in reconcileScaling, so a pending one
		// would otherwise be timed from its scale up until scaling is back.
		r.coldStarts.forget(client.ObjectKeyFromObject(md))
		return nil
	}
	return r.reconcileScaling(ctx, md, dep, profile, obs)
}

func (r *ModelDeploymentReconciler) reconcileDeployment(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, model servingv1alpha1.ModelSource,
	version string, p hafenruntime.Profile, replicas func(*appsv1.Deployment) int32,
) (*appsv1.Deployment, error) {
	var download *hafenruntime.Download
	if r.WeightDownloaderImage != "" {
		d, err := hafenruntime.NewDownload(model, r.WeightDownloaderImage)
		if err != nil {
			return nil, fmt.Errorf("build %s weight download for %s/%s: %w", version, md.Namespace, md.Name, err)
		}
		download = &d
	}
	tpl, err := podTemplate(md, model, version, p, download)
	if err != nil {
		return nil, fmt.Errorf("build %s pod template for %s/%s: %w", version, md.Namespace, md.Name, err)
	}

	dep := &appsv1.Deployment{Name: versionName(md, version), Namespace: md.Namespace}
	var oldHash string
	var oldReplicas int32
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		if dep.Labels == nil {
			dep.Labels = map[string]string{}
		}
		maps.Copy(dep.Labels, versionLabels(md, version))
		if err := controllerutil.SetControllerReference(md, dep, r.Scheme); err != nil {
			return err
		}
		if dep.CreationTimestamp.IsZero() {
			dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: selectorLabels(md, version)}
		}
		oldHash = dep.Spec.Template.Annotations[annotationTemplateHash]
		if dep.Spec.Replicas != nil {
			oldReplicas = *dep.Spec.Replicas
		}
		dep.Spec.Replicas = new(replicas(dep))
		dep.Spec.Strategy = deploymentStrategy(md)

		// The API server fills in defaults on the template, so comparing it
		// field by field would see a change on every reconcile. The hash of
		// our own inputs decides instead, which also means manual edits to
		// the template are not reverted until the inputs change.
		if dep.Spec.Template.Annotations[annotationTemplateHash] != tpl.Annotations[annotationTemplateHash] {
			dep.Spec.Template = tpl
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile deployment %s/%s: %w", md.Namespace, dep.Name, err)
	}
	r.recordDeploymentEvent(md, dep, result, model, version, oldHash, oldReplicas)
	if result != controllerutil.OperationResultNone {
		logf.FromContext(ctx).Info("Reconciled model Deployment", "deployment", dep.Name, "operation", result,
			"version", version, "image", p.Image, "replicas", *dep.Spec.Replicas,
			"templateHash", tpl.Annotations[annotationTemplateHash])
	}
	return dep, nil
}

func (r *ModelDeploymentReconciler) reconcileService(ctx context.Context, md *servingv1alpha1.ModelDeployment, version string) error {
	svc := &corev1.Service{Name: versionName(md, version), Namespace: md.Namespace}
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if svc.Labels == nil {
			svc.Labels = map[string]string{}
		}
		maps.Copy(svc.Labels, versionLabels(md, version))
		if err := controllerutil.SetControllerReference(md, svc, r.Scheme); err != nil {
			return err
		}
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Selector = selectorLabels(md, version)
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       portName,
			Port:       servicePort,
			TargetPort: intstr.FromString(portName),
			Protocol:   corev1.ProtocolTCP,
		}}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reconcile service %s/%s: %w", md.Namespace, svc.Name, err)
	}
	if result == controllerutil.OperationResultCreated {
		r.eventf(md, svc, corev1.EventTypeNormal, eventServiceCreated, actionCreate,
			"created service %s on port %d for the %s version", svc.Name, servicePort, version)
	}
	if result != controllerutil.OperationResultNone {
		logf.FromContext(ctx).Info("Reconciled model Service", "service", svc.Name, "operation", result, "version", version)
	}
	return nil
}

// recordDeploymentEvent reports a created Deployment, or an updated one whose
// pods change, with the model version and replica counts behind it.
func (r *ModelDeploymentReconciler) recordDeploymentEvent(
	md *servingv1alpha1.ModelDeployment, dep *appsv1.Deployment, result controllerutil.OperationResult,
	model servingv1alpha1.ModelSource, version, oldHash string, oldReplicas int32,
) {
	replicas := *dep.Spec.Replicas
	switch result {
	case controllerutil.OperationResultCreated:
		reason := eventWorkloadCreated
		if version == versionCanary {
			reason = eventCanaryCreated
		}
		r.eventf(md, dep, corev1.EventTypeNormal, reason, actionCreate,
			"created %s deployment %s for %s with %d replicas", version, dep.Name, modelVersion(model), replicas)
	case controllerutil.OperationResultUpdated:
		newHash := dep.Spec.Template.Annotations[annotationTemplateHash]
		switch {
		case newHash != oldHash:
			r.eventf(md, dep, corev1.EventTypeNormal, eventWorkloadUpdated, actionUpdate,
				"rolled %s to %s, template %s -> %s, %d replicas", version, modelVersion(model), oldHash, newHash, replicas)
		case replicas != oldReplicas:
			r.eventf(md, dep, corev1.EventTypeNormal, eventWorkloadUpdated, actionUpdate,
				"set %s replicas %d -> %d", version, oldReplicas, replicas)
		}
	}
}
