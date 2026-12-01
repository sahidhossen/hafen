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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

var _ = Describe("Canary promotion and rollback", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		recorder   *events.FakeRecorder
		routerPods *fakeRouter
		md         *servingv1alpha1.ModelDeployment
		stableKey  types.NamespacedName
		canaryKey  types.NamespacedName
		now        time.Time
		podCount   int
	)

	newReconciler := func() {
		reconciler, recorder = newTestReconciler()
		reconciler.RouterMetrics = routerPods
		reconciler.Now = func() time.Time { return now }
	}

	reconcileOnce := func() reconcile.Result {
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	current := func() *servingv1alpha1.ModelDeployment {
		got := &servingv1alpha1.ModelDeployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), got)).To(Succeed())
		return got
	}

	getDeployment := func(key types.NamespacedName) *appsv1.Deployment {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		return dep
	}

	canaryGone := func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, canaryKey, &appsv1.Deployment{}))
	}

	// setReady stands in for the Deployment controller, which envtest does
	// not run.
	setReady := func(key types.NamespacedName) {
		dep := getDeployment(key)
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	// addCanaryPod stands in for the kubelet running a canary pod.
	addCanaryPod := func(ready bool, cs corev1.ContainerStatus) {
		podCount++
		pod := &corev1.Pod{
			Name: md.Name + "-canary-pod-" + string(rune('a'+podCount)), Namespace: namespace,
			Labels: map[string]string{labelModelDeployment: md.Name, labelVersion: versionCanary},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: "vllm"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed()) })
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		cs.Name = containerName
		pod.Status = corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			ContainerStatuses: []corev1.ContainerStatus{cs},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// startCanary runs the first reconciles: the workload is created, made
	// ready, and the first check takes the router baselines.
	startCanary := func() {
		reconcileOnce()
		setReady(stableKey)
		setReady(canaryKey)
		addCanaryPod(true, corev1.ContainerStatus{Ready: true})
		reconcileOnce()
		a := current().Status.Analysis
		Expect(a).NotTo(BeNil())
		Expect(a.Reason).To(Equal("InsufficientTraffic"))
		Expect(current().Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 80, CanaryWeight: 20}))
	}

	// check moves the clock one interval on, has the router report c and
	// runs one reconcile.
	check := func(c routerCounts) *servingv1alpha1.ModelDeployment {
		now = now.Add(time.Minute)
		routerPods.set("router-a", c)
		reconcileOnce()
		return current()
	}

	BeforeEach(func() {
		now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		md = &servingv1alpha1.ModelDeployment{Name: uniqueName("rollout"), Namespace: namespace, Spec: servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v1"},
			Rollout: &servingv1alpha1.RolloutSpec{
				Canary: &servingv1alpha1.CanarySpec{
					Model:  servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v2"},
					Weight: 20,
				},
				Analysis: &servingv1alpha1.AnalysisSpec{
					Interval:     &metav1.Duration{Duration: time.Minute},
					PromoteAfter: &metav1.Duration{Duration: 3 * time.Minute},
				},
			},
		}}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		routerPods = &fakeRouter{model: client.ObjectKeyFromObject(md)}
		routerPods.set("router-a", routerCounts{})
		newReconciler()
		stableKey = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		canaryKey = types.NamespacedName{Name: md.Name + "-canary", Namespace: namespace}
		DeferCleanup(func() {
			for _, key := range []types.NamespacedName{stableKey, canaryKey} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: namespace}))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: key.Name, Namespace: namespace}))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	})

	It("promotes a healthy canary after promoteAfter without touching the spec", func() {
		startCanary()

		By("checking only once per interval")
		now = now.Add(30 * time.Second)
		routerPods.set("router-a", routerCounts{requests: 20, fast: 20})
		Expect(reconcileOnce().RequeueAfter).To(Equal(30 * time.Second))
		Expect(current().Status.Analysis.LastCheck.Time).To(BeTemporally("==", now.Add(-30*time.Second)))

		got := check(routerCounts{requests: 20, fast: 20})
		Expect(got.Status.Analysis.Reason).To(Equal("Healthy"))
		Expect(got.Status.Analysis.ConsecutiveHealthy).To(Equal(int32(1)))
		c := meta.FindStatusCondition(got.Status.Conditions, conditionCanaryHealthy)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		check(routerCounts{requests: 40, fast: 40})
		check(routerCounts{requests: 60, fast: 60})
		Expect(canaryGone()).To(BeFalse())
		drainEvents(recorder)

		got = check(routerCounts{requests: 80, fast: 80})
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v2"))
		Expect(canaryGone()).To(BeTrue())
		Expect(got.Spec.Model.Revision).To(Equal("v1"), "the spec is never written")
		Expect(got.Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
		Expect(got.Status.Canary).To(BeNil())
		Expect(got.Status.Analysis).To(BeNil())
		Expect(got.Status.Stable.Revision).To(Equal("v2"))
		lr := got.Status.LastRollout
		Expect(lr).NotTo(BeNil())
		Expect(lr.Version).To(Equal("Qwen/Qwen3-0.6B@v2"))
		Expect(lr.Result).To(Equal(servingv1alpha1.RolloutPromoted))
		Expect(lr.Reason).To(Equal("Healthy"))
		Expect(lr.Message).To(ContainSubstring("healthy for 3m0s >= promoteAfter 3m0s"))
		Expect(lr.Time.Time).To(BeTemporally("==", now))
		Expect(got.Status.Phase).NotTo(Equal(servingv1alpha1.PhaseRollingOut))
		Expect(drainEvents(recorder)).To(ContainElements(
			HavePrefix("Normal Promoted promoted canary Qwen/Qwen3-0.6B@v2 to stable: p95 TTFT 95ms, error rate 0.00% over 20 requests"),
			HavePrefix("Normal CanaryRemoved removed canary deployment "+canaryKey.Name),
			HavePrefix("Normal WorkloadUpdated rolled stable to Qwen/Qwen3-0.6B@v2"),
		))

		By("keeping the promoted version while the canary spec is unchanged")
		now = now.Add(10 * time.Minute)
		reconcileOnce()
		Expect(canaryGone()).To(BeTrue())
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v2"))
	})

	// promote runs a canary through its analysis until it is promoted.
	promote := func() {
		startCanary()
		for i := 1; i <= 4; i++ {
			check(routerCounts{requests: 20 * i, fast: 20 * i})
		}
		Expect(current().Status.LastRollout.Result).To(Equal(servingv1alpha1.RolloutPromoted))
		Expect(canaryGone()).To(BeTrue())
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v2"))
		drainEvents(recorder)
	}

	updateSpec := func(edit func(*servingv1alpha1.ModelDeployment)) {
		latest := current()
		edit(latest)
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
	}

	// expectPodsUntouched reconciles and checks the stable Deployment
	// did not change.
	expectPodsUntouched := func() {
		before := getDeployment(stableKey)
		reconcileOnce()
		after := getDeployment(stableKey)
		Expect(after.Generation).To(Equal(before.Generation))
		Expect(after.Spec.Template.Annotations[annotationTemplateHash]).To(Equal(before.Spec.Template.Annotations[annotationTemplateHash]))
		Expect(after.Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v2"))
		Expect(canaryGone()).To(BeTrue())
		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring("WorkloadUpdated")))
	}

	It("records the replaced model and keeps the promotion when the canary weight changes or the canary is removed", func() {
		promote()
		lr := current().Status.LastRollout
		Expect(lr.PromotedSource).To(Equal("hf://Qwen/Qwen3-0.6B"))
		Expect(lr.PromotedRevision).To(Equal("v2"))
		Expect(lr.ReplacedSource).To(Equal("hf://Qwen/Qwen3-0.6B"))
		Expect(lr.ReplacedRevision).To(Equal("v1"))

		By("changing the canary weight")
		updateSpec(func(m *servingv1alpha1.ModelDeployment) { m.Spec.Rollout.Canary.Weight = 50 })
		expectPodsUntouched()
		Expect(current().Status.LastRollout).To(Equal(lr))

		By("removing the canary block without touching spec.model")
		updateSpec(func(m *servingv1alpha1.ModelDeployment) { m.Spec.Rollout.Canary = nil })
		expectPodsUntouched()
		got := current()
		Expect(got.Status.Stable.Revision).To(Equal("v2"))
		Expect(got.Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
		Expect(meta.FindStatusCondition(got.Status.Conditions, conditionCanaryHealthy)).To(BeNil())
	})

	It("leaves the pods alone when spec.model catches up with the promotion", func() {
		promote()
		// Validation rejects a canary equal to spec.model, so the user drops
		// it in the same edit.
		updateSpec(func(m *servingv1alpha1.ModelDeployment) {
			m.Spec.Model.Revision = "v2"
			m.Spec.Rollout.Canary = nil
		})
		expectPodsUntouched()
		Expect(current().Spec.Model.Revision).To(Equal("v2"))
	})

	It("rolls out a third model set in spec.model after a promotion", func() {
		promote()
		updateSpec(func(m *servingv1alpha1.ModelDeployment) {
			m.Spec.Model.Revision = "v3"
			m.Spec.Rollout.Canary = nil
		})
		reconcileOnce()
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v3"))
		Expect(drainEvents(recorder)).To(ContainElement(HavePrefix("Normal WorkloadUpdated rolled stable to Qwen/Qwen3-0.6B@v3")))
	})

	It("does not undo a promotion when a reconcile reads a copy from before the decision", func() {
		startCanary()
		for i := 1; i <= 3; i++ {
			check(routerCounts{requests: 20 * i, fast: 20 * i})
		}
		stale := current()
		Expect(stale.Status.LastRollout).To(BeNil())
		check(routerCounts{requests: 80, fast: 80})
		Expect(current().Status.LastRollout.Result).To(Equal(servingv1alpha1.RolloutPromoted))
		Expect(canaryGone()).To(BeTrue())

		By("reconciling from a cache that has not seen the decision yet")
		reconciler.Client = staleModelClient{Client: k8sClient, stale: stale}
		now = now.Add(time.Minute)
		reconcileOnce()
		Expect(canaryGone()).To(BeTrue(), "the decided canary must not come back")
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v2"))
		Expect(current().Status.LastRollout.Result).To(Equal(servingv1alpha1.RolloutPromoted))
	})

	It("rolls back on a latency breach, does not retry and starts over on a new canary spec", func() {
		startCanary()
		drainEvents(recorder)

		got := check(routerCounts{requests: 20, slow: 20})
		Expect(canaryGone()).To(BeTrue())
		Expect(got.Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
		Expect(got.Status.Phase).To(Equal(servingv1alpha1.PhaseRolledBack))
		Expect(got.Status.Stable.Revision).To(Equal("v1"))
		lr := got.Status.LastRollout
		Expect(lr.Result).To(Equal(servingv1alpha1.RolloutRolledBack))
		Expect(lr.Reason).To(Equal("TTFTExceeded"))
		Expect(lr.Message).To(Equal("p95 TTFT 2.425s > limit 800ms over 20 requests"))
		c := meta.FindStatusCondition(got.Status.Conditions, conditionCanaryHealthy)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("TTFTExceeded"))
		Expect(drainEvents(recorder)).To(ContainElements(
			"Warning RolledBack rolled back canary Qwen/Qwen3-0.6B@v2, TTFTExceeded: p95 TTFT 2.425s > limit 800ms over 20 requests",
			"Normal PhaseChanged RollingOut -> RolledBack, 1/1 stable replicas ready",
		))
		Expect(getDeployment(stableKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v1"))

		By("never retrying the same canary spec")
		for range 3 {
			check(routerCounts{requests: 20, slow: 20})
		}
		Expect(canaryGone()).To(BeTrue())
		Expect(current().Status.Phase).To(Equal(servingv1alpha1.PhaseRolledBack))

		By("not restarting the rolled back canary when its weight changes")
		latest := current()
		latest.Spec.Rollout.Canary.Weight = 30
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		reconcileOnce()
		Expect(canaryGone()).To(BeTrue())
		Expect(current().Status.Phase).To(Equal(servingv1alpha1.PhaseRolledBack))

		By("starting a new rollout with a fresh analysis on a new canary spec")
		oldHash := lr.CanaryHash
		latest = current()
		latest.Spec.Rollout.Canary.Model.Revision = "v3"
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		reconcileOnce()
		Expect(getDeployment(canaryKey).Spec.Template.Annotations).To(HaveKeyWithValue(annotationModelRevision, "v3"))
		reconcileOnce()
		got = current()
		Expect(got.Status.Phase).To(Equal(servingv1alpha1.PhaseRollingOut))
		Expect(got.Status.Analysis).NotTo(BeNil())
		Expect(got.Status.Analysis.CanaryHash).NotTo(Equal(oldHash))
		Expect(got.Status.Analysis.ConsecutiveHealthy).To(BeZero())
		Expect(got.Status.LastRollout.CanaryHash).To(Equal(oldHash), "the last rollout stays on record")
	})

	It("rolls back on an error rate breach", func() {
		startCanary()
		got := check(routerCounts{requests: 20, errors: 5, fast: 15})
		Expect(canaryGone()).To(BeTrue())
		Expect(got.Status.LastRollout.Reason).To(Equal("ErrorRateExceeded"))
		Expect(got.Status.LastRollout.Message).To(Equal("error rate 25.00% (5 of 20 requests) > limit 2%"))
		Expect(meta.FindStatusCondition(got.Status.Conditions, conditionCanaryHealthy).Reason).To(Equal("ErrorRateExceeded"))
	})

	It("rolls back a crash looping canary", func() {
		reconcileOnce()
		setReady(stableKey)
		addCanaryPod(false, corev1.ContainerStatus{
			RestartCount: 2,
			State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		})
		reconcileOnce()
		got := current()
		Expect(canaryGone()).To(BeTrue())
		Expect(got.Status.Phase).To(Equal(servingv1alpha1.PhaseRolledBack))
		Expect(got.Status.LastRollout.Reason).To(Equal("CrashLooping"))
		Expect(got.Status.LastRollout.Message).To(Equal("canary pod crash looping, 2 restarts"))
	})

	It("keeps the analysis across an operator restart", func() {
		startCanary()
		check(routerCounts{requests: 20, fast: 20})
		check(routerCounts{requests: 40, fast: 40})
		Expect(current().Status.Analysis.HealthyFor.Duration).To(Equal(time.Minute))

		By("restarting with no router baselines in memory")
		newReconciler()
		got := check(routerCounts{requests: 60, fast: 60})
		Expect(got.Status.Analysis.Reason).To(Equal("InsufficientTraffic"), "the first check after a restart only takes baselines")
		Expect(got.Status.Analysis.HealthyFor.Duration).To(Equal(time.Minute))
		Expect(got.Status.Analysis.ConsecutiveHealthy).To(Equal(int32(2)))

		check(routerCounts{requests: 80, fast: 80})
		Expect(canaryGone()).To(BeFalse())
		got = check(routerCounts{requests: 100, fast: 100})
		Expect(canaryGone()).To(BeTrue())
		Expect(got.Status.LastRollout.Result).To(Equal(servingv1alpha1.RolloutPromoted))
	})
})

// staleModelClient serves a fixed copy of one ModelDeployment, like an
// informer cache that has not caught up with a status write yet.
type staleModelClient struct {
	client.Client
	stale *servingv1alpha1.ModelDeployment
}

func (c staleModelClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if md, ok := obj.(*servingv1alpha1.ModelDeployment); ok && key == client.ObjectKeyFromObject(c.stale) {
		c.stale.DeepCopyInto(md)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
