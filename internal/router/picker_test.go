package router

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/types"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

func canaryModel(canaryWeight int32) Model {
	m := coldModel("qwen", 50*time.Millisecond)
	m.Traffic = servingv1alpha1.TrafficStatus{StableWeight: 100 - canaryWeight, CanaryWeight: canaryWeight}
	return m
}

func TestWeightedPickerDistribution(t *testing.T) {
	const n = 20000
	tests := []struct {
		weight   int32
		min, max float64
	}{
		{weight: 0, min: 0, max: 0},
		{weight: 10, min: 0.09, max: 0.11},
		{weight: 50, min: 0.48, max: 0.52},
		{weight: 100, min: 1, max: 1},
	}
	for _, tt := range tests {
		pick := WeightedPicker(rand.NewPCG(1, 2))
		m := canaryModel(tt.weight)
		canary := 0
		for range n {
			switch v := pick(m); v {
			case VersionCanary:
				canary++
			case VersionStable:
			default:
				t.Fatalf("weight %d: picked unknown version %q", tt.weight, v)
			}
		}
		if got := float64(canary) / n; got < tt.min || got > tt.max {
			t.Errorf("weight %d: canary share %.4f, want within [%.2f, %.2f]", tt.weight, got, tt.min, tt.max)
		}
	}
}

func TestWeightedPickerNoTrafficStatus(t *testing.T) {
	pick := WeightedPicker(nil)
	for range 1000 {
		if v := pick(model("a", "qwen")); v != VersionStable {
			t.Fatalf("picked %q for a model without status.traffic", v)
		}
	}
}

// TestWeightedPickerConcurrent is meant for -race: the seeded source is
// shared by every request goroutine.
func TestWeightedPickerConcurrent(_ *testing.T) {
	pick := WeightedPicker(rand.NewPCG(3, 4))
	m := canaryModel(30)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 500 {
				pick(m)
			}
		})
	}
	wg.Wait()
}

func TestFallbackVersion(t *testing.T) {
	tests := []struct {
		weight  int32
		version string
		want    string
		ok      bool
	}{
		{weight: 10, version: VersionCanary, want: VersionStable, ok: true},
		{weight: 0, version: VersionCanary, want: VersionStable, ok: true},
		{weight: 10, version: VersionStable, want: VersionCanary, ok: true},
		{weight: 0, version: VersionStable, ok: false},
		{weight: 10, version: "blue", ok: false},
	}
	for _, tt := range tests {
		got, ok := fallbackVersion(canaryModel(tt.weight), tt.version)
		if got != tt.want || ok != tt.ok {
			t.Errorf("weight %d, %s: got (%q, %v), want (%q, %v)", tt.weight, tt.version, got, ok, tt.want, tt.ok)
		}
	}
}

func chat(t *testing.T, base string) int {
	t.Helper()
	resp := post(t, context.Background(), base, "/v1/chat/completions",
		`{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func startedVersions(o *recordingObserver) map[string]int {
	o.mu.Lock()
	defer o.mu.Unlock()
	got := map[string]int{}
	for _, r := range o.started {
		got[r.Version]++
	}
	return got
}

func TestRouterSplitsByWeight(t *testing.T) {
	stable, canary := mockUpstream(t, "qwen", nil), mockUpstream(t, "qwen", nil)
	dir := &fakeDirectory{models: []Model{canaryModel(10)}}
	dir.setEndpoints("a/qwen/stable", hostOf(t, stable.URL))
	dir.setEndpoints("a/qwen/canary", hostOf(t, canary.URL))
	srv, obs := newRouter(t, dir, func(c *Config) { c.PickVersion = WeightedPicker(rand.NewPCG(5, 6)) })

	const n = 400
	for range n {
		if code := chat(t, srv.URL); code != http.StatusOK {
			t.Fatalf("got status %d", code)
		}
	}
	got := startedVersions(obs)
	if got[VersionStable]+got[VersionCanary] != n {
		t.Fatalf("got versions %v, want only stable and canary", got)
	}
	// 10% of 400 is 40; a binomial standard deviation is 6.
	if c := got[VersionCanary]; c < 22 || c > 58 {
		t.Fatalf("canary got %d of %d requests, want about 40", c, n)
	}
}

func TestRouterWeightZeroSendsNoCanary(t *testing.T) {
	stable, canary := mockUpstream(t, "qwen", nil), mockUpstream(t, "qwen", nil)
	dir := &fakeDirectory{models: []Model{canaryModel(0)}}
	dir.setEndpoints("a/qwen/stable", hostOf(t, stable.URL))
	dir.setEndpoints("a/qwen/canary", hostOf(t, canary.URL))
	srv, obs := newRouter(t, dir, func(c *Config) { c.PickVersion = WeightedPicker(rand.NewPCG(7, 8)) })

	for range 200 {
		if code := chat(t, srv.URL); code != http.StatusOK {
			t.Fatalf("got status %d", code)
		}
	}
	if got := startedVersions(obs); got[VersionCanary] != 0 {
		t.Fatalf("canary got %d requests at weight 0", got[VersionCanary])
	}

	// Without stable endpoints the canary must not be used as a fallback
	// either, so the request is held and times out.
	dir.setEndpoints("a/qwen/stable")
	if code := chat(t, srv.URL); code != http.StatusServiceUnavailable {
		t.Fatalf("got status %d, want 503 with only canary endpoints at weight 0", code)
	}
	if got := startedVersions(obs); got[VersionCanary] != 0 {
		t.Fatalf("canary got %d requests at weight 0", got[VersionCanary])
	}
}

func TestRouterFallsBackToOtherVersion(t *testing.T) {
	tests := []struct {
		name   string
		picked string
		ready  string
	}{
		{name: "canary not ready", picked: VersionCanary, ready: VersionStable},
		{name: "stable not ready", picked: VersionStable, ready: VersionCanary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up := mockUpstream(t, "qwen", nil)
			dir := &fakeDirectory{models: []Model{canaryModel(20)}}
			dir.setEndpoints("a/qwen/"+tt.ready, hostOf(t, up.URL))
			rt, base, reg := newHoldRouter(t, dir, func(c *Config) {
				c.PickVersion = func(Model) string { return tt.picked }
			})

			for range 3 {
				if code := chat(t, base); code != http.StatusOK {
					t.Fatalf("got status %d", code)
				}
			}
			want := `
# HELP hafen_router_version_fallbacks_total Requests sent to the other version because the picked version had no ready endpoint.
# TYPE hafen_router_version_fallbacks_total counter
hafen_router_version_fallbacks_total{model="qwen",namespace="a",version="` + tt.picked + `"} 3
`
			if err := testutil.GatherAndCompare(reg, strings.NewReader(want), MetricVersionFallbacksTotal); err != nil {
				t.Fatal(err)
			}
			requests := mustMetrics(t, rt).requests.WithLabelValues("a", "qwen", tt.ready, "200")
			// The proxy records a request after the client has read its response.
			waitFor(t, "requests counted on the ready version", func() bool { return testutil.ToFloat64(requests) == 3 })
		})
	}
}

func TestRouterHoldRepicksOnWake(t *testing.T) {
	up := mockUpstream(t, "qwen", nil)
	m := canaryModel(100)
	m.ColdStartTimeout = time.Minute
	dir := &fakeDirectory{models: []Model{m}}
	rt, base, reg := newHoldRouter(t, dir, func(c *Config) { c.PickVersion = WeightedPicker(nil) })

	res := postAsync(context.Background(), base, `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`)
	waitFor(t, "the request to be held", func() bool { return pendingOf(t, reg, "qwen") == 1 })
	dir.setEndpoints("a/qwen/stable", hostOf(t, up.URL))
	rt.ModelChanged(types.NamespacedName{Namespace: "a", Name: "qwen"})

	r := <-res
	if r.err != nil || r.status != http.StatusOK {
		t.Fatalf("got status %d, err %v, want 200 from the stable fallback", r.status, r.err)
	}
	if got := testutil.ToFloat64(mustMetrics(t, rt).fallbacks.WithLabelValues("a", "qwen", VersionCanary)); got != 1 {
		t.Fatalf("got %v fallbacks, want 1", got)
	}
}

func mustMetrics(t *testing.T, rt *Router) *Metrics {
	t.Helper()
	m, ok := rt.cfg.Observer.(*Metrics)
	if !ok {
		t.Fatalf("observer is %T, want *Metrics", rt.cfg.Observer)
	}
	return m
}

func TestMetricsPerVersion(t *testing.T) {
	stable := mockUpstream(t, "qwen", nil)
	canary := mockUpstream(t, "qwen", func(c *server.Config) { c.ErrorRate = 1 })
	dir := &fakeDirectory{models: []Model{canaryModel(50)}}
	dir.setEndpoints("a/qwen/stable", hostOf(t, stable.URL))
	dir.setEndpoints("a/qwen/canary", hostOf(t, canary.URL))
	var mu sync.Mutex
	next := VersionStable
	rt, base, reg := newHoldRouter(t, dir, func(c *Config) {
		c.PickVersion = func(Model) string {
			mu.Lock()
			defer mu.Unlock()
			v := next
			next = map[string]string{VersionStable: VersionCanary, VersionCanary: VersionStable}[v]
			return v
		}
	})

	for range 4 {
		chat(t, base)
	}
	m := mustMetrics(t, rt)
	waitFor(t, "all requests to finish", func() bool {
		return testutil.ToFloat64(m.inFlight.vec.WithLabelValues("a", "qwen", VersionStable)) == 0 &&
			testutil.ToFloat64(m.inFlight.vec.WithLabelValues("a", "qwen", VersionCanary)) == 0 &&
			testutil.CollectAndCount(m.requests) == 2
	})
	want := `
# HELP hafen_router_request_errors_total Requests to a model version that failed with an upstream 5xx or a proxy error.
# TYPE hafen_router_request_errors_total counter
hafen_router_request_errors_total{model="qwen",namespace="a",version="canary"} 2
# HELP hafen_router_requests_total Requests routed to a model version, by response status code.
# TYPE hafen_router_requests_total counter
hafen_router_requests_total{code="200",model="qwen",namespace="a",version="stable"} 2
hafen_router_requests_total{code="500",model="qwen",namespace="a",version="canary"} 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		MetricRequestErrorsTotal, MetricRequestsTotal); err != nil {
		t.Fatal(err)
	}
	// Failed answers are left out of the time to first token.
	if got := testutil.CollectAndCount(m.ttft); got != 1 {
		t.Fatalf("got %d time to first token series, want only stable", got)
	}
	if got := histogramCount(t, m, VersionStable); got != 2 {
		t.Fatalf("got %d stable time to first token observations, want 2", got)
	}
}

func TestMetricsProxyErrorCounted(t *testing.T) {
	dir := &fakeDirectory{models: []Model{canaryModel(0)}}
	// Nothing listens on port 1 of localhost.
	dir.setEndpoints("a/qwen/stable", "127.0.0.1:1")
	rt, base, _ := newHoldRouter(t, dir, nil)
	if code := chat(t, base); code != http.StatusBadGateway {
		t.Fatalf("got status %d, want 502", code)
	}
	errs := mustMetrics(t, rt).errors.WithLabelValues("a", "qwen", VersionStable)
	waitFor(t, "the proxy error to be counted", func() bool { return testutil.ToFloat64(errs) == 1 })
}

func histogramCount(t *testing.T, m *Metrics, version string) uint64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 16)
	m.ttft.Collect(ch)
	close(ch)
	for metric := range ch {
		var pb dto.Metric
		if err := metric.Write(&pb); err != nil {
			t.Fatal(err)
		}
		for _, l := range pb.GetLabel() {
			if l.GetName() == labelVersion && l.GetValue() == version {
				return pb.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

// ttftObserver records the time to first token of every request.
type ttftObserver struct {
	nopObserver
	mu   sync.Mutex
	ttft []time.Duration
}

func (o *ttftObserver) FirstToken(_ Route, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ttft = append(o.ttft, d)
}

// sseUpstream serves the given events as a stream, sleeping before each one
// for its delay.
func sseUpstream(t *testing.T, events ...sseEvent) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		for _, e := range events {
			time.Sleep(e.delay)
			_, _ = io.WriteString(w, e.data)
			_ = rc.Flush()
		}
	}))
	t.Cleanup(up.Close)
	return hostOf(t, up.URL)
}

type sseEvent struct {
	delay time.Duration
	data  string
}

func timeToFirstToken(t *testing.T, body, addr string) time.Duration {
	t.Helper()
	dir := &fakeDirectory{models: []Model{model("a", "qwen")}}
	dir.setEndpoints("a/qwen/stable", addr)
	obs := &ttftObserver{}
	srv, _ := newRouter(t, dir, func(c *Config) { c.Observer = obs })

	resp := post(t, context.Background(), srv.URL, "/v1/chat/completions", body)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.ttft) != 1 {
		t.Fatalf("got %d time to first token observations, want 1", len(obs.ttft))
	}
	return obs.ttft[0]
}

const (
	streamBody   = `{"model":"qwen","stream":true}`
	roleChunk    = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	contentChunk = `data: {"choices":[{"index":0,"delta":{"content":"Hi"}}]}` + "\n\n"
)

func TestTimeToFirstTokenSkipsRoleChunk(t *testing.T) {
	const prefill, rest = 100 * time.Millisecond, 300 * time.Millisecond
	got := timeToFirstToken(t, streamBody, sseUpstream(t,
		sseEvent{data: roleChunk},
		sseEvent{delay: prefill, data: contentChunk},
		sseEvent{delay: rest, data: "data: [DONE]\n\n"},
	))
	if got < prefill || got >= prefill+rest {
		t.Fatalf("time to first token %v, want from %v until before the end of the stream", got, prefill)
	}
}

func TestTimeToFirstTokenScanCap(t *testing.T) {
	const late = 200 * time.Millisecond
	// Enough role-only chunks to pass the scan limit before any content.
	filler := strings.Repeat(roleChunk, maxTTFTScanBytes/len(roleChunk)+1)
	got := timeToFirstToken(t, streamBody, sseUpstream(t,
		sseEvent{data: filler},
		sseEvent{delay: late, data: contentChunk},
	))
	if got >= late {
		t.Fatalf("time to first token %v, want the first byte time, before %v", got, late)
	}
}

func TestTimeToFirstTokenNonStreaming(t *testing.T) {
	const generation = 100 * time.Millisecond
	up := mockUpstream(t, "qwen", func(c *server.Config) { c.TTFT = generation })
	got := timeToFirstToken(t, `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`, hostOf(t, up.URL))
	if got < generation {
		t.Fatalf("time to first token %v, want at least the generation time %v", got, generation)
	}
}

func TestTimeToFirstTokenStreamWithoutContent(t *testing.T) {
	const firstByte, rest = 30 * time.Millisecond, 200 * time.Millisecond
	got := timeToFirstToken(t, streamBody, sseUpstream(t,
		sseEvent{delay: firstByte, data: roleChunk},
		sseEvent{delay: rest, data: "data: [DONE]\n\n"},
	))
	if got < firstByte || got >= firstByte+rest {
		t.Fatalf("time to first token %v, want the first byte time from %v", got, firstByte)
	}
}

func TestTimeToFirstTokenErrorStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, contentChunk)
	}))
	t.Cleanup(up.Close)
	dir := &fakeDirectory{models: []Model{model("a", "qwen")}}
	dir.setEndpoints("a/qwen/stable", hostOf(t, up.URL))
	obs := &ttftObserver{}
	srv, _ := newRouter(t, dir, func(c *Config) { c.Observer = obs })

	resp := post(t, context.Background(), srv.URL, "/v1/chat/completions", streamBody)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("got status %d, want 500", resp.StatusCode)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.ttft) != 0 {
		t.Fatalf("got time to first token %v for an error response, want none", obs.ttft)
	}
}
