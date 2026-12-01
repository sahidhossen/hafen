package router

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
)

// Metrics the router serves on its /metrics endpoint. The operator scrapes
// MetricPendingRequests from every router pod to scale a model up from zero,
// and the per-version request, error and time to first token metrics to
// analyse a canary, so these names and their labels are a stable interface.
// The version label is always VersionStable or VersionCanary.
const (
	// MetricPendingRequests is a gauge of the requests held for a model while
	// it has no ready endpoint. Labels: namespace, model.
	MetricPendingRequests = "hafen_router_pending_requests"
	// MetricRequestsTotal counts the requests routed to a model version, by
	// response status code. Labels: namespace, model, version, code.
	MetricRequestsTotal = "hafen_router_requests_total"
	// MetricInFlightRequests is a gauge of the requests being proxied to a
	// model version. Labels: namespace, model, version.
	MetricInFlightRequests = "hafen_router_in_flight_requests"
	// MetricTimeToFirstToken is a histogram of the seconds from sending a
	// request upstream to its first token, for responses with a status below
	// 400. Time a request is held for a cold model is not included. For a
	// streamed response it ends at the first event with generated content,
	// text, reasoning or tool calls, falling back to the first body byte when
	// none appears in the first 64 KiB. For a non-streamed response it ends
	// at the response headers, so it includes the whole generation. Its
	// buckets are vLLM's, so the canary analysis reads it the same way as the
	// runtime's own histogram. Labels: namespace, model, version.
	MetricTimeToFirstToken = "hafen_router_time_to_first_token_seconds"
	// MetricRequestErrorsTotal counts the requests to a model version that
	// failed with a 5xx from the upstream or a proxy error such as an
	// unreachable pod. Requests the router rejects itself, for example after
	// a cold start timeout, are not counted. Labels: namespace, model,
	// version.
	MetricRequestErrorsTotal = "hafen_router_request_errors_total"
	// MetricVersionFallbacksTotal counts the requests whose picked version
	// had no ready endpoint and that were sent to the other version instead.
	// version is the picked version. Labels: namespace, model, version.
	MetricVersionFallbacksTotal = "hafen_router_version_fallbacks_total"
)

// ttftBuckets are vLLM's bucket boundaries for
// vllm:time_to_first_token_seconds.
var ttftBuckets = []float64{
	0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75,
	1.0, 2.5, 5.0, 7.5, 10.0, 20.0, 40.0, 80.0, 160.0, 640.0, 2560.0,
}

const (
	labelNamespace = "namespace"
	labelModel     = "model"
	labelVersion   = "version"
	labelCode      = "code"
)

// Metrics records the router's Prometheus metrics. It implements Observer.
type Metrics struct {
	pending   *countedGauge
	requests  *prometheus.CounterVec
	inFlight  *countedGauge
	ttft      *prometheus.HistogramVec
	errors    *prometheus.CounterVec
	fallbacks *prometheus.CounterVec
}

var _ Observer = (*Metrics)(nil)

// NewMetrics creates the router metrics and registers them with reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		pending: newCountedGauge(prometheus.GaugeOpts{
			Name: MetricPendingRequests,
			Help: "Requests held by the router while the model has no ready endpoint.",
		}, []string{labelNamespace, labelModel}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricRequestsTotal,
			Help: "Requests routed to a model version, by response status code.",
		}, []string{labelNamespace, labelModel, labelVersion, labelCode}),
		inFlight: newCountedGauge(prometheus.GaugeOpts{
			Name: MetricInFlightRequests,
			Help: "Requests being proxied to a model version.",
		}, []string{labelNamespace, labelModel, labelVersion}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    MetricTimeToFirstToken,
			Help:    "Seconds from the upstream request to the first token, per model version.",
			Buckets: ttftBuckets,
		}, []string{labelNamespace, labelModel, labelVersion}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricRequestErrorsTotal,
			Help: "Requests to a model version that failed with an upstream 5xx or a proxy error.",
		}, []string{labelNamespace, labelModel, labelVersion}),
		fallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricVersionFallbacksTotal,
			Help: "Requests sent to the other version because the picked version had no ready endpoint.",
		}, []string{labelNamespace, labelModel, labelVersion}),
	}
	for _, c := range []prometheus.Collector{m.pending.vec, m.requests, m.inFlight.vec, m.ttft, m.errors, m.fallbacks} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register router metrics: %w", err)
		}
	}
	return m, nil
}

// Started implements Observer.
func (m *Metrics) Started(r Route) {
	m.inFlight.add(1, r.Model.Namespace, r.Model.Name, r.Version)
}

// FirstToken implements Observer.
func (m *Metrics) FirstToken(r Route, sinceStart time.Duration) {
	values := []string{r.Model.Namespace, r.Model.Name, r.Version}
	// Same as in Finished: a forgotten version must not come back.
	if m.inFlight.has(values...) {
		m.ttft.WithLabelValues(values...).Observe(sinceStart.Seconds())
	}
}

// Finished implements Observer.
func (m *Metrics) Finished(r Route, status int, _ time.Duration) {
	// A request that outlived its model or version is not counted, so it
	// does not bring back the series ForgetModel or ForgetVersion removed.
	if !m.inFlight.add(-1, r.Model.Namespace, r.Model.Name, r.Version) {
		return
	}
	m.Rejected(r, status)
	// Proxy errors reach here as the 502 the router answers with.
	if status >= http.StatusInternalServerError {
		m.errors.WithLabelValues(r.Model.Namespace, r.Model.Name, r.Version).Inc()
	}
}

// Rejected implements Observer.
func (m *Metrics) Rejected(r Route, status int) {
	m.requests.WithLabelValues(r.Model.Namespace, r.Model.Name, r.Version, strconv.Itoa(status)).Inc()
}

// Fallback implements Observer. Unlike the other per-version series it is
// not guarded by the in-flight count, so a fallback racing ForgetVersion can
// bring back one series, which is bounded and cleared with the model.
func (m *Metrics) Fallback(picked Route, _ string) {
	m.fallbacks.WithLabelValues(picked.Model.Namespace, picked.Model.Name, picked.Version).Inc()
}

// HoldStarted implements Observer.
func (m *Metrics) HoldStarted(model types.NamespacedName) {
	m.pending.add(1, model.Namespace, model.Name)
}

// HoldEnded implements Observer.
func (m *Metrics) HoldEnded(model types.NamespacedName) {
	m.pending.add(-1, model.Namespace, model.Name)
}

// ForgetModel deletes every series of model, so a deleted ModelDeployment
// does not leave stale series behind.
func (m *Metrics) ForgetModel(model types.NamespacedName) {
	match := prometheus.Labels{labelNamespace: model.Namespace, labelModel: model.Name}
	m.pending.forget(match)
	m.inFlight.forget(match)
	m.deleteVersioned(match)
}

// ForgetVersion deletes the series of one version of model, once the
// version's Service is gone.
func (m *Metrics) ForgetVersion(model types.NamespacedName, version string) {
	match := prometheus.Labels{labelNamespace: model.Namespace, labelModel: model.Name, labelVersion: version}
	m.inFlight.forget(match)
	m.deleteVersioned(match)
}

func (m *Metrics) deleteVersioned(match prometheus.Labels) {
	m.requests.DeletePartialMatch(match)
	m.ttft.DeletePartialMatch(match)
	m.errors.DeletePartialMatch(match)
	m.fallbacks.DeletePartialMatch(match)
}

// countedGauge is a gauge vector of counts that can drop series while
// requests are still counted in them. A decrement for a dropped series is
// ignored, so a request that ends after its model was deleted neither
// recreates the series nor drives it below zero.
type countedGauge struct {
	vec    *prometheus.GaugeVec
	labels []string

	mu     sync.Mutex
	counts map[string]int
}

func newCountedGauge(opts prometheus.GaugeOpts, labels []string) *countedGauge {
	return &countedGauge{vec: prometheus.NewGaugeVec(opts, labels), labels: labels, counts: map[string]int{}}
}

// add changes the count of a series and reports whether it was counted.
func (g *countedGauge) add(delta int, values ...string) bool {
	key := strings.Join(values, "\x00")
	g.mu.Lock()
	defer g.mu.Unlock()
	n, ok := g.counts[key]
	if !ok && delta < 0 {
		return false
	}
	n += delta
	g.counts[key] = n
	g.vec.WithLabelValues(values...).Set(float64(n))
	return true
}

// has reports whether a series is counted.
func (g *countedGauge) has(values ...string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.counts[strings.Join(values, "\x00")]
	return ok
}

func (g *countedGauge) forget(match prometheus.Labels) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.vec.DeletePartialMatch(match)
	for key := range g.counts {
		values := strings.Split(key, "\x00")
		if g.matches(values, match) {
			delete(g.counts, key)
		}
	}
}

func (g *countedGauge) matches(values []string, match prometheus.Labels) bool {
	for i, name := range g.labels {
		if want, ok := match[name]; ok && values[i] != want {
			return false
		}
	}
	return true
}
