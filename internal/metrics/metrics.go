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

// Package metrics scrapes a model server's Prometheus endpoint and extracts
// the load signals the scaler uses. It has no Kubernetes client.
package metrics

import (
	"cmp"
	"math"
	"slices"
	"strconv"

	dto "github.com/prometheus/client_model/go"
)

const (
	// VLLMWaitingMetric counts requests queued in a vLLM engine.
	VLLMWaitingMetric = "vllm:num_requests_waiting"
	// VLLMRunningMetric counts requests generating tokens in a vLLM engine.
	VLLMRunningMetric = "vllm:num_requests_running"
	// VLLMKVCacheMetric is the KV cache usage of a vLLM engine, from 0 to 1.
	VLLMKVCacheMetric = "vllm:kv_cache_usage_perc"
	// VLLMLegacyKVCacheMetric is the name older vLLM versions use for
	// VLLMKVCacheMetric.
	VLLMLegacyKVCacheMetric = "vllm:gpu_cache_usage_perc"
	// VLLMRequestsMetric counts completed requests in a vLLM engine.
	VLLMRequestsMetric = "vllm:request_success_total"
	// VLLMGenerationTokensMetric counts the tokens a vLLM engine generated.
	VLLMGenerationTokensMetric = "vllm:generation_tokens_total"
)

// Names are the metrics read from a runtime. An empty name means the runtime
// does not expose that signal.
type Names struct {
	Waiting string
	Running string
	KVCache string
	// LegacyKVCache is read when KVCache is missing.
	LegacyKVCache string
	// Requests is a monotonic counter of handled requests.
	Requests string
	// GenerationTokens is a monotonic counter of generated tokens.
	GenerationTokens string
}

// VLLMNames returns the metric names vLLM exposes.
func VLLMNames() Names {
	return Names{
		Waiting:          VLLMWaitingMetric,
		Running:          VLLMRunningMetric,
		KVCache:          VLLMKVCacheMetric,
		LegacyKVCache:    VLLMLegacyKVCacheMetric,
		Requests:         VLLMRequestsMetric,
		GenerationTokens: VLLMGenerationTokensMetric,
	}
}

// Filter selects series whose labels have all the given values, for example
// model_name=<served name> when one server hosts several models.
type Filter map[string]string

type series struct {
	labels map[string]string
	value  float64
}

// bucketSuffix and labelLe name the cumulative bucket series of a histogram
// in the text format.
const (
	bucketSuffix = "_bucket"
	labelLe      = "le"
)

// Sample is one parsed scrape. Gauge, counter and untyped series are kept,
// and each histogram as its <name>_bucket series with an "le" label, the way
// the text format writes them. Summaries are dropped.
type Sample struct {
	series map[string][]series
}

func newSample(families map[string]*dto.MetricFamily) Sample {
	s := Sample{series: make(map[string][]series, len(families))}
	for name, mf := range families {
		for _, m := range mf.GetMetric() {
			if m.Histogram != nil {
				s.addHistogram(name, m)
				continue
			}
			var v float64
			switch {
			case m.Gauge != nil:
				v = m.GetGauge().GetValue()
			case m.Counter != nil:
				v = m.GetCounter().GetValue()
			case m.Untyped != nil:
				v = m.GetUntyped().GetValue()
			default:
				continue
			}
			labels := make(map[string]string, len(m.GetLabel()))
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			s.series[name] = append(s.series[name], series{labels: labels, value: v})
		}
	}
	return s
}

// Empty reports whether the scrape holds no series at all.
func (s Sample) Empty() bool {
	return len(s.series) == 0
}

// addHistogram stores the buckets of one histogram series. The protobuf form
// leaves out the +Inf bucket, which holds the sample count.
func (s Sample) addHistogram(name string, m *dto.Metric) {
	h := m.GetHistogram()
	bucket := func(le, count float64) {
		labels := make(map[string]string, len(m.GetLabel())+1)
		for _, lp := range m.GetLabel() {
			labels[lp.GetName()] = lp.GetValue()
		}
		labels[labelLe] = strconv.FormatFloat(le, 'g', -1, 64)
		s.series[name+bucketSuffix] = append(s.series[name+bucketSuffix], series{labels: labels, value: count})
	}
	hasInf := false
	for _, b := range h.GetBucket() {
		bucket(b.GetUpperBound(), float64(b.GetCumulativeCount()))
		hasInf = hasInf || math.IsInf(b.GetUpperBound(), 1)
	}
	if !hasInf {
		bucket(math.Inf(1), float64(h.GetSampleCount()))
	}
}

// values returns the finite values of name that match f. NaN and infinite
// values are skipped: vLLM reports NaN for some gauges before the engine has
// stats, and one such series must not poison a sum.
func (s Sample) values(name string, f Filter) []float64 {
	if name == "" {
		return nil
	}
	var out []float64
	for _, sr := range s.series[name] {
		if !matches(sr.labels, f) || math.IsNaN(sr.value) || math.IsInf(sr.value, 0) {
			continue
		}
		out = append(out, sr.value)
	}
	return out
}

func matches(labels map[string]string, f Filter) bool {
	for k, v := range f {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// Sum adds the matching series of name. found is false when no finite series
// matches.
func (s Sample) Sum(name string, f Filter) (sum float64, found bool) {
	vs := s.values(name, f)
	for _, v := range vs {
		sum += v
	}
	return sum, len(vs) > 0
}

// Max returns the largest matching series of name. found is false when no
// finite series matches.
func (s Sample) Max(name string, f Filter) (maxValue float64, found bool) {
	vs := s.values(name, f)
	if len(vs) == 0 {
		return 0, false
	}
	maxValue = vs[0]
	for _, v := range vs[1:] {
		maxValue = max(maxValue, v)
	}
	return maxValue, true
}

// Waiting returns the queued requests, summed over engines.
func (s Sample) Waiting(n Names, f Filter) (float64, bool) {
	return s.Sum(n.Waiting, f)
}

// Running returns the requests generating tokens, summed over engines.
func (s Sample) Running(n Names, f Filter) (float64, bool) {
	return s.Sum(n.Running, f)
}

// Requests returns the handled-request counter, summed over labels such as
// finished_reason. It only grows while the pod lives, so the scaler compares
// two scrapes to tell whether traffic happened.
func (s Sample) Requests(n Names, f Filter) (float64, bool) {
	return s.Sum(n.Requests, f)
}

// GenerationTokens returns the generated-token counter, summed over engines.
func (s Sample) GenerationTokens(n Names, f Filter) (float64, bool) {
	return s.Sum(n.GenerationTokens, f)
}

// KVCachePercent returns KV cache usage as an integer percent from 0 to 100,
// matching maxKvCacheUsagePercent. With several engines it takes the fullest
// one, because a single full engine already makes requests wait.
func (s Sample) KVCachePercent(n Names, f Filter) (int32, bool) {
	v, ok := s.Max(n.KVCache, f)
	if !ok {
		v, ok = s.Max(n.LegacyKVCache, f)
	}
	if !ok {
		return 0, false
	}
	return int32(math.Round(min(max(v, 0), 1) * 100)), true
}

// Bucket is one cumulative histogram bucket.
type Bucket struct {
	// UpperBound is the bucket's "le" label. The last bucket is +Inf.
	UpperBound float64
	// Count is the number of observations less than or equal to UpperBound.
	Count float64
}

// Buckets returns the cumulative buckets of histogram name, summed per upper
// bound over the matching series and sorted by upper bound. found is false
// when no series matches. Series with an unparsable "le" label are skipped.
func (s Sample) Buckets(name string, f Filter) (buckets []Bucket, found bool) {
	byLe := map[float64]float64{}
	for _, sr := range s.series[name+bucketSuffix] {
		if !matches(sr.labels, f) || math.IsNaN(sr.value) || math.IsInf(sr.value, 0) {
			continue
		}
		le, err := strconv.ParseFloat(sr.labels[labelLe], 64)
		if err != nil || math.IsNaN(le) {
			continue
		}
		byLe[le] += sr.value
	}
	if len(byLe) == 0 {
		return nil, false
	}
	buckets = make([]Bucket, 0, len(byLe))
	for le, count := range byLe {
		buckets = append(buckets, Bucket{UpperBound: le, Count: count})
	}
	slices.SortFunc(buckets, func(a, b Bucket) int { return cmp.Compare(a.UpperBound, b.UpperBound) })
	return buckets, true
}
