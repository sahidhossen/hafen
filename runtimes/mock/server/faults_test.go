package server

import (
	"bufio"
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

const (
	chatBody       = `{"model":"mock-model","messages":[{"role":"user","content":"hi"}]}`
	chatStreamBody = `{"model":"mock-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

func TestMetricsEndpoint(t *testing.T) {
	s, _ := newTestServer(t, func(c *Config) { c.ModelName = "llama" })
	h := s.Handler()
	body := `{"model":"llama","messages":[{"role":"user","content":"hi"}]}`
	if rr := do(t, h, http.MethodPost, "/v1/chat/completions", body); rr.Code != http.StatusOK {
		t.Fatalf("completion: status %d", rr.Code)
	}

	rr := do(t, h, http.MethodGet, "/metrics", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("metrics: status %d", rr.Code)
	}
	out := rr.Body.String()
	for _, want := range []string{
		"# TYPE vllm:num_requests_waiting gauge",
		`vllm:num_requests_waiting{engine="0",model_name="llama"} 0`,
		"# TYPE vllm:num_requests_running gauge",
		`vllm:num_requests_running{engine="0",model_name="llama"} 0`,
		"# TYPE vllm:kv_cache_usage_perc gauge",
		`vllm:kv_cache_usage_perc{engine="0",model_name="llama"} 0`,
		"# TYPE vllm:gpu_cache_usage_perc gauge",
		`vllm:gpu_cache_usage_perc{engine="0",model_name="llama"} 0`,
		"# TYPE vllm:time_to_first_token_seconds histogram",
		`vllm:time_to_first_token_seconds_count{engine="0",model_name="llama"} 1`,
		"# TYPE vllm:request_success_total counter",
		`vllm:request_success_total{engine="0",finished_reason="stop",model_name="llama"} 1`,
		"# TYPE mock:request_errors_total counter",
		`mock:request_errors_total{model_name="llama"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output is missing %q", want)
		}
	}
}

func TestSuccessCounterFinishReason(t *testing.T) {
	s, _ := newTestServer(t, nil)
	h := s.Handler()
	do(t, h, http.MethodPost, "/v1/completions", `{"model":"mock-model","prompt":"hi"}`)
	do(t, h, http.MethodPost, "/v1/completions", `{"model":"mock-model","prompt":"hi","stream":true,"max_tokens":1}`)
	do(t, h, http.MethodPost, "/v1/completions", `{"model":"other","prompt":"hi"}`)

	if got := testutil.ToFloat64(s.metrics.success.WithLabelValues("stop")); got != 1 {
		t.Errorf("stop successes = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.metrics.success.WithLabelValues("length")); got != 1 {
		t.Errorf("length successes = %v, want 1", got)
	}
}

func TestStartupDelay(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	s, _ := newTestServer(t, func(c *Config) { c.StartupDelay = 30 * time.Second }, WithClock(clock))
	h := s.Handler()

	steps := []struct {
		advance time.Duration
		want    int
	}{
		{0, http.StatusServiceUnavailable},
		{29 * time.Second, http.StatusServiceUnavailable},
		{time.Second, http.StatusOK},
		{time.Hour, http.StatusOK},
	}
	for _, step := range steps {
		advance(step.advance)
		if rr := do(t, h, http.MethodGet, "/health", ""); rr.Code != step.want {
			t.Errorf("at %v: status %d, want %d", clock(), rr.Code, step.want)
		}
	}

	s.SetReady(false)
	if rr := do(t, h, http.MethodGet, "/health", ""); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("after SetReady(false): status %d, want 503", rr.Code)
	}
}

func TestTTFT(t *testing.T) {
	const ttft = 30 * time.Millisecond
	for _, body := range []string{chatBody, chatStreamBody} {
		s, _ := newTestServer(t, func(c *Config) { c.TTFT = ttft })
		start := time.Now()
		rr := do(t, s.Handler(), http.MethodPost, "/v1/chat/completions", body)
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d", rr.Code)
		}
		if elapsed := time.Since(start); elapsed < ttft {
			t.Errorf("request took %v, want at least %v", elapsed, ttft)
		}
		count, sum := histogram(t, s)
		if count != 1 || sum < ttft.Seconds() {
			t.Errorf("ttft histogram count=%d sum=%v, want 1 sample of at least %v", count, sum, ttft.Seconds())
		}
	}
}

func TestErrorRate(t *testing.T) {
	tests := []struct {
		name       string
		rate       float64
		wantErrors int
	}{
		{"never", 0, 0},
		{"always", 1, 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, func(c *Config) { c.ErrorRate = tt.rate })
			h := s.Handler()
			errs := 0
			for range 20 {
				rr := do(t, h, http.MethodPost, "/v1/chat/completions", chatStreamBody)
				if rr.Code == http.StatusInternalServerError {
					errs++
					var e errorResponse
					if err := json.Unmarshal(rr.Body.Bytes(), &e); err != nil || e.Error.Type != "server_error" {
						t.Errorf("injected error body %q is not an OpenAI error", rr.Body)
					}
				}
			}
			if errs != tt.wantErrors {
				t.Errorf("got %d errors, want %d", errs, tt.wantErrors)
			}
			if got := testutil.ToFloat64(s.metrics.errors); got != float64(tt.wantErrors) {
				t.Errorf("error counter = %v, want %d", got, tt.wantErrors)
			}
			if got := testutil.ToFloat64(s.metrics.success.WithLabelValues("stop")); got != float64(20-tt.wantErrors) {
				t.Errorf("success counter = %v, want %d", got, 20-tt.wantErrors)
			}
		})
	}
}

func TestErrorRateIsReproducibleWithSeed(t *testing.T) {
	run := func() []int {
		s, _ := newTestServer(t, func(c *Config) { c.ErrorRate = 0.5 }, WithRand(rand.New(rand.NewPCG(1, 2))))
		h := s.Handler()
		codes := make([]int, 0, 50)
		for range 50 {
			codes = append(codes, do(t, h, http.MethodPost, "/v1/chat/completions", chatBody).Code)
		}
		return codes
	}
	first, second := run(), run()
	failed := 0
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("request %d: status %d then %d with the same seed", i, first[i], second[i])
		}
		if first[i] == http.StatusInternalServerError {
			failed++
		}
	}
	if failed == 0 || failed == len(first) {
		t.Errorf("%d of %d requests failed at rate 0.5", failed, len(first))
	}
}

func TestKVCacheUsageIsClamped(t *testing.T) {
	s, _ := newTestServer(t, func(c *Config) { c.KVCachePerRequest = 0.4 })
	tests := []struct {
		running int
		want    float64
	}{
		{0, 0},
		{1, 0.4},
		{2, 0.8},
		{3, 1},
		{10, 1},
	}
	for _, tt := range tests {
		s.observeLoad(tt.running, 0)
		kv, gpu := testutil.ToFloat64(s.metrics.kvCache), testutil.ToFloat64(s.metrics.gpuCache)
		if kv != tt.want || gpu != tt.want {
			t.Errorf("running=%d: kv=%v gpu=%v, want %v", tt.running, kv, gpu, tt.want)
		}
	}
}

func TestConcurrencyLimitQueuesThenRuns(t *testing.T) {
	s, ts := newLoadServer(t)
	cancelA := holdSlot(t, ts)
	waitLoad(t, s, 1, 0, 0.1)

	done := make(chan int, 1)
	go func() {
		resp, err := post(context.Background(), ts, `{"model":"mock-model","max_tokens":1,"prompt":"hi"}`)
		if err != nil {
			t.Errorf("queued request: %v", err)
			done <- 0
			return
		}
		_ = resp.Body.Close()
		done <- resp.StatusCode
	}()
	waitLoad(t, s, 1, 1, 0.1)

	cancelA()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("queued request: status %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued request never ran after the slot freed")
	}
	waitLoad(t, s, 0, 0, 0)
}

func TestConcurrencyLimitCancelWhileQueued(t *testing.T) {
	s, ts := newLoadServer(t)
	cancelA := holdSlot(t, ts)
	waitLoad(t, s, 1, 0, 0.1)

	ctx, cancelB := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		resp, err := post(ctx, ts, `{"model":"mock-model","prompt":"hi"}`)
		if err == nil {
			_ = resp.Body.Close()
		}
		errc <- err
	}()
	waitLoad(t, s, 1, 1, 0.1)

	cancelB()
	if err := <-errc; err == nil {
		t.Error("expected the queued request to fail after cancel")
	}
	waitLoad(t, s, 1, 0, 0.1)

	cancelA()
	waitLoad(t, s, 0, 0, 0)
}

// newLoadServer returns a server with one slot whose requests stream slowly
// enough to stay running until the test cancels them.
func newLoadServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s, _ := newTestServer(t, func(c *Config) {
		c.MaxConcurrency = 1
		c.OutputTokens = 10000
		c.TokensPerSecond = 50
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

// holdSlot starts a streaming request, waits until it is producing tokens and
// returns a func that cancels it.
func holdSlot(t *testing.T, ts *httptest.Server) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	resp, err := post(ctx, ts, `{"model":"mock-model","stream":true,"prompt":"hi"}`)
	if err != nil {
		t.Fatalf("hold slot: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatalf("read first event: %v", err)
	}
	return cancel
}

func post(ctx context.Context, ts *httptest.Server, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/completions", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	return ts.Client().Do(req)
}

func waitLoad(t *testing.T, s *Server, running, waiting, kv float64) {
	t.Helper()
	eventually(t, func() bool {
		return testutil.ToFloat64(s.metrics.running) == running &&
			testutil.ToFloat64(s.metrics.waiting) == waiting &&
			testutil.ToFloat64(s.metrics.kvCache) == kv &&
			testutil.ToFloat64(s.metrics.gpuCache) == kv
	}, "running=%v waiting=%v kv=%v", running, waiting, kv)
}

func histogram(t *testing.T, s *Server) (uint64, float64) {
	t.Helper()
	families, err := s.metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == metricTTFT {
			h := f.GetMetric()[0].GetHistogram()
			return h.GetSampleCount(), h.GetSampleSum()
		}
	}
	t.Fatalf("%s not gathered", metricTTFT)
	return 0, 0
}
