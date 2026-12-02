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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
)

// conflictRequeueDelay is short because a conflict clears as soon as the
// cache catches up with the write that caused it.
const conflictRequeueDelay = time.Second

// ModelDeploymentReconciler reconciles a ModelDeployment object
type ModelDeploymentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Recorder emits Kubernetes events for the decisions the reconciler makes.
	Recorder events.EventRecorder
	// RouterEndpoint is the shared router URL reported as every
	// ModelDeployment's endpoint.
	RouterEndpoint string
	// Metrics scrapes model pods. Nil means a metrics.Client with defaults.
	Metrics MetricsSource
	// Pending reports the requests the router holds and routes. Nil
	// disables scale to zero, since nothing could scale the model back up;
	// only tests leave it nil.
	Pending PendingSource
	// RouterMetrics scrapes the router pods for the canary analysis. Nil
	// leaves the analysis with pod health only, so a canary can be rolled
	// back but never promoted; only tests leave it nil.
	RouterMetrics RouterMetricsSource
	// WeightDownloaderImage runs the init container that downloads the
	// model into the weight cache. Empty leaves the cache as it is, for
	// caches filled ahead of time and for the mock runtime in e2e tests.
	WeightDownloaderImage string
	// ScaleInterval is how often a ModelDeployment whose replica count can
	// change is revisited. Zero means DefaultScaleInterval.
	ScaleInterval time.Duration
	// ZeroScaleInterval is how often a ModelDeployment at zero replicas is
	// revisited. Zero means DefaultZeroScaleInterval.
	ZeroScaleInterval time.Duration
	// ScaleDownDelay is how long demand must stay lower before one stable
	// pod is removed. Zero means scaler.DefaultScaleDownDelay.
	ScaleDownDelay time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	// ModelMetrics records cold starts and drops a deleted model's series.
	// Nil records nothing.
	ModelMetrics *modelmetrics.Recorder

	counters       tickMemory[map[types.UID]float64]
	routerRequests tickMemory[map[string]map[string]float64]
	missingQueue   tickMemory[map[types.UID]bool]
	baselines      routerBaselines
	rollouts       rolloutMemory
	// coldStarts holds when the stable version was scaled from zero, until
	// its first pod is ready.
	coldStarts tickMemory[time.Time]
}

// The reconciler never writes a ModelDeployment's spec or metadata, only its
// status. The finalizers update lets it set blockOwnerDeletion on owner
// references when the OwnerReferencesPermissionEnforcement admission plugin is on.
// Deployments and Services are deleted only to remove a canary that left the spec.
// +kubebuilder:rbac:groups=serving.hafen.dev,resources=modeldeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=serving.hafen.dev,resources=modeldeployments/status,verbs=update
// +kubebuilder:rbac:groups=serving.hafen.dev,resources=modeldeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the cluster state toward the ModelDeployment spec.
func (r *ModelDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	md := &servingv1alpha1.ModelDeployment{}
	if err := r.Get(ctx, req.NamespacedName, md); err != nil {
		if apierrors.IsNotFound(err) {
			r.counters.forget(req.NamespacedName)
			r.routerRequests.forget(req.NamespacedName)
			r.missingQueue.forget(req.NamespacedName)
			r.baselines.forget(req.NamespacedName)
			r.rollouts.forget(req.NamespacedName)
			r.coldStarts.forget(req.NamespacedName)
			if r.ModelMetrics != nil {
				// The collector may still Record this model after the
				// Forget; that is harmless, since its next tick no longer
				// lists the model and forgets the series again.
				r.ModelMetrics.ForgetModel(req.Namespace, req.Name)
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get modeldeployment %s: %w", req.NamespacedName, err)
	}
	if !md.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	r.rollouts.restore(md)

	obs := &observed{}
	stepErr := r.reconcileWorkload(ctx, md, obs)
	// A conflict only means our cached copy is stale; retry with a fresh
	// read instead of logging an error and backing off.
	if apierrors.IsConflict(stepErr) {
		return ctrl.Result{RequeueAfter: conflictRequeueDelay}, nil
	}

	requeue, statusErr := r.updateStatus(ctx, md, obs, stepErr)
	if stepErr != nil {
		if statusErr != nil {
			logf.FromContext(ctx).Error(statusErr, "Failed to record reconcile error in status")
		}
		return ctrl.Result{}, stepErr
	}
	if statusErr != nil {
		if apierrors.IsConflict(statusErr) {
			return ctrl.Result{RequeueAfter: conflictRequeueDelay}, nil
		}
		return ctrl.Result{}, statusErr
	}
	if tick := r.nextScaleTick(obs.scaling); scalingEnabled(md) && (requeue <= 0 || requeue > tick) {
		requeue = tick
	}
	if d := obs.analysisRequeue; d > 0 && (requeue <= 0 || requeue > d) {
		requeue = d
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *ModelDeploymentReconciler) reconcileWorkload(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed,
) error {
	for _, step := range []func(context.Context, *servingv1alpha1.ModelDeployment, *observed) error{
		r.reconcileWeightCache,
		r.analyzeCanary,
		r.reconcileStable,
		r.reconcileCanary,
	} {
		if err := step(ctx, md, obs); err != nil {
			return err
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Every status write would otherwise trigger another reconcile, and
		// the scaling state changes on most ticks; the scale interval
		// requeue drives the loop instead.
		For(&servingv1alpha1.ModelDeployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.PersistentVolumeClaim{}).
		// Deployment status changes also run a scaling tick. That only
		// scrapes sooner; Decide keys on time, not on how often it runs.
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Named("modeldeployment").
		Complete(r)
}
