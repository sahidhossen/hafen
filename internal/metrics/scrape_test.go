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

package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

func TestScrape(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		client  Client
		wantErr error
		errText string
		waiting want
	}{
		{
			name: "text format",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.Header.Get("Accept"), "text/plain") {
					t.Errorf("Accept = %q, want text/plain first", r.Header.Get("Accept"))
				}
				w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
				_, _ = io.WriteString(w, vllmText)
			},
			waiting: want{5, true},
		},
		{
			name: "openmetrics format",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/openmetrics-text; version=1.0.0; charset=utf-8")
				_, _ = io.WriteString(w, "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 6.0\n# EOF\n")
			},
			waiting: want{6, true},
		},
		{
			name: "non-200 status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "loading", http.StatusServiceUnavailable)
			},
			errText: "503",
		},
		{
			name: "body over limit",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, strings.Repeat("# padding\n", 100))
			},
			client:  Client{MaxBytes: 500},
			wantErr: ErrTooLarge,
		},
		{
			name: "body at limit",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "vllm:num_requests_waiting 1\n")
			},
			client:  Client{MaxBytes: int64(len("vllm:num_requests_waiting 1\n"))},
			waiting: want{1, true},
		},
		{
			name: "timeout",
			handler: func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			},
			client:  Client{Timeout: 50 * time.Millisecond},
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "unparseable body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "not metrics at all {\n")
			},
			errText: "parse metrics",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(tt.handler)
			t.Cleanup(ts.Close)

			s, err := tt.client.Scrape(context.Background(), ts.URL)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			case tt.errText != "":
				if err == nil || !strings.Contains(err.Error(), tt.errText) {
					t.Fatalf("err = %v, want containing %q", err, tt.errText)
				}
				return
			case err != nil:
				t.Fatalf("Scrape: %v", err)
			}
			v, ok := s.Waiting(VLLMNames(), nil)
			if v != tt.waiting.value || ok != tt.waiting.found {
				t.Errorf("Waiting = %v, %v; want %+v", v, ok, tt.waiting)
			}
		})
	}
}

func TestScrapeDoesNotFollowRedirects(t *testing.T) {
	var hit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = io.WriteString(w, "vllm:num_requests_waiting 1\n")
	}))
	t.Cleanup(other.Close)
	pod := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	t.Cleanup(pod.Close)

	var c Client
	_, err := c.Scrape(context.Background(), pod.URL)
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Errorf("err = %v, want unexpected status 302", err)
	}
	if hit.Load() {
		t.Error("redirect target was requested")
	}
}

func TestScrapeAll(t *testing.T) {
	var inFlight, peak atomic.Int32
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "vllm:num_requests_waiting 2\n")
	}))
	t.Cleanup(ok.Close)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	targets := []Target{
		{Name: "a", URL: ok.URL},
		{Name: "b", URL: failing.URL},
		{Name: "c", URL: ok.URL},
		{Name: "d", URL: ok.URL},
		{Name: "e", URL: ok.URL},
	}
	var c Client
	results := c.ScrapeAll(context.Background(), targets, 2)

	if len(results) != len(targets) {
		t.Fatalf("got %d results, want %d", len(results), len(targets))
	}
	for i, r := range results {
		if r.Target != targets[i] {
			t.Errorf("result %d target = %+v, want %+v", i, r.Target, targets[i])
		}
		if r.Target.Name == "b" {
			if r.Err == nil {
				t.Errorf("target b: want error")
			}
			continue
		}
		if r.Err != nil {
			t.Errorf("target %s: %v", r.Target.Name, r.Err)
			continue
		}
		if v, found := r.Sample.Waiting(VLLMNames(), nil); !found || v != 2 {
			t.Errorf("target %s: Waiting = %v, %v; want 2, true", r.Target.Name, v, found)
		}
	}
	if p := peak.Load(); p > 2 {
		t.Errorf("peak concurrency = %d, want at most 2", p)
	}
}

func TestScrapeAllCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var c Client
	results := c.ScrapeAll(ctx, []Target{{Name: "a", URL: "http://127.0.0.1:1/metrics"}}, 1)
	if !errors.Is(results[0].Err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", results[0].Err)
	}
}

func TestScrapeMockRuntime(t *testing.T) {
	cfg := server.DefaultConfig()
	cfg.ModelName = "my-model"
	srv, err := server.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new mock server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for range 3 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/v1/completions",
			strings.NewReader(`{"model":"my-model","prompt":"hi","max_tokens":2}`))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("completion: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("completion status = %d", resp.StatusCode)
		}
	}

	var c Client
	s, err := c.Scrape(context.Background(), ts.URL+"/metrics")
	if err != nil {
		t.Fatalf("Scrape: %v", err)
	}
	names := VLLMNames()
	f := Filter{"model_name": "my-model"}
	if v, ok := s.Waiting(names, f); !ok || v != 0 {
		t.Errorf("Waiting = %v, %v; want 0, true", v, ok)
	}
	if v, ok := s.Running(names, f); !ok || v != 0 {
		t.Errorf("Running = %v, %v; want 0, true", v, ok)
	}
	if v, ok := s.KVCachePercent(names, f); !ok || v != 0 {
		t.Errorf("KVCachePercent = %v, %v; want 0, true", v, ok)
	}
	if v, ok := s.Requests(names, f); !ok || v != 3 {
		t.Errorf("Requests = %v, %v; want 3, true", v, ok)
	}
	if _, ok := s.Waiting(names, Filter{"model_name": "other"}); ok {
		t.Error("Waiting found for another model")
	}
}
