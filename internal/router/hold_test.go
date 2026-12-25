package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/types"
)

// newHoldRouter returns a router whose metrics are in their own registry, so
// tests can read the pending gauge.
func newHoldRouter(t *testing.T, dir Directory, mutate func(*Config)) (*Router, string, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	metrics, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Directory: dir, Observer: metrics, Log: logr.Discard()}
	if mutate != nil {
		mutate(&cfg)
	}
	rt, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rt)
	t.Cleanup(srv.Close)
	return rt, srv.URL, reg
}

func pendingOf(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != MetricPendingRequests {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["namespace"] == "a" && labels["model"] == name {
				return m.GetGauge().GetValue()
			}
		}
	}
	return 0
}

// waitFor polls cond until it holds or a deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type result struct {
	status int
	body   string
	err    error
}

func postAsync(ctx context.Context, base, body string) <-chan result {
	out := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			out <- result{err: err}
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		out <- result{status: resp.StatusCode, body: string(body), err: err}
	}()
	return out
}

func TestHoldReleasedWhenEndpointAppears(t *testing.T) {
	up := mockUpstream(t, "qwen", nil)
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute)}}
	rt, base, reg := newHoldRouter(t, dir, nil)
	m := types.NamespacedName{Namespace: "a", Name: "qwen"}

	done := postAsync(context.Background(), base, `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })

	// A change without a ready endpoint keeps the request held.
	rt.ModelChanged(m)
	dir.setEndpoints("a/qwen/stable", hostOf(t, up.URL))
	rt.ModelChanged(m)

	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.status != http.StatusOK {
		t.Fatalf("got status %d: %s", res.status, res.body)
	}
	if got := pendingOf(t, reg, "qwen"); got != 0 {
		t.Fatalf("got %v pending after release, want 0", got)
	}
	if got := rt.holds.pending(m); got != 0 {
		t.Fatalf("got %d waiters after release, want 0", got)
	}
}

func TestHoldTimesOut(t *testing.T) {
	dir := &fakeDirectory{models: []Model{coldModel("qwen", 50*time.Millisecond)}}
	_, base, reg := newHoldRouter(t, dir, nil)

	start := time.Now()
	resp := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"qwen"}`)
	defer func() { _ = resp.Body.Close() }()
	if waited := time.Since(start); waited < 50*time.Millisecond {
		t.Fatalf("answered after %v, before the cold start timeout", waited)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("got status %d, Retry-After %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if e := decodeError(t, resp); e.Code == nil || *e.Code != codeNoReadyEndpoint {
		t.Fatalf("got error %+v, want code %s", e, codeNoReadyEndpoint)
	}
	if got := pendingOf(t, reg, "qwen"); got != 0 {
		t.Fatalf("got %v pending after timeout, want 0", got)
	}
}

func TestHoldCancelledByClient(t *testing.T) {
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute)}}
	rt, base, reg := newHoldRouter(t, dir, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := postAsync(ctx, base, `{"model":"qwen"}`)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })
	cancel()

	if res := <-done; !errors.Is(res.err, context.Canceled) {
		t.Fatalf("got %v, want a cancelled request", res.err)
	}
	waitFor(t, "the waiter to be removed", func() bool {
		return pendingOf(t, reg, "qwen") == 0 && rt.holds.pending(types.NamespacedName{Namespace: "a", Name: "qwen"}) == 0
	})
}

func TestHoldCapsWaitersPerModel(t *testing.T) {
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute), coldModel("other", time.Minute)}}
	_, base, reg := newHoldRouter(t, dir, func(c *Config) { c.MaxPendingPerModel = 2 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	held := []<-chan result{postAsync(ctx, base, `{"model":"qwen"}`), postAsync(ctx, base, `{"model":"qwen"}`)}
	waitFor(t, "two held requests", func() bool { return pendingOf(t, reg, "qwen") == 2 })

	resp := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"qwen"}`)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("got status %d, Retry-After %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if e := decodeError(t, resp); e.Code == nil || *e.Code != codeTooManyPending {
		t.Fatalf("got error %+v, want code %s", e, codeTooManyPending)
	}

	// The cap is per model, so another model can still hold a request.
	other := postAsync(ctx, base, `{"model":"other"}`)
	waitFor(t, "a held request for the other model", func() bool { return pendingOf(t, reg, "other") == 1 })

	cancel()
	for _, c := range append(held, other) {
		<-c
	}
}

func TestMetricsValues(t *testing.T) {
	up := mockUpstream(t, "qwen", nil)
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute), coldModel("cold", time.Millisecond)}}
	dir.setEndpoints("a/qwen/stable", hostOf(t, up.URL))
	_, base, reg := newHoldRouter(t, dir, nil)

	for range 2 {
		resp := post(t, context.Background(), base, "/v1/chat/completions",
			`{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	resp := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"cold"}`)
	_ = resp.Body.Close()

	want := `
# HELP hafen_router_in_flight_requests Requests being proxied to a model version.
# TYPE hafen_router_in_flight_requests gauge
hafen_router_in_flight_requests{model="qwen",namespace="a",version="stable"} 0
# HELP hafen_router_pending_requests Requests held by the router while the model has no ready endpoint.
# TYPE hafen_router_pending_requests gauge
hafen_router_pending_requests{model="cold",namespace="a"} 0
# HELP hafen_router_requests_total Requests routed to a model version, by response status code.
# TYPE hafen_router_requests_total counter
hafen_router_requests_total{code="200",model="qwen",namespace="a",version="stable"} 2
hafen_router_requests_total{code="503",model="cold",namespace="a",version="stable"} 1
`
	// The proxy records a request after the client has read its response.
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = testutil.GatherAndCompare(reg, strings.NewReader(want),
			MetricInFlightRequests, MetricPendingRequests, MetricRequestsTotal)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestMetricsInFlight(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	r := Route{Model: types.NamespacedName{Namespace: "a", Name: "qwen"}, Version: VersionStable}
	m.Started(r)
	m.Started(r)
	if got := testutil.ToFloat64(m.inFlight.vec.WithLabelValues("a", "qwen", VersionStable)); got != 2 {
		t.Fatalf("got %v in flight, want 2", got)
	}
	m.Finished(r, http.StatusOK, time.Second)
	if got := testutil.ToFloat64(m.inFlight.vec.WithLabelValues("a", "qwen", VersionStable)); got != 1 {
		t.Fatalf("got %v in flight, want 1", got)
	}
	m.HoldStarted(r.Model)
	if got := testutil.ToFloat64(m.pending.vec.WithLabelValues("a", "qwen")); got != 1 {
		t.Fatalf("got %v pending, want 1", got)
	}
	m.HoldEnded(r.Model)
	if got := testutil.ToFloat64(m.pending.vec.WithLabelValues("a", "qwen")); got != 0 {
		t.Fatalf("got %v pending, want 0", got)
	}
	if _, err := NewMetrics(reg); err == nil {
		t.Fatal("registering the metrics twice did not fail")
	}
}

func TestHoldsNotifyWithoutWaiters(t *testing.T) {
	h := newHolds(1, 10)
	m := types.NamespacedName{Namespace: "a", Name: "qwen"}
	h.notify(m)
	if h.wakeup(m) != nil || h.pending(m) != 0 {
		t.Fatal("notify created state for a model without waiters")
	}
	if err := h.enter(m, 1); err != nil {
		t.Fatalf("first waiter rejected: %v", err)
	}
	wake := h.wakeup(m)
	h.notify(m)
	select {
	case <-wake:
	default:
		t.Fatal("notify did not wake the waiter")
	}
	if err := h.enter(m, 1); !errors.Is(err, errTooManyPending) {
		t.Fatalf("got %v for a waiter beyond the cap, want %v", err, errTooManyPending)
	}
	h.leave(m, 1)
	if h.pending(m) != 0 {
		t.Fatal("waiter not removed")
	}
}

func TestHoldsCapBytesAcrossModels(t *testing.T) {
	h := newHolds(10, 100)
	a := types.NamespacedName{Namespace: "a", Name: "qwen"}
	b := types.NamespacedName{Namespace: "a", Name: "other"}
	enter := func(m types.NamespacedName, size int64, want error) {
		t.Helper()
		if err := h.enter(m, size); !errors.Is(err, want) {
			t.Fatalf("enter %s with %d bytes: got %v, want %v", m, size, err, want)
		}
	}

	enter(a, 101, errHeldBytesFull)
	enter(a, 60, nil)
	enter(b, 41, errHeldBytesFull)
	if len(h.models) != 1 {
		t.Fatalf("got %d tracked models, a refused request must not leave one behind", len(h.models))
	}
	enter(b, 40, nil)
	enter(a, 1, errHeldBytesFull)
	h.leave(a, 60)
	enter(b, 60, nil)
	h.leave(b, 40)
	h.leave(b, 60)
	if h.bytes != 0 || len(h.models) != 0 {
		t.Fatalf("got %d bytes and %d models after all waiters left, want none", h.bytes, len(h.models))
	}
}

func TestRouterCapsHeldBytes(t *testing.T) {
	const body = `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`
	up := mockUpstream(t, "qwen", nil)
	warm := mockUpstream(t, "warm", nil)
	dir := &fakeDirectory{models: []Model{
		coldModel("qwen", time.Minute), coldModel("other", 50*time.Millisecond), coldModel("warm", time.Minute),
	}}
	dir.setEndpoints("a/warm/stable", hostOf(t, warm.URL))
	rt, base, reg := newHoldRouter(t, dir, func(c *Config) { c.MaxHeldBytes = int64(len(body)) })

	held := postAsync(context.Background(), base, body)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })

	resp := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"other"}`)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("got status %d, Retry-After %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if e := decodeError(t, resp); e.Code == nil || *e.Code != codeHeldBytesFull {
		t.Fatalf("got error %+v, want code %s", e, codeHeldBytesFull)
	}

	// A model with a ready pod does not need the budget.
	ready := <-postAsync(context.Background(), base, `{"model":"warm","messages":[{"role":"user","content":"hi"}]}`)
	if ready.err != nil || ready.status != http.StatusOK {
		t.Fatalf("got %+v for a ready model, want 200", ready)
	}

	dir.setEndpoints("a/qwen/stable", hostOf(t, up.URL))
	rt.ModelChanged(types.NamespacedName{Namespace: "a", Name: "qwen"})
	if res := <-held; res.err != nil || res.status != http.StatusOK {
		t.Fatalf("got %+v for the held request, want 200", res)
	}

	// The budget is free again, so the other model is held until it times out.
	again := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"other"}`)
	defer func() { _ = again.Body.Close() }()
	if e := decodeError(t, again); e.Code == nil || *e.Code != codeNoReadyEndpoint {
		t.Fatalf("got error %+v, want code %s", e, codeNoReadyEndpoint)
	}
	rt.holds.mu.Lock()
	defer rt.holds.mu.Unlock()
	if rt.holds.bytes != 0 {
		t.Fatalf("got %d held bytes after a release and a timeout, want 0", rt.holds.bytes)
	}
}

func TestHoldModelDeleted(t *testing.T) {
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute)}}
	rt, base, reg := newHoldRouter(t, dir, nil)

	done := postAsync(context.Background(), base, `{"model":"qwen"}`)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })
	dir.removeModel("a", "qwen")
	rt.ModelChanged(types.NamespacedName{Namespace: "a", Name: "qwen"})

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.status != http.StatusNotFound || !strings.Contains(res.body, codeModelNotFound) {
			t.Fatalf("got status %d: %s, want 404 %s", res.status, res.body, codeModelNotFound)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held request not answered after the model was deleted")
	}
}

func TestDrainReleasesHeldRequests(t *testing.T) {
	dir := &fakeDirectory{models: []Model{coldModel("qwen", time.Minute)}}
	rt, base, reg := newHoldRouter(t, dir, nil)

	done := postAsync(context.Background(), base, `{"model":"qwen"}`)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })
	rt.Drain()
	rt.Drain()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.status != http.StatusServiceUnavailable || !strings.Contains(res.body, codeNotReady) {
			t.Fatalf("got status %d: %s, want 503 %s", res.status, res.body, codeNotReady)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held request not answered on drain")
	}

	resp := post(t, context.Background(), base, "/v1/chat/completions", `{"model":"qwen"}`)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("got status %d, Retry-After %q after drain, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = ready.Body.Close()
	if ready.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got readiness %d while draining, want 503", ready.StatusCode)
	}
}

func TestMetricsForget(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	qwen := types.NamespacedName{Namespace: "a", Name: "qwen"}
	stable := Route{Model: qwen, Version: VersionStable}
	canary := Route{Model: qwen, Version: "canary"}
	other := Route{Model: types.NamespacedName{Namespace: "a", Name: "other"}, Version: VersionStable}
	for _, r := range []Route{stable, canary, other} {
		m.Started(r)
		m.Rejected(r, http.StatusServiceUnavailable)
	}
	m.HoldStarted(qwen)
	// Each version of qwen gets a time to first token, error and fallback
	// series, which forgetting must remove too.
	for _, r := range []Route{stable, canary} {
		m.Started(r)
		m.FirstToken(r, 10*time.Millisecond)
		m.Finished(r, http.StatusBadGateway, time.Second)
		m.Fallback(r, VersionStable)
	}
	versioned := map[string]prometheus.Collector{"ttft": m.ttft, "errors": m.errors, "fallbacks": m.fallbacks}
	expectSeries := func(when string, want int) {
		t.Helper()
		for name, c := range versioned {
			if got := testutil.CollectAndCount(c); got != want {
				t.Fatalf("got %d %s series %s, want %d", got, name, when, want)
			}
		}
	}
	expectSeries("before forgetting", 2)

	m.ForgetVersion(qwen, "canary")
	expectSeries("after forgetting the canary", 1)
	if got := testutil.CollectAndCount(m.inFlight.vec); got != 2 {
		t.Fatalf("got %d in flight series after forgetting the canary, want 2", got)
	}
	// Stable has a 503 and a 502 series, other a 503 one.
	if got := testutil.CollectAndCount(m.requests); got != 3 {
		t.Fatalf("got %d request series after forgetting the canary, want 3", got)
	}

	m.ForgetModel(qwen)
	expectSeries("after forgetting the model", 0)
	// Requests that end after their model is gone must not bring it back.
	m.Finished(stable, http.StatusOK, time.Second)
	m.HoldEnded(qwen)
	want := `
# HELP hafen_router_in_flight_requests Requests being proxied to a model version.
# TYPE hafen_router_in_flight_requests gauge
hafen_router_in_flight_requests{model="other",namespace="a",version="stable"} 1
# HELP hafen_router_requests_total Requests routed to a model version, by response status code.
# TYPE hafen_router_requests_total counter
hafen_router_requests_total{code="503",model="other",namespace="a",version="stable"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}
