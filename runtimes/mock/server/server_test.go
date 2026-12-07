package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func newTestServer(t *testing.T, mutate func(*Config), opts ...Option) (*Server, *logRecorder) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.OutputTokens = 3
	if mutate != nil {
		mutate(&cfg)
	}
	rec := &logRecorder{}
	s, err := New(cfg, slog.New(rec), opts...)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	s.SetReady(true)
	return s, rec
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHealth(t *testing.T) {
	s, _ := newTestServer(t, nil)
	h := s.Handler()

	s.SetReady(false)
	if rr := do(t, h, http.MethodGet, "/health", ""); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("not ready: got status %d, want 503", rr.Code)
	}
	s.SetReady(true)
	if rr := do(t, h, http.MethodGet, "/health", ""); rr.Code != http.StatusOK {
		t.Errorf("ready: got status %d, want 200", rr.Code)
	}
}

func TestModels(t *testing.T) {
	s, _ := newTestServer(t, func(c *Config) { c.ModelName = "llama" })
	rr := do(t, s.Handler(), http.MethodGet, "/v1/models", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rr.Code)
	}
	var got modelList
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Object != "list" || len(got.Data) != 1 || got.Data[0].ID != "llama" || got.Data[0].Object != "model" {
		t.Errorf("unexpected model list: %+v", got)
	}
}

func TestChatCompletions(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantText   string
		wantFinish string
		wantUsage  usage
	}{
		{
			name:       "string content",
			body:       `{"model":"mock-model","messages":[{"role":"user","content":"hello there world"}]}`,
			wantText:   "token0 token1 token2",
			wantFinish: "stop",
			wantUsage:  usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6},
		},
		{
			name: "content parts and system message",
			body: `{"model":"mock-model","messages":[{"role":"system","content":"be brief"},` +
				`{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"x"}}]}]}`,
			wantText:   "token0 token1 token2",
			wantFinish: "stop",
			wantUsage:  usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6},
		},
		{
			name:       "max_tokens caps output",
			body:       `{"model":"mock-model","max_tokens":2,"messages":[{"role":"user","content":"hi"}]}`,
			wantText:   "token0 token1",
			wantFinish: "length",
			wantUsage:  usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
		},
		{
			name:       "max_tokens above configured output",
			body:       `{"model":"mock-model","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
			wantText:   "token0 token1 token2",
			wantFinish: "stop",
			wantUsage:  usage{PromptTokens: 1, CompletionTokens: 3, TotalTokens: 4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			rr := do(t, s.Handler(), http.MethodPost, "/v1/chat/completions", tt.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200: %s", rr.Code, rr.Body)
			}
			if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			var got chatCompletion
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.Object != "chat.completion" || got.Model != "mock-model" || !strings.HasPrefix(got.ID, "chatcmpl-") {
				t.Errorf("unexpected envelope: %+v", got)
			}
			if len(got.Choices) != 1 {
				t.Fatalf("got %d choices, want 1", len(got.Choices))
			}
			c := got.Choices[0]
			if c.Message.Role != "assistant" || c.Message.Content != tt.wantText || c.FinishReason != tt.wantFinish {
				t.Errorf("unexpected choice: %+v", c)
			}
			if got.Usage != tt.wantUsage {
				t.Errorf("usage = %+v, want %+v", got.Usage, tt.wantUsage)
			}
		})
	}
}

func TestChatCompletionsResponseText(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*Config)
		wantText  string
	}{
		{
			name:      "unset keeps filler tokens",
			configure: nil,
			wantText:  "token0 token1 token2",
		},
		{
			name: "set streams the text word by word",
			configure: func(c *Config) {
				c.ResponseText = "hello readable world"
			},
			wantText: "hello readable world",
		},
		{
			name: "shorter than the token count repeats",
			configure: func(c *Config) {
				c.ResponseText = "hi there"
			},
			wantText: "hi there hi",
		},
	}
	body := `{"model":"mock-model","messages":[{"role":"user","content":"hello"}]}`
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, tt.configure)
			rr := do(t, s.Handler(), http.MethodPost, "/v1/chat/completions", body)
			if rr.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200: %s", rr.Code, rr.Body)
			}
			var got chatCompletion
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(got.Choices) != 1 {
				t.Fatalf("got %d choices, want 1", len(got.Choices))
			}
			if c := got.Choices[0].Message.Content; c != tt.wantText {
				t.Errorf("content = %q, want %q", c, tt.wantText)
			}
		})
	}
}

func TestCompletions(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantText   string
		wantFinish string
		wantUsage  usage
	}{
		{
			name:       "string prompt",
			body:       `{"model":"mock-model","prompt":"once upon a time"}`,
			wantText:   "token0 token1 token2",
			wantFinish: "stop",
			wantUsage:  usage{PromptTokens: 4, CompletionTokens: 3, TotalTokens: 7},
		},
		{
			name:       "one-element array prompt",
			body:       `{"model":"mock-model","prompt":["one two three"]}`,
			wantText:   "token0 token1 token2",
			wantFinish: "stop",
			wantUsage:  usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6},
		},
		{
			name:       "max_tokens caps output",
			body:       `{"model":"mock-model","prompt":"x","max_tokens":1}`,
			wantText:   "token0",
			wantFinish: "length",
			wantUsage:  usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			rr := do(t, s.Handler(), http.MethodPost, "/v1/completions", tt.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200: %s", rr.Code, rr.Body)
			}
			var got completion
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.Object != "text_completion" || got.Model != "mock-model" || !strings.HasPrefix(got.ID, "cmpl-") {
				t.Errorf("unexpected envelope: %+v", got)
			}
			if len(got.Choices) != 1 {
				t.Fatalf("got %d choices, want 1", len(got.Choices))
			}
			c := got.Choices[0]
			if c.Text != tt.wantText || c.FinishReason == nil || *c.FinishReason != tt.wantFinish {
				t.Errorf("unexpected choice: %+v", c)
			}
			if got.Usage == nil || *got.Usage != tt.wantUsage {
				t.Errorf("usage = %+v, want %+v", got.Usage, tt.wantUsage)
			}
			if n := testutil.ToFloat64(s.metrics.tokens); n != float64(tt.wantUsage.CompletionTokens) {
				t.Errorf("%s = %v, want %d", metricTokens, n, tt.wantUsage.CompletionTokens)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		body       string
		wantStatus int
		wantParam  string
		wantCode   string
		wantMsg    string
	}{
		{"chat bad json", "/v1/chat/completions", `{"model":`, 400, "", "", "invalid JSON"},
		{"chat missing model", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, 400, "model", "", "model is required"},
		{"chat unknown model", "/v1/chat/completions", `{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`,
			404, "model", "model_not_found", `"gpt-4" does not exist`},
		{"chat missing messages", "/v1/chat/completions", `{"model":"mock-model"}`, 400, "messages", "", "messages is required"},
		{"chat bad content", "/v1/chat/completions", `{"model":"mock-model","messages":[{"role":"user","content":42}]}`,
			400, "messages", "", "messages[0]"},
		{"chat zero max_tokens", "/v1/chat/completions", `{"model":"mock-model","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`,
			400, "max_tokens", "", "max_tokens"},
		{"completions bad json", "/v1/completions", `not json`, 400, "", "", "invalid JSON"},
		{"completions missing model", "/v1/completions", `{"prompt":"hi"}`, 400, "model", "", "model is required"},
		{"completions unknown model", "/v1/completions", `{"model":"other","prompt":"hi"}`, 404, "model", "model_not_found", "does not exist"},
		{"completions missing prompt", "/v1/completions", `{"model":"mock-model"}`, 400, "prompt", "", "prompt is required"},
		{"completions empty prompt list", "/v1/completions", `{"model":"mock-model","prompt":[]}`, 400, "prompt", "", "must not be empty"},
		{"completions multiple prompts", "/v1/completions", `{"model":"mock-model","prompt":["a","b"]}`,
			400, "prompt", "", "only one prompt is supported"},
		{"completions body too large", "/v1/completions",
			`{"model":"mock-model","prompt":"` + strings.Repeat("a", maxBodyBytes) + `"}`, 413, "", "", "exceeds"},
		{"completions bad prompt", "/v1/completions", `{"model":"mock-model","prompt":{"a":1}}`, 400, "prompt", "", "string or an array"},
		{"completions negative max_tokens", "/v1/completions", `{"model":"mock-model","prompt":"hi","max_tokens":-5}`,
			400, "max_tokens", "", "max_tokens"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			rr := do(t, s.Handler(), http.MethodPost, tt.path, tt.body)
			if rr.Code != tt.wantStatus {
				t.Fatalf("got status %d, want %d: %s", rr.Code, tt.wantStatus, rr.Body)
			}
			var got errorResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode error body %q: %v", rr.Body, err)
			}
			e := got.Error
			if e.Type != "invalid_request_error" || !strings.Contains(e.Message, tt.wantMsg) {
				t.Errorf("unexpected error: %+v", e)
			}
			if deref(e.Param) != tt.wantParam || deref(e.Code) != tt.wantCode {
				t.Errorf("param=%q code=%q, want param=%q code=%q", deref(e.Param), deref(e.Code), tt.wantParam, tt.wantCode)
			}
		})
	}
}

func TestMethodNotAllowed(t *testing.T) {
	s, _ := newTestServer(t, nil)
	if rr := do(t, s.Handler(), http.MethodGet, "/v1/chat/completions", ""); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("got status %d, want 405", rr.Code)
	}
}

func TestStreaming(t *testing.T) {
	tests := []struct {
		name string
		path string
		body string
		// wantContent is the concatenated generated text across chunks.
		wantContent string
		wantFinish  string
		wantUsage   *usage
	}{
		{
			name:        "chat",
			path:        "/v1/chat/completions",
			body:        `{"model":"mock-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantContent: "token0 token1 token2",
			wantFinish:  "stop",
		},
		{
			name: "chat with usage",
			path: "/v1/chat/completions",
			body: `{"model":"mock-model","stream":true,"stream_options":{"include_usage":true},"max_tokens":2,` +
				`"messages":[{"role":"user","content":"hi you"}]}`,
			wantContent: "token0 token1",
			wantFinish:  "length",
			wantUsage:   &usage{PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4},
		},
		{
			name:        "completions",
			path:        "/v1/completions",
			body:        `{"model":"mock-model","stream":true,"prompt":"hi"}`,
			wantContent: "token0 token1 token2",
			wantFinish:  "stop",
		},
		{
			name:        "completions with usage",
			path:        "/v1/completions",
			body:        `{"model":"mock-model","stream":true,"stream_options":{"include_usage":true},"prompt":"a b c"}`,
			wantContent: "token0 token1 token2",
			wantFinish:  "stop",
			wantUsage:   &usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			rr := do(t, s.Handler(), http.MethodPost, tt.path, tt.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200: %s", rr.Code, rr.Body)
			}
			if ct := rr.Header().Get("Content-Type"); ct != "text/event-stream" {
				t.Errorf("Content-Type = %q", ct)
			}
			events := parseSSE(t, rr.Body.String())
			if len(events) == 0 || events[len(events)-1] != "[DONE]" {
				t.Fatalf("stream does not end with [DONE]: %q", events)
			}

			var content, finish string
			var gotUsage *usage
			ids := map[string]bool{}
			for _, ev := range events[:len(events)-1] {
				var c struct {
					ID      string `json:"id"`
					Object  string `json:"object"`
					Model   string `json:"model"`
					Choices []struct {
						Text  string `json:"text"`
						Delta struct {
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"delta"`
						FinishReason *string `json:"finish_reason"`
					} `json:"choices"`
					Usage *usage `json:"usage"`
				}
				if err := json.Unmarshal([]byte(ev), &c); err != nil {
					t.Fatalf("chunk %q is not JSON: %v", ev, err)
				}
				ids[c.ID] = true
				wantObject := "text_completion"
				if strings.Contains(tt.path, "chat") {
					wantObject = "chat.completion.chunk"
				}
				if c.Object != wantObject || c.Model != "mock-model" {
					t.Errorf("unexpected chunk envelope: %s", ev)
				}
				if c.Usage != nil {
					gotUsage = c.Usage
					if len(c.Choices) != 0 {
						t.Errorf("usage chunk has choices: %s", ev)
					}
				}
				for _, ch := range c.Choices {
					content += ch.Text + ch.Delta.Content
					if ch.FinishReason != nil {
						if finish != "" {
							t.Errorf("finish_reason sent twice")
						}
						finish = *ch.FinishReason
					}
				}
			}
			if len(ids) != 1 {
				t.Errorf("chunks carry %d distinct ids, want 1", len(ids))
			}
			if content != tt.wantContent {
				t.Errorf("content = %q, want %q", content, tt.wantContent)
			}
			if finish != tt.wantFinish {
				t.Errorf("finish_reason = %q, want %q", finish, tt.wantFinish)
			}
			if (gotUsage == nil) != (tt.wantUsage == nil) || (gotUsage != nil && *gotUsage != *tt.wantUsage) {
				t.Errorf("usage = %+v, want %+v", gotUsage, tt.wantUsage)
			}
		})
	}
}

func TestChatStreamStartsWithRole(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rr := do(t, s.Handler(), http.MethodPost, "/v1/chat/completions",
		`{"model":"mock-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	events := parseSSE(t, rr.Body.String())
	if len(events) == 0 || !strings.Contains(events[0], `"delta":{"role":"assistant"}`) {
		t.Errorf("first chunk does not carry the assistant role: %q", events)
	}
}

func TestStreamPacing(t *testing.T) {
	s, _ := newTestServer(t, func(c *Config) {
		c.OutputTokens = 5
		c.TokensPerSecond = 100
	})
	start := time.Now()
	rr := do(t, s.Handler(), http.MethodPost, "/v1/completions", `{"model":"mock-model","stream":true,"prompt":"hi"}`)
	elapsed := time.Since(start)
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d", rr.Code)
	}
	// 5 tokens at 100/s take at least 50ms.
	if elapsed < 50*time.Millisecond {
		t.Errorf("stream took %v, want at least 50ms", elapsed)
	}
}

func TestStreamCancellation(t *testing.T) {
	tests := []struct {
		name string
		path string
		body string
	}{
		{"chat", "/v1/chat/completions", `{"model":"mock-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"completions", "/v1/completions", `{"model":"mock-model","stream":true,"prompt":"hi"}`},
		{"non-streaming", "/v1/completions", `{"model":"mock-model","prompt":"hi"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, rec := newTestServer(t, func(c *Config) {
				c.OutputTokens = 10000
				c.TokensPerSecond = 50
			})
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tt.body, `"stream":true`) {
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatalf("request: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				// Wait for the first event so the handler is mid-stream.
				if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
					t.Fatalf("read first event: %v", err)
				}
				cancel()
			} else {
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
				resp, err := ts.Client().Do(req)
				if err == nil {
					_ = resp.Body.Close()
					t.Fatalf("expected request to be cancelled, got status %d", resp.StatusCode)
				}
			}

			rec.eventually(t, "request cancelled by client")
		})
	}
}

func TestGenerateStopsOnCancelledContext(t *testing.T) {
	for _, tps := range []float64{0, 1000} {
		s, _ := newTestServer(t, func(c *Config) { c.TokensPerSecond = tps })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.generate(ctx, generation{tokens: 100}, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("tps=%v: got %v, want context.Canceled", tps, err)
		}
	}
}

func TestGenerateStopsOnEmitError(t *testing.T) {
	s, _ := newTestServer(t, nil)
	boom := errors.New("boom")
	calls := 0
	_, err := s.generate(context.Background(), generation{tokens: 10}, func(string) error {
		calls++
		return boom
	})
	if !errors.Is(err, boom) || calls != 1 {
		t.Errorf("got err=%v after %d calls, want boom after 1", err, calls)
	}
}

func parseSSE(t *testing.T, body string) []string {
	t.Helper()
	var events []string
	for block := range strings.SplitSeq(body, "\n\n") {
		if block == "" {
			continue
		}
		data, ok := strings.CutPrefix(block, "data: ")
		if !ok || strings.Contains(data, "\n") {
			t.Fatalf("malformed SSE event %q", block)
		}
		events = append(events, data)
	}
	return events
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// logRecorder is a slog.Handler that records messages so tests can observe
// handler goroutines that finish after the client has already returned.
type logRecorder struct {
	mu       sync.Mutex
	messages []string
}

func (r *logRecorder) has(msg string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.messages, msg)
}

func (r *logRecorder) eventually(t *testing.T, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !r.has(msg) {
		if time.Now().After(deadline) {
			t.Fatalf("log message %q not seen within 5s", msg)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, rec.Message)
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }

func (r *logRecorder) WithGroup(string) slog.Handler { return r }
