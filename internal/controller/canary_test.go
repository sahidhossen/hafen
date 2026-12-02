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
	"errors"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

var _ = Describe("Canary Deployment and Service", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		recorder   *events.FakeRecorder
		md         *servingv1alpha1.ModelDeployment
		stableKey  types.NamespacedName
		canaryKey  types.NamespacedName
	)

	reconcileOnce := func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		Expect(err).NotTo(HaveOccurred())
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

	getService := func(key types.NamespacedName) *corev1.Service {
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		return svc
	}

	// setReady stands in for the Deployment controller and the kubelet,
	// which envtest does not run.
	setReady := func(key types.NamespacedName, ready int32) {
		dep := getDeployment(key)
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation,
			Replicas:           1,
			UpdatedReplicas:    1,
			ReadyReplicas:      ready,
			AvailableReplicas:  ready,
		}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	BeforeEach(func() {
		reconciler, recorder = newTestReconciler()
		md = &servingv1alpha1.ModelDeployment{Name: uniqueName("canary"), Namespace: namespace, Spec: servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v1"},
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 1, Memory: new(resource.MustParse("16Gi"))},
			Rollout: &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{
				Model:  servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v2"},
				Weight: 20,
			}},
		}}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		stableKey = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		canaryKey = types.NamespacedName{Name: md.Name + "-canary", Namespace: namespace}
		// envtest has no garbage collector, so owned objects are removed here.
		DeferCleanup(func() {
			for _, key := range []types.NamespacedName{stableKey, canaryKey} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: namespace}))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: key.Name, Namespace: namespace}))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	})

	It("builds the canary from the stable builders with its own selector", func() {
		reconcileOnce()

		stable, canary := getDeployment(stableKey), getDeployment(canaryKey)
		owner := canary.OwnerReferences
		Expect(owner).To(HaveLen(1))
		Expect(owner[0].UID).To(Equal(md.UID))
		Expect(canary.Labels).To(HaveKeyWithValue("hafen.dev/version", "canary"))
		Expect(canary.Spec.Selector.MatchLabels).To(Equal(map[string]string{
			"hafen.dev/model-deployment": md.Name, "hafen.dev/version": "canary",
		}))
		Expect(*canary.Spec.Replicas).To(Equal(int32(1)))
		Expect(canary.Spec.Strategy).To(Equal(stable.Spec.Strategy))

		tpl := canary.Spec.Template
		Expect(tpl.Annotations).To(HaveKeyWithValue("hafen.dev/model-revision", "v2"))
		Expect(tpl.Spec.Volumes).To(Equal(stable.Spec.Template.Spec.Volumes), "same weight cache")
		c, s := tpl.Spec.Containers[0], stable.Spec.Template.Spec.Containers[0]
		Expect(c.Args[0]).To(Equal("/models/hf/Qwen/Qwen3-0.6B/v2"))
		Expect(tpl.Spec.InitContainers).To(HaveLen(1))
		Expect(tpl.Spec.InitContainers[0].Env).To(ContainElement(
			corev1.EnvVar{Name: "MODEL_PATH", Value: "/models/hf/Qwen/Qwen3-0.6B/v2"}), "the canary downloads its own version")
		Expect(c.Resources).To(Equal(s.Resources))
		Expect(c.StartupProbe).To(Equal(s.StartupProbe))
		Expect(c.ReadinessProbe).To(Equal(s.ReadinessProbe))
		Expect(c.LivenessProbe).To(Equal(s.LivenessProbe))
		Expect(c.Lifecycle).To(Equal(s.Lifecycle))
		Expect(tpl.Spec.TerminationGracePeriodSeconds).To(Equal(stable.Spec.Template.Spec.TerminationGracePeriodSeconds))
		Expect(c.VolumeMounts).To(Equal(s.VolumeMounts))

		stableSvc, canarySvc := getService(stableKey), getService(canaryKey)
		Expect(canarySvc.Spec.Ports).To(Equal(stableSvc.Spec.Ports))
		for _, sel := range []map[string]string{stable.Spec.Selector.MatchLabels, stableSvc.Spec.Selector} {
			Expect(labels.SelectorFromSet(sel).Matches(labels.Set(tpl.Labels))).To(BeFalse(), "stable selector matches canary pods")
		}
		for _, sel := range []map[string]string{canary.Spec.Selector.MatchLabels, canarySvc.Spec.Selector} {
			Expect(labels.SelectorFromSet(sel).Matches(labels.Set(stable.Spec.Template.Labels))).To(BeFalse(), "canary selector matches stable pods")
		}

		Expect(drainEvents(recorder)).To(ContainElement(
			"Normal CanaryCreated created canary deployment " + canaryKey.Name + " for Qwen/Qwen3-0.6B@v2 with 1 replicas"))
		got := current().Status
		Expect(got.Canary).To(Equal(&servingv1alpha1.VersionStatus{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v2"}))
		Expect(got.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
	})

	It("shifts traffic once the canary is ready and resets it when the canary is removed", func() {
		reconcileOnce()
		setReady(stableKey, 1)
		reconcileOnce()
		got := current().Status
		Expect(got.Phase).To(Equal(servingv1alpha1.PhaseRollingOut))
		Expect(got.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}), "canary not ready yet")

		drainEvents(recorder)
		setReady(canaryKey, 1)
		reconcileOnce()
		got = current().Status
		Expect(got.Canary.ReadyReplicas).To(Equal(int32(1)))
		Expect(got.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 80, CanaryWeight: 20}))
		Expect(drainEvents(recorder)).To(ConsistOf(
			"Normal CanaryReady canary Qwen/Qwen3-0.6B@v2 ready with 1/1 replicas, traffic stable 80 / canary 20"))

		setReady(canaryKey, 0)
		reconcileOnce()
		Expect(current().Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}), "canary lost its ready pod")
		setReady(canaryKey, 1)
		reconcileOnce()
		Expect(current().Status.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 80, CanaryWeight: 20}))
		drainEvents(recorder)

		latest := current()
		latest.Spec.Rollout = nil
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		reconcileOnce()

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, canaryKey, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, canaryKey, &corev1.Service{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, stableKey, &appsv1.Deployment{})).To(Succeed())
		got = current().Status
		Expect(got.Canary).To(BeNil())
		Expect(got.Traffic).To(Equal(servingv1alpha1.TrafficStatus{StableWeight: 100}))
		Expect(got.Phase).To(Equal(servingv1alpha1.PhaseReady))
		Expect(drainEvents(recorder)).To(ContainElements(
			"Normal CanaryRemoved removed canary deployment "+canaryKey.Name+" for Qwen/Qwen3-0.6B@v2 with 1/1 replicas ready",
			"Normal PhaseChanged RollingOut -> Ready, 1/1 stable replicas ready"))

		reconcileOnce()
		Expect(drainEvents(recorder)).To(BeEmpty(), "removing an absent canary is a no-op")
	})

	It("rolls an existing canary to a new revision without recreating it", func() {
		reconcileOnce()
		drainEvents(recorder)

		latest := current()
		latest.Spec.Rollout.Canary.Model.Revision = "v3"
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		reconcileOnce()

		got := drainEvents(recorder)
		Expect(got).To(ContainElement(HavePrefix("Normal WorkloadUpdated rolled canary to Qwen/Qwen3-0.6B@v3, template ")))
		Expect(got).NotTo(ContainElement(ContainSubstring("CanaryCreated")))
		Expect(getDeployment(canaryKey).Spec.Template.Annotations).To(HaveKeyWithValue("hafen.dev/model-revision", "v3"))
	})

	It("scales the canary to zero with the stable version and back", func() {
		latest := current()
		latest.Spec.Scaling = &servingv1alpha1.ScalingSpec{MinReplicas: new(int32(0)), MaxReplicas: new(int32(2))}
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		reconciler.Metrics = &fakeMetrics{loads: map[string]vllmLoad{}, errs: map[string]error{}}
		reconciler.Pending = &fakePending{}
		reconcileOnce()
		Expect(*getDeployment(canaryKey).Spec.Replicas).To(Equal(int32(1)))

		// Stands in for the scaler deciding to scale the idle stable to zero.
		stable := getDeployment(stableKey)
		stable.Spec.Replicas = new(int32(0))
		Expect(k8sClient.Update(ctx, stable)).To(Succeed())
		drainEvents(recorder)
		reconcileOnce()
		Expect(*getDeployment(stableKey).Spec.Replicas).To(BeZero())
		Expect(*getDeployment(canaryKey).Spec.Replicas).To(BeZero())
		Expect(drainEvents(recorder)).To(ContainElement("Normal WorkloadUpdated set canary replicas 1 -> 0"))

		reconciler.Pending = &fakePending{n: 3}
		reconcileOnce()
		Expect(*getDeployment(stableKey).Spec.Replicas).To(Equal(int32(1)), "held requests wake the stable version")
		Expect(*getDeployment(canaryKey).Spec.Replicas).To(Equal(int32(1)))
	})
})

func TestComputeStatusUnobservedCanary(t *testing.T) {
	md := &servingv1alpha1.ModelDeployment{
		Spec: servingv1alpha1.ModelDeploymentSpec{
			Rollout: &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{Weight: 10}},
		},
		Status: servingv1alpha1.ModelDeploymentStatus{
			Canary:  &servingv1alpha1.VersionStatus{Source: "hf://m", Revision: "v2", Replicas: 1, ReadyReplicas: 1},
			Traffic: servingv1alpha1.TrafficStatus{StableWeight: 90, CanaryWeight: 10},
		},
	}
	r := &ModelDeploymentReconciler{}
	st, _ := r.computeStatus(md, &observed{}, errors.New("get canary: boom"), time.Now())

	want := &servingv1alpha1.VersionStatus{Source: "hf://m", Revision: "v2", Replicas: 1}
	if *st.Canary != *want {
		t.Errorf("canary = %+v, want %+v", *st.Canary, *want)
	}
	if st.Traffic != (servingv1alpha1.TrafficStatus{StableWeight: 100}) {
		t.Errorf("traffic = %+v, want stable 100 / canary 0", st.Traffic)
	}
	if md.Status.Canary.ReadyReplicas != 1 {
		t.Error("computeStatus changed the stored status")
	}
}

func TestTrafficSplit(t *testing.T) {
	withCanary := func(weight int32) *servingv1alpha1.ModelDeployment {
		return &servingv1alpha1.ModelDeployment{Spec: servingv1alpha1.ModelDeploymentSpec{
			Rollout: &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{Weight: weight}},
		}}
	}
	tests := []struct {
		name   string
		md     *servingv1alpha1.ModelDeployment
		canary *servingv1alpha1.VersionStatus
		want   servingv1alpha1.TrafficStatus
	}{
		{name: "no canary", md: &servingv1alpha1.ModelDeployment{}, want: servingv1alpha1.TrafficStatus{StableWeight: 100}},
		{name: "canary not observed yet", md: withCanary(10), want: servingv1alpha1.TrafficStatus{StableWeight: 100}},
		{
			name: "canary not ready", md: withCanary(10), canary: &servingv1alpha1.VersionStatus{Replicas: 1},
			want: servingv1alpha1.TrafficStatus{StableWeight: 100},
		},
		{
			name: "canary ready", md: withCanary(10), canary: &servingv1alpha1.VersionStatus{Replicas: 1, ReadyReplicas: 1},
			want: servingv1alpha1.TrafficStatus{StableWeight: 90, CanaryWeight: 10},
		},
		{
			name: "canary removed from spec", md: &servingv1alpha1.ModelDeployment{},
			canary: &servingv1alpha1.VersionStatus{ReadyReplicas: 1}, want: servingv1alpha1.TrafficStatus{StableWeight: 100},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := trafficSplit(tt.md, tt.canary); got != tt.want {
				t.Errorf("trafficSplit() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
