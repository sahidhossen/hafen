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
	"maps"
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
)

// gaugeValues returns every gathered series of reg as name{namespace/model/
// version[/quantile]} -> value.
func gaugeValues(t *testing.T, reg prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			key := fmt.Sprintf("%s{%s/%s/%s}", f.GetName(), l["namespace"], l["model"], l["version"])
			if q, ok := l["quantile"]; ok {
				key = fmt.Sprintf("%s{%s/%s/%s/%s}", f.GetName(), l["namespace"], l["model"], l["version"], q)
			}
			out[key] = m.GetGauge().GetValue()
		}
	}
	return out
}

func assertGauges(t *testing.T, step string, got, want map[string]float64) {
	t.Helper()
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s: %s missing", step, k)
			continue
		}
		if math.Abs(g-w) > 1e-9 {
			t.Errorf("%s: %s = %v, want %v", step, k, g, w)
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: unexpected %s = %v", step, k, g)
		}
	}
}

func TestModelMetricsCollector(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := servingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	md := &servingv1alpha1.ModelDeployment{
		Name: "chat", Namespace: "default",
		Spec: servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 2},
			Rollout: &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{
				Model: servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-1.7B"}, Weight: 10,
			}},
		},
	}
	deployment := func(version string, replicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{Name: versionName(md, version), Namespace: md.Namespace,
			Spec: appsv1.DeploymentSpec{Replicas: new(replicas)}}
	}
	pod := func(name, version, ip string, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			Name: name, Namespace: md.Namespace, UID: types.UID(name), Labels: selectorLabels(md, version),
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning, PodIP: ip,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			},
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		md,
		deployment(versionStable, 3), deployment(versionCanary, 1),
		pod("stable-a", versionStable, "10.0.0.1", true),
		pod("stable-b", versionStable, "10.0.0.2", true),
		pod("stable-starting", versionStable, "10.0.0.3", false),
		pod("canary-a", versionCanary, "10.0.0.4", true),
	).Build()

	pods := &fakeMetrics{model: md.Name, loads: map[string]vllmLoad{}, errs: map[string]error{}}
	routers := &fakeRouter{model: client.ObjectKeyFromObject(md)}
	reg := prometheus.NewRegistry()
	rec, err := modelmetrics.NewRecorder(reg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	collector := &ModelMetricsCollector{
		Reader: c, Recorder: rec, Metrics: pods, RouterMetrics: routers,
		Now: func() time.Time { return now }, GPUPricePerHour: 1.5,
	}
	ctx := context.Background()

	const (
		stable = "{default/chat/stable}"
		canary = "{default/chat/canary}"
	)
	replicaGauges := map[string]float64{
		modelmetrics.MetricDesiredReplicas + stable: 3,
		modelmetrics.MetricReadyReplicas + stable:   2,
		modelmetrics.MetricDesiredReplicas + canary: 1,
		modelmetrics.MetricReadyReplicas + canary:   1,
		// Ready pods x 2 GPUs x 1.5 per GPU hour.
		modelmetrics.MetricCostPerHour + stable: 6,
		modelmetrics.MetricCostPerHour + canary: 3,
	}
	with := func(extra map[string]float64) map[string]float64 {
		out := maps.Clone(replicaGauges)
		maps.Copy(out, extra)
		return out
	}

	steps := []struct {
		name    string
		advance time.Duration
		setup   func()
		want    map[string]float64
	}{
		{
			name: "first collection has gauges but no rates",
			setup: func() {
				pods.set("stable-a", vllmLoad{waiting: 1, kv: 0.4, tokens: 100})
				pods.set("stable-b", vllmLoad{waiting: 2, kv: 0.7, tokens: 50})
				pods.set("canary-a", vllmLoad{kv: 0.1})
				routers.set("router-b", routerCounts{requests: 10, fast: 10})
			},
			want: with(map[string]float64{
				modelmetrics.MetricWaitingRequests + stable: 3,
				modelmetrics.MetricKVCacheUsage + stable:    70,
				modelmetrics.MetricWaitingRequests + canary: 0,
				modelmetrics.MetricKVCacheUsage + canary:    10,
			}),
		},
		{
			name:    "second collection turns counters into rates",
			advance: 15 * time.Second,
			setup: func() {
				pods.set("stable-a", vllmLoad{waiting: 1, kv: 0.4, tokens: 160})
				pods.set("stable-b", vllmLoad{waiting: 2, kv: 0.7, tokens: 80})
				pods.set("canary-a", vllmLoad{kv: 0.1, tokens: 30})
				// 20 canary requests, 5 failed, 15 fast and 5 slow.
				routers.set("router-b", routerCounts{requests: 30, errors: 5, fast: 25, slow: 5})
			},
			want: with(map[string]float64{
				modelmetrics.MetricWaitingRequests + stable:                        3,
				modelmetrics.MetricKVCacheUsage + stable:                           70,
				modelmetrics.MetricGenerationTokensPerSecond + stable:              6,
				modelmetrics.MetricWaitingRequests + canary:                        0,
				modelmetrics.MetricKVCacheUsage + canary:                           10,
				modelmetrics.MetricGenerationTokensPerSecond + canary:              2,
				modelmetrics.MetricCostPerMillionTokens + stable:                   6.0 / (6 * 3600) * 1e6,
				modelmetrics.MetricCostPerMillionTokens + canary:                   3.0 / (2 * 3600) * 1e6,
				modelmetrics.MetricErrorRatio + canary:                             0.25,
				modelmetrics.MetricTimeToFirstToken + "{default/chat/canary/0.5}":  0.1 * 10 / 15,
				modelmetrics.MetricTimeToFirstToken + "{default/chat/canary/0.95}": 1 + 1.5*4/5,
			}),
		},
		{
			name:    "a failed pod and router scrape drop what they measure",
			advance: 15 * time.Second,
			setup: func() {
				pods.fail("stable-a")
				pods.set("stable-b", vllmLoad{waiting: 2, kv: 0.7, tokens: 80})
				routers.err = errors.New("no ready router pods")
			},
			want: with(map[string]float64{
				modelmetrics.MetricWaitingRequests + stable:           2,
				modelmetrics.MetricKVCacheUsage + stable:              70,
				modelmetrics.MetricGenerationTokensPerSecond + stable: 0,
				modelmetrics.MetricWaitingRequests + canary:           0,
				modelmetrics.MetricKVCacheUsage + canary:              10,
				modelmetrics.MetricGenerationTokensPerSecond + canary: 0,
			}),
		},
		{
			name:    "a canary that left the spec loses its series",
			advance: 15 * time.Second,
			setup: func() {
				current := &servingv1alpha1.ModelDeployment{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(md), current); err != nil {
					t.Fatal(err)
				}
				current.Spec.Rollout = nil
				if err := c.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
			},
			want: map[string]float64{
				modelmetrics.MetricDesiredReplicas + stable:           3,
				modelmetrics.MetricReadyReplicas + stable:             2,
				modelmetrics.MetricCostPerHour + stable:               6,
				modelmetrics.MetricWaitingRequests + stable:           2,
				modelmetrics.MetricKVCacheUsage + stable:              70,
				modelmetrics.MetricGenerationTokensPerSecond + stable: 0,
			},
		},
		{
			name:    "a deleted ModelDeployment loses every series",
			advance: 15 * time.Second,
			setup: func() {
				if err := c.Delete(ctx, &servingv1alpha1.ModelDeployment{Name: md.Name, Namespace: md.Namespace}); err != nil {
					t.Fatal(err)
				}
			},
			want: map[string]float64{},
		},
	}
	for _, step := range steps {
		now = now.Add(step.advance)
		step.setup()
		collector.collect(ctx)
		assertGauges(t, step.name, gaugeValues(t, reg), step.want)
	}
}

func TestPodSnapshot(t *testing.T) {
	names := metrics.VLLMNames()
	filter := metrics.Filter{"model_name": "chat"}
	start := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ok := func(uid string, l vllmLoad) podScrape {
		return podScrape{uid: types.UID(uid), pod: uid, sample: vllmSample("chat", l)}
	}
	failed := func(uid string) podScrape {
		return podScrape{uid: types.UID(uid), pod: uid, err: errors.New("timeout")}
	}
	tests := []struct {
		name        string
		scrapes     []podScrape
		prev        collectState
		wantWaiting *float64
		wantKV      *float64
		wantTokens  *float64
		wantCounts  map[types.UID]float64
	}{
		{
			name:       "no pods answered",
			scrapes:    []podScrape{failed("a")},
			wantCounts: map[types.UID]float64{},
		},
		{
			name:        "first scrape sets the token baseline",
			scrapes:     []podScrape{ok("a", vllmLoad{waiting: 2, kv: 0.5, tokens: 100})},
			wantWaiting: new(2.0), wantKV: new(50.0),
			wantCounts: map[types.UID]float64{"a": 100},
		},
		{
			name: "only pods seen twice count toward the tokens",
			scrapes: []podScrape{
				ok("a", vllmLoad{waiting: 1, kv: 0.2, tokens: 130}),
				ok("new", vllmLoad{waiting: 1, kv: 0.9, tokens: 5000}),
			},
			prev:        collectState{at: start, tokens: map[types.UID]float64{"a": 100}},
			wantWaiting: new(2.0), wantKV: new(90.0), wantTokens: new(30.0),
			wantCounts: map[types.UID]float64{"a": 130, "new": 5000},
		},
		{
			name:        "a restarted pod counts from zero",
			scrapes:     []podScrape{ok("a", vllmLoad{tokens: 12})},
			prev:        collectState{at: start, tokens: map[types.UID]float64{"a": 100}},
			wantWaiting: new(0.0), wantKV: new(0.0), wantTokens: new(12.0),
			wantCounts: map[types.UID]float64{"a": 12},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap, counts, window := podSnapshot(tt.scrapes, names, filter, tt.prev, start.Add(10*time.Second))
			checkPtr(t, "waiting", snap.Waiting, tt.wantWaiting)
			checkPtr(t, "kv cache", snap.KVCachePercent, tt.wantKV)
			checkPtr(t, "tokens", window.Tokens, tt.wantTokens)
			if tt.wantTokens != nil && window.Elapsed != 10*time.Second {
				t.Errorf("elapsed = %s, want 10s", window.Elapsed)
			}
			if fmt.Sprint(counts) != fmt.Sprint(tt.wantCounts) {
				t.Errorf("counters = %v, want %v", counts, tt.wantCounts)
			}
		})
	}
}

func checkPtr(t *testing.T, what string, got, want *float64) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil:
		t.Errorf("%s = %v, want %v", what, got, want)
	case *got != *want:
		t.Errorf("%s = %v, want %v", what, *got, *want)
	}
}

func TestObserveColdStart(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := servingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	const series = modelmetrics.MetricColdStart + "{default/chat/stable}"
	tests := []struct {
		name string
		// disabledFor reconciles the stable version this long after the
		// scale from zero with scaling off, before scaling is on again.
		disabledFor time.Duration
		readyAfter  time.Duration
		ready       int32
		want        map[string]float64
		pending     bool
	}{
		{name: "first ready pod records", readyAfter: 40 * time.Second, ready: 1,
			want: map[string]float64{series: 40}},
		{name: "no ready pod keeps waiting", readyAfter: 40 * time.Second, ready: 0,
			want: map[string]float64{}, pending: true},
		{name: "within timeout and slack records", readyAfter: 200 * time.Second, ready: 1,
			want: map[string]float64{series: 200}},
		{name: "over timeout is dropped", readyAfter: 3 * time.Hour, ready: 1,
			want: map[string]float64{}},
		{name: "disabled then enabled is dropped", disabledFor: time.Minute, readyAfter: 90 * time.Second, ready: 1,
			want: map[string]float64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := &servingv1alpha1.ModelDeployment{
				Name: "chat", Namespace: "default",
				Spec: servingv1alpha1.ModelDeploymentSpec{
					Runtime: servingv1alpha1.RuntimeVLLM,
					Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
					Scaling: &servingv1alpha1.ScalingSpec{MinReplicas: new(int32(0)), MaxReplicas: new(int32(3))},
				},
			}
			reg := prometheus.NewRegistry()
			rec, err := modelmetrics.NewRecorder(reg)
			if err != nil {
				t.Fatal(err)
			}
			now := start
			r := &ModelDeploymentReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(md).Build(),
				Scheme: scheme, Recorder: events.NewFakeRecorder(10), ModelMetrics: rec,
				Now: func() time.Time { return now },
			}
			key := client.ObjectKeyFromObject(md)
			r.coldStarts.set(key, start)
			if tt.disabledFor > 0 {
				fixed := md.DeepCopy()
				fixed.Spec.Scaling = &servingv1alpha1.ScalingSpec{MinReplicas: new(int32(1)), MaxReplicas: new(int32(1))}
				now = start.Add(tt.disabledFor)
				if err := r.reconcileStable(context.Background(), fixed, &observed{}); err != nil {
					t.Fatalf("reconcile with scaling off: %v", err)
				}
			}
			now = start.Add(tt.readyAfter)
			r.observeColdStart(md, tt.ready)
			assertGauges(t, tt.name, gaugeValues(t, reg), tt.want)
			if pending := !r.coldStarts.get(key).IsZero(); pending != tt.pending {
				t.Errorf("entry pending = %v, want %v", pending, tt.pending)
			}
		})
	}
}
