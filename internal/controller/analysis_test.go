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
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/rollout"
)

// routerCounts are the cumulative canary series one router pod reports.
// fast requests took 0.1s to the first token and slow ones 2s.
type routerCounts struct {
	requests, errors, fast, slow int
}

// routerText renders c as the router's /metrics for md's canary, next to a
// busy stable series and another model that the analysis must ignore.
func routerText(md types.NamespacedName, c routerCounts) string {
	var b strings.Builder
	series := func(name, model, version, extra string, v int) {
		fmt.Fprintf(&b, "%s{namespace=%q,model=%q,version=%q%s} %d\n", name, md.Namespace, model, version, extra, v)
	}
	b.WriteString("# TYPE hafen_router_requests_total counter\n")
	series("hafen_router_requests_total", md.Name, "canary", `,code="200"`, c.requests-c.errors)
	series("hafen_router_requests_total", md.Name, "canary", `,code="500"`, c.errors)
	series("hafen_router_requests_total", md.Name, "stable", `,code="200"`, 1000)
	series("hafen_router_requests_total", md.Name+"-other", "canary", `,code="200"`, 1000)
	b.WriteString("# TYPE hafen_router_request_errors_total counter\n")
	series("hafen_router_request_errors_total", md.Name, "canary", "", c.errors)
	series("hafen_router_request_errors_total", md.Name, "stable", "", 500)
	b.WriteString("# TYPE hafen_router_time_to_first_token_seconds histogram\n")
	for _, bucket := range []struct {
		le    string
		count int
	}{{"0.1", c.fast}, {"0.5", c.fast}, {"1", c.fast}, {"2.5", c.fast + c.slow}, {"+Inf", c.fast + c.slow}} {
		series("hafen_router_time_to_first_token_seconds_bucket", md.Name, "canary", fmt.Sprintf(",le=%q", bucket.le), bucket.count)
		series("hafen_router_time_to_first_token_seconds_bucket", md.Name, "stable", fmt.Sprintf(",le=%q", bucket.le), 900)
	}
	series("hafen_router_time_to_first_token_seconds_count", md.Name, "canary", "", c.fast+c.slow)
	return b.String()
}

// fakeRouter stands in for the router pods, each reporting the counts set
// for it.
type fakeRouter struct {
	mu    sync.Mutex
	model types.NamespacedName
	pods  map[string]routerCounts
	err   error
}

func (f *fakeRouter) set(pod string, c routerCounts) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pods == nil {
		f.pods = map[string]routerCounts{}
	}
	f.pods[pod] = c
}

func (f *fakeRouter) ScrapeRouters(context.Context) ([]metrics.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []metrics.Result
	for name, c := range f.pods {
		s, err := metrics.Parse([]byte(routerText(f.model, c)), "")
		out = append(out, metrics.Result{Target: metrics.Target{Name: name}, Sample: s, Err: err})
	}
	return out, nil
}

func TestCanaryTraffic(t *testing.T) {
	md := types.NamespacedName{Namespace: "default", Name: "chat"}
	ok := func(pod string, c routerCounts) metrics.Result {
		s, err := metrics.Parse([]byte(routerText(md, c)), "")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return metrics.Result{Target: metrics.Target{Name: pod}, Sample: s}
	}
	failed := func(pod string) metrics.Result {
		return metrics.Result{Target: metrics.Target{Name: pod}, Err: errors.New("timeout")}
	}
	notReady := func(pod string) metrics.Result {
		return metrics.Result{Target: metrics.Target{Name: pod}, Err: errRouterNotReady}
	}
	ttft := func(fast, slow float64) []rollout.Bucket {
		return []rollout.Bucket{
			{UpperBound: 0.1, Count: fast}, {UpperBound: 0.5, Count: fast}, {UpperBound: 1, Count: fast},
			{UpperBound: 2.5, Count: fast + slow}, {UpperBound: math.Inf(1), Count: fast + slow},
		}
	}

	type want struct {
		requests, errors int64
		ttft             []rollout.Bucket
		baselines        []string
	}
	steps := []struct {
		name    string
		results []metrics.Result
		want    want
	}{
		{
			name:    "first scrape only sets baselines",
			results: []metrics.Result{ok("a", routerCounts{requests: 50, errors: 2, fast: 48}), ok("b", routerCounts{})},
			want:    want{baselines: []string{"a", "b"}},
		},
		{
			name: "growth is summed over the pods",
			results: []metrics.Result{
				ok("a", routerCounts{requests: 60, errors: 3, fast: 57}),
				ok("b", routerCounts{requests: 5, fast: 4, slow: 1}),
			},
			want: want{requests: 15, errors: 1, ttft: ttft(13, 1), baselines: []string{"a", "b"}},
		},
		{
			name: "a reset on one pod counts its new value and is not hidden by the other",
			results: []metrics.Result{
				ok("a", routerCounts{requests: 4, errors: 1, fast: 3}),
				ok("b", routerCounts{requests: 10, fast: 8, slow: 2}),
			},
			want: want{requests: 9, errors: 1, ttft: ttft(7, 1), baselines: []string{"a", "b"}},
		},
		{
			name:    "a failed pod keeps its baseline and a new pod only sets one",
			results: []metrics.Result{failed("a"), ok("b", routerCounts{requests: 12, fast: 10, slow: 2}), ok("c", routerCounts{requests: 99})},
			want:    want{requests: 2, ttft: ttft(2, 0), baselines: []string{"a", "b", "c"}},
		},
		{
			name:    "a pod that is not ready keeps its baseline",
			results: []metrics.Result{notReady("a"), ok("b", routerCounts{requests: 12, fast: 10, slow: 2}), ok("c", routerCounts{requests: 99})},
			want:    want{ttft: ttft(0, 0), baselines: []string{"a", "b", "c"}},
		},
		{
			name:    "the failed pod's traffic counts once it answers, and a gone pod is dropped",
			results: []metrics.Result{ok("a", routerCounts{requests: 7, errors: 1, fast: 6}), ok("c", routerCounts{requests: 99})},
			want:    want{requests: 3, ttft: ttft(3, 0), baselines: []string{"a", "c"}},
		},
	}
	var prev map[string]canarySeries
	for _, step := range steps {
		got := canaryTraffic(step.results, md, prev)
		if got.requests != step.want.requests || got.errors != step.want.errors {
			t.Errorf("%s: requests, errors = %d, %d, want %d, %d", step.name,
				got.requests, got.errors, step.want.requests, step.want.errors)
		}
		if !reflect.DeepEqual(got.ttft, step.want.ttft) {
			t.Errorf("%s: ttft = %v, want %v", step.name, got.ttft, step.want.ttft)
		}
		var pods []string
		for _, p := range []string{"a", "b", "c"} {
			if _, ok := got.baselines[p]; ok {
				pods = append(pods, p)
			}
		}
		if !reflect.DeepEqual(pods, step.want.baselines) {
			t.Errorf("%s: baselines for %v, want %v", step.name, pods, step.want.baselines)
		}
		prev = got.baselines
	}

	// The router drops a version's series when its Service goes away, which
	// reads as zero and then as a counter starting over.
	prev = canaryTraffic([]metrics.Result{ok("a", routerCounts{requests: 30, fast: 30})}, md, nil).baselines
	gone := canaryTraffic([]metrics.Result{{Target: metrics.Target{Name: "a"}, Sample: metrics.Sample{}}}, md, prev)
	if gone.requests != 0 || gone.ttft != nil {
		t.Errorf("dropped series = %d requests, ttft %v, want none", gone.requests, gone.ttft)
	}
	back := canaryTraffic([]metrics.Result{ok("a", routerCounts{requests: 3, fast: 3})}, md, gone.baselines)
	if back.requests != 3 || !reflect.DeepEqual(back.ttft, ttft(3, 0)) {
		t.Errorf("series back = %d requests, ttft %v, want 3 fast", back.requests, back.ttft)
	}
}

func TestCanaryPodHealth(t *testing.T) {
	pod := func(ready bool, restarts int32, waiting string) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		cs := corev1.ContainerStatus{RestartCount: restarts}
		if waiting != "" {
			cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: waiting}
		}
		return corev1.Pod{Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			ContainerStatuses: []corev1.ContainerStatus{cs},
		}}
	}
	terminating := pod(false, 9, "CrashLoopBackOff")
	terminating.DeletionTimestamp = new(metav1.Now())

	tests := []struct {
		name         string
		pods         []corev1.Pod
		ready        int32
		restarts     int32
		crashLooping bool
	}{
		{name: "no pods"},
		{name: "ready and loading", pods: []corev1.Pod{pod(true, 0, ""), pod(false, 1, "")}, ready: 1, restarts: 1},
		{name: "back off", pods: []corev1.Pod{pod(false, 1, "CrashLoopBackOff")}, restarts: 1, crashLooping: true},
		{name: "running between restarts", pods: []corev1.Pod{pod(true, 3, "")}, ready: 1, restarts: 3, crashLooping: true},
		{name: "terminating pods are left out", pods: []corev1.Pod{terminating, pod(true, 0, "")}, ready: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready, restarts, crashLooping := canaryPodHealth(tt.pods)
			if ready != tt.ready || restarts != tt.restarts || crashLooping != tt.crashLooping {
				t.Errorf("canaryPodHealth() = %d, %d, %t, want %d, %d, %t",
					ready, restarts, crashLooping, tt.ready, tt.restarts, tt.crashLooping)
			}
		})
	}
}

func TestAnalysisStatusRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	st := rollout.State{
		LastCheck:          now,
		NotReadySince:      now.Add(-time.Minute),
		HealthyFor:         90 * time.Second,
		ConsecutiveHealthy: 3,
		Window: rollout.Window{Requests: 4, Errors: 1, TTFT: []rollout.Bucket{
			{UpperBound: 0.25, Count: 3}, {UpperBound: math.Inf(1), Count: 4},
		}},
		LastVerdict: rollout.VerdictContinue,
		LastReason:  rollout.ReasonInsufficientTraffic,
	}
	a := analysisStatus(st, "abc", string(st.LastReason), "4 of minimum 10 requests so far")
	if a.Window.TTFT[1].Le != "+Inf" {
		t.Errorf("+Inf bucket stored as %q", a.Window.TTFT[1].Le)
	}
	got := analysisState(a, "abc")
	if !got.LastCheck.Equal(st.LastCheck) || !got.NotReadySince.Equal(st.NotReadySince) {
		t.Errorf("times = %v, %v, want %v, %v", got.LastCheck, got.NotReadySince, st.LastCheck, st.NotReadySince)
	}
	got.LastCheck, got.NotReadySince = st.LastCheck, st.NotReadySince
	if !reflect.DeepEqual(got, st) {
		t.Errorf("analysisState() = %+v, want %+v", got, st)
	}
	if fresh := analysisState(a, "other"); !reflect.DeepEqual(fresh, rollout.State{}) {
		t.Errorf("state of another canary spec = %+v, want the zero state", fresh)
	}
}

func TestStableModelFollowsThePromotion(t *testing.T) {
	v1 := servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v1"}
	v2 := servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v2"}
	v3 := servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v3"}
	canary := &servingv1alpha1.CanarySpec{Model: v2, Weight: 10}
	rolledBack := &servingv1alpha1.LastRolloutStatus{Result: servingv1alpha1.RolloutRolledBack, CanaryHash: canaryHash(canary)}
	promoted := &servingv1alpha1.LastRolloutStatus{
		Result: servingv1alpha1.RolloutPromoted, CanaryHash: canaryHash(canary),
		PromotedSource: v2.Source, PromotedRevision: v2.Revision,
		ReplacedSource: v1.Source, ReplacedRevision: v1.Revision,
	}
	tests := []struct {
		name   string
		model  servingv1alpha1.ModelSource
		canary *servingv1alpha1.CanarySpec
		last   *servingv1alpha1.LastRolloutStatus
		want   servingv1alpha1.ModelSource
		active bool
	}{
		{name: "no canary", model: v1, want: v1},
		{name: "undecided canary", model: v1, canary: canary, want: v1, active: true},
		{name: "promoted canary in place", model: v1, canary: canary, last: promoted, want: v2},
		{name: "rolled back canary in place", model: v1, canary: canary, last: rolledBack, want: v1},
		{name: "promoted canary removed", model: v1, last: promoted, want: v2},
		{
			name: "weight changed after a promotion", model: v1,
			canary: &servingv1alpha1.CanarySpec{Model: v2, Weight: 50}, last: promoted, want: v2,
		},
		{
			name: "weight changed after a rollback", model: v1,
			canary: &servingv1alpha1.CanarySpec{Model: v2, Weight: 20}, last: rolledBack, want: v1,
		},
		{
			name: "new canary after a promotion runs next to the promoted model", model: v1,
			canary: &servingv1alpha1.CanarySpec{Model: v3, Weight: 10}, last: promoted, want: v2, active: true,
		},
		{name: "spec.model caught up with the promotion", model: v2, last: promoted, want: v2},
		{name: "spec.model moved on", model: v3, canary: canary, last: promoted, want: v3},
		{
			name:  "defaulted revision is the same model",
			model: servingv1alpha1.ModelSource{Source: v1.Source},
			last: &servingv1alpha1.LastRolloutStatus{
				Result: servingv1alpha1.RolloutPromoted, PromotedSource: v2.Source, PromotedRevision: v2.Revision,
				ReplacedSource: v1.Source, ReplacedRevision: "main",
			},
			want: v2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := &servingv1alpha1.ModelDeployment{
				Spec:   servingv1alpha1.ModelDeploymentSpec{Model: tt.model},
				Status: servingv1alpha1.ModelDeploymentStatus{LastRollout: tt.last},
			}
			if tt.canary != nil {
				md.Spec.Rollout = &servingv1alpha1.RolloutSpec{Canary: tt.canary}
			}
			if got := stableModel(md); got != tt.want {
				t.Errorf("stableModel() = %+v, want %+v", got, tt.want)
			}
			if got := canaryActive(md); got != tt.active {
				t.Errorf("canaryActive() = %t, want %t", got, tt.active)
			}
		})
	}
}

func TestCanaryHashCoversOnlyTheModel(t *testing.T) {
	base := servingv1alpha1.CanarySpec{Model: servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "main"}, Weight: 10}
	same := []servingv1alpha1.CanarySpec{
		{Model: base.Model, Weight: 90},
		{Model: servingv1alpha1.ModelSource{Source: base.Model.Source}, Weight: 10},
	}
	for _, c := range same {
		if canaryHash(&c) != canaryHash(&base) {
			t.Errorf("canaryHash(%+v) differs from %+v", c, base)
		}
	}
	other := servingv1alpha1.CanarySpec{Model: servingv1alpha1.ModelSource{Source: base.Model.Source, Revision: "v2"}, Weight: 10}
	if canaryHash(&other) == canaryHash(&base) {
		t.Errorf("canaryHash ignores the revision")
	}
}
