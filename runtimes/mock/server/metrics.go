package server

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metric names follow vLLM so the operator scrapes the mock exactly like the
// real engine.
const (
	metricWaiting       = "vllm:num_requests_waiting"
	metricRunning       = "vllm:num_requests_running"
	metricKVCache       = "vllm:kv_cache_usage_perc"
	metricGPUCache      = "vllm:gpu_cache_usage_perc"
	metricTTFT          = "vllm:time_to_first_token_seconds"
	metricSuccess       = "vllm:request_success_total"
	metricTokens        = "vllm:generation_tokens_total"
	metricInjectedError = "mock:request_errors_total"

	labelModelName      = "model_name"
	labelEngine         = "engine"
	labelFinishedReason = "finished_reason"
)

// ttftBuckets are vLLM's bucket boundaries for time to first token.
var ttftBuckets = []float64{
	0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75,
	1.0, 2.5, 5.0, 7.5, 10.0, 20.0, 40.0, 80.0, 160.0, 640.0, 2560.0,
}

// metrics holds the mock's Prometheus metrics in a dedicated registry, so
// /metrics shows only engine metrics and tests never share global state.
type metrics struct {
	registry *prometheus.Registry

	waiting  prometheus.Gauge
	running  prometheus.Gauge
	kvCache  prometheus.Gauge
	gpuCache prometheus.Gauge
	ttft     prometheus.Histogram
	success  *prometheus.CounterVec
	tokens   prometheus.Counter
	errors   prometheus.Counter
}

func newMetrics(model string) (*metrics, error) {
	// vLLM V1 labels each metric with the engine index; the mock is one engine.
	labels := prometheus.Labels{labelModelName: model, labelEngine: "0"}
	gauge := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help, ConstLabels: labels})
	}
	m := &metrics{
		registry: prometheus.NewRegistry(),
		waiting:  gauge(metricWaiting, "Number of requests waiting to be processed."),
		running:  gauge(metricRunning, "Number of requests in model execution batches."),
		kvCache:  gauge(metricKVCache, "KV-cache usage. 1 means 100 percent usage."),
		// Older vLLM releases expose the same value under this name.
		gpuCache: gauge(metricGPUCache, "GPU KV-cache usage. 1 means 100 percent usage."),
		ttft: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:        metricTTFT,
			Help:        "Histogram of time to first token in seconds.",
			ConstLabels: labels,
			Buckets:     ttftBuckets,
		}),
		success: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        metricSuccess,
			Help:        "Count of successfully processed requests.",
			ConstLabels: labels,
		}, []string{labelFinishedReason}),
		tokens: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        metricTokens,
			Help:        "Number of generation tokens processed.",
			ConstLabels: labels,
		}),
		errors: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        metricInjectedError,
			Help:        "Count of requests failed on purpose by MOCK_ERROR_RATE.",
			ConstLabels: prometheus.Labels{labelModelName: model},
		}),
	}
	for _, c := range []prometheus.Collector{m.waiting, m.running, m.kvCache, m.gpuCache, m.ttft, m.success, m.tokens, m.errors} {
		if err := m.registry.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
