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

	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
	"github.com/sahidhossen/hafen/internal/rollout"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

// collectConcurrency bounds the model versions collected at once.
const collectConcurrency = 8

// ModelMetricsCollector exports the serving metrics of every model version
// on a fixed interval. It runs apart from the reconciler because the
// reconciler scrapes only the stable pods of models that autoscale, and only
// when it reconciles, while the metrics need every version on a steady clock.
type ModelMetricsCollector struct {
	// Reader lists ModelDeployments, Deployments and pods.
	Reader client.Reader
	// Recorder holds the gauges.
	Recorder *modelmetrics.Recorder
	// Metrics scrapes model pods. Nil means a metrics.Client with defaults.
	Metrics MetricsSource
	// RouterMetrics scrapes the router pods for TTFT and errors. Nil leaves
	// those series out.
	RouterMetrics RouterMetricsSource
	// Interval is how often metrics are collected. Zero means
	// DefaultScaleInterval.
	Interval time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	// GPUPricePerHour is the price of one GPU for one hour. Zero leaves
	// the cost series out.
	GPUPricePerHour float64

	// state is only written by the collection loop, after its version
	// goroutines are done.
	state map[modelmetrics.Key]collectState
}

// collectState is what a version reported on the last collection, to turn
// counters into rates on the next one.
type collectState struct {
	at     time.Time
	tokens map[types.UID]float64
	router map[string]canarySeries
}

// Start implements manager.Runnable. It needs leader election, the default,
// so only one operator replica exports the series.
func (c *ModelMetricsCollector) Start(ctx context.Context) error {
	ticker := time.NewTicker(c.interval())
	defer ticker.Stop()
	for {
		c.collect(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (c *ModelMetricsCollector) interval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultScaleInterval
}

func (c *ModelMetricsCollector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// collect records one snapshot of every version and deletes the series of
// versions that are gone since the last collection.
func (c *ModelMetricsCollector) collect(ctx context.Context) {
	log := logf.FromContext(ctx)
	mds := &servingv1alpha1.ModelDeploymentList{}
	if err := c.Reader.List(ctx, mds); err != nil {
		log.Info("Failed to list ModelDeployments, skipping metrics collection", "error", err.Error())
		return
	}
	var routers []metrics.Result
	routersOK := false
	if c.RouterMetrics != nil {
		var err error
		if routers, err = c.RouterMetrics.ScrapeRouters(ctx); err != nil {
			log.Info("Failed to scrape router pods, leaving TTFT and error ratio out", "error", err.Error())
		} else {
			routersOK = true
		}
	}
	source := c.Metrics
	if source == nil {
		source = defaultMetricsSource
	}
	now := c.now()
	type job struct {
		md      *servingv1alpha1.ModelDeployment
		version string
		key     modelmetrics.Key
		st      collectState
		ok      bool
		err     error
	}
	var jobs []*job
	for i := range mds.Items {
		md := &mds.Items[i]
		if !md.DeletionTimestamp.IsZero() {
			continue
		}
		for _, version := range []string{versionStable, versionCanary} {
			jobs = append(jobs, &job{md: md, version: version,
				key: modelmetrics.Key{Namespace: md.Namespace, Model: md.Name, Version: version}})
		}
	}
	// A pod that hangs costs the scrape timeout, so versions are collected
	// in parallel to keep many models within one interval.
	var g errgroup.Group
	g.SetLimit(collectConcurrency)
	for _, j := range jobs {
		g.Go(func() error {
			j.st, j.ok, j.err = c.collectVersion(ctx, source, j.md, j.version, routers, routersOK, c.state[j.key], now)
			return nil
		})
	}
	_ = g.Wait()
	next := make(map[modelmetrics.Key]collectState, len(c.state))
	for _, j := range jobs {
		if j.err != nil {
			log.Info("Failed to collect model metrics", "modeldeployment", j.md.Name,
				"namespace", j.md.Namespace, "version", j.version, "error", j.err.Error())
			// Keep the series and counters, so a passing API error
			// neither drops the version nor resets its rates.
			if prev, known := c.state[j.key]; known {
				next[j.key] = prev
			}
			continue
		}
		if j.ok {
			next[j.key] = j.st
		}
	}
	for key := range c.state {
		if _, ok := next[key]; !ok {
			c.Recorder.Forget(key)
		}
	}
	c.state = next
	if took, interval := c.now().Sub(now), c.interval(); took > interval {
		log.Info("Model metrics collection overran its interval", "took", took.String(),
			"interval", interval.String(), "versions", len(jobs))
	}
}

// collectVersion records one version of md. It reports false when the
// version does not run, so its series are dropped.
func (c *ModelMetricsCollector) collectVersion(
	ctx context.Context, source MetricsSource, md *servingv1alpha1.ModelDeployment, version string,
	routers []metrics.Result, routersOK bool, prev collectState, now time.Time,
) (collectState, bool, error) {
	profile, ok, err := versionProfile(md, version)
	if err != nil || !ok {
		return collectState{}, false, err
	}
	dep := &appsv1.Deployment{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Name: versionName(md, version), Namespace: md.Namespace}, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return collectState{}, false, nil
		}
		return collectState{}, false, fmt.Errorf("get %s deployment: %w", version, err)
	}
	scrapes, ready, err := scrapeReady(ctx, c.Reader, source, md, version, profile)
	if err != nil {
		return collectState{}, false, err
	}
	names, filter := metricNames(md.Spec.Runtime, profile.Metrics), metricFilter(md)
	snap, tokens, window := podSnapshot(scrapes, names, filter, prev, now)
	snap.DesiredReplicas, snap.ReadyReplicas = deploymentReplicas(dep), ready
	if ready == 0 {
		// No pod serves, so nothing waits in a pod or generates tokens;
		// requests held for a cold model show in the router's pending gauge.
		snap.Waiting, snap.TokensPerSecond = new(0.0), new(0.0)
	}
	next := collectState{at: now, tokens: tokens, router: prev.router}
	if routersOK {
		t := versionTraffic(routers, client.ObjectKeyFromObject(md), version, prev.router)
		next.router = t.baselines
		window.Requests, window.Errors, window.TTFT = float64(t.requests), float64(t.errors), t.ttft
	}
	window.Apply(&snap)
	snap.EstimateCost(c.GPUPricePerHour, gpusPerPod(md))
	c.Recorder.Record(modelmetrics.Key{Namespace: md.Namespace, Model: md.Name, Version: version}, snap)
	return next, true, nil
}

// versionProfile returns the runtime profile of a version of md, and false
// when md does not run that version.
func versionProfile(md *servingv1alpha1.ModelDeployment, version string) (hafenruntime.Profile, bool, error) {
	if version == versionCanary {
		if !canaryActive(md) {
			return hafenruntime.Profile{}, false, nil
		}
		p, err := hafenruntime.ForCanary(md)
		if err != nil {
			return p, false, fmt.Errorf("build canary runtime profile: %w", err)
		}
		return p, true, nil
	}
	serving := md.DeepCopy()
	serving.Spec.Model = stableModel(md)
	p, err := hafenruntime.ForStable(serving)
	if err != nil {
		return p, false, fmt.Errorf("build stable runtime profile: %w", err)
	}
	return p, true, nil
}

// gpusPerPod is the GPU count each pod of md asks for, the same number
// containerResources sets as the nvidia.com/gpu limit. Both versions share it.
func gpusPerPod(md *servingv1alpha1.ModelDeployment) int32 {
	if md.Spec.Resources == nil {
		return 0
	}
	return md.Spec.Resources.GPU
}

// podSnapshot sums the waiting requests of the pods that answered and takes
// the fullest KV cache, like the scaler. It also returns each pod's
// generated-token counter and the tokens generated since prev. Only pods that
// answered both collections count toward the tokens, so a new pod does not
// add its whole history; a lower counter means the pod restarted and counts
// from zero.
func podSnapshot(
	scrapes []podScrape, n metrics.Names, f metrics.Filter, prev collectState, now time.Time,
) (modelmetrics.Snapshot, map[types.UID]float64, modelmetrics.Window) {
	var snap modelmetrics.Snapshot
	var window modelmetrics.Window
	tokens := map[types.UID]float64{}
	var waiting, generated float64
	answered, counted := false, false
	for _, ps := range scrapes {
		if ps.err != nil {
			// The pod also drops out of tokens, so what it generated
			// between its last answer and its next one is never counted
			// and the rate reads slightly low after a flaky scrape.
			continue
		}
		answered = true
		w, _ := ps.sample.Waiting(n, f)
		waiting += w
		if kv, ok := ps.sample.KVCachePercent(n, f); ok && (snap.KVCachePercent == nil || float64(kv) > *snap.KVCachePercent) {
			snap.KVCachePercent = new(float64(kv))
		}
		total, ok := ps.sample.GenerationTokens(n, f)
		if !ok {
			continue
		}
		tokens[ps.uid] = total
		if last, seen := prev.tokens[ps.uid]; seen {
			generated += rollout.CounterDelta(last, total)
			counted = true
		}
	}
	if answered {
		snap.Waiting = new(waiting)
	}
	if counted && !prev.at.IsZero() {
		window.Tokens = new(generated)
		window.Elapsed = now.Sub(prev.at)
	}
	return snap, tokens, window
}
