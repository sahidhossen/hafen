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
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/metrics"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
	"github.com/sahidhossen/hafen/internal/scaler"
)

// metricNames maps a runtime profile's metric names to the names the
// metrics package reads. vLLM also exposes running requests, a request
// counter and the legacy KV cache name; custom runtimes only promise what
// the profile lists.
func metricNames(rt servingv1alpha1.Runtime, m hafenruntime.MetricNames) metrics.Names {
	if rt != servingv1alpha1.RuntimeVLLM {
		return metrics.Names{Waiting: m.QueueDepth, KVCache: m.KVCacheUsage}
	}
	n := metrics.VLLMNames()
	n.Waiting = m.QueueDepth
	if m.KVCacheUsage != "" {
		n.KVCache = m.KVCacheUsage
	}
	return n
}

// metricFilter selects the series of md's model. vLLM labels every series
// with model_name, which is the served model name, md's name.
func metricFilter(md *servingv1alpha1.ModelDeployment) metrics.Filter {
	if md.Spec.Runtime != servingv1alpha1.RuntimeVLLM {
		return nil
	}
	return metrics.Filter{"model_name": md.Name}
}

// podScrape is the scrape of one running pod on one tick.
type podScrape struct {
	uid    types.UID
	pod    string
	sample metrics.Sample
	err    error
}

// podSignals is what the scrapes of one tick add up to.
type podSignals struct {
	signals scaler.Signals
	// counters holds each scraped pod's request counter, to compare on the
	// next tick.
	counters map[types.UID]float64
	// failed is the number of pods whose scrape failed.
	failed int
}

// buildSignals sums the waiting and running requests of the pods that
// answered, takes the fullest KV cache, and reports traffic when a request
// counter rose since prev or any request is running or waiting. A pod with no
// previous counter, new or first seen after an operator restart, cannot tell
// whether traffic happened, so it only counts through its running and waiting
// requests. Replica counts and router pending are left to the caller.
func buildSignals(scrapes []podScrape, n metrics.Names, f metrics.Filter, prev map[types.UID]float64) podSignals {
	out := podSignals{counters: make(map[types.UID]float64, len(scrapes))}
	s := &out.signals
	for _, ps := range scrapes {
		if ps.err != nil {
			out.failed++
			if c, ok := prev[ps.uid]; ok {
				// Keep the last counter, so one failed scrape does not hide
				// the traffic between the ticks around it.
				out.counters[ps.uid] = c
			}
			continue
		}
		waiting, _ := ps.sample.Waiting(n, f)
		running, _ := ps.sample.Running(n, f)
		s.Waiting += int64(waiting)
		s.Running += int64(running)
		if kv, ok := ps.sample.KVCachePercent(n, f); ok {
			s.MaxKVCachePercent = max(s.MaxKVCachePercent, float64(kv))
		}
		if waiting > 0 || running > 0 {
			s.TrafficSeen = true
		}
		total, ok := ps.sample.Requests(n, f)
		if !ok {
			continue
		}
		out.counters[ps.uid] = total
		if last, seen := prev[ps.uid]; seen {
			// A lower value means the counter reset, for example after the
			// container restarted, so anything above zero is new traffic.
			if total > last || (total < last && total > 0) {
				s.TrafficSeen = true
			}
		}
	}
	return out
}

// routerTraffic reports whether the router pods routed a request to the model
// since prev, the request counters of the previous tick, and returns the
// counters to compare the next tick against. A router pod with no previous
// counters, new or first seen after an operator restart, only sets its
// baseline. For a known pod a counter that rose, a lower counter above zero
// (the router restarted) or a new series above zero is traffic; a series that
// is gone, such as a finished canary, is not. A request in flight is traffic
// too, since the counters only count finished requests. A pod that did not
// answer keeps its old counters, and when no router pod could be read prev is
// kept as it is.
func routerTraffic(prev map[string]map[string]float64, load RouterLoad) (bool, map[string]map[string]float64) {
	if len(load.Requests) == 0 && len(load.Unanswered) == 0 {
		return load.InFlight > 0, prev
	}
	next := make(map[string]map[string]float64, len(load.Requests)+len(load.Unanswered))
	for _, name := range load.Unanswered {
		if p, ok := prev[name]; ok {
			next[name] = p
		}
	}
	seen := load.InFlight > 0
	for name, cur := range load.Requests {
		next[name] = cur
		last, known := prev[name]
		if !known {
			continue
		}
		for version, total := range cur {
			before, had := last[version]
			if total > before || (had && total < before && total > 0) {
				seen = true
			}
		}
	}
	return seen, next
}

// queueMetricChanges finds the answering pods whose scrape has no series of
// the queue metric n.Waiting, which the scaler would silently count as an
// empty queue. prev holds the pods that had none on the last tick. It returns
// the pods that lost the metric since, the pods that have it again, and the
// pods to compare the next tick against. A pod whose scrape failed or held no
// series at all keeps its last state: a failed scrape says nothing about the
// metric, and TEI serves an empty /metrics until its first request, so an
// empty scrape is a server that has not served yet, not a wrong metric name.
// Without a queue metric, as for a custom runtime that does not scale on
// queue depth, nothing is missing.
func queueMetricChanges(
	scrapes []podScrape, n metrics.Names, f metrics.Filter, prev map[types.UID]bool,
) (lost, found []string, next map[types.UID]bool) {
	next = map[types.UID]bool{}
	if n.Waiting == "" {
		return nil, nil, next
	}
	for _, ps := range scrapes {
		if ps.err != nil || ps.sample.Empty() {
			if prev[ps.uid] {
				next[ps.uid] = true
			}
			continue
		}
		_, ok := ps.sample.Waiting(n, f)
		switch {
		case !ok && !prev[ps.uid]:
			lost = append(lost, ps.pod)
		case ok && prev[ps.uid]:
			found = append(found, ps.pod)
		}
		if !ok {
			next[ps.uid] = true
		}
	}
	return lost, found, next
}

// describeFilter renders f as Prometheus label matchers, such as
// {model_name="chat"}, or an empty string when f selects every series.
func describeFilter(f metrics.Filter) string {
	if len(f) == 0 {
		return ""
	}
	parts := make([]string, 0, len(f))
	for _, k := range slices.Sorted(maps.Keys(f)) {
		parts = append(parts, fmt.Sprintf("%s=%q", k, f[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}
