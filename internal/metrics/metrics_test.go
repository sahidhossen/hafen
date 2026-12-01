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
	"math"
	"slices"
	"testing"
)

// vllmText mirrors the shape of a vLLM V1 /metrics response: engine and
// model_name labels on every series, a histogram, and a counter split by
// finished_reason.
const vllmText = `# HELP vllm:num_requests_running Number of requests in model execution batches.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="llama"} 3.0
# HELP vllm:num_requests_waiting Number of requests waiting to be processed.
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="llama"} 5.0
# HELP vllm:kv_cache_usage_perc KV-cache usage. 1 means 100 percent usage.
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="llama"} 0.426
# HELP vllm:request_success_total Count of successfully processed requests.
# TYPE vllm:request_success_total counter
vllm:request_success_total{engine="0",finished_reason="stop",model_name="llama"} 12.0
vllm:request_success_total{engine="0",finished_reason="length",model_name="llama"} 4.0
vllm:request_success_total{engine="0",finished_reason="abort",model_name="llama"} 0.0
# HELP vllm:request_success_created Count of successfully processed requests.
# TYPE vllm:request_success_created gauge
vllm:request_success_created{engine="0",finished_reason="stop",model_name="llama"} 1.7e+09
# HELP vllm:time_to_first_token_seconds Histogram of time to first token in seconds.
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{engine="0",le="0.001",model_name="llama"} 0.0
vllm:time_to_first_token_seconds_bucket{engine="0",le="+Inf",model_name="llama"} 16.0
vllm:time_to_first_token_seconds_count{engine="0",model_name="llama"} 16.0
vllm:time_to_first_token_seconds_sum{engine="0",model_name="llama"} 2.5
`

const twoModelsText = `# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="a"} 2
vllm:num_requests_waiting{engine="1",model_name="a"} 3
vllm:num_requests_waiting{engine="0",model_name="b"} 7
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="a"} 1
vllm:num_requests_running{engine="1",model_name="a"} NaN
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="a"} 0.2
vllm:kv_cache_usage_perc{engine="1",model_name="a"} 0.9
vllm:kv_cache_usage_perc{engine="0",model_name="b"} 0.5
`

const legacyText = `# TYPE vllm:gpu_cache_usage_perc gauge
vllm:gpu_cache_usage_perc{model_name="old"} 0.155
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="old"} 0
`

const nanText = `# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="m"} NaN
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="m"} NaN
vllm:num_requests_waiting{engine="1",model_name="m"} 4
`

const customText = `# TYPE queue_size gauge
queue_size 9
# TYPE kv gauge
kv 1.7
`

type want struct {
	value float64
	found bool
}

func TestExtraction(t *testing.T) {
	vllm := VLLMNames()
	tests := []struct {
		name     string
		body     string
		names    Names
		filter   Filter
		waiting  want
		running  want
		requests want
		kv       want
	}{
		{
			name:     "vllm v1 output",
			body:     vllmText,
			names:    vllm,
			waiting:  want{5, true},
			running:  want{3, true},
			requests: want{16, true},
			kv:       want{43, true},
		},
		{
			name:     "filter by served model",
			body:     vllmText,
			names:    vllm,
			filter:   Filter{"model_name": "llama"},
			waiting:  want{5, true},
			running:  want{3, true},
			requests: want{16, true},
			kv:       want{43, true},
		},
		{
			name:   "filter matches nothing",
			body:   vllmText,
			names:  vllm,
			filter: Filter{"model_name": "other"},
		},
		{
			name:    "several engines and models summed per model",
			body:    twoModelsText,
			names:   vllm,
			filter:  Filter{"model_name": "a"},
			waiting: want{5, true},
			running: want{1, true},
			kv:      want{90, true},
		},
		{
			name:    "no filter sums all models",
			body:    twoModelsText,
			names:   vllm,
			waiting: want{12, true},
			running: want{1, true},
			kv:      want{90, true},
		},
		{
			name:    "legacy kv cache name",
			body:    legacyText,
			names:   vllm,
			waiting: want{0, true},
			kv:      want{16, true},
		},
		{
			name:    "NaN series skipped",
			body:    nanText,
			names:   vllm,
			waiting: want{4, true},
		},
		{
			name:    "custom runtime without kv cache",
			body:    customText,
			names:   Names{Waiting: "queue_size"},
			waiting: want{9, true},
		},
		{
			name:    "kv cache clamped to 100",
			body:    customText,
			names:   Names{Waiting: "queue_size", KVCache: "kv"},
			waiting: want{9, true},
			kv:      want{100, true},
		},
		{
			name:  "empty body",
			body:  "",
			names: vllm,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := Parse([]byte(tt.body), "text/plain; version=0.0.4; charset=utf-8")
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			check := func(what string, got float64, found bool, w want) {
				t.Helper()
				if found != w.found || got != w.value {
					t.Errorf("%s = %v, %v; want %v, %v", what, got, found, w.value, w.found)
				}
			}
			v, ok := s.Waiting(tt.names, tt.filter)
			check("Waiting", v, ok, tt.waiting)
			v, ok = s.Running(tt.names, tt.filter)
			check("Running", v, ok, tt.running)
			v, ok = s.Requests(tt.names, tt.filter)
			check("Requests", v, ok, tt.requests)
			kv, ok := s.KVCachePercent(tt.names, tt.filter)
			check("KVCachePercent", float64(kv), ok, tt.kv)
		})
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		contentType string
		wantErr     bool
		wantWaiting want
		wantReqs    want
	}{
		{
			name:        "classic text",
			body:        vllmText,
			contentType: "text/plain; version=0.0.4",
			wantWaiting: want{5, true},
			wantReqs:    want{16, true},
		},
		{
			name:        "no content type",
			body:        vllmText,
			wantWaiting: want{5, true},
			wantReqs:    want{16, true},
		},
		{
			name: "openmetrics",
			body: `# HELP vllm:num_requests_waiting Waiting.
# TYPE vllm:num_requests_waiting gauge
# UNIT vllm:num_requests_waiting requests
vllm:num_requests_waiting{engine="0",model_name="m {x}"} 2.0 1.7e9
# TYPE vllm:request_success counter
vllm:request_success_total{engine="0",model_name="m"} 3.0 # {trace_id="a b"} 1.0 1.7e9
vllm:request_success_created{engine="0",model_name="m"} 1.7e9
# TYPE build info
build_info{version="1"} 1
# EOF
`,
			contentType: "application/openmetrics-text; version=1.0.0; charset=utf-8",
			wantWaiting: want{2, true},
			wantReqs:    want{3, true},
		},
		{
			name:        "malformed text",
			body:        "vllm:num_requests_waiting{engine=\"0\" 1\n",
			contentType: "text/plain",
			wantErr:     true,
		},
		{
			name:        "protobuf rejected",
			body:        "",
			contentType: "application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited",
			wantErr:     true,
		},
		{
			name:        "bad content type",
			body:        vllmText,
			contentType: "text/plain; ;;",
			wantErr:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := Parse([]byte(tt.body), tt.contentType)
			if tt.wantErr {
				if err == nil {
					t.Fatal("Parse succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			v, ok := s.Waiting(VLLMNames(), nil)
			if v != tt.wantWaiting.value || ok != tt.wantWaiting.found {
				t.Errorf("Waiting = %v, %v; want %+v", v, ok, tt.wantWaiting)
			}
			v, ok = s.Requests(VLLMNames(), nil)
			if v != tt.wantReqs.value || ok != tt.wantReqs.found {
				t.Errorf("Requests = %v, %v; want %+v", v, ok, tt.wantReqs)
			}
		})
	}
}

func TestBuckets(t *testing.T) {
	const twoEngines = `# TYPE ttft histogram
ttft_bucket{engine="0",model="a",le="0.1"} 2
ttft_bucket{engine="0",model="a",le="0.5"} 5
ttft_bucket{engine="0",model="a",le="+Inf"} 6
ttft_count{engine="0",model="a"} 6
ttft_sum{engine="0",model="a"} 1.5
ttft_bucket{engine="1",model="a",le="0.1"} 1
ttft_bucket{engine="1",model="a",le="0.5"} 1
ttft_bucket{engine="1",model="a",le="+Inf"} 3
ttft_count{engine="1",model="a"} 3
ttft_sum{engine="1",model="a"} 4
ttft_bucket{engine="0",model="b",le="0.1"} 9
ttft_bucket{engine="0",model="b",le="0.5"} 9
ttft_bucket{engine="0",model="b",le="+Inf"} 9
ttft_count{engine="0",model="b"} 9
ttft_sum{engine="0",model="b"} 0.2
`
	want := []Bucket{{UpperBound: 0.1, Count: 3}, {UpperBound: 0.5, Count: 6}, {UpperBound: math.Inf(1), Count: 9}}
	for _, contentType := range []string{"", contentTypeOpenMetrics + "; version=1.0.0"} {
		t.Run("content type "+contentType, func(t *testing.T) {
			s, err := Parse([]byte(twoEngines), contentType)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got, found := s.Buckets("ttft", Filter{"model": "a"})
			if !found || !slices.Equal(got, want) {
				t.Errorf("Buckets() = %v, %v, want %v, true", got, found, want)
			}
			if _, found := s.Buckets("ttft", Filter{"model": "c"}); found {
				t.Error("Buckets() found a series for a model with none")
			}
			if _, found := s.Buckets("missing", nil); found {
				t.Error("Buckets() found a missing histogram")
			}
		})
	}
}

func TestEmpty(t *testing.T) {
	empty, err := Parse(nil, "")
	if err != nil {
		t.Fatalf("parse empty body: %v", err)
	}
	if !empty.Empty() {
		t.Error("an empty body should give an empty sample")
	}
	s, err := Parse([]byte("te_queue_size 0\n"), "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if s.Empty() {
		t.Error("a sample with a series should not be empty")
	}
}
