package router

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
)

// Metrics the router serves on its /metrics endpoint. The operator scrapes
// MetricPendingRequests from every router pod to scale a model up from zero,
// so these names and their labels are a stable interface.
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
)

const (
	labelNamespace = "namespace"
	labelModel     = "model"
	labelVersion   = "version"
	labelCode      = "code"
)

// Metrics records the router's Prometheus metrics. It implements Observer.
type Metrics struct {
	pending  *countedGauge
	requests *prometheus.CounterVec
	inFlight *countedGauge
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
	}
	for _, c := range []prometheus.Collector{m.pending.vec, m.requests, m.inFlight.vec} {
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

// FirstByte implements Observer.
func (m *Metrics) FirstByte(Route, time.Duration) {}

// Finished implements Observer.
func (m *Metrics) Finished(r Route, status int, _ time.Duration) {
	// A request that outlived its model or version is not counted, so it
	// does not bring back the series ForgetModel or ForgetVersion removed.
	if m.inFlight.add(-1, r.Model.Namespace, r.Model.Name, r.Version) {
		m.Rejected(r, status)
	}
}

// Rejected implements Observer.
func (m *Metrics) Rejected(r Route, status int) {
	m.requests.WithLabelValues(r.Model.Namespace, r.Model.Name, r.Version, strconv.Itoa(status)).Inc()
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
	m.requests.DeletePartialMatch(match)
}

// ForgetVersion deletes the series of one version of model, once the
// version's Service is gone.
func (m *Metrics) ForgetVersion(model types.NamespacedName, version string) {
	match := prometheus.Labels{labelNamespace: model.Namespace, labelModel: model.Name, labelVersion: version}
	m.inFlight.forget(match)
	m.requests.DeletePartialMatch(match)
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
