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
	"fmt"
	"maps"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
	"github.com/sahidhossen/hafen/internal/scaler"
)

// vllmLoad is what a fake vLLM pod reports for one model.
type vllmLoad struct {
	waiting, running, kv, requests, tokens float64
}

// vllmSample builds the sample a vLLM pod serving model would return. A
// second model on the same server shows that the filter applies.
func vllmSample(model string, l vllmLoad) metrics.Sample {
	text := fmt.Sprintf(`vllm:num_requests_waiting{model_name=%[1]q} %[2]g
vllm:num_requests_waiting{model_name="other"} 100
vllm:num_requests_running{model_name=%[1]q} %[3]g
vllm:kv_cache_usage_perc{model_name=%[1]q} %[4]g
vllm:request_success_total{model_name=%[1]q,finished_reason="stop"} %[5]g
vllm:request_success_total{model_name="other",finished_reason="stop"} 1000
vllm:generation_tokens_total{model_name=%[1]q} %[6]g
vllm:generation_tokens_total{model_name="other"} 5000
`, model, l.waiting, l.running, l.kv, l.requests, l.tokens)
	s, err := metrics.Parse([]byte(text), "")
	if err != nil {
		panic(err)
	}
	return s
}

func TestMetricNames(t *testing.T) {
	vllm := metricNames(servingv1alpha1.RuntimeVLLM, hafenruntime.MetricNames{
		QueueDepth: "custom:waiting", KVCacheUsage: hafenruntime.VLLMKVCacheMetric,
	})
	want := metrics.VLLMNames()
	want.Waiting = "custom:waiting"
	if vllm != want {
		t.Errorf("vllm names = %+v, want %+v", vllm, want)
	}

	custom := metricNames(servingv1alpha1.RuntimeCustom, hafenruntime.MetricNames{QueueDepth: "queue"})
	if custom != (metrics.Names{Waiting: "queue"}) {
		t.Errorf("custom names = %+v, want only the queue depth", custom)
	}
}

func TestBuildSignals(t *testing.T) {
	const model = "llama"
	names := metrics.VLLMNames()
	filter := metrics.Filter{"model_name": model}
	errScrape := errors.New("connection refused")
	pod := func(uid string, l vllmLoad) podScrape {
		return podScrape{uid: types.UID(uid), sample: vllmSample(model, l)}
	}

	tests := []struct {
		name         string
		scrapes      []podScrape
		prev         map[types.UID]float64
		want         scaler.Signals
		wantCounters map[types.UID]float64
		wantFailed   int
	}{
		{
			name:         "no pods",
			wantCounters: map[types.UID]float64{},
		},
		{
			name: "sums queues and takes the fullest cache",
			scrapes: []podScrape{
				pod("a", vllmLoad{waiting: 4, running: 2, kv: 0.5, requests: 10}),
				pod("b", vllmLoad{waiting: 3, running: 1, kv: 0.91, requests: 7}),
			},
			prev:         map[types.UID]float64{"a": 10, "b": 7},
			want:         scaler.Signals{Waiting: 7, Running: 3, MaxKVCachePercent: 91, TrafficSeen: true},
			wantCounters: map[types.UID]float64{"a": 10, "b": 7},
		},
		{
			name:         "idle pod with unchanged counter",
			scrapes:      []podScrape{pod("a", vllmLoad{requests: 10})},
			prev:         map[types.UID]float64{"a": 10},
			wantCounters: map[types.UID]float64{"a": 10},
		},
		{
			name:         "counter rose between ticks",
			scrapes:      []podScrape{pod("a", vllmLoad{requests: 12})},
			prev:         map[types.UID]float64{"a": 10},
			want:         scaler.Signals{TrafficSeen: true},
			wantCounters: map[types.UID]float64{"a": 12},
		},
		{
			name:         "counter reset with new requests",
			scrapes:      []podScrape{pod("a", vllmLoad{requests: 2})},
			prev:         map[types.UID]float64{"a": 10},
			want:         scaler.Signals{TrafficSeen: true},
			wantCounters: map[types.UID]float64{"a": 2},
		},
		{
			name:         "counter reset to zero",
			scrapes:      []podScrape{pod("a", vllmLoad{})},
			prev:         map[types.UID]float64{"a": 10},
			wantCounters: map[types.UID]float64{"a": 0},
		},
		{
			name:         "first sight of a pod is not traffic",
			scrapes:      []podScrape{pod("new", vllmLoad{requests: 50})},
			wantCounters: map[types.UID]float64{"new": 50},
		},
		{
			name: "failed pod is counted and keeps its counter",
			scrapes: []podScrape{
				pod("a", vllmLoad{waiting: 2, requests: 10}),
				{uid: "b", err: errScrape},
				{uid: "c", err: errScrape},
			},
			prev:         map[types.UID]float64{"a": 10, "b": 4, "gone": 9},
			want:         scaler.Signals{Waiting: 2, TrafficSeen: true},
			wantCounters: map[types.UID]float64{"a": 10, "b": 4},
			wantFailed:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildSignals(tt.scrapes, names, filter, tt.prev)
			if got.signals != tt.want {
				t.Errorf("signals = %+v, want %+v", got.signals, tt.want)
			}
			if !maps.Equal(got.counters, tt.wantCounters) {
				t.Errorf("counters = %v, want %v", got.counters, tt.wantCounters)
			}
			if got.failed != tt.wantFailed {
				t.Errorf("failed = %d, want %d", got.failed, tt.wantFailed)
			}
		})
	}
}

func TestRouterTraffic(t *testing.T) {
	type counters = map[string]map[string]float64
	prev := counters{"router-a": {"stable": 10}, "router-b": {"stable": 4, "canary": 2}}

	tests := []struct {
		name     string
		prev     counters
		load     RouterLoad
		wantSeen bool
		wantNext counters
	}{
		{
			name:     "first tick after an operator restart only sets baselines",
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}}},
			wantNext: counters{"router-a": {"stable": 10}},
		},
		{
			name:     "unchanged counters are no traffic",
			prev:     prev,
			load:     RouterLoad{Requests: prev},
			wantNext: prev,
		},
		{
			name:     "a rise on one of several router pods is traffic",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}, "router-b": {"stable": 5, "canary": 2}}},
			wantSeen: true,
			wantNext: counters{"router-a": {"stable": 10}, "router-b": {"stable": 5, "canary": 2}},
		},
		{
			name:     "a lower counter above zero is a router restart with traffic",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 3}, "router-b": {"stable": 4, "canary": 2}}},
			wantSeen: true,
			wantNext: counters{"router-a": {"stable": 3}, "router-b": {"stable": 4, "canary": 2}},
		},
		{
			name:     "a new series on a known router pod is traffic",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10, "canary": 1}, "router-b": {"stable": 4, "canary": 2}}},
			wantSeen: true,
			wantNext: counters{"router-a": {"stable": 10, "canary": 1}, "router-b": {"stable": 4, "canary": 2}},
		},
		{
			name:     "a series that is gone, such as a finished canary, is no traffic",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}, "router-b": {"stable": 4}}},
			wantNext: counters{"router-a": {"stable": 10}, "router-b": {"stable": 4}},
		},
		{
			name:     "a new router pod only sets its baseline and a gone one is dropped",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}, "router-c": {"stable": 50}}},
			wantNext: counters{"router-a": {"stable": 10}, "router-c": {"stable": 50}},
		},
		{
			name:     "a router pod that did not answer keeps its counters",
			prev:     prev,
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}}, Unanswered: []string{"router-b"}},
			wantNext: prev,
		},
		{
			name:     "a request in flight is traffic though no counter rose",
			prev:     prev,
			load:     RouterLoad{Requests: prev, InFlight: 1},
			wantSeen: true,
			wantNext: prev,
		},
		{
			name:     "a request in flight is traffic on the first tick after an operator restart",
			load:     RouterLoad{Requests: counters{"router-a": {"stable": 10}}, InFlight: 1},
			wantSeen: true,
			wantNext: counters{"router-a": {"stable": 10}},
		},
		{
			name:     "no router pod read keeps every counter",
			prev:     prev,
			load:     RouterLoad{},
			wantNext: prev,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen, next := routerTraffic(tt.prev, tt.load)
			if seen != tt.wantSeen {
				t.Errorf("traffic seen = %v, want %v", seen, tt.wantSeen)
			}
			if !maps.EqualFunc(next, tt.wantNext, maps.Equal) {
				t.Errorf("next = %v, want %v", next, tt.wantNext)
			}
		})
	}
}

func TestQueueMetricChanges(t *testing.T) {
	vllm := metricNames(servingv1alpha1.RuntimeVLLM, hafenruntime.MetricNames{QueueDepth: hafenruntime.VLLMQueueDepthMetric})
	custom := metrics.Names{Waiting: "te_queue_size"}
	chat := metrics.Filter{"model_name": "chat"}
	with := func(uid string) podScrape {
		return podScrape{uid: types.UID(uid), pod: "pod-" + uid, sample: vllmSample("chat", vllmLoad{})}
	}
	without := func(uid string) podScrape {
		// The pod serves another model name, so no series matches the filter.
		return podScrape{uid: types.UID(uid), pod: "pod-" + uid, sample: vllmSample("other-name", vllmLoad{})}
	}
	failed := func(uid string) podScrape {
		return podScrape{uid: types.UID(uid), pod: "pod-" + uid, err: errors.New("connection refused")}
	}
	missing := func(uids ...string) map[types.UID]bool {
		m := map[types.UID]bool{}
		for _, u := range uids {
			m[types.UID(u)] = true
		}
		return m
	}

	tests := []struct {
		name      string
		scrapes   []podScrape
		names     metrics.Names
		filter    metrics.Filter
		prev      map[types.UID]bool
		wantLost  []string
		wantFound []string
		wantNext  map[types.UID]bool
	}{
		{
			name:     "every pod exposes the metric",
			scrapes:  []podScrape{with("a"), with("b")},
			names:    vllm,
			filter:   chat,
			wantNext: missing(),
		},
		{
			name:     "a pod without the series is lost once",
			scrapes:  []podScrape{with("a"), without("b")},
			names:    vllm,
			filter:   chat,
			wantLost: []string{"pod-b"},
			wantNext: missing("b"),
		},
		{
			name:     "a pod still without the series is not reported again",
			scrapes:  []podScrape{without("b")},
			names:    vllm,
			filter:   chat,
			prev:     missing("b"),
			wantNext: missing("b"),
		},
		{
			name:      "a pod with the series again is found",
			scrapes:   []podScrape{with("b")},
			names:     vllm,
			filter:    chat,
			prev:      missing("b"),
			wantFound: []string{"pod-b"},
			wantNext:  missing(),
		},
		{
			name:     "a failed scrape keeps the last state",
			scrapes:  []podScrape{failed("a"), failed("b")},
			names:    vllm,
			filter:   chat,
			prev:     missing("b"),
			wantNext: missing("b"),
		},
		{
			name: "an empty scrape, as from TEI before its first request, keeps the last state",
			scrapes: []podScrape{
				{uid: "a", pod: "pod-a", sample: metrics.Sample{}},
				{uid: "b", pod: "pod-b", sample: metrics.Sample{}},
			},
			names:    custom,
			prev:     missing("b"),
			wantNext: missing("b"),
		},
		{
			name:     "a pod that is gone is dropped",
			scrapes:  []podScrape{with("a")},
			names:    vllm,
			filter:   chat,
			prev:     missing("b"),
			wantNext: missing(),
		},
		{
			name:     "a custom runtime metric that is not exposed is lost",
			scrapes:  []podScrape{with("a")},
			names:    custom,
			wantLost: []string{"pod-a"},
			wantNext: missing("a"),
		},
		{
			name:     "without a queue metric nothing is missing",
			scrapes:  []podScrape{with("a")},
			names:    metrics.Names{},
			prev:     missing("a"),
			wantNext: missing(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lost, found, next := queueMetricChanges(tt.scrapes, tt.names, tt.filter, tt.prev)
			if !slices.Equal(lost, tt.wantLost) {
				t.Errorf("lost = %v, want %v", lost, tt.wantLost)
			}
			if !slices.Equal(found, tt.wantFound) {
				t.Errorf("found = %v, want %v", found, tt.wantFound)
			}
			if !maps.Equal(next, tt.wantNext) {
				t.Errorf("next = %v, want %v", next, tt.wantNext)
			}
		})
	}
}

func TestDescribeFilter(t *testing.T) {
	if got := describeFilter(nil); got != "" {
		t.Errorf("describeFilter(nil) = %q, want empty", got)
	}
	if got, want := describeFilter(metrics.Filter{"model_name": "chat", "a": "b"}), `{a="b",model_name="chat"}`; got != want {
		t.Errorf("describeFilter = %q, want %q", got, want)
	}
}
