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
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
	"github.com/sahidhossen/hafen/internal/scaler"
)

const (
	// DefaultScaleInterval is how often a ModelDeployment whose replica count
	// can change is scraped and its replica count decided.
	DefaultScaleInterval = 15 * time.Second

	// DefaultZeroScaleInterval is how often a ModelDeployment at zero
	// replicas is revisited. The router holds a request until a pod is
	// ready, so this bounds the delay it adds to every cold start.
	DefaultZeroScaleInterval = 2 * time.Second

	// scrapeConcurrency bounds the scrapes in flight for one ModelDeployment.
	scrapeConcurrency = 8

	// coldStartSlack is how far past its coldStartTimeout a cold start is
	// still recorded. The first ready pod is seen on the Deployment status
	// reconcile, so a real cold start overshoots the timeout by little.
	coldStartSlack = 30 * time.Second

	eventScaledUp       = "ScaledUp"
	eventScaledDown     = "ScaledDown"
	eventScaledToZero   = "ScaledToZero"
	eventScaledFromZero = "ScaledFromZero"

	eventQueueMetricMissing = "QueueMetricMissing"
	actionScale             = "Scale"

	reasonPartialScrape    = "PartialScrape"
	reasonNoPendingSource  = "NoPendingSource"
	reasonRouterReadFailed = "RouterReadFailed"
)

// MetricsSource scrapes the metrics endpoints of model pods.
// *metrics.Client implements it.
type MetricsSource interface {
	ScrapeAll(ctx context.Context, targets []metrics.Target, concurrency int) []metrics.Result
}

// RouterLoad is what the router pods report for one ModelDeployment on one tick.
type RouterLoad struct {
	// Pending is the number of requests held because no pod can serve them
	// yet, summed over the router pods that answered.
	Pending int64
	// Requests holds the request counter of each router pod that answered,
	// keyed by pod name and then by model version.
	Requests map[string]map[string]float64
	// InFlight is the number of requests being proxied to the model, summed
	// over the router pods that answered.
	InFlight float64
	// Unanswered names the router pods that exist but did not answer.
	Unanswered []string
}

// PendingSource reports what the router pods see for a ModelDeployment: the
// requests they hold because no pod can serve them yet and the requests they
// routed to it.
type PendingSource interface {
	Load(ctx context.Context, md types.NamespacedName) (RouterLoad, error)
}

var defaultMetricsSource MetricsSource = &metrics.Client{}

// tickMemory keeps a value per ModelDeployment from one scaling tick to the
// next, such as the request counters, to tell whether traffic arrived in
// between. It lives in memory only: after an operator restart the first tick
// has nothing to compare against, so traffic shows only through running,
// waiting and pending requests until the second tick, which at worst delays
// scale to zero by one interval.
type tickMemory[V any] struct {
	mu sync.Mutex
	m  map[types.NamespacedName]V
}

func (c *tickMemory[V]) get(key types.NamespacedName) V {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[key]
}

// set replaces the value of key, which drops pods that are gone.
func (c *tickMemory[V]) set(key types.NamespacedName, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[types.NamespacedName]V{}
	}
	c.m[key] = v
}

func (c *tickMemory[V]) forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

// scalingEnabled reports whether the replica count of md can change. The
// API server defaults spec.scaling to minReplicas = maxReplicas = 1, a fixed
// count that needs no scraping.
func scalingEnabled(md *servingv1alpha1.ModelDeployment) bool {
	p := scalingPolicy(md)
	return p.MinReplicas == 0 || p.MaxReplicas > p.MinReplicas
}

func (r *ModelDeploymentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ModelDeploymentReconciler) scaleInterval() time.Duration {
	if r.ScaleInterval > 0 {
		return r.ScaleInterval
	}
	return DefaultScaleInterval
}

func (r *ModelDeploymentReconciler) zeroScaleInterval() time.Duration {
	if r.ZeroScaleInterval > 0 {
		return r.ZeroScaleInterval
	}
	return DefaultZeroScaleInterval
}

// nextScaleTick returns when md is next scraped, sooner while it sits at zero
// replicas so a request the router holds is noticed quickly.
func (r *ModelDeploymentReconciler) nextScaleTick(st *servingv1alpha1.ScalingStatus) time.Duration {
	if st != nil && st.DesiredReplicas != nil && *st.DesiredReplicas == 0 {
		return r.zeroScaleInterval()
	}
	return r.scaleInterval()
}

func (r *ModelDeploymentReconciler) metricsSource() MetricsSource {
	if r.Metrics != nil {
		return r.Metrics
	}
	return defaultMetricsSource
}

func int32Value(p *int32, def int32) int32 {
	if p == nil {
		return def
	}
	return *p
}

func scalingPolicy(md *servingv1alpha1.ModelDeployment) scaler.Policy {
	s := md.Spec.Scaling
	if s == nil {
		s = &servingv1alpha1.ScalingSpec{}
	}
	// The fallbacks match the CRD defaults, for objects stored before a
	// default existed.
	p := scaler.Policy{
		MinReplicas:            int32Value(s.MinReplicas, 1),
		MaxReplicas:            int32Value(s.MaxReplicas, 1),
		TargetQueueDepth:       int32Value(s.TargetQueueDepth, 5),
		MaxKVCacheUsagePercent: int32Value(s.MaxKVCacheUsagePercent, 80),
		ScaleToZeroAfter:       15 * time.Minute,
	}
	if s.ScaleToZeroAfter != nil {
		p.ScaleToZeroAfter = s.ScaleToZeroAfter.Duration
	}
	return p
}

func scalerState(st *servingv1alpha1.ScalingStatus) scaler.State {
	if st == nil {
		return scaler.State{}
	}
	return scaler.State{LastTrafficTime: st.LastTrafficTime.Time, BelowSince: st.BelowSince.Time}
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// scrapeStable scrapes the ready stable pods of md and returns how many there are.
func (r *ModelDeploymentReconciler) scrapeStable(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, p hafenruntime.Profile,
) ([]podScrape, int32, error) {
	scrapes, ready, err := scrapeReady(ctx, r, r.metricsSource(), md, versionStable, p)
	log := logf.FromContext(ctx)
	for _, ps := range scrapes {
		if ps.err != nil {
			log.Info("Failed to scrape ready model pod, deciding without it", "pod", ps.pod, "error", ps.err.Error())
		}
	}
	return scrapes, ready, err
}

// scrapeReady scrapes the ready pods of one version of md and returns how
// many there are.
func scrapeReady(
	ctx context.Context, reader client.Reader, source MetricsSource,
	md *servingv1alpha1.ModelDeployment, version string, p hafenruntime.Profile,
) ([]podScrape, int32, error) {
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(md.Namespace),
		client.MatchingLabels(selectorLabels(md, version))); err != nil {
		return nil, 0, fmt.Errorf("list %s pods of %s/%s: %w", version, md.Namespace, md.Name, err)
	}
	var ready int32
	var targets []metrics.Target
	var uids []types.UID
	for i := range pods.Items {
		pod := &pods.Items[i]
		// A pod that is not ready, such as one still loading or crash
		// looping, has no load to report; scraping it would only turn its
		// failures into partial data that blocks scale down.
		if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || !podReady(pod) {
			continue
		}
		ready++
		targets = append(targets, metrics.Target{
			Name: pod.Name,
			URL:  "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(p.Port))) + p.MetricsPath,
		})
		uids = append(uids, pod.UID)
	}
	if len(targets) == 0 {
		return nil, ready, nil
	}
	results := source.ScrapeAll(ctx, targets, scrapeConcurrency)
	scrapes := make([]podScrape, len(results))
	for i, res := range results {
		scrapes[i] = podScrape{uid: uids[i], pod: res.Target.Name, sample: res.Sample, err: res.Err}
	}
	return scrapes, ready, nil
}

// reconcileScaling scrapes the stable pods, decides the replica count and
// applies it to dep. It records the outcome in obs.scaling.
func (r *ModelDeploymentReconciler) reconcileScaling(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, dep *appsv1.Deployment, p hafenruntime.Profile, obs *observed,
) error {
	key := client.ObjectKeyFromObject(md)
	scrapes, ready, err := r.scrapeStable(ctx, md, p)
	if err != nil {
		return err
	}
	r.observeColdStart(md, ready)
	names, filter := metricNames(md.Spec.Runtime, p.Metrics), metricFilter(md)
	sig := buildSignals(scrapes, names, filter, r.counters.get(key))
	r.reportQueueMetric(ctx, md, scrapes, names, filter)

	signals := sig.signals
	signals.Replicas = deploymentReplicas(dep)
	signals.ReadyReplicas = ready
	var pendingErr error
	routerReqs := r.routerRequests.get(key)
	if r.Pending != nil {
		// On a partial failure the pods that answered still count: pending
		// requests they report are real demand. At zero replicas a lower
		// count is impossible, so a failure there only waits for the next tick.
		var load RouterLoad
		load, pendingErr = r.Pending.Load(ctx, key)
		if err := pendingErr; err != nil {
			logf.FromContext(ctx).Info("Failed to read router pending requests, deciding on the pods that answered",
				"pending", load.Pending, "error", err.Error())
		}
		signals.RouterPending = load.Pending
		// Custom runtimes may expose no request counter, so a fast model
		// that never queues shows its traffic only through the router.
		var routed bool
		routed, routerReqs = routerTraffic(routerReqs, load)
		signals.TrafficSeen = signals.TrafficSeen || routed
	}

	prev := md.Status.Scaling
	state := scalerState(prev)
	now := r.now()
	policy := scalingPolicy(md)
	policy.ScaleDownDelay = r.ScaleDownDelay
	decision := scaler.Decide(policy, signals, state, now)
	if r.Pending == nil && decision.Replicas == 0 {
		// Without the router's pending count nothing can bring the model
		// back from zero, so zero is never chosen.
		floor := max(policy.MinReplicas, 1)
		change := fmt.Sprintf("replicas stay at %d", floor)
		if signals.Replicas != floor {
			change = fmt.Sprintf("replicas %d -> %d", signals.Replicas, floor)
		}
		decision = scaler.Decision{
			Replicas: floor,
			Reason:   reasonNoPendingSource,
			Message:  fmt.Sprintf("not scaling to zero without a router pending source to scale back, %s", change),
			State:    decision.State,
		}
	}
	if pendingErr != nil && decision.Replicas == 0 && signals.Replicas > 0 {
		// A router that did not answer may hold requests for the model, and
		// at zero nothing would serve them until the router is read again.
		held := decision.State
		held.BelowSince = state.BelowSince
		decision = scaler.Decision{
			Replicas: signals.Replicas,
			Reason:   reasonRouterReadFailed,
			Message: fmt.Sprintf("not scaling to zero without the router pending count (%v), replicas stay at %d",
				pendingErr, signals.Replicas),
			State: held,
		}
	}
	if sig.failed > 0 && decision.Replicas < signals.Replicas {
		// The pods that did not answer may be the busy ones, so a lower
		// count could be wrong. Scaling up stays allowed: the pods that did
		// answer already prove the demand.
		held := decision.State
		held.BelowSince = state.BelowSince
		decision = scaler.Decision{
			Replicas: signals.Replicas,
			Reason:   reasonPartialScrape,
			Message: fmt.Sprintf("scrape failed for %d of %d ready pods, not scaling down on partial data, replicas stay at %d",
				sig.failed, len(scrapes), signals.Replicas),
			State: held,
		}
	}

	st := &servingv1alpha1.ScalingStatus{
		DesiredReplicas: new(decision.Replicas),
		LastTrafficTime: statusTime(decision.State.LastTrafficTime),
		BelowSince:      statusTime(decision.State.BelowSince),
		LastDecision:    servingv1alpha1.ScalingDecision{Reason: string(decision.Reason), Message: decision.Message},
	}
	if prev != nil {
		st.LastScaleTime = prev.LastScaleTime
	}
	obs.scaling = st

	from := signals.Replicas
	if decision.Replicas == 0 {
		// A cold start that never got a ready pod has no duration.
		r.coldStarts.forget(key)
	}
	if decision.Replicas == from {
		r.counters.set(key, sig.counters)
		r.routerRequests.set(key, routerReqs)
		return nil
	}
	dep.Spec.Replicas = new(decision.Replicas)
	if err := r.Update(ctx, dep); err != nil {
		return fmt.Errorf("scale deployment %s/%s to %d: %w", dep.Namespace, dep.Name, decision.Replicas, err)
	}
	// Counters are kept only once the tick is applied, so a failed update
	// does not swallow the traffic the retry should see.
	r.counters.set(key, sig.counters)
	r.routerRequests.set(key, routerReqs)
	st.LastScaleTime = statusTime(now)
	if from == 0 {
		r.coldStarts.set(key, now)
	}
	r.eventf(md, dep, corev1.EventTypeNormal, scaleEventReason(from, decision.Replicas), actionScale, "%s", decision.Message)
	logf.FromContext(ctx).Info("Scaled model Deployment", "deployment", dep.Name, "from", from, "to", decision.Replicas,
		"reason", decision.Reason, "waiting", signals.Waiting, "running", signals.Running,
		"maxKVCachePercent", signals.MaxKVCachePercent, "routerPending", signals.RouterPending)
	return nil
}

// observeColdStart records how long the last scale from zero took once the
// first stable pod is ready. Deployment status changes trigger a reconcile,
// so the pod is seen ready without waiting for the next tick.
func (r *ModelDeploymentReconciler) observeColdStart(md *servingv1alpha1.ModelDeployment, ready int32) {
	key := client.ObjectKeyFromObject(md)
	start := r.coldStarts.get(key)
	if start.IsZero() || ready == 0 {
		return
	}
	r.coldStarts.forget(key)
	took := r.now().Sub(start)
	if took > coldStartTimeout(md)+coldStartSlack {
		// The entry outlived its scale up, for example while scaling was
		// off, so the time since then is not a cold start.
		return
	}
	if r.ModelMetrics != nil {
		r.ModelMetrics.ColdStart(modelmetrics.Key{Namespace: md.Namespace, Model: md.Name, Version: versionStable}, took)
	}
}

// reportQueueMetric warns once, in one event per tick, when ready pods stop
// exposing the queue metric and logs when they expose it again. An event per change, not a
// condition, because it is a per-pod configuration problem that should be
// seen, not a state of the ModelDeployment that other tools act on.
func (r *ModelDeploymentReconciler) reportQueueMetric(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, scrapes []podScrape, n metrics.Names, f metrics.Filter,
) {
	key := client.ObjectKeyFromObject(md)
	lost, found, next := queueMetricChanges(scrapes, n, f, r.missingQueue.get(key))
	r.missingQueue.set(key, next)
	metric := n.Waiting + describeFilter(f)
	switch len(lost) {
	case 0:
	case 1:
		r.eventf(md, nil, corev1.EventTypeWarning, eventQueueMetricMissing, actionScale,
			"pod %s exposes no %s series, so its queue depth counts as 0", lost[0], metric)
	default:
		r.eventf(md, nil, corev1.EventTypeWarning, eventQueueMetricMissing, actionScale,
			"pods %s expose no %s series, so their queue depth counts as 0", strings.Join(lost, ", "), metric)
	}
	if len(found) > 0 {
		logf.FromContext(ctx).Info("Model pods expose the queue depth metric again", "pods", found, "metric", metric)
	}
}

// statusTime cuts t to the whole seconds a metav1.Time keeps when stored, so
// a recomputed status equals the stored one and an unchanged state writes
// nothing.
func statusTime(t time.Time) metav1.Time {
	if t.IsZero() {
		return metav1.Time{}
	}
	return metav1.NewTime(t.Truncate(time.Second))
}

func scaleEventReason(from, to int32) string {
	switch {
	case to == 0:
		return eventScaledToZero
	case from == 0:
		return eventScaledFromZero
	case to > from:
		return eventScaledUp
	default:
		return eventScaledDown
	}
}
