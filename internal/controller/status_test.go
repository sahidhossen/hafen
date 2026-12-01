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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const testRouterEndpoint = "http://router.test.svc/v1"

var _ = Describe("ModelDeployment status", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		md         *servingv1alpha1.ModelDeployment
		stableKey  types.NamespacedName
	)

	reconcileMD := func() (reconcile.Result, error) {
		return reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
	}

	reconcileOnce := func() reconcile.Result {
		res, err := reconcileMD()
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	getMD := func() *servingv1alpha1.ModelDeployment {
		current := &servingv1alpha1.ModelDeployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), current)).To(Succeed())
		return current
	}

	condition := func(current *servingv1alpha1.ModelDeployment, condType string) metav1.Condition {
		c := meta.FindStatusCondition(current.Status.Conditions, condType)
		Expect(c).NotTo(BeNil(), "condition %s", condType)
		return *c
	}

	expectCondition := func(current *servingv1alpha1.ModelDeployment, condType string, status metav1.ConditionStatus, reason string) {
		c := condition(current, condType)
		Expect(c.Status).To(Equal(status), "condition %s: %s", condType, c.Message)
		Expect(c.Reason).To(Equal(reason), "condition %s", condType)
		Expect(c.ObservedGeneration).To(Equal(current.Generation), "condition %s", condType)
	}

	// setDeploymentStatus stands in for the Deployment controller and the
	// kubelet, which envtest does not run.
	setDeploymentStatus := func(replicas, updated, ready, available int32) {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, stableKey, dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation,
			Replicas:           replicas,
			UpdatedReplicas:    updated,
			ReadyReplicas:      ready,
			AvailableReplicas:  available,
		}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	deletePVC := func(key types.NamespacedName) {
		Eventually(func(g Gomega) {
			pvc := &corev1.PersistentVolumeClaim{}
			err := k8sClient.Get(ctx, key, pvc)
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			pvc.Finalizers = nil
			g.Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))).To(Succeed())
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, pvc))).To(BeTrue())
		}).Should(Succeed())
	}

	create := func(spec servingv1alpha1.ModelDeploymentSpec) {
		md = &servingv1alpha1.ModelDeployment{Name: uniqueName("status"), Namespace: namespace, Spec: spec}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		stableKey = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		// envtest has no garbage collector, so owned objects are removed here.
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			deletePVC(types.NamespacedName{Name: md.Name + "-weights", Namespace: namespace})
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	}

	defaultSpec := func() servingv1alpha1.ModelDeploymentSpec {
		return servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
		}
	}

	BeforeEach(func() {
		reconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), RouterEndpoint: testRouterEndpoint}
	})

	It("moves from Pending through Loading to Ready", func() {
		create(defaultSpec())

		By("reporting Pending before any pod exists")
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "a Pending deployment is checked again at the cold start timeout")
		Expect(res.RequeueAfter).To(BeNumerically("<=", 180*time.Second))
		current := getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhasePending))
		Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
		Expect(current.Status.Endpoint).To(Equal(testRouterEndpoint))
		Expect(current.Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
		Expect(current.Status.Stable).To(Equal(servingv1alpha1.VersionStatus{Source: "hf://Qwen/Qwen3-0.6B", Revision: "main"}))
		expectCondition(current, conditionReady, metav1.ConditionFalse, reasonReplicasNotReady)
		expectCondition(current, conditionProgressing, metav1.ConditionTrue, reasonRolloutInProgress)
		expectCondition(current, conditionDegraded, metav1.ConditionFalse, reasonReconcileSucceeded)

		By("reporting Loading while pods exist but none is ready")
		setDeploymentStatus(1, 1, 0, 0)
		reconcileOnce()
		current = getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseLoading))
		Expect(current.Status.Stable.Replicas).To(Equal(int32(1)))
		Expect(current.Status.Stable.ReadyReplicas).To(BeZero())
		expectCondition(current, conditionProgressing, metav1.ConditionTrue, reasonRolloutInProgress)

		By("reporting Ready once a pod is ready")
		setDeploymentStatus(1, 1, 1, 1)
		res = reconcileOnce()
		Expect(res.RequeueAfter).To(BeZero())
		current = getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseReady))
		Expect(current.Status.Stable.ReadyReplicas).To(Equal(int32(1)))
		expectCondition(current, conditionReady, metav1.ConditionTrue, reasonReplicasReady)
		Expect(condition(current, conditionReady).Message).To(Equal("1/1 stable replicas ready"))
		expectCondition(current, conditionProgressing, metav1.ConditionFalse, reasonRolloutComplete)
		expectCondition(current, conditionDegraded, metav1.ConditionFalse, reasonReconcileSucceeded)
	})

	It("does not write the status when nothing changed", func() {
		create(defaultSpec())
		reconcileOnce()
		setDeploymentStatus(1, 1, 1, 1)
		reconcileOnce()
		before := getMD().ResourceVersion

		reconcileOnce()
		reconcileOnce()
		Expect(getMD().ResourceVersion).To(Equal(before))
	})

	It("follows spec changes with observedGeneration", func() {
		create(defaultSpec())
		reconcileOnce()
		setDeploymentStatus(1, 1, 1, 1)
		reconcileOnce()
		Expect(getMD().Status.ObservedGeneration).To(Equal(int64(1)))

		current := getMD()
		current.Spec.Model.Revision = "v2"
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		Expect(current.Generation).To(Equal(int64(2)))
		reconcileOnce()

		current = getMD()
		Expect(current.Status.ObservedGeneration).To(Equal(int64(2)))
		Expect(current.Status.Stable.Revision).To(Equal("v2"))
		// The Deployment controller has not seen the new template yet.
		expectCondition(current, conditionProgressing, metav1.ConditionTrue, reasonRolloutInProgress)
		expectCondition(current, conditionReady, metav1.ConditionTrue, reasonReplicasReady)
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseReady))
	})

	It("reports Failed past the cold start timeout and restarts the clock on a spec change", func() {
		spec := defaultSpec()
		spec.Scaling = &servingv1alpha1.ScalingSpec{ColdStartTimeout: &metav1.Duration{Duration: 2 * time.Second}}
		create(spec)
		reconcileOnce()
		setDeploymentStatus(1, 1, 0, 0)

		Eventually(func(g Gomega) {
			_, err := reconcileMD()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(getMD().Status.Phase).To(Equal(servingv1alpha1.PhaseFailed))
		}).WithTimeout(10 * time.Second).Should(Succeed())
		current := getMD()
		expectCondition(current, conditionReady, metav1.ConditionFalse, reasonColdStartTimeoutExceeded)
		Expect(condition(current, conditionReady).Message).To(ContainSubstring("2s coldStartTimeout"))
		expectCondition(current, conditionDegraded, metav1.ConditionFalse, reasonReconcileSucceeded)

		By("fixing the spec, which rolls a new template")
		current.Spec.Engine = &servingv1alpha1.EngineSpec{Args: []string{"--max-model-len=2048"}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileOnce()
		setDeploymentStatus(1, 1, 0, 0)
		res := reconcileOnce()

		current = getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseLoading))
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		expectCondition(current, conditionReady, metav1.ConditionFalse, reasonReplicasNotReady)
		expectCondition(current, conditionProgressing, metav1.ConditionTrue, reasonRolloutInProgress)
	})

	It("reports a failed reconcile step as Degraded and returns the error", func() {
		create(defaultSpec())
		// A Service controlled by another object cannot be adopted.
		other := &corev1.ConfigMap{Name: uniqueName("owner"), Namespace: namespace}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, other)).To(Succeed()) })
		svc := &corev1.Service{
			Name: stableKey.Name, Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: other.Name, UID: other.UID, Controller: new(true),
			}},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
		}
		Expect(k8sClient.Create(ctx, svc)).To(Succeed())

		_, err := reconcileMD()
		Expect(err).To(HaveOccurred())

		current := getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseFailed))
		expectCondition(current, conditionDegraded, metav1.ConditionTrue, reasonReconcileError)
		Expect(condition(current, conditionDegraded).Message).To(Equal(err.Error()))

		By("clearing Degraded once the reconcile succeeds")
		Expect(k8sClient.Delete(ctx, svc)).To(Succeed())
		reconcileOnce()
		current = getMD()
		expectCondition(current, conditionDegraded, metav1.ConditionFalse, reasonReconcileSucceeded)
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhasePending))
	})

	Context("when the weight cache cannot grow", func() {
		bindPVC := func() *corev1.PersistentVolumeClaim {
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: md.Name + "-weights", Namespace: namespace}, pvc)).To(Succeed())
			pvc.Status.Phase = corev1.ClaimBound
			pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}
			Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
			return pvc
		}

		growCache := func() {
			current := getMD()
			current.Spec.Cache.Size = new(resource.MustParse("30Gi"))
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
		}

		createWithClass := func(allowExpansion bool) {
			class := &storagev1.StorageClass{
				Name:                 uniqueName("class"),
				Provisioner:          "example.com/fake",
				AllowVolumeExpansion: new(allowExpansion),
			}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, class)).To(Succeed()) })
			spec := defaultSpec()
			spec.Cache = &servingv1alpha1.CacheSpec{StorageClassName: new(class.Name)}
			create(spec)
			reconcileOnce()
		}

		It("reports CacheResizeFailed when the storage class does not allow expansion", func() {
			createWithClass(false)
			bindPVC()
			growCache()
			reconcileOnce()

			current := getMD()
			expectCondition(current, conditionDegraded, metav1.ConditionTrue, reasonCacheResizeFailed)
			Expect(condition(current, conditionDegraded).Message).To(ContainSubstring("from 20Gi to 30Gi"))
			Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseFailed))

			By("staying Ready while a pod serves, with Degraded only as a condition")
			setDeploymentStatus(1, 1, 1, 1)
			reconcileOnce()
			current = getMD()
			Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseReady))
			expectCondition(current, conditionReady, metav1.ConditionTrue, reasonReplicasReady)
			expectCondition(current, conditionDegraded, metav1.ConditionTrue, reasonCacheResizeFailed)
		})

		It("reports CacheResizeFailed when the claim has a resize error", func() {
			createWithClass(true)
			pvc := bindPVC()
			pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
				Type:    corev1.PersistentVolumeClaimControllerResizeError,
				Status:  corev1.ConditionTrue,
				Message: "volume backend refused the new size",
			}}
			Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
			reconcileOnce()

			current := getMD()
			expectCondition(current, conditionDegraded, metav1.ConditionTrue, reasonCacheResizeFailed)
			Expect(condition(current, conditionDegraded).Message).To(ContainSubstring("volume backend refused the new size"))
		})
	})
})

func TestReadyCondition(t *testing.T) {
	tests := []struct {
		name       string
		desired    int32
		ready      int32
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{name: "no pod ready", desired: 2, ready: 0, wantStatus: metav1.ConditionFalse, wantReason: reasonReplicasNotReady},
		{name: "one pod ready", desired: 2, ready: 1, wantStatus: metav1.ConditionTrue, wantReason: reasonReplicasReady},
		{name: "scaled to zero", desired: 0, ready: 0, wantStatus: metav1.ConditionTrue, wantReason: reasonScaledToZero},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := &appsv1.Deployment{
				Spec:   appsv1.DeploymentSpec{Replicas: new(tt.desired)},
				Status: appsv1.DeploymentStatus{ReadyReplicas: tt.ready},
			}
			got := readyCondition(dep)
			if got.Status != tt.wantStatus || got.Reason != tt.wantReason {
				t.Errorf("readyCondition() = %s/%s, want %s/%s", got.Status, got.Reason, tt.wantStatus, tt.wantReason)
			}
		})
	}
}
