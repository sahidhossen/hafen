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

// Package modelmetrics turns what the operator observes about each model
// version into Prometheus gauges. It holds no Kubernetes client: callers pass
// in the numbers they scraped and listed.
package modelmetrics

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sahidhossen/hafen/internal/rollout"
)

// Metric names. Dashboards and alerts read them, so they are a stable
// interface. Every metric has the labels namespace, model (the
// ModelDeployment name) and version (stable or canary).
const (
	// MetricDesiredReplicas is the replica count the operator asks for.
	MetricDesiredReplicas = "hafen_model_desired_replicas"
	// MetricReadyReplicas is the number of ready pods.
	MetricReadyReplicas = "hafen_model_ready_replicas"
	// MetricWaitingRequests is the number of requests queued in the pods.
	MetricWaitingRequests = "hafen_model_waiting_requests"
	// MetricKVCacheUsage is the KV cache usage of the fullest pod, in percent.
	MetricKVCacheUsage = "hafen_model_kv_cache_usage_percent"
	// MetricGenerationTokensPerSecond is the token generation rate over all
	// pods during the last collection interval.
	MetricGenerationTokensPerSecond = "hafen_model_generation_tokens_per_second"
	// MetricTimeToFirstToken is a quantile of the router's time to first
	// token during the last collection interval. Extra label: quantile.
	MetricTimeToFirstToken = "hafen_model_time_to_first_token_seconds"
	// MetricErrorRatio is the share of routed requests that failed during
	// the last collection interval, from 0 to 1.
	MetricErrorRatio = "hafen_model_error_ratio"
	// MetricColdStart is the seconds from the last scale from zero decision
	// to the first ready pod.
	MetricColdStart = "hafen_model_cold_start_seconds"
	// MetricCostPerHour is the estimated cost of the ready GPU pods per
	// hour, in the currency of the configured GPU price.
	MetricCostPerHour = "hafen_model_cost_per_hour"
	// MetricCostPerMillionTokens is the estimated cost of generating one
	// million tokens at the current rate and cost per hour.
	MetricCostPerMillionTokens = "hafen_model_cost_per_million_tokens"
)

const (
	labelNamespace = "namespace"
	labelModel     = "model"
	labelVersion   = "version"
	labelQuantile  = "quantile"
)

// quantiles are the TTFT quantiles exported.
var quantiles = []float64{0.5, 0.95}

// Key names one version of one ModelDeployment.
type Key struct {
	Namespace string
	Model     string
	Version   string
}

func (k Key) values() []string { return []string{k.Namespace, k.Model, k.Version} }

func (k Key) labels() prometheus.Labels {
	return prometheus.Labels{labelNamespace: k.Namespace, labelModel: k.Model, labelVersion: k.Version}
}

// Snapshot is what one collection observed for a version. A nil field is
// unknown, for example a rate on the first collection, and drops its series
// instead of reporting a made up value.
type Snapshot struct {
	DesiredReplicas int32
	ReadyReplicas   int32
	Waiting         *float64
	KVCachePercent  *float64
	TokensPerSecond *float64
	// TTFT holds the TTFT seconds per exported quantile.
	TTFT       map[float64]float64
	ErrorRatio *float64
	// CostPerHour and CostPerMillionTokens are nil unless EstimateCost
	// set them.
	CostPerHour          *float64
	CostPerMillionTokens *float64
}

// ValidateGPUPrice rejects a GPU price per hour that cannot be a price.
// Zero is valid and turns the cost estimate off.
func ValidateGPUPrice(price float64) error {
	if price < 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return fmt.Errorf("gpu price per hour must be a finite number of at least 0, got %v", price)
	}
	return nil
}

// EstimateCost fills the cost of s from the price of one GPU per hour and
// the GPUs each pod gets. Call it after the rates are filled. It counts only
// ready pods and leaves out node overhead, so it is an estimate. A price or
// GPU count of 0 leaves the cost unknown, since a CPU model has no GPU price
// to go by. The cost per token is unknown while no tokens are generated.
func (s *Snapshot) EstimateCost(pricePerGPUHour float64, gpusPerPod int32) {
	s.CostPerHour, s.CostPerMillionTokens = nil, nil
	if pricePerGPUHour <= 0 || gpusPerPod <= 0 {
		return
	}
	perHour := float64(s.ReadyReplicas) * float64(gpusPerPod) * pricePerGPUHour
	s.CostPerHour = &perHour
	if s.TokensPerSecond == nil || *s.TokensPerSecond <= 0 {
		return
	}
	s.CostPerMillionTokens = new(perHour / (*s.TokensPerSecond * 3600) * 1e6)
}

// Window is what a version served between two collections, summed over its
// pods and the router pods that answered both times.
type Window struct {
	Elapsed time.Duration
	// Tokens is the number of tokens generated, nil when no pod exposes a
	// generated-token counter or none was seen on both collections.
	Tokens   *float64
	Requests float64
	Errors   float64
	TTFT     []rollout.Bucket
}

// Apply fills the rates of s from w.
func (w Window) Apply(s *Snapshot) {
	if w.Tokens != nil && w.Elapsed > 0 {
		s.TokensPerSecond = new(*w.Tokens / w.Elapsed.Seconds())
	}
	if w.Requests > 0 {
		s.ErrorRatio = new(min(w.Errors/w.Requests, 1))
	}
	for _, q := range quantiles {
		if v, ok := rollout.Quantile(q, w.TTFT); ok {
			if s.TTFT == nil {
				s.TTFT = map[float64]float64{}
			}
			s.TTFT[q] = v
		}
	}
}

// Recorder holds the per-version gauges.
type Recorder struct {
	desired   *prometheus.GaugeVec
	ready     *prometheus.GaugeVec
	waiting   *prometheus.GaugeVec
	kvCache   *prometheus.GaugeVec
	tokens    *prometheus.GaugeVec
	ttft      *prometheus.GaugeVec
	errors    *prometheus.GaugeVec
	coldStart *prometheus.GaugeVec
	cost      *prometheus.GaugeVec
	costToken *prometheus.GaugeVec
}

// NewRecorder creates the gauges and registers them with reg.
func NewRecorder(reg prometheus.Registerer) (*Recorder, error) {
	labels := []string{labelNamespace, labelModel, labelVersion}
	gauge := func(name, help string, extra ...string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, append(labels, extra...))
	}
	r := &Recorder{
		desired:   gauge(MetricDesiredReplicas, "Replicas the operator asks for, per model version."),
		ready:     gauge(MetricReadyReplicas, "Ready pods, per model version."),
		waiting:   gauge(MetricWaitingRequests, "Requests queued in the model pods, per model version."),
		kvCache:   gauge(MetricKVCacheUsage, "KV cache usage of the fullest pod in percent, per model version."),
		tokens:    gauge(MetricGenerationTokensPerSecond, "Tokens generated per second over the last interval, per model version."),
		ttft:      gauge(MetricTimeToFirstToken, "Router time to first token quantile over the last interval, per model version.", labelQuantile),
		errors:    gauge(MetricErrorRatio, "Share of routed requests that failed over the last interval, per model version."),
		coldStart: gauge(MetricColdStart, "Seconds from the last scale from zero decision to the first ready pod."),
		cost:      gauge(MetricCostPerHour, "Estimated cost per hour of the ready GPU pods, per model version."),
		costToken: gauge(MetricCostPerMillionTokens, "Estimated cost per million generated tokens, per model version."),
	}
	for _, c := range r.all() {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register model metrics: %w", err)
		}
	}
	return r, nil
}

func (r *Recorder) all() []*prometheus.GaugeVec {
	return []*prometheus.GaugeVec{r.desired, r.ready, r.waiting, r.kvCache, r.tokens, r.ttft, r.errors, r.coldStart, r.cost, r.costToken}
}

// Record sets the series of k to s. Cold start is left alone, since it is
// recorded when it happens.
func (r *Recorder) Record(k Key, s Snapshot) {
	r.desired.WithLabelValues(k.values()...).Set(float64(s.DesiredReplicas))
	r.ready.WithLabelValues(k.values()...).Set(float64(s.ReadyReplicas))
	setOrDelete(r.waiting, k, s.Waiting)
	setOrDelete(r.kvCache, k, s.KVCachePercent)
	setOrDelete(r.tokens, k, s.TokensPerSecond)
	setOrDelete(r.errors, k, s.ErrorRatio)
	setOrDelete(r.cost, k, s.CostPerHour)
	setOrDelete(r.costToken, k, s.CostPerMillionTokens)
	for _, q := range quantiles {
		values := append(k.values(), strconv.FormatFloat(q, 'g', -1, 64))
		if v, ok := s.TTFT[q]; ok {
			r.ttft.WithLabelValues(values...).Set(v)
		} else {
			r.ttft.DeleteLabelValues(values...)
		}
	}
}

func setOrDelete(g *prometheus.GaugeVec, k Key, v *float64) {
	if v == nil {
		g.DeleteLabelValues(k.values()...)
		return
	}
	g.WithLabelValues(k.values()...).Set(*v)
}

// ColdStart records how long the last cold start of k took.
func (r *Recorder) ColdStart(k Key, d time.Duration) {
	r.coldStart.WithLabelValues(k.values()...).Set(d.Seconds())
}

// Forget deletes every series of k, once the version is gone.
func (r *Recorder) Forget(k Key) {
	for _, g := range r.all() {
		g.DeletePartialMatch(k.labels())
	}
}

// ForgetModel deletes every series of a ModelDeployment, once it is deleted.
func (r *Recorder) ForgetModel(namespace, model string) {
	match := prometheus.Labels{labelNamespace: namespace, labelModel: model}
	for _, g := range r.all() {
		g.DeletePartialMatch(match)
	}
}
