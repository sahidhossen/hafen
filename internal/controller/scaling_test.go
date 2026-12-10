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
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
)

// fakeMetrics serves a vLLM load or an error per pod name. With queueMetric
// set it serves a custom runtime that exposes only that queue gauge, and with
// empty set as well no series at all, as TEI does before its first request.
type fakeMetrics struct {
	mu          sync.Mutex
	model       string
	queueMetric string
	empty       bool
	loads       map[string]vllmLoad
	errs        map[string]error
}

func (f *fakeMetrics) set(pod string, l vllmLoad) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads[pod] = l
	delete(f.errs, pod)
}

func (f *fakeMetrics) fail(pod string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[pod] = errors.New("connection refused")
}

func (f *fakeMetrics) ScrapeAll(_ context.Context, targets []metrics.Target, _ int) []metrics.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]metrics.Result, len(targets))
	for i, t := range targets {
		out[i].Target = t
		if err := f.errs[t.Name]; err != nil {
			out[i].Err = err
			continue
		}
		if f.queueMetric == "" {
			out[i].Sample = vllmSample(f.model, f.loads[t.Name])
			continue
		}
		body := fmt.Appendf(nil, "%s %g\n", f.queueMetric, f.loads[t.Name].waiting)
		if f.empty {
			body = nil
		}
		sample, err := metrics.Parse(body, "")
		if err != nil {
			panic(err)
		}
		out[i].Sample = sample
	}
	return out
}

type fakePending struct {
	n        int64
	requests map[string]map[string]float64
	inFlight float64
	err      error
}

func (f *fakePending) Load(context.Context, types.NamespacedName) (RouterLoad, error) {
	return RouterLoad{Pending: f.n, Requests: f.requests, InFlight: f.inFlight}, f.err
}

var _ = Describe("Stable autoscaling", func() {
	const (
		namespace = "default"
		interval  = 50 * time.Millisecond
		zeroTick  = 20 * time.Millisecond
	)

	var (
		reconciler *ModelDeploymentReconciler
		recorder   *events.FakeRecorder
		source     *fakeMetrics
		pending    *fakePending
		now        time.Time
		md         *servingv1alpha1.ModelDeployment
		stableKey  types.NamespacedName
	)

	newReconciler := func() {
		reconciler, recorder = newTestReconciler()
		reconciler.Metrics = source
		reconciler.Pending = pending
		reconciler.ScaleInterval = interval
		reconciler.ZeroScaleInterval = zeroTick
		reconciler.Now = func() time.Time { return now }
	}

	BeforeEach(func() {
		source = &fakeMetrics{loads: map[string]vllmLoad{}, errs: map[string]error{}}
		pending = &fakePending{}
		now = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		newReconciler()
	})

	reconcileOnce := func() reconcile.Result {
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	advance := func(d time.Duration) { now = now.Add(d) }

	getMD := func() *servingv1alpha1.ModelDeployment {
		current := &servingv1alpha1.ModelDeployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), current)).To(Succeed())
		return current
	}

	replicas := func() int32 {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, stableKey, dep)).To(Succeed())
		return *dep.Spec.Replicas
	}

	// setDeploymentStatus stands in for the Deployment controller.
	setDeploymentStatus := func(n int32) {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, stableKey, dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
		}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	// addPodReady stands in for the scheduler and the kubelet: it creates a
	// running stable pod with the given readiness.
	addPodReady := func(name string, l vllmLoad, ready bool) {
		pod := &corev1.Pod{
			Name: md.Name + "-" + name, Namespace: namespace, Labels: selectorLabels(md, versionStable),
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: "vllm"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed()) })
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: fmt.Sprintf("10.0.0.%d", len(source.loads)+len(source.errs)+1),
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now(),
			}},
		}
		if ready {
			pod.Status.Conditions[0].Status = corev1.ConditionTrue
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		source.set(pod.Name, l)
	}

	addPod := func(name string, l vllmLoad) { addPodReady(name, l, true) }

	setLoad := func(name string, l vllmLoad) { source.set(md.Name+"-"+name, l) }

	deletePod := func(name string) {
		Expect(k8sClient.Delete(ctx, &corev1.Pod{Name: md.Name + "-" + name, Namespace: namespace})).To(Succeed())
	}

	createSpec := func(spec servingv1alpha1.ModelDeploymentSpec) {
		md = &servingv1alpha1.ModelDeployment{
			Name: uniqueName("scale"), Namespace: namespace, Spec: spec,
		}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		source.model = md.Name
		stableKey = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			pvc := &corev1.PersistentVolumeClaim{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: md.Name + "-weights", Namespace: namespace}, pvc); err == nil {
				pvc.Finalizers = nil
				Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	}

	create := func(s servingv1alpha1.ScalingSpec) {
		createSpec(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
			Scaling: &s,
		})
	}

	createCustom := func(s servingv1alpha1.ScalingSpec) {
		source.queueMetric = "te_queue_size"
		createSpec(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeCustom,
			Model:   servingv1alpha1.ModelSource{Source: "hf://BAAI/bge-small-en-v1.5"},
			Engine:  &servingv1alpha1.EngineSpec{Image: "ghcr.io/huggingface/tei:1.8", QueueDepthMetric: source.queueMetric},
			Scaling: &s,
		})
	}

	scaling := func() *servingv1alpha1.ScalingStatus {
		st := getMD().Status.Scaling
		Expect(st).NotTo(BeNil())
		return st
	}

	scaleEvents := func() []string {
		var out []string
		for _, e := range drainEvents(recorder) {
			for _, reason := range []string{eventScaledUp, eventScaledDown, eventScaledToZero, eventScaledFromZero} {
				if strings.HasPrefix(e, "Normal "+reason+" ") {
					out = append(out, e)
				}
			}
		}
		return out
	}

	It("scales up at once on queue depth and shows Scaling until the pods exist", func() {
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(4)), TargetQueueDepth: new(int32(5))})
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(Equal(interval))
		Expect(replicas()).To(Equal(int32(1)))
		addPod("a", vllmLoad{waiting: 14, running: 2, requests: 3})
		setDeploymentStatus(1)
		drainEvents(recorder)

		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)))
		Expect(scaleEvents()).To(ConsistOf("Normal ScaledUp queue depth 14 over target 5 needs 3, replicas 1 -> 3"))
		current := getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseScaling))
		st := current.Status.Scaling
		Expect(*st.DesiredReplicas).To(Equal(int32(3)))
		Expect(st.LastDecision.Reason).To(Equal("ScaleUp"))
		Expect(st.LastScaleTime.Time).To(BeTemporally("==", now))
		Expect(st.LastTrafficTime.Time).To(BeTemporally("==", now))

		setDeploymentStatus(3)
		reconcileOnce()
		Expect(getMD().Status.Phase).To(Equal(servingv1alpha1.PhaseReady))
		Expect(replicas()).To(Equal(int32(3)), "the live count is kept, not reset to minReplicas")
	})

	It("waits the scale down delay, across an operator restart, before removing one pod", func() {
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(4)), TargetQueueDepth: new(int32(5))})
		reconcileOnce()
		addPod("a", vllmLoad{waiting: 15})
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)))
		addPod("b", vllmLoad{})
		addPod("c", vllmLoad{})
		setLoad("a", vllmLoad{})
		setDeploymentStatus(3)
		drainEvents(recorder)

		start := now.Add(time.Second)
		advance(time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)))
		Expect(scaling().BelowSince.Time).To(BeTemporally("==", start))

		// A new reconciler has no memory of its own; the delay continues
		// from the status.
		newReconciler()
		advance(4 * time.Minute)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)))
		st := scaling()
		Expect(st.BelowSince.Time).To(BeTemporally("==", start))
		Expect(st.LastDecision.Reason).To(Equal("Hold"))
		Expect(st.LastDecision.Message).To(ContainSubstring("below 3 replicas for 4m0s of 5m0s"))

		advance(time.Minute)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(2)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledDown queue depth 0 over target 5 needs 0, clamped to [1, 4], below 3 replicas for 5m0s >= 5m0s, replicas 3 -> 2"))
		st = scaling()
		Expect(*st.DesiredReplicas).To(Equal(int32(2)))
		Expect(st.LastScaleTime.Time).To(BeTemporally("==", now))
	})

	It("uses the configured scale down delay instead of the default", func() {
		reconciler.ScaleDownDelay = 20 * time.Second
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(4)), TargetQueueDepth: new(int32(5))})
		reconcileOnce()
		addPod("a", vllmLoad{waiting: 10})
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(2)))
		addPod("b", vllmLoad{})
		setLoad("a", vllmLoad{})
		setDeploymentStatus(2)
		drainEvents(recorder)

		advance(time.Second)
		reconcileOnce()
		advance(19 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(2)))
		Expect(scaling().LastDecision.Message).To(ContainSubstring("below 2 replicas for 19s of 20s"))

		advance(time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledDown queue depth 0 over target 5 needs 0, clamped to [1, 4], below 2 replicas for 20s >= 20s, replicas 2 -> 1"))
	})

	It("scales to zero after the idle time, stays at zero, and scales from zero on router pending", func() {
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{requests: 10})
		setDeploymentStatus(1)
		reconcileOnce()
		drainEvents(recorder)

		advance(30 * time.Second)
		setLoad("a", vllmLoad{requests: 11})
		reconcileOnce()
		Expect(scaling().LastTrafficTime.Time).To(BeTemporally("==", now), "a rising request counter is traffic")

		advance(45 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)), "only 45s since the last request")

		advance(15 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(BeZero())
		Expect(scaleEvents()).To(ConsistOf("Normal ScaledToZero no traffic for 1m0s >= scaleToZeroAfter 1m0s, replicas 1 -> 0"))

		deletePod("a")
		setDeploymentStatus(0)
		for range 3 {
			advance(time.Hour)
			Expect(reconcileOnce().RequeueAfter).To(Equal(zeroTick), "a model at zero is checked often for held requests")
		}
		Expect(replicas()).To(BeZero())
		Expect(scaleEvents()).To(BeEmpty())
		current := getMD()
		Expect(current.Status.Phase).To(Equal(servingv1alpha1.PhaseReady))
		ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
		Expect(ready.Reason).To(Equal(reasonScaledToZero))
		Expect(*current.Status.Scaling.DesiredReplicas).To(BeZero())

		pending.n = 2
		Expect(reconcileOnce().RequeueAfter).To(BeNumerically(">", zeroTick))
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledFromZero no pods, queue depth 0 + 2 held in the router over target 5 needs 1, replicas 0 -> 1"))
		current = getMD()
		Expect(current.Status.Phase).NotTo(Equal(servingv1alpha1.PhaseReady), "no pod serves the model yet")
		Expect(*current.Status.Scaling.DesiredReplicas).To(Equal(int32(1)))
	})

	It("records the cold start from the scale from zero decision to the first ready pod", func() {
		reg := prometheus.NewRegistry()
		rec, err := modelmetrics.NewRecorder(reg)
		Expect(err).NotTo(HaveOccurred())
		reconciler.ModelMetrics = rec
		coldStart := func() []float64 {
			families, err := reg.Gather()
			Expect(err).NotTo(HaveOccurred())
			var out []float64
			for _, f := range families {
				if f.GetName() == modelmetrics.MetricColdStart {
					for _, m := range f.GetMetric() {
						out = append(out, m.GetGauge().GetValue())
					}
				}
			}
			return out
		}
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("warm", vllmLoad{})
		setDeploymentStatus(1)
		for range 10 {
			if replicas() == 0 {
				break
			}
			advance(30 * time.Second)
			reconcileOnce()
		}
		Expect(replicas()).To(BeZero(), "an idle model scales to zero")
		deletePod("warm")
		setDeploymentStatus(0)
		reconcileOnce()
		Expect(coldStart()).To(BeEmpty(), "scaling to zero is not a cold start")

		pending.n = 1
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)))
		advance(40 * time.Second)
		addPodReady("a", vllmLoad{}, false)
		reconcileOnce()
		Expect(coldStart()).To(BeEmpty(), "no pod is ready yet")

		advance(5 * time.Second)
		deletePod("a")
		addPod("b", vllmLoad{waiting: 1})
		reconcileOnce()
		Expect(coldStart()).To(ConsistOf(45.0))

		advance(time.Minute)
		reconcileOnce()
		Expect(coldStart()).To(ConsistOf(45.0), "a warm model keeps the last cold start")

		Expect(k8sClient.Delete(ctx, md)).To(Succeed())
		reconcileOnce()
		Expect(coldStart()).To(BeEmpty(), "a deleted model loses its series")
	})

	It("keeps a custom runtime with router traffic and no queue awake, and scales it to zero once traffic stops", func() {
		createCustom(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{})
		setDeploymentStatus(1)
		routed := 10.0
		pending.requests = map[string]map[string]float64{"router-a": {"stable": routed}}
		reconcileOnce()
		drainEvents(recorder)

		for range 4 {
			advance(30 * time.Second)
			routed += 5
			pending.requests = map[string]map[string]float64{"router-a": {"stable": routed}}
			reconcileOnce()
			Expect(replicas()).To(Equal(int32(1)), "the router routed requests since the last tick")
			Expect(scaling().LastTrafficTime.Time).To(BeTemporally("==", now))
		}
		Expect(scaleEvents()).To(BeEmpty())

		advance(30 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)), "only 30s since the last routed request")

		advance(30 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(BeZero())
		Expect(scaleEvents()).To(ConsistOf("Normal ScaledToZero no traffic for 1m0s >= scaleToZeroAfter 1m0s, replicas 1 -> 0"))
	})

	It("keeps a custom runtime awake through a long request in flight with no completions", func() {
		createCustom(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{})
		setDeploymentStatus(1)
		pending.requests = map[string]map[string]float64{"router-a": {"stable": 10}}
		pending.inFlight = 1
		reconcileOnce()
		drainEvents(recorder)

		for range 4 {
			advance(30 * time.Second)
			reconcileOnce()
			Expect(replicas()).To(Equal(int32(1)), "a request is still in flight")
		}
		Expect(scaleEvents()).To(BeEmpty())

		pending.inFlight = 0
		advance(30 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)), "only 30s since the request was last seen in flight")
		advance(30 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(BeZero())
	})

	It("warns once per pod when the queue metric is missing, apart from failed scrapes", func() {
		queueEvents := func() []string {
			var out []string
			for _, e := range drainEvents(recorder) {
				if strings.HasPrefix(e, "Warning "+eventQueueMetricMissing+" ") {
					out = append(out, e)
				}
			}
			return out
		}
		createCustom(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(3))})
		reconcileOnce()
		By("serving no series at all, as TEI does before its first request")
		source.empty = true
		addPod("a", vllmLoad{waiting: 40})
		addPod("b", vllmLoad{waiting: 40})
		setDeploymentStatus(2)
		reconcileOnce()
		Expect(queueEvents()).To(BeEmpty(), "an empty scrape is a server that has not served yet")

		By("serving a metric name that differs from engine.queueDepthMetric")
		source.empty = false
		source.queueMetric = "te_queue_depth"
		advance(interval)
		reconcileOnce()
		Expect(queueEvents()).To(ConsistOf("Warning QueueMetricMissing pods " + md.Name + "-a, " + md.Name +
			"-b expose no te_queue_size series, so their queue depth counts as 0"))
		Expect(replicas()).To(Equal(int32(1)), "a missing queue counts as empty")

		for range 2 {
			advance(interval)
			reconcileOnce()
		}
		Expect(queueEvents()).To(BeEmpty(), "warned once, not on every tick")

		By("failing the scrape, which is not a missing metric")
		source.fail(md.Name + "-a")
		advance(interval)
		reconcileOnce()
		setLoad("a", vllmLoad{waiting: 40})
		advance(interval)
		reconcileOnce()
		Expect(queueEvents()).To(BeEmpty(), "a failed scrape neither clears nor repeats the warning")

		By("exposing the metric, which clears the warning")
		source.queueMetric = "te_queue_size"
		advance(interval)
		reconcileOnce()
		Expect(queueEvents()).To(BeEmpty())
		Expect(replicas()).To(Equal(int32(3)), "the queue counts once the metric is there")

		By("losing the metric again, which warns again")
		source.queueMetric = "te_queue_depth"
		advance(interval)
		reconcileOnce()
		Expect(queueEvents()).To(HaveLen(1))
	})

	It("does not scale to zero while the router cannot be read", func() {
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{})
		setDeploymentStatus(1)
		reconcileOnce()
		drainEvents(recorder)

		pending.err = errors.New("no ready router pods match app.kubernetes.io/component=router in hafen-system")
		for range 3 {
			advance(time.Hour)
			reconcileOnce()
		}
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(BeEmpty())
		Expect(scaling().LastDecision).To(Equal(servingv1alpha1.ScalingDecision{
			Reason: reasonRouterReadFailed,
			Message: "not scaling to zero without the router pending count (no ready router pods match " +
				"app.kubernetes.io/component=router in hafen-system), replicas stay at 1",
		}))

		pending.err = nil
		reconcileOnce()
		Expect(replicas()).To(BeZero(), "the idle time still counts once the router answers")
	})

	It("stays at zero while the router cannot be read and scales up on the routers that answer", func() {
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(3)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{})
		setDeploymentStatus(1)
		reconcileOnce()
		advance(2 * time.Minute)
		reconcileOnce()
		Expect(replicas()).To(BeZero())
		deletePod("a")
		setDeploymentStatus(0)
		drainEvents(recorder)

		pending.err = errors.New("scrape 2 of 2 router pods failed")
		for range 3 {
			advance(time.Minute)
			Expect(reconcileOnce().RequeueAfter).To(Equal(zeroTick), "a failed read is retried on the next short tick")
		}
		Expect(replicas()).To(BeZero())
		Expect(scaleEvents()).To(BeEmpty())

		pending.n, pending.err = 1, errors.New("scrape 1 of 2 router pods failed")
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledFromZero no pods, queue depth 0 + 1 held in the router over target 5 needs 1, replicas 0 -> 1"))
	})

	It("scales a burst of held requests from zero to the pods it needs in one step", func() {
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(3)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconcileOnce()
		addPod("a", vllmLoad{})
		setDeploymentStatus(1)
		reconcileOnce()
		advance(2 * time.Minute)
		reconcileOnce()
		Expect(replicas()).To(BeZero())
		deletePod("a")
		setDeploymentStatus(0)
		drainEvents(recorder)

		pending.n = 12
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledFromZero no pods, queue depth 0 + 12 held in the router over target 5 needs 3, replicas 0 -> 3"))

		setDeploymentStatus(0)
		advance(30 * time.Second)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(3)), "loading pods are kept while the router still holds the burst")
		Expect(scaleEvents()).To(BeEmpty())
	})

	It("decides without a pod that fails to scrape and never scales down on partial data", func() {
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(4)), TargetQueueDepth: new(int32(5))})
		reconcileOnce()
		addPod("a", vllmLoad{waiting: 10})
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(2)))
		addPod("b", vllmLoad{})
		setLoad("a", vllmLoad{})
		setDeploymentStatus(2)
		drainEvents(recorder)

		source.fail(md.Name + "-b")
		for range 3 {
			advance(10 * time.Minute)
			reconcileOnce()
		}
		Expect(replicas()).To(Equal(int32(2)))
		Expect(scaleEvents()).To(BeEmpty())
		Expect(scaling().LastDecision).To(Equal(servingv1alpha1.ScalingDecision{
			Reason:  reasonPartialScrape,
			Message: "scrape failed for 1 of 2 ready pods, not scaling down on partial data, replicas stay at 2",
		}))

		setLoad("a", vllmLoad{waiting: 18})
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(4)), "the pods that answered are enough to scale up")
		Expect(scaleEvents()).To(ConsistOf("Normal ScaledUp queue depth 18 over target 5 needs 4, replicas 2 -> 4"))
	})

	It("ignores pods that are not ready, so they never block a scale down", func() {
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(4)), TargetQueueDepth: new(int32(5))})
		reconcileOnce()
		addPod("a", vllmLoad{waiting: 10})
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(2)))
		addPod("b", vllmLoad{})
		addPodReady("crashing", vllmLoad{}, false)
		source.fail(md.Name + "-crashing")
		setLoad("a", vllmLoad{})
		setDeploymentStatus(2)
		drainEvents(recorder)

		advance(time.Second)
		reconcileOnce()
		advance(5 * time.Minute)
		reconcileOnce()
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(ConsistOf(
			"Normal ScaledDown queue depth 0 over target 5 needs 0, clamped to [1, 4], below 2 replicas for 5m0s >= 5m0s, replicas 2 -> 1"))
	})

	It("never scales to zero without a router pending source", func() {
		create(servingv1alpha1.ScalingSpec{
			MinReplicas: new(int32(0)), MaxReplicas: new(int32(2)),
			ScaleToZeroAfter: &metav1.Duration{Duration: time.Minute},
		})
		reconciler.Pending = nil
		reconcileOnce()
		addPod("a", vllmLoad{requests: 10})
		setDeploymentStatus(1)
		drainEvents(recorder)

		for range 3 {
			advance(time.Hour)
			reconcileOnce()
		}
		Expect(replicas()).To(Equal(int32(1)))
		Expect(scaleEvents()).To(BeEmpty())
		Expect(scaling().LastDecision).To(Equal(servingv1alpha1.ScalingDecision{
			Reason:  reasonNoPendingSource,
			Message: "not scaling to zero without a router pending source to scale back, replicas stay at 1",
		}))
	})

	It("leaves a fixed replica count alone and clears the scaling status", func() {
		create(servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(2))})
		reconcileOnce()
		Expect(getMD().Status.Scaling).NotTo(BeNil())

		current := getMD()
		current.Spec.Scaling.MaxReplicas = new(int32(1))
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		addPod("a", vllmLoad{waiting: 50})
		setDeploymentStatus(1)
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(BeZero())
		Expect(replicas()).To(Equal(int32(1)))
		Expect(getMD().Status.Scaling).To(BeNil())
	})
})
