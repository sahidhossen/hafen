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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/rollout"
	"github.com/sahidhossen/hafen/internal/router"
)

const (
	// The fallbacks match the CRD defaults of rollout.analysis.
	defaultAnalysisInterval    = time.Minute
	defaultMaxP95TTFT          = 800 * time.Millisecond
	defaultMaxErrorRatePercent = 2
	defaultPromoteAfter        = 10 * time.Minute

	// crashLoopRestarts is the container restart count at which a canary pod
	// counts as crash looping even while it is briefly running between
	// restarts.
	crashLoopRestarts = 3

	reasonCrashLoopBackOff = "CrashLoopBackOff"
	// analysisPaused is the reason recorded while the canary is scaled to
	// zero with the stable version and has nothing to measure.
	analysisPaused = "Paused"
)

// canaryHash identifies the canary's model version, so a decision made for
// it is kept until the user changes the model. The weight is left out:
// changing it must never restart or undo a decided rollout. The engine is
// shared with the stable version, so it does not tell canaries apart. The
// revision is defaulted first, because the API server may or may not have
// filled it in.
func canaryHash(c *servingv1alpha1.CanarySpec) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s", c.Model.Source, modelRevision(c.Model)))
	return hex.EncodeToString(sum[:8])
}

// decidedRollout returns the last rollout when it decided the canary spec in
// place, and nil when there is no canary or it is still undecided.
func decidedRollout(md *servingv1alpha1.ModelDeployment) *servingv1alpha1.LastRolloutStatus {
	lr := md.Status.LastRollout
	if !canaryEnabled(md) || lr == nil || lr.CanaryHash != canaryHash(md.Spec.Rollout.Canary) {
		return nil
	}
	return lr
}

// canaryActive reports whether a canary should run: one is in the spec and
// it has not been promoted or rolled back yet.
func canaryActive(md *servingv1alpha1.ModelDeployment) bool {
	return canaryEnabled(md) && decidedRollout(md) == nil
}

// stableModel is the model the stable version serves. Promotion never writes
// the spec, so the promoted model serves for as long as spec.model is the one
// it replaced, with or without rollout.canary. Any change to spec.model ends
// that, and spec.model is followed again.
func stableModel(md *servingv1alpha1.ModelDeployment) servingv1alpha1.ModelSource {
	if m, ok := promotedModel(md); ok {
		return m
	}
	return md.Spec.Model
}

// promotedModel returns the model of the last promotion while it is still in
// effect.
func promotedModel(md *servingv1alpha1.ModelDeployment) (servingv1alpha1.ModelSource, bool) {
	lr := md.Status.LastRollout
	if lr == nil || lr.PromotedSource == "" {
		return servingv1alpha1.ModelSource{}, false
	}
	replaced := servingv1alpha1.ModelSource{Source: lr.ReplacedSource, Revision: lr.ReplacedRevision}
	if !sameModel(md.Spec.Model, replaced) {
		return servingv1alpha1.ModelSource{}, false
	}
	return servingv1alpha1.ModelSource{Source: lr.PromotedSource, Revision: lr.PromotedRevision}, true
}

func sameModel(a, b servingv1alpha1.ModelSource) bool {
	return a.Source == b.Source && modelRevision(a) == modelRevision(b)
}

func analysisSettings(md *servingv1alpha1.ModelDeployment) (rollout.Limits, time.Duration) {
	a := &servingv1alpha1.AnalysisSpec{}
	if md.Spec.Rollout != nil && md.Spec.Rollout.Analysis != nil {
		a = md.Spec.Rollout.Analysis
	}
	d := func(v *metav1.Duration, def time.Duration) time.Duration {
		if v == nil {
			return def
		}
		return v.Duration
	}
	return rollout.Limits{
		MaxP95TTFT:          d(a.MaxP95TTFT, defaultMaxP95TTFT),
		MaxErrorRatePercent: int32Value(a.MaxErrorRatePercent, defaultMaxErrorRatePercent),
		PromoteAfter:        d(a.PromoteAfter, defaultPromoteAfter),
	}, d(a.Interval, defaultAnalysisInterval)
}

// analyzeCanary checks the canary once every analysis interval and records a
// promotion or rollback. It runs before the workload steps, so they already
// act on a decision made in the same reconcile.
func (r *ModelDeploymentReconciler) analyzeCanary(ctx context.Context, md *servingv1alpha1.ModelDeployment, obs *observed) error {
	key := client.ObjectKeyFromObject(md)
	if !canaryActive(md) {
		r.baselines.forget(key)
		return nil
	}
	hash := canaryHash(md.Spec.Rollout.Canary)
	limits, interval := analysisSettings(md)
	st := analysisState(md.Status.Analysis, hash)
	now := r.now()
	if since := now.Sub(st.LastCheck); !st.LastCheck.IsZero() && since < interval {
		obs.analysisRequeue = interval - since
		return nil
	}
	obs.analysisRequeue = interval

	dep := &appsv1.Deployment{}
	switch err := r.Get(ctx, types.NamespacedName{Name: versionName(md, versionCanary), Namespace: md.Namespace}, dep); {
	case apierrors.IsNotFound(err):
		// The canary step creates it later in this reconcile.
		return nil
	case err != nil:
		return fmt.Errorf("get canary deployment of %s: %w", key, err)
	}
	if deploymentReplicas(dep) == 0 {
		// Moving LastCheck keeps the idle time out of the healthy time, and
		// the pods get a full startup grace once they come back.
		st.LastCheck, st.NotReadySince = now, time.Time{}
		obs.analysis = analysisStatus(st, hash, analysisPaused,
			"canary scaled to zero with the stable version, analysis paused")
		return nil
	}

	o, err := r.observeCanary(ctx, md, hash)
	if err != nil {
		return err
	}
	o.DesiredPods = deploymentReplicas(dep)
	res := rollout.Analyze(limits, o, st, now)
	obs.analysis = analysisStatus(res.State, hash, string(res.Reason), res.Message)
	logf.FromContext(ctx).Info("Analyzed canary", "verdict", res.Verdict, "reason", res.Reason, "message", res.Message,
		"requests", o.Requests, "errors", o.Errors, "readyPods", o.ReadyPods, "desiredPods", o.DesiredPods,
		"restarts", o.Restarts, "crashLooping", o.CrashLooping)

	switch res.Verdict {
	case rollout.VerdictPromote:
		return r.recordRollout(ctx, md, obs.analysis, servingv1alpha1.RolloutPromoted, res, now)
	case rollout.VerdictRollback:
		return r.recordRollout(ctx, md, obs.analysis, servingv1alpha1.RolloutRolledBack, res, now)
	}
	return nil
}

// recordRollout writes the decision to the status before any workload
// changes, so a crash between the two cannot bring a decided canary back.
func (r *ModelDeploymentReconciler) recordRollout(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, analysis *servingv1alpha1.AnalysisStatus,
	result servingv1alpha1.RolloutResult, res rollout.Result, now time.Time,
) error {
	canary := md.Spec.Rollout.Canary
	version := modelVersion(canary.Model)
	lr := &servingv1alpha1.LastRolloutStatus{
		Version:    version,
		Result:     result,
		Reason:     string(res.Reason),
		Message:    res.Message,
		CanaryHash: analysis.CanaryHash,
		Time:       statusTime(now),
	}
	switch prev, inEffect := promotedModel(md); {
	case result == servingv1alpha1.RolloutPromoted:
		lr.PromotedSource, lr.PromotedRevision = canary.Model.Source, modelRevision(canary.Model)
		lr.ReplacedSource, lr.ReplacedRevision = md.Spec.Model.Source, modelRevision(md.Spec.Model)
	case inEffect:
		// A rolled back canary must not undo the promotion that is serving.
		lr.PromotedSource, lr.PromotedRevision = prev.Source, prev.Revision
		lr.ReplacedSource, lr.ReplacedRevision = md.Spec.Model.Source, modelRevision(md.Spec.Model)
	}
	md.Status.Analysis = analysis
	md.Status.LastRollout = lr
	if err := r.Status().Update(ctx, md); err != nil {
		return fmt.Errorf("record %s of canary %s for %s/%s: %w", result, version, md.Namespace, md.Name, err)
	}
	r.rollouts.remember(md)
	if result == servingv1alpha1.RolloutPromoted {
		r.eventf(md, nil, corev1.EventTypeNormal, eventPromoted, actionReconcile,
			"promoted canary %s to stable: %s", version, res.Message)
	} else {
		r.eventf(md, nil, corev1.EventTypeWarning, eventRolledBack, actionReconcile,
			"rolled back canary %s, %s: %s", version, res.Reason, res.Message)
	}
	logf.FromContext(ctx).Info("Decided canary", "version", version, "result", result,
		"reason", res.Reason, "message", res.Message)
	return nil
}

// rolloutMemory remembers the rollout decisions this operator wrote, per
// ModelDeployment. Right after a decision the informer cache may still hold
// the object without it, and a reconcile from that copy would bring the
// decided canary back and switch the stable version back for a moment.
type rolloutMemory struct {
	mu sync.Mutex
	m  map[types.NamespacedName]rememberedRollout
}

type rememberedRollout struct {
	uid  types.UID
	last servingv1alpha1.LastRolloutStatus
}

// remember records md's last rollout as written to the API server.
func (m *rolloutMemory) remember(md *servingv1alpha1.ModelDeployment) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[types.NamespacedName]rememberedRollout{}
	}
	m.m[client.ObjectKeyFromObject(md)] = rememberedRollout{uid: md.UID, last: *md.Status.LastRollout.DeepCopy()}
}

// restore puts the remembered decision into md when md is a cached copy that
// predates it, and forgets the decision once the cache has caught up. Status
// times are whole seconds and decisions are at least an analysis interval
// apart, so an older time means an older copy.
func (m *rolloutMemory) restore(md *servingv1alpha1.ModelDeployment) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := client.ObjectKeyFromObject(md)
	v, ok := m.m[key]
	if !ok {
		return
	}
	if v.uid != md.UID {
		delete(m.m, key)
		return
	}
	if lr := md.Status.LastRollout; lr != nil && !lr.Time.Before(&v.last.Time) {
		delete(m.m, key)
		return
	}
	md.Status.LastRollout = v.last.DeepCopy()
}

func (m *rolloutMemory) forget(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, key)
}

// observeCanary measures the canary traffic since the last check and the
// health of its pods. DesiredPods is left to the caller.
func (r *ModelDeploymentReconciler) observeCanary(
	ctx context.Context, md *servingv1alpha1.ModelDeployment, hash string,
) (rollout.Observation, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(md.Namespace),
		client.MatchingLabels(selectorLabels(md, versionCanary))); err != nil {
		return rollout.Observation{}, fmt.Errorf("list canary pods of %s/%s: %w", md.Namespace, md.Name, err)
	}
	var o rollout.Observation
	o.ReadyPods, o.Restarts, o.CrashLooping = canaryPodHealth(pods.Items)

	if r.RouterMetrics == nil {
		return o, nil
	}
	key := client.ObjectKeyFromObject(md)
	log := logf.FromContext(ctx)
	results, err := r.RouterMetrics.ScrapeRouters(ctx)
	if err != nil {
		// Without traffic numbers the check can still catch unhealthy pods;
		// it only cannot judge or promote.
		log.Info("Failed to scrape router pods, checking canary pod health only", "error", err.Error())
		return o, nil
	}
	t := canaryTraffic(results, key, r.baselines.get(key, hash))
	r.baselines.set(key, hash, t.baselines)
	for _, res := range results {
		if res.Err != nil && !errors.Is(res.Err, errRouterNotReady) {
			log.Info("Failed to scrape router pod, counting its canary traffic on a later check",
				"pod", res.Target.Name, "error", res.Err.Error())
		}
	}
	o.Requests, o.Errors, o.TTFT = t.requests, t.errors, t.ttft
	return o, nil
}

// canaryPodHealth counts the ready canary pods, adds up their container
// restarts and reports whether any of them is crash looping.
func canaryPodHealth(pods []corev1.Pod) (ready, restarts int32, crashLooping bool) {
	for i := range pods {
		pod := &pods[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if pod.Status.Phase == corev1.PodRunning && podReady(pod) {
			ready++
		}
		for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for _, cs := range list {
				restarts += cs.RestartCount
				if cs.RestartCount >= crashLoopRestarts ||
					(cs.State.Waiting != nil && cs.State.Waiting.Reason == reasonCrashLoopBackOff) {
					crashLooping = true
				}
			}
		}
	}
	return ready, restarts, crashLooping
}

// canarySeries is what one router pod reported for a model's canary.
type canarySeries struct {
	requests float64
	errors   float64
	ttft     []rollout.Bucket
}

// trafficDelta is the canary traffic the router pods saw since the last check.
type trafficDelta struct {
	requests int64
	errors   int64
	ttft     []rollout.Bucket
	// baselines are the series to compare the next check against.
	baselines map[string]canarySeries
}

// canaryTraffic sums the growth of md's canary series over the router pods
// since prev, the previous scrape keyed by pod name. The growth is taken per
// pod, so one pod's counter reset cannot hide behind the others. A pod with
// no previous scrape, new or first seen after an operator restart, only sets
// its baseline, since its counters may hold traffic that was already judged.
// A pod whose scrape failed or that is briefly not ready keeps its old
// baseline, so its traffic is counted once it answers again; only a pod that
// is gone loses it. A missing series counts as zero, which is
// how a router that has not served the canary yet reports it.
func canaryTraffic(results []metrics.Result, md types.NamespacedName, prev map[string]canarySeries) trafficDelta {
	return versionTraffic(results, md, router.VersionCanary, prev)
}

// versionTraffic is canaryTraffic for any version.
func versionTraffic(results []metrics.Result, md types.NamespacedName, version string, prev map[string]canarySeries) trafficDelta {
	out := trafficDelta{baselines: make(map[string]canarySeries, len(results))}
	var requests, failures float64
	for _, res := range results {
		name := res.Target.Name
		if res.Err != nil {
			if p, ok := prev[name]; ok {
				out.baselines[name] = p
			}
			continue
		}
		cur := readVersionSeries(res.Sample, md, version)
		out.baselines[name] = cur
		p, ok := prev[name]
		if !ok {
			continue
		}
		requests += rollout.CounterDelta(p.requests, cur.requests)
		failures += rollout.CounterDelta(p.errors, cur.errors)
		out.ttft = rollout.AddBuckets(out.ttft, rollout.BucketDelta(p.ttft, cur.ttft))
	}
	out.requests, out.errors = int64(math.Round(requests)), int64(math.Round(failures))
	if len(out.ttft) == 0 {
		out.ttft = nil
	}
	return out
}

func readVersionSeries(s metrics.Sample, md types.NamespacedName, version string) canarySeries {
	f := routerFilter(md, version)
	var out canarySeries
	out.requests, _ = s.Sum(router.MetricRequestsTotal, f)
	out.errors, _ = s.Sum(router.MetricRequestErrorsTotal, f)
	buckets, _ := s.Buckets(router.MetricTimeToFirstToken, f)
	for _, b := range buckets {
		out.ttft = append(out.ttft, rollout.Bucket{UpperBound: b.UpperBound, Count: b.Count})
	}
	return out
}

// analysisState returns the stored analysis state of the canary spec hash,
// or the zero state, which starts a new analysis, when the stored one
// belongs to another spec.
func analysisState(a *servingv1alpha1.AnalysisStatus, hash string) rollout.State {
	if a == nil || a.CanaryHash != hash {
		return rollout.State{}
	}
	st := rollout.State{
		LastCheck:          a.LastCheck.Time,
		NotReadySince:      a.NotReadySince.Time,
		HealthyFor:         a.HealthyFor.Duration,
		ConsecutiveHealthy: a.ConsecutiveHealthy,
		Window:             rollout.Window{Requests: a.Window.Requests, Errors: a.Window.Errors},
		LastVerdict:        rollout.Verdict(a.Verdict),
		LastReason:         rollout.Reason(a.Reason),
	}
	for _, b := range a.Window.TTFT {
		le, err := strconv.ParseFloat(b.Le, 64)
		if err != nil {
			// A bucket that cannot be read makes the histogram unusable;
			// the window keeps its counts but no latency.
			st.Window.TTFT = nil
			break
		}
		st.Window.TTFT = append(st.Window.TTFT, rollout.Bucket{UpperBound: le, Count: float64(b.Count)})
	}
	return st
}

func analysisStatus(st rollout.State, hash, reason, message string) *servingv1alpha1.AnalysisStatus {
	a := &servingv1alpha1.AnalysisStatus{
		CanaryHash:         hash,
		LastCheck:          statusTime(st.LastCheck),
		NotReadySince:      statusTime(st.NotReadySince),
		HealthyFor:         metav1.Duration{Duration: st.HealthyFor},
		ConsecutiveHealthy: st.ConsecutiveHealthy,
		Window:             servingv1alpha1.AnalysisWindow{Requests: st.Window.Requests, Errors: st.Window.Errors},
		Verdict:            string(st.LastVerdict),
		Reason:             reason,
		Message:            truncateNote(message),
	}
	if a.Verdict == "" {
		a.Verdict = string(rollout.VerdictContinue)
	}
	for _, b := range st.Window.TTFT {
		a.Window.TTFT = append(a.Window.TTFT, servingv1alpha1.HistogramBucket{
			Le: strconv.FormatFloat(b.UpperBound, 'g', -1, 64), Count: int64(math.Round(b.Count)),
		})
	}
	return a
}

// routerBaselines remembers the canary series each router pod reported on
// the last check, per ModelDeployment. Like the scaling tickMemory it lives in
// memory only: after an operator restart the first check only sets the
// baselines, which delays the analysis by one interval.
type routerBaselines struct {
	mu sync.Mutex
	m  map[types.NamespacedName]routerBaseline
}

type routerBaseline struct {
	canaryHash string
	pods       map[string]canarySeries
}

// get returns the baselines of key, or nil when they were taken for another
// canary spec.
func (b *routerBaselines) get(key types.NamespacedName, hash string) map[string]canarySeries {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v, ok := b.m[key]; ok && v.canaryHash == hash {
		return v.pods
	}
	return nil
}

func (b *routerBaselines) set(key types.NamespacedName, hash string, pods map[string]canarySeries) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[types.NamespacedName]routerBaseline{}
	}
	b.m[key] = routerBaseline{canaryHash: hash, pods: pods}
}

func (b *routerBaselines) forget(key types.NamespacedName) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.m, key)
}
