package loadtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

const mockOutputTokens = 8

// startMock serves the mock runtime on a test server and returns its URL.
func startMock(t *testing.T, mutate func(*server.Config), opts ...server.Option) string {
	t.Helper()
	cfg := server.DefaultConfig()
	cfg.OutputTokens = mockOutputTokens
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := server.New(cfg, slog.New(slog.DiscardHandler), opts...)
	if err != nil {
		t.Fatalf("new mock server: %v", err)
	}
	s.SetReady(true)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

func newTestClient(t *testing.T, url string, mutate func(*ClientConfig)) *Client {
	t.Helper()
	cfg := ClientConfig{
		BaseURL:     url,
		Model:       server.DefaultModelName,
		Prompt:      "hello there",
		MaxTokens:   64,
		Stream:      true,
		Timeout:     10 * time.Second,
		Connections: 4,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	return c
}

func runAgainst(t *testing.T, c *Client, concurrency, requests int) Report {
	t.Helper()
	r, err := Run(context.Background(), Options{
		Sender:   c,
		Profile:  Constant{Concurrency: concurrency},
		Requests: requests,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	return r
}

func TestNewClientValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ClientConfig)
		wantErr string
	}{
		{name: "relative url", mutate: func(c *ClientConfig) { c.BaseURL = "localhost:8000" }, wantErr: "absolute http"},
		{name: "other scheme", mutate: func(c *ClientConfig) { c.BaseURL = "ftp://host" }, wantErr: "absolute http"},
		{name: "unparsable url", mutate: func(c *ClientConfig) { c.BaseURL = "http://[::1" }, wantErr: "parse url"},
		{name: "no model", mutate: func(c *ClientConfig) { c.Model = " " }, wantErr: "model"},
		{name: "zero max tokens", mutate: func(c *ClientConfig) { c.MaxTokens = 0 }, wantErr: "max tokens"},
		{name: "zero timeout", mutate: func(c *ClientConfig) { c.Timeout = 0 }, wantErr: "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := ClientConfig{BaseURL: "http://localhost:8000", Model: "m", MaxTokens: 1, Timeout: time.Second}
			tt.mutate(&cfg)
			_, err := NewClient(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("NewClient() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestRequestBody(t *testing.T) {
	tests := []struct {
		name       string
		stream     bool
		wantStream string
	}{
		{name: "streaming asks for usage", stream: true, wantStream: `"stream":true,"stream_options":{"include_usage":true}}`},
		{name: "non-streaming has no stream options", stream: false, wantStream: `"stream":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got = r.Method + " " + r.URL.Path + " " + string(b)
				http.Error(w, "stop", http.StatusTeapot)
			}))
			defer ts.Close()

			c := newTestClient(t, ts.URL+"/", func(c *ClientConfig) { c.Stream = tt.stream; c.MaxTokens = 5 })
			c.Send(context.Background())
			want := `POST /v1/chat/completions {"model":"mock-model","messages":[{"role":"user","content":"hello there"}],` +
				`"max_tokens":5,` + tt.wantStream
			if got != want {
				t.Errorf("request =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestMockCounts(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			url := startMock(t, nil)
			r := runAgainst(t, newTestClient(t, url, func(c *ClientConfig) { c.Stream = stream }), 4, 20)

			if r.Requests != 20 || r.OK != 20 || r.Failed != 0 || r.ErrorRate != 0 {
				t.Errorf("counts = %d/%d/%d rate %v, want 20/20/0 rate 0", r.Requests, r.OK, r.Failed, r.ErrorRate)
			}
			if r.OutputTokens != 20*mockOutputTokens {
				t.Errorf("output tokens = %d, want %d", r.OutputTokens, 20*mockOutputTokens)
			}
			if r.OutputTokensPerSecond <= 0 {
				t.Errorf("output tokens per second = %v, want positive", r.OutputTokensPerSecond)
			}
		})
	}
}

func TestMockMaxTokens(t *testing.T) {
	url := startMock(t, nil)
	r := runAgainst(t, newTestClient(t, url, func(c *ClientConfig) { c.MaxTokens = 3 }), 1, 2)
	if r.OutputTokens != 6 {
		t.Errorf("output tokens = %d, want 6", r.OutputTokens)
	}
}

func TestMockErrorRate(t *testing.T) {
	const requests = 40
	tests := []struct {
		name string
		rate float64
	}{
		{name: "every request fails", rate: 1},
		{name: "about half fail", rate: 0.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The mock draws one number per request from this seeded source,
			// so the number of failures is known whatever the request order.
			want := 0
			expect := rand.New(rand.NewPCG(1, 2))
			for range requests {
				if expect.Float64() < tt.rate {
					want++
				}
			}

			url := startMock(t, func(c *server.Config) { c.ErrorRate = tt.rate }, server.WithRand(rand.New(rand.NewPCG(1, 2))))
			r := runAgainst(t, newTestClient(t, url, nil), 4, requests)

			if r.Requests != requests || r.Failed != want || r.OK != requests-want {
				t.Errorf("counts = %d/%d/%d, want %d/%d/%d", r.Requests, r.OK, r.Failed, requests, requests-want, want)
			}
			if wantRate := float64(want) / requests; r.ErrorRate != wantRate {
				t.Errorf("error rate = %v, want %v", r.ErrorRate, wantRate)
			}
			if r.Errors["http_500"] != want {
				t.Errorf("errors = %v, want http_500: %d", r.Errors, want)
			}
			if r.OutputTokens != (requests-want)*mockOutputTokens {
				t.Errorf("output tokens = %d, want only those of successful requests", r.OutputTokens)
			}
		})
	}
}

func TestMockStreamingTTFT(t *testing.T) {
	const ttft = 40 * time.Millisecond
	// 100 tokens/s puts 10ms between tokens, so the stream lasts well past
	// the first token and TTFT must be measured at the first chunk.
	url := startMock(t, func(c *server.Config) {
		c.TTFT = ttft
		c.TokensPerSecond = 100
	})
	c := newTestClient(t, url, nil)

	s := c.Send(context.Background())
	if s.Err != nil {
		t.Fatalf("Send() error = %v", s.Err)
	}
	if s.TTFT < ttft {
		t.Errorf("ttft = %v, want at least %v", s.TTFT, ttft)
	}
	minDecode := time.Duration(mockOutputTokens-1) * 10 * time.Millisecond
	if s.Latency < s.TTFT+minDecode {
		t.Errorf("latency = %v with ttft %v, want at least %v more for the remaining tokens", s.Latency, s.TTFT, minDecode)
	}
	if !s.Streamed || s.OutputTokens != mockOutputTokens {
		t.Errorf("sample = %+v, want a streamed sample with %d tokens", s, mockOutputTokens)
	}

	r := runAgainst(t, c, 2, 4)
	if r.TTFTSeconds.P50 < ttft.Seconds() {
		t.Errorf("ttft p50 = %v, want at least %v", r.TTFTSeconds.P50, ttft)
	}
	if r.DecodeTokensPerSecond.P50 <= 0 {
		t.Errorf("decode p50 = %v, want positive", r.DecodeTokensPerSecond.P50)
	}
}

func TestMockNonStreamingTTFTIsLatency(t *testing.T) {
	url := startMock(t, func(c *server.Config) { c.TTFT = 20 * time.Millisecond })
	s := newTestClient(t, url, func(c *ClientConfig) { c.Stream = false }).Send(context.Background())
	if s.Err != nil {
		t.Fatalf("Send() error = %v", s.Err)
	}
	if s.TTFT != s.Latency || s.Latency < 20*time.Millisecond {
		t.Errorf("ttft = %v, latency = %v; want equal and at least 20ms", s.TTFT, s.Latency)
	}
	if s.OutputTokens != mockOutputTokens {
		t.Errorf("output tokens = %d, want %d", s.OutputTokens, mockOutputTokens)
	}
}

func TestMockTimeout(t *testing.T) {
	url := startMock(t, func(c *server.Config) { c.TTFT = 5 * time.Second })
	c := newTestClient(t, url, func(c *ClientConfig) { c.Timeout = 50 * time.Millisecond })
	r := runAgainst(t, c, 1, 1)
	if r.Errors[KindTimeout] != 1 {
		t.Errorf("errors = %v, want one timeout", r.Errors)
	}
}

func TestMockUnknownModel(t *testing.T) {
	url := startMock(t, nil)
	s := newTestClient(t, url, func(c *ClientConfig) { c.Model = "other" }).Send(context.Background())
	if s.Err == nil || errorKind(s.Err) != "http_404" || !strings.Contains(s.Err.Error(), "other") {
		t.Errorf("Send() error = %v, want an http_404 naming the model", s.Err)
	}
}

func TestStreamWithoutUsage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, tok := range []string{"a", "b", "c"} {
			chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": tok}}}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer ts.Close()

	s := newTestClient(t, ts.URL, nil).Send(context.Background())
	if s.Err != nil {
		t.Fatalf("Send() error = %v", s.Err)
	}
	if s.OutputTokens != 3 {
		t.Errorf("output tokens = %d, want 3 counted from chunks", s.OutputTokens)
	}
}

func TestInvalidResponses(t *testing.T) {
	tests := []struct {
		name   string
		stream bool
		body   string
	}{
		{name: "truncated stream", stream: true, body: `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n"},
		{name: "malformed chunk", stream: true, body: "data: {oops\n\ndata: [DONE]\n\n"},
		{name: "malformed json body", stream: false, body: `{"choices":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tt.body)
			}))
			defer ts.Close()

			s := newTestClient(t, ts.URL, func(c *ClientConfig) { c.Stream = tt.stream }).Send(context.Background())
			if kind := errorKind(s.Err); kind != KindInvalidResponse {
				t.Errorf("error kind = %q (%v), want %q", kind, s.Err, KindInvalidResponse)
			}
		})
	}
}

func TestConnectionError(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	url := ts.URL
	ts.Close()

	s := newTestClient(t, url, nil).Send(context.Background())
	if kind := errorKind(s.Err); kind != KindConnection {
		t.Errorf("error kind = %q (%v), want %q", kind, s.Err, KindConnection)
	}
}

func TestMockProfiles(t *testing.T) {
	tests := []struct {
		name     string
		profile  Profile
		duration time.Duration
		// minSendWindow is a lower bound on when the last request started.
		minSendWindow time.Duration
	}{
		{name: ProfileConstant, profile: Constant{Concurrency: 3}, duration: 200 * time.Millisecond},
		{name: ProfileRamp, profile: Ramp{Start: 1, End: 4, Duration: 100 * time.Millisecond}, duration: 250 * time.Millisecond},
		{
			// The second burst cannot start before 200ms, so a request
			// started after that proves the profile came back from idle.
			name:          ProfileBurst,
			profile:       Burst{High: 4, HighFor: 100 * time.Millisecond, Low: 0, LowFor: 100 * time.Millisecond},
			duration:      350 * time.Millisecond,
			minSendWindow: 200 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := startMock(t, func(c *server.Config) { c.TokensPerSecond = 200 })
			r, err := Run(context.Background(), Options{
				Sender:   newTestClient(t, url, nil),
				Profile:  tt.profile,
				Duration: tt.duration,
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if r.Profile != tt.name {
				t.Errorf("profile = %q, want %q", r.Profile, tt.name)
			}
			if r.Requests == 0 || r.Failed != 0 {
				t.Errorf("requests = %d, failed = %d; want some requests and no failures", r.Requests, r.Failed)
			}
			if r.OutputTokens != r.OK*mockOutputTokens {
				t.Errorf("output tokens = %d, want %d", r.OutputTokens, r.OK*mockOutputTokens)
			}
			if r.SendDurationSeconds < tt.minSendWindow.Seconds() {
				t.Errorf("last request started at %vs, want at least %v", r.SendDurationSeconds, tt.minSendWindow)
			}
		})
	}
}
